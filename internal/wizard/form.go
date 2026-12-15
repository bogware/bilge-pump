package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/bogware/bilge-pump/internal/scheduler"
)

// ui wraps huh form execution with shared settings.
type ui struct {
	ctx        context.Context
	in         io.Reader
	out        io.Writer
	accessible bool
}

func newUI(ctx context.Context, in io.Reader, out io.Writer, accessible bool) *ui {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	if os.Getenv("ACCESSIBLE") != "" || os.Getenv("TERM") == "dumb" {
		accessible = true
	}
	return &ui{ctx: ctx, in: in, out: out, accessible: accessible}
}

// run shows one form made of groups.
func (u *ui) run(groups ...*huh.Group) error {
	f := huh.NewForm(groups...).
		WithTheme(huh.ThemeFunc(huh.ThemeCharm)).
		WithAccessible(u.accessible).
		WithInput(u.in).
		WithOutput(u.out).
		WithShowHelp(true)
	err := f.RunWithContext(u.ctx)
	if errors.Is(err, huh.ErrUserAborted) || errors.Is(err, context.Canceled) {
		return ErrAborted
	}
	return err
}

// note prints a styled informational block.
func (u *ui) note(title, body string) {
	h := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	fmt.Fprintln(u.out, h.Render(title))
	if body != "" {
		fmt.Fprintln(u.out, body)
	}
	fmt.Fprintln(u.out)
}

func (u *ui) confirm(title, desc string, def bool) (bool, error) {
	v := def
	err := u.run(huh.NewGroup(huh.NewConfirm().Title(title).Description(desc).Affirmative("Yes").Negative("No").Value(&v)))
	return v, err
}

// Validators.

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

func validName(s string) error {
	if !nameRE.MatchString(strings.TrimSpace(s)) {
		return errors.New("use lowercase letters, digits, '.', '_' or '-' (max 64)")
	}
	return nil
}

func required(what string) func(string) error {
	return func(s string) error {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("%s is required", what)
		}
		return nil
	}
}

func optionalInt(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if _, err := strconv.Atoi(strings.TrimSpace(s)); err != nil {
		return errors.New("enter a whole number")
	}
	return nil
}

func requiredInt(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("a number is required")
	}
	return optionalInt(s)
}

// atoi converts a value accepted by optionalInt; an empty one is 0.
func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func validCron(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("a cron expression is required")
	}
	return scheduler.Validate(strings.TrimSpace(s))
}

func validTZ(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	_, err := time.LoadLocation(strings.TrimSpace(s))
	return err
}

// splitLines splits multi-line / comma separated input into items.
func splitLines(s string) []string {
	return trimList(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }))
}
