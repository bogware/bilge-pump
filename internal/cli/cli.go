// Package cli implements the `bilge-pump` command line interface. Commands are
// thin: they translate flags into engine requests and render results as text
// or JSON. Interactive flows live in internal/wizard.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/secret"
	"github.com/bogware/bilge-pump/internal/version"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
	ExitPartial = 3
	ExitSkipped = 4 // another run of the policy is in progress
)

// exitError carries a specific exit code. A nil err with a code prints
// nothing (the command already reported the outcome).
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

// usageError marks invalid command line usage (exit code 2).
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, a ...any) error {
	return &usageError{fmt.Errorf(format, a...)}
}

// silentExit returns an error that sets the exit code without printing.
func silentExit(code int) error { return &exitError{code: code} }

// IO bundles the standard streams.
type IO struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// app holds global flag values and lazily initialised runtime state.
type app struct {
	hooks Hooks
	io    IO

	cfgPath   string
	logLevel  string
	logFormat string
	output    string
	outFile   string // --output FILE on commands annotated with annOutputFile
	noColor   bool
	yes       bool
	quiet     bool

	cfg      *config.Config
	cfgFile  string
	secrets  *secret.Resolver
	tel      Telemetry
	notifier engine.Notifier
	eng      EngineAPI
	progress *progressSink
	p        *printer
}

// Execute runs the CLI with process arguments and streams.
func Execute(ctx context.Context, hooks Hooks) int {
	return ExecuteArgs(ctx, os.Args[1:], IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, hooks)
}

// ExecuteArgs runs the CLI with explicit arguments and streams (testable).
func ExecuteArgs(ctx context.Context, args []string, streams IO, hooks Hooks) int {
	a := &app{hooks: hooks.withDefaults(), io: streams}
	root := a.rootCmd()
	root.SetArgs(args)
	root.SetIn(streams.In)
	root.SetOut(streams.Out)
	root.SetErr(streams.Err)
	err := root.ExecuteContext(ctx)
	a.shutdown()
	return a.exitCode(err)
}

func (a *app) exitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var ee *exitError
	if errors.As(err, &ee) {
		if ee.err != nil {
			fmt.Fprintln(a.io.Err, "Error: "+redact.Error(ee.err))
		}
		return ee.code
	}
	var ue *usageError
	if errors.As(err, &ue) || isCobraUsageError(err) {
		fmt.Fprintln(a.io.Err, "Error: "+redact.Error(err))
		fmt.Fprintln(a.io.Err, "Run 'bilge-pump --help' or 'bilge-pump <command> --help' for usage.")
		return ExitUsage
	}
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(a.io.Err, "Cancelled.")
		return ExitFailure
	}
	fmt.Fprintln(a.io.Err, "Error: "+redact.Error(err))
	return ExitFailure
}

// isCobraUsageError recognises cobra's own argument / command errors, which
// are plain errors.
func isCobraUsageError(err error) bool {
	msg := err.Error()
	for _, p := range []string{"unknown command", "unknown flag", "unknown shorthand flag", "accepts ", "requires at least", "requires at most", "invalid argument", "flag needs an argument", "required flag(s)", "if any flags in the group"} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "bilge-pump",
		Short: "Back up and restore your VCS platforms (GitHub, Azure DevOps, ...)",
		Long: `bilge-pump takes complete, encrypted, verifiable backups of GitHub and Azure DevOps
(git data, LFS, wikis, issues, pull requests, work items, pipelines, settings
and more) to the storage of your choice, and restores them anywhere.

Get started with 'bilge-pump init', then 'bilge-pump backup'.`,
		SilenceErrors: true,
		SilenceUsage:  true,
		Version:       version.Get().Version,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return a.setup(cmd)
		},
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &usageError{err} })

	pf := root.PersistentFlags()
	pf.StringVarP(&a.cfgPath, "config", "c", "", "config file (default: $BILGE_PUMP_CONFIG, ./bilge-pump.yaml|toml|json, user config dir)")
	pf.StringVar(&a.logLevel, "log-level", "", "log level: debug, info, warn, error (overrides config)")
	pf.StringVar(&a.logFormat, "log-format", "", "log format: text or json (overrides config)")
	pf.StringVarP(&a.output, "output", "o", "text", "output format: text or json")
	pf.BoolVar(&a.noColor, "no-color", false, "disable coloured output")
	pf.BoolVarP(&a.yes, "yes", "y", false, "assume yes for confirmation prompts")
	pf.BoolVarP(&a.quiet, "quiet", "q", false, "only print errors and final results")

	root.AddGroup(
		&cobra.Group{ID: "ops", Title: "Backup & recovery:"},
		&cobra.Group{ID: "manage", Title: "Configuration & management:"},
		&cobra.Group{ID: "run", Title: "Long-running services:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = group
			root.AddCommand(c)
		}
	}
	add("ops", a.backupCmd(), a.restoreCmd(), a.snapshotsCmd(), a.pruneCmd(), a.verifyCmd(), a.drillCmd(), a.discoverCmd())
	add("manage", a.initCmd(), a.configCmd(), a.sourcesCmd(), a.destinationsCmd(), a.keysCmd(), a.guardCmd(), a.authCmd(), a.doctorCmd(), a.versionCmd())
	add("run", a.daemonCmd(), a.serverCmd())
	root.SetHelpCommandGroupID("manage")
	root.SetCompletionCommandGroupID("manage")
	return root
}

// annOutputFile marks commands where --output may name a file instead of a
// format (config schema / config export).
const annOutputFile = "bilge-pump/output-file"

// setup validates global flags and prepares the printer.
func (a *app) setup(cmd *cobra.Command) error {
	if cmd.Annotations[annOutputFile] == "true" && !oneOf(a.output, "text", "json") {
		a.outFile, a.output = a.output, "text"
	}
	switch a.output {
	case "text", "json":
	default:
		return usagef("--output must be text or json, got %q", a.output)
	}
	if a.logLevel != "" && !oneOf(a.logLevel, "debug", "info", "warn", "error") {
		return usagef("--log-level must be debug, info, warn or error")
	}
	if a.logFormat != "" && !oneOf(a.logFormat, "text", "json") {
		return usagef("--log-format must be text or json")
	}
	a.p = &printer{out: a.io.Out, json: a.output == "json", color: colorEnabled(a.io.Out, a.noColor), quiet: a.quiet}
	return nil
}

func oneOf(v string, opts ...string) bool {
	for _, o := range opts {
		if v == o {
			return true
		}
	}
	return false
}

// loadConfig finds and loads the configuration once.
func (a *app) loadConfig() (*config.Config, error) {
	if a.cfg != nil {
		return a.cfg, nil
	}
	path, err := config.Find(a.cfgPath)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	a.cfg, a.cfgFile = cfg, path
	return cfg, nil
}

// runtime initialises secrets, telemetry and notifications.
func (a *app) runtime(ctx context.Context) error {
	if a.tel != nil {
		return nil
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	a.secrets = secret.NewResolver()
	tel, err := a.hooks.SetupTelemetry(ctx, cfg.Telemetry, TelemetryOptions{
		Service: "bilge-pump", Stderr: a.io.Err, LevelOverride: a.logLevel, FormatOverride: a.logFormat, Secrets: a.secrets,
	})
	if err != nil {
		return fmt.Errorf("setting up telemetry: %w", err)
	}
	a.tel = tel
	a.secrets.OnPlain = func(string) {
		a.logger().Warn("configuration uses a plain: secret reference; move it to env:, file:, keyring: or a secret manager")
	}
	if a.hooks.NewNotifier != nil && len(cfg.Notifications) > 0 {
		n, err := a.hooks.NewNotifier(ctx, cfg, a.secrets.Func(), a.logger())
		if err != nil {
			return fmt.Errorf("setting up notifications: %w", err)
		}
		a.notifier = n
	}
	return nil
}

func (a *app) logger() *slog.Logger {
	if a.tel != nil && a.tel.Logger() != nil {
		return a.tel.Logger()
	}
	return slog.New(redact.Handler(slog.NewTextHandler(a.io.Err, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

// engine builds the engine (with progress rendering) once.
func (a *app) engine(ctx context.Context) (EngineAPI, error) {
	if a.eng != nil {
		return a.eng, nil
	}
	if err := a.runtime(ctx); err != nil {
		return nil, err
	}
	verbose := a.logLevel == "debug" || (a.logLevel == "" && a.cfg.Telemetry.Log.Level == "debug")
	errColor := colorEnabled(a.io.Err, a.noColor)
	a.progress = newProgressSink(a.io.Err, errColor, isTerminal(a.io.Err), a.quiet, verbose)
	sinks := engine.MultiSink{a.progress}
	if s := a.tel.Sink(); s != nil {
		sinks = append(sinks, s)
	}
	eng, err := a.hooks.NewEngine(ctx, engine.Options{
		Config:    a.cfg,
		Logger:    a.logger(),
		Events:    sinks,
		Secrets:   a.secrets,
		Notifier:  a.notifier,
		PublicURL: a.cfg.Server.PublicURL,
	})
	if err != nil {
		return nil, fmt.Errorf("initialising engine: %w", err)
	}
	a.eng = eng
	return eng, nil
}

// shutdown releases runtime resources after the command finishes.
func (a *app) shutdown() {
	if a.progress != nil {
		a.progress.Close()
	}
	if a.eng != nil {
		if err := a.eng.Close(); err != nil {
			a.logger().Warn("closing engine", "error", err)
		}
	}
	if a.tel != nil {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := a.tel.Shutdown(ctx); err != nil {
			a.logger().Warn("flushing telemetry", "error", err)
		}
	}
}

// flushMetrics pushes metrics after one-shot runs (best effort).
func (a *app) flushMetrics(ctx context.Context) {
	if a.tel == nil {
		return
	}
	if err := a.tel.PushMetrics(ctx); err != nil {
		a.logger().Warn("pushing metrics", "error", err)
	}
	if err := a.tel.WriteTextfile(); err != nil {
		a.logger().Warn("writing metrics textfile", "error", err)
	}
}

// policyName resolves --policy, defaulting to the only configured policy.
func (a *app) policyName(name string) (string, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return "", err
	}
	if name != "" {
		if _, ok := cfg.Policy(name); !ok {
			return "", usagef("unknown policy %q (available: %s)", name, strings.Join(policyNames(cfg), ", "))
		}
		return name, nil
	}
	switch len(cfg.Policies) {
	case 0:
		return "", config.ErrNoPolicies
	case 1:
		return cfg.Policies[0].Name, nil
	default:
		return "", usagef("several policies are configured; choose one with --policy (%s)", strings.Join(policyNames(cfg), ", "))
	}
}

func policyNames(cfg *config.Config) []string {
	out := make([]string, 0, len(cfg.Policies))
	for _, p := range cfg.Policies {
		out = append(out, p.Name)
	}
	sort.Strings(out)
	return out
}

// destinationName resolves --destination, defaulting to the only destination.
func (a *app) destinationName(name string) (string, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(cfg.Destinations))
	for _, d := range cfg.Destinations {
		names = append(names, d.Name)
	}
	sort.Strings(names)
	if name != "" {
		if _, ok := cfg.Destination(name); !ok {
			return "", usagef("unknown destination %q (available: %s)", name, strings.Join(names, ", "))
		}
		return name, nil
	}
	switch len(names) {
	case 0:
		return "", errors.New("no destinations configured")
	case 1:
		return names[0], nil
	default:
		return "", usagef("several destinations are configured; choose one with --destination (%s)", strings.Join(names, ", "))
	}
}

// interactive reports whether stdin and stdout are terminals.
func (a *app) interactive() bool {
	return isTerminal(a.io.In) && isTerminal(a.io.Out)
}

// confirm asks a yes/no question unless --yes was given. Non-interactive
// sessions without --yes are refused.
func (a *app) confirm(question string) error {
	if a.yes {
		return nil
	}
	if !isTerminal(a.io.In) {
		return usagef("%s: confirmation required; re-run with --yes", question)
	}
	fmt.Fprintf(a.io.Err, "%s [y/N]: ", question)
	var answer string
	if _, err := fmt.Fscanln(a.io.In, &answer); err != nil {
		return errors.New("aborted")
	}
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		return errors.New("aborted")
	}
	return nil
}

// confirmTyped requires typing an exact value (for destructive operations).
func (a *app) confirmTyped(prompt, want string) error {
	if a.yes {
		return nil
	}
	if !isTerminal(a.io.In) {
		return usagef("confirmation required; re-run with --yes")
	}
	fmt.Fprintf(a.io.Err, "%s\nType %q to continue: ", prompt, want)
	var answer string
	if _, err := fmt.Fscanln(a.io.In, &answer); err != nil || strings.TrimSpace(answer) != want {
		return errors.New("aborted: confirmation did not match")
	}
	return nil
}
