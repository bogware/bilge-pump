package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
)

// printer renders command results as text tables or JSON.
type printer struct {
	out   io.Writer
	json  bool
	color bool
	quiet bool
}

var (
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleDim    = lipgloss.NewStyle().Faint(true)
	styleOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	styleWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	styleFail   = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	styleAccent = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
)

// isTerminal reports whether w is an interactive terminal.
func isTerminal(w any) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// colorEnabled decides whether ANSI styling should be written to w.
func colorEnabled(w any, noColor bool) bool {
	if noColor || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	if !isTerminal(w) {
		return false
	}
	enableVirtualTerminal(w)
	return true
}

func (p *printer) style(s lipgloss.Style, text string) string {
	if !p.color {
		return text
	}
	return s.Render(text)
}

// status renders a status word with semantic colour.
func (p *printer) status(s string) string {
	switch strings.ToLower(s) {
	case string(engine.StatusSuccess), engine.CheckOK, "pass", "yes":
		return p.style(styleOK, s)
	case string(engine.StatusPartial), engine.CheckWarn, string(engine.StatusSkipped), "locked":
		return p.style(styleWarn, s)
	case string(engine.StatusFailed), engine.CheckFail, string(engine.StatusCancelled), "error", "no":
		return p.style(styleFail, s)
	default:
		return s
	}
}

// JSON writes v as indented JSON.
func (p *printer) JSON(v any) error {
	enc := json.NewEncoder(p.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// Println writes a redacted line (suppressed in quiet mode).
func (p *printer) Println(a ...any) {
	if p.quiet {
		return
	}
	fmt.Fprintln(p.out, redact.String(fmt.Sprint(a...)))
}

// Printf writes a redacted formatted string (suppressed in quiet mode).
func (p *printer) Printf(format string, a ...any) {
	if p.quiet {
		return
	}
	fmt.Fprint(p.out, redact.String(fmt.Sprintf(format, a...)))
}

// Heading writes a bold section title.
func (p *printer) Heading(s string) {
	if p.quiet {
		return
	}
	fmt.Fprintln(p.out, p.style(styleBold, s))
}

// table is a simple aligned text table. Cells are plain text; per-column
// stylers are applied after padding so alignment is preserved with ANSI.
type table struct {
	headers []string
	rows    [][]string
	stylers map[int]func(string) string
}

func newTable(headers ...string) *table {
	return &table{headers: headers, stylers: map[int]func(string) string{}}
}

func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

func (t *table) styleCol(i int, f func(string) string) { t.stylers[i] = f }

// Table renders t.
func (p *printer) Table(t *table) {
	if p.quiet {
		return
	}
	n := len(t.headers)
	widths := make([]int, n)
	for i, h := range t.headers {
		widths[i] = len([]rune(h))
	}
	for _, r := range t.rows {
		for i := 0; i < n && i < len(r); i++ {
			if w := len([]rune(r[i])); w > widths[i] {
				widths[i] = w
			}
		}
	}
	var b strings.Builder
	line := func(cells []string, header bool) {
		for i := 0; i < n; i++ {
			c := ""
			if i < len(cells) {
				c = redact.String(cells[i])
			}
			pad := widths[i] - len([]rune(c))
			if pad < 0 {
				pad = 0
			}
			cell := c
			switch {
			case header:
				cell = p.style(styleBold, c)
			case t.stylers[i] != nil:
				cell = t.stylers[i](c)
			}
			b.WriteString(cell)
			if i < n-1 {
				b.WriteString(strings.Repeat(" ", pad+2))
			}
		}
		b.WriteString("\n")
	}
	line(t.headers, true)
	for _, r := range t.rows {
		line(r, false)
	}
	fmt.Fprint(p.out, b.String())
}

// KV renders aligned key/value pairs.
func (p *printer) KV(pairs [][2]string) {
	if p.quiet {
		return
	}
	w := 0
	for _, kv := range pairs {
		if len(kv[0]) > w {
			w = len(kv[0])
		}
	}
	for _, kv := range pairs {
		fmt.Fprintf(p.out, "%s  %s\n", p.style(styleDim, fmt.Sprintf("%-*s", w, kv[0])), redact.String(kv[1]))
	}
}

// humanBytes formats a byte count using binary units.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// humanDuration formats a duration compactly (1h2m, 3.4s).
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	case d < time.Minute:
		return d.Round(100 * time.Millisecond).String()
	default:
		return d.Round(time.Second).String()
	}
}

func humanSeconds(s float64) string { return humanDuration(time.Duration(s * float64(time.Second))) }

// formatTime renders a timestamp in local time for tables.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 3 {
		return string(r[:n])
	}
	return string(r[:n-3]) + "..."
}

// plural formats a count with the singular or plural noun: "1 policy",
// "3 policies".
func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
