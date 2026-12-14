// Command termcast renders a recorded terminal session as a looping,
// animated SVG for the README (see docs/assets/demo/record.sh).
//
// The input holds scenes separated by "#scene" lines. Lines starting with
// "$ " are typed commands; everything else is their output. Animation is
// plain CSS, which GitHub renders in images, and every line is laid out
// with an explicit text length so columns line up in any monospace font.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"html"
	"log"
	"os"
	"regexp"
	"strings"
)

const (
	fontSize   = 13.0
	charW      = 7.8 // advance of one cell; text is stretched to match
	lineH      = 18.0
	padX       = 20.0
	padTop     = 48.0 // title bar and margin
	padBottom  = 18.0
	cols       = 116
	rows       = 25
	typeDelay  = 0.045 // seconds per typed character
	typeMax    = 2.4
	afterType  = 0.45
	lineStep   = 0.055
	workStep   = 0.5 // extra pause after a line that reports progress
	afterCmd   = 1.3
	sceneHold  = 3.6
	finalHold  = 2.0
	minVisible = 0.0005 // seconds; avoids zero-length keyframe gaps
)

type line struct {
	text  string
	cmd   bool
	start float64 // seconds when it appears (typing starts for commands)
	typed float64 // seconds when typing ends (commands only)
}

type scene struct {
	lines      []line
	start, end float64
}

func main() {
	in := flag.String("in", "docs/assets/demo/cast.txt", "recorded session")
	out := flag.String("out", "docs/assets/demo.svg", "SVG to write")
	title := flag.String("title", "bilge-pump", "window title")
	flag.Parse()

	scenes, err := parse(*in)
	if err != nil {
		log.Fatal(err)
	}
	total := schedule(scenes)
	svg := render(scenes, total, *title)
	if err := os.WriteFile(*out, []byte(svg), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s: %d scenes, %.1fs loop\n", *out, len(scenes), total)
	for i, s := range scenes {
		fmt.Fprintf(os.Stderr, "  scene %d: %.1fs-%.1fs\n", i+1, s.start, s.end)
	}
}

func parse(path string) ([]*scene, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var scenes []*scene
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		t := strings.TrimRight(sc.Text(), " \t\r")
		if t == "#scene" {
			scenes = append(scenes, &scene{})
			continue
		}
		if len(scenes) == 0 {
			scenes = append(scenes, &scene{})
		}
		s := scenes[len(scenes)-1]
		if strings.HasPrefix(t, "$ ") {
			s.lines = append(s.lines, line{text: t, cmd: true})
			continue
		}
		for _, w := range wrap(t, cols) {
			s.lines = append(s.lines, line{text: w})
		}
	}
	return scenes, sc.Err()
}

// wrap breaks a line at cols, preferring a space, like a terminal would
// soft-wrap a long log line.
func wrap(s string, n int) []string {
	var out []string
	for len(s) > n {
		cut := strings.LastIndex(s[:n], " ")
		if cut < n/2 {
			cut = n
		}
		out = append(out, s[:cut])
		s = strings.TrimLeft(s[cut:], " ")
	}
	return append(out, s)
}

func schedule(scenes []*scene) float64 {
	t := 0.4
	for _, s := range scenes {
		s.start = t
		for i := range s.lines {
			l := &s.lines[i]
			if l.cmd {
				t += 0.5
				l.start = t
				d := float64(len(l.text)-2) * typeDelay
				if d > typeMax {
					d = typeMax
				}
				l.typed = t + d
				t = l.typed + afterType
				continue
			}
			l.start = t
			t += lineStep
			if reWork.MatchString(l.text) {
				t += workStep
			}
			if i+1 < len(s.lines) && s.lines[i+1].cmd {
				t += afterCmd
			}
		}
		t += sceneHold
		s.end = t
	}
	return t + finalHold
}

var (
	reSuccess = regexp.MustCompile(`\b(success|ok|yes|verified)\b`)
	reFail    = regexp.MustCompile(`\b(failed|refused)\b|^Error:|write guard:`)
	reUnit    = regexp.MustCompile(`\bacme/[\w./-]+`)
	reHash    = regexp.MustCompile(`\b[0-9a-f]{32}\b|\b\d{8}T\d{6}Z-[0-9a-f]{8}\b`)
	reHeader  = regexp.MustCompile(`^[A-Z]{3,}( {2,}[A-Z]+)+`)
	reCommit  = regexp.MustCompile(`^[0-9a-f]{7} `)
	reWork    = regexp.MustCompile(`^\[\d+/\d+\]|verified$|^(discovered|materializing|checking out) `)
	reKey     = regexp.MustCompile(`^(policy|duration|units|snapshots|uploaded|warnings|snapshot|unit|target|path|report:)\s`)
)

// colorize returns styled tspans for an output line.
func colorize(s string) string {
	if reHeader.MatchString(s) {
		return `<tspan class="h">` + esc(s) + `</tspan>`
	}
	cls := make([]string, len(s))
	mark := func(re *regexp.Regexp, c string) {
		for _, m := range re.FindAllStringIndex(s, -1) {
			for i := m[0]; i < m[1]; i++ {
				cls[i] = c
			}
		}
	}
	if m := reKey.FindStringIndex(s); m != nil {
		for i := m[0]; i < m[1]; i++ {
			cls[i] = "d"
		}
	}
	if m := reCommit.FindStringIndex(s); m != nil {
		for i := 0; i < 7; i++ {
			cls[i] = "y"
		}
	}
	mark(reHash, "d")
	mark(reUnit, "u")
	mark(reSuccess, "g")
	for _, m := range reFail.FindAllStringIndex(s, -1) {
		if m[0] >= 2 && s[m[0]-2:m[0]] == "0 " {
			continue // "0 failed" is good news
		}
		for i := m[0]; i < m[1]; i++ {
			cls[i] = "r"
		}
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		j := i
		for j < len(s) && cls[j] == cls[i] {
			j++
		}
		if cls[i] == "" {
			b.WriteString(esc(s[i:j]))
		} else {
			fmt.Fprintf(&b, `<tspan class="%s">%s</tspan>`, cls[i], esc(s[i:j]))
		}
		i = j
	}
	return b.String()
}

func esc(s string) string { return html.EscapeString(s) }

func pct(t, total float64) string { return fmt.Sprintf("%.4f%%", 100*t/total) }

func render(scenes []*scene, total float64, title string) string {
	w := padX*2 + cols*charW
	h := padTop + rows*lineH + padBottom
	var css, body strings.Builder
	n := 0
	// visible writes keyframes showing an element from a to b seconds.
	visible := func(a, b float64) string {
		n++
		name := fmt.Sprintf("v%d", n)
		fmt.Fprintf(&css, "@keyframes %s{0%%,%s{opacity:0}%s,%s{opacity:1}%s,100%%{opacity:0}}\n",
			name, pct(a-minVisible, total), pct(a, total), pct(b, total), pct(b+minVisible, total))
		return name
	}
	for _, s := range scenes {
		k := visible(s.start, s.end)
		fmt.Fprintf(&body, `<g style="animation-name:%s">`+"\n", k)
		// Scroll when a scene is taller than the window.
		over := len(s.lines) - rows
		y0 := padTop + fontSize
		if over > 0 {
			y0 -= float64(over) * lineH
		}
		for li, l := range s.lines {
			y := y0 + float64(li)*lineH
			if y < padTop {
				continue
			}
			text := strings.TrimRight(l.text, " ")
			length := float64(len(text)) * charW
			kk := visible(l.start, s.end)
			if !l.cmd {
				if text == "" {
					continue
				}
				fmt.Fprintf(&body, `<text x="%.1f" y="%.1f" textLength="%.1f" lengthAdjust="spacing" style="animation-name:%s">%s</text>`+"\n",
					padX, y, length, kk, colorize(text))
				continue
			}
			cmd := text[2:]
			fmt.Fprintf(&body, `<g style="animation-name:%s"><text x="%.1f" y="%.1f" textLength="%.1f" lengthAdjust="spacing"><tspan class="p">$ </tspan><tspan class="c">%s</tspan></text>`,
				kk, padX, y, length, esc(cmd))
			// A cover in the background colour slides right one cell at a
			// time to "type" the command; the cursor rides on its edge.
			chars := len(cmd)
			n++
			mv := fmt.Sprintf("t%d", n)
			x0 := padX + 2*charW
			fmt.Fprintf(&css, "@keyframes %s{0%%,%s{transform:translateX(0)}%s,100%%{transform:translateX(%.1fpx)}}\n",
				mv, pct(l.start, total), pct(l.typed, total), float64(chars)*charW)
			fmt.Fprintf(&css, ".%s{animation:%s %.3fs infinite;animation-timing-function:steps(%d,end)}\n", mv, mv, total, chars)
			fmt.Fprintf(&body, `<g class="%s"><rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" class="bg"/><rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" class="cur"/></g>`,
				mv, x0, y-fontSize, w, lineH, x0, y-fontSize+1, charW, lineH-2)
			// Hide the cursor once the command's output starts.
			next := s.end
			if li+1 < len(s.lines) {
				next = s.lines[li+1].start
			}
			kc := visible(l.start, next-0.01)
			fmt.Fprintf(&css, ".%s .cur{animation-name:%s}\n", mv, kc)
			body.WriteString("</g>\n")
		}
		body.WriteString("</g>\n")
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" role="img" aria-label="bilge-pump terminal demo: backup, verify, restore drill, restore, and the write guard refusing to restore over a source">`+"\n", w, h, w, h)
	fmt.Fprintf(&b, "<title>bilge-pump demo</title>\n<style>\n")
	fmt.Fprintf(&b, `text{font-family:ui-monospace,SFMono-Regular,"SF Mono",Menlo,Consolas,"Liberation Mono",monospace;font-size:%.0fpx;fill:#c9d1d9;white-space:pre}`+"\n", fontSize)
	b.WriteString(`g,text,rect{animation-duration:` + fmt.Sprintf("%.3fs", total) + `;animation-iteration-count:infinite;animation-timing-function:linear}` + "\n")
	b.WriteString(`.h{fill:#8b949e;font-weight:600}.d{fill:#8b949e}.u{fill:#79c0ff}.g{fill:#3fb950}.r{fill:#ff7b72}.y{fill:#e3b341}.p{fill:#3fb950;font-weight:700}.c{fill:#f0f6fc;font-weight:600}.bg{fill:#0d1117}.cur{fill:#58a6ff;opacity:0}` + "\n")
	b.WriteString(css.String())
	b.WriteString("</style>\n")
	fmt.Fprintf(&b, `<defs><clipPath id="screen"><rect x="0" y="%.1f" width="%.0f" height="%.1f"/></clipPath></defs>`+"\n", padTop-fontSize-4, w, h-padTop+fontSize+4)
	fmt.Fprintf(&b, `<rect width="%.0f" height="%.0f" rx="10" fill="#0d1117" stroke="#30363d"/>`+"\n", w, h)
	fmt.Fprintf(&b, `<path d="M10 0.5h%.0fa9.5 9.5 0 0 1 9.5 9.5v22H0.5V10A9.5 9.5 0 0 1 10 0.5z" fill="#161b22"/>`+"\n", w-20)
	fmt.Fprintf(&b, `<line x1="0.5" y1="32" x2="%.1f" y2="32" stroke="#30363d"/>`+"\n", w-0.5)
	b.WriteString(`<circle cx="20" cy="16" r="6" fill="#ff5f57"/><circle cx="40" cy="16" r="6" fill="#febc2e"/><circle cx="60" cy="16" r="6" fill="#28c840"/>` + "\n")
	fmt.Fprintf(&b, `<text x="%.1f" y="20.5" text-anchor="middle" style="fill:#8b949e;font-size:12px">%s</text>`+"\n", w/2, esc(title))
	b.WriteString(`<g clip-path="url(#screen)">` + "\n")
	b.WriteString(body.String())
	b.WriteString("</g>\n</svg>\n")
	return b.String()
}
