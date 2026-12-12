package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
)

// progressSink renders engine events for humans on stderr. In live mode (a
// colour-capable terminal) it keeps a single status line at the bottom that
// is redrawn in place; completed units are printed above it. Otherwise it
// prints one plain line per notable event, which is safe for log capture,
// CI and Windows consoles without VT support.
type progressSink struct {
	perSource map[string]int // units discovered per source
	mu        sync.Mutex
	w         io.Writer
	p         *printer
	live      bool
	quiet     bool
	verbose   bool

	total, done, failed int
	running             map[string]string // unit key -> phase
	lastDraw            time.Time
	statusShown         bool
}

func newProgressSink(w io.Writer, color, live, quiet, verbose bool) *progressSink {
	return &progressSink{
		w:       w,
		p:       &printer{out: w, color: color},
		live:    live && color,
		quiet:   quiet,
		verbose: verbose,
		running: map[string]string{},
	}
}

func fieldString(f map[string]any, key string) string {
	if f == nil {
		return ""
	}
	switch v := f[key].(type) {
	case nil:
		return ""
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}

func fieldInt(f map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := f[k].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
	}
	return 0
}

// displayKey turns a unit key (provider/host/owner.../type[/name]) into
// "owner/name" for compact output.
func displayKey(key string) string {
	segs := strings.Split(key, "/")
	n := len(segs)
	switch {
	case n >= 5 && (segs[n-2] == "repo" || segs[n-2] == "gist"):
		return strings.Join(segs[2:n-2], "/") + "/" + segs[n-1]
	case n >= 4 && segs[n-1] == "org":
		return strings.Join(segs[2:n-1], "/") + " (org)"
	default:
		return key
	}
}

// Emit implements engine.EventSink.
func (s *progressSink) Emit(e engine.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch e.Type {
	case engine.EvDiscover, engine.EvRunStart:
		if n := fieldInt(e.Fields, "units", "total"); n > 0 {
			src, _ := e.Fields["source"].(string)
			if e.Type == engine.EvDiscover && src != "" {
				// One event per source: the run's total is their sum.
				if s.perSource == nil {
					s.perSource = map[string]int{}
				}
				s.perSource[src] = n
				s.total = 0
				for _, c := range s.perSource {
					s.total += c
				}
			} else {
				s.total = n
			}
		}
		s.line(e.Message, "")
	case engine.EvUnitStart:
		s.running[e.UnitKey] = "start"
		if s.verbose && !s.live {
			s.line("start "+displayKey(e.UnitKey), "")
		}
	case engine.EvUnitPhase:
		ph := fieldString(e.Fields, "phase")
		if ph == "" {
			ph = e.Message
		}
		s.running[e.UnitKey] = ph
		if s.verbose && !s.live {
			s.line(fmt.Sprintf("%-8s %s", ph, displayKey(e.UnitKey)), "")
		}
	case engine.EvUnitDone:
		delete(s.running, e.UnitKey)
		s.done++
		st := fieldString(e.Fields, "status")
		if st == "" {
			st = string(engine.StatusSuccess)
			if e.Level == "error" {
				st = string(engine.StatusFailed)
			}
		}
		if st == string(engine.StatusFailed) {
			s.failed++
		}
		counter := fmt.Sprintf("[%*d/%d]", digits(s.total), s.done, max(s.total, s.done))
		detail := ""
		if errMsg := fieldString(e.Fields, "error"); errMsg != "" {
			detail = errMsg
		} else if d := fieldString(e.Fields, "duration"); d != "" {
			detail = d
		}
		if s.quiet && st != string(engine.StatusFailed) {
			break
		}
		msg := fmt.Sprintf("%s %s %s", counter, padRight(s.p.status(st), st, 8), displayKey(e.UnitKey))
		if detail != "" {
			msg += "  " + s.p.style(styleDim, detail)
		}
		s.line(msg, "")
	case engine.EvWarning:
		s.line(s.p.style(styleWarn, "warning: ")+s.scope(e)+e.Message, "warn")
	case engine.EvError:
		s.line(s.p.style(styleFail, "error: ")+s.scope(e)+e.Message, "error")
	case engine.EvLog:
		if s.verbose || e.Level == "warn" || e.Level == "error" {
			s.line(s.scope(e)+e.Message, e.Level)
		}
	case engine.EvRunDone, engine.EvVerifyDone, engine.EvDrillDone, engine.EvRestoreDone:
		s.clearStatus()
		s.line(e.Message, e.Level)
		return
	default:
		// prune, snapshot.written, verify.start, drill.*, restore.* ...
		if e.Type == engine.EvSnapshot && !s.verbose {
			break
		}
		s.line(s.scope(e)+e.Message, e.Level)
	}
	s.drawStatus(false)
}

func (s *progressSink) scope(e engine.Event) string {
	switch {
	case e.UnitKey != "" && e.Destination != "":
		return displayKey(e.UnitKey) + " -> " + e.Destination + ": "
	case e.UnitKey != "":
		return displayKey(e.UnitKey) + ": "
	case e.Destination != "":
		return e.Destination + ": "
	}
	return ""
}

func (s *progressSink) line(msg, level string) {
	if msg == "" {
		return
	}
	if s.quiet && level != "warn" && level != "error" {
		return
	}
	s.clearStatus()
	fmt.Fprintln(s.w, redact.String(msg))
}

func (s *progressSink) clearStatus() {
	if s.live && s.statusShown {
		fmt.Fprint(s.w, "\r\x1b[K")
		s.statusShown = false
	}
}

func (s *progressSink) drawStatus(force bool) {
	if !s.live || s.quiet || len(s.running) == 0 {
		s.clearStatus()
		return
	}
	if !force && s.statusShown && time.Since(s.lastDraw) < 100*time.Millisecond {
		return
	}
	keys := make([]string, 0, len(s.running))
	for k := range s.running {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	first := keys[0]
	status := fmt.Sprintf("running %d | done %d/%d | failed %d | %s: %s",
		len(s.running), s.done, max(s.total, s.done), s.failed, displayKey(first), s.running[first])
	fmt.Fprint(s.w, "\r\x1b[K"+s.p.style(styleAccent, truncate(redact.String(status), 110)))
	s.statusShown = true
	s.lastDraw = time.Now()
}

// Close removes any status line.
func (s *progressSink) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearStatus()
}

func digits(n int) int {
	d := 1
	for n >= 10 {
		n /= 10
		d++
	}
	return d
}

// padRight pads a styled string based on its plain width.
func padRight(styled, plain string, w int) string {
	if pad := w - len(plain); pad > 0 {
		return styled + strings.Repeat(" ", pad)
	}
	return styled
}
