// Command ci is the local CI driver. It runs the same gates as the hosted
// workflows so contributors can validate changes without burning CI minutes:
//
//	go run ./tools/ci all
//	go run ./tools/ci test lint
//	go run ./tools/ci help
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Pinned tool versions (bump manually and deliberately).
const (
	govulncheckVersion = "v1.11.0"
	golangciMinMajor   = "2."
)

type target struct {
	desc string
	run  func() error
}

var targets map[string]target

func init() {
	targets = map[string]target{
		"fmt":         {"check gofmt formatting", fmtCheck},
		"fmt-fix":     {"apply gofmt", func() error { return gofmt("-w") }},
		"tidy":        {"verify go.mod/go.sum are tidy", tidyCheck},
		"vet":         {"go vet", func() error { return run("go", "vet", "./...") }},
		"lint":        {"golangci-lint", lint},
		"test":        {"unit tests (race detector when available)", test},
		"cover":       {"unit tests with coverage report in ./coverage", cover},
		"fuzz":        {"run every fuzz test for a while (BILGE_PUMP_CI_FUZZTIME, default 20s each)", fuzz},
		"integration": {"integration tests against storage emulators (Docker)", integration},
		"vuln": {"govulncheck", func() error {
			return run("go", "run", "golang.org/x/vuln/cmd/govulncheck@"+govulncheckVersion, "./...")
		}},
		"secrets": {"gitleaks over working tree and git history", secrets},
		"build":   {"build ./bin/bilge-pump for the host platform", build},
		"cross":   {"cross-compile all release platforms into ./dist (smoke test)", cross},
		"docker": {"build the container image (bilge-pump:dev)", func() error {
			return run("docker", "build", "-t", "bilge-pump:dev", "-f", "deploy/docker/Dockerfile", ".")
		}},
		"schema": {"regenerate the config JSON Schema", func() error {
			return run("go", "run", "./cmd/bilge-pump", "config", "schema", "--output", "schema/bilge-pump.schema.json")
		}},
		"all": {"fmt tidy vet lint test vuln secrets build", all},
	}
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		usage()
		return
	}
	for _, a := range args {
		t, ok := targets[a]
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown target %q\n\n", a)
			usage()
			os.Exit(2)
		}
		start := time.Now()
		fmt.Printf("==> %s: %s\n", a, t.desc)
		if err := t.run(); err != nil {
			fmt.Fprintf(os.Stderr, "FAIL %s (%s): %v\n", a, time.Since(start).Round(time.Millisecond), err)
			os.Exit(1)
		}
		fmt.Printf("ok  %s (%s)\n", a, time.Since(start).Round(time.Millisecond))
	}
}

func usage() {
	fmt.Println("usage: go run ./tools/ci <target> [target...]\n\ntargets:")
	names := make([]string, 0, len(targets))
	for n := range targets {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Printf("  %-12s %s\n", n, targets[n].desc)
	}
}

func run(name string, args ...string) error {
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	return cmd.Run()
}

func output(name string, args ...string) (string, error) {
	// Standard error is kept apart: go reports module downloads there.
	var stdout, stderr strings.Builder
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

func have(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

func all() error {
	for _, n := range []string{"fmt", "tidy", "vet", "lint", "test", "vuln", "secrets", "build"} {
		fmt.Printf("==> %s\n", n)
		if err := targets[n].run(); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	return nil
}

func fmtCheck() error {
	dirs, err := goDirs()
	if err != nil {
		return err
	}
	out, err := output("gofmt", append([]string{"-l", "-s"}, dirs...)...)
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	if s := strings.TrimSpace(out); s != "" {
		return fmt.Errorf("files need gofmt (run `go run ./tools/ci fmt-fix`):\n%s", s)
	}
	return nil
}

func tidyCheck() error {
	before, _ := os.ReadFile("go.mod")
	beforeSum, _ := os.ReadFile("go.sum")
	if err := run("go", "mod", "tidy"); err != nil {
		return err
	}
	after, _ := os.ReadFile("go.mod")
	afterSum, _ := os.ReadFile("go.sum")
	if string(before) != string(after) || string(beforeSum) != string(afterSum) {
		return errors.New("go.mod/go.sum were not tidy; `go mod tidy` has updated them — review and commit")
	}
	return nil
}

func lint() error {
	if !have("golangci-lint") {
		return errors.New("golangci-lint not found; install v2: https://golangci-lint.run/welcome/install/")
	}
	v, _ := output("golangci-lint", "version", "--short")
	if !strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(v), "v"), golangciMinMajor) {
		fmt.Printf("warning: golangci-lint %s; v2 expected\n", strings.TrimSpace(v))
	}
	return run("golangci-lint", "run", "./...")
}

func raceSupported() bool {
	if os.Getenv("BILGE_PUMP_CI_NO_RACE") != "" {
		return false
	}
	if runtime.GOOS == "windows" || os.Getenv("CGO_ENABLED") == "0" {
		// The race detector needs cgo and a C toolchain.
		return have("gcc")
	}
	return true
}

func test() error {
	args := []string{"test", "-count=1", "-timeout=20m"}
	if raceSupported() {
		args = append(args, "-race")
		os.Setenv("CGO_ENABLED", "1")
	} else {
		fmt.Println("note: race detector unavailable (needs cgo + gcc); running without -race")
	}
	return run("go", append(args, "./...")...)
}

func cover() error {
	if err := os.MkdirAll("coverage", 0o755); err != nil {
		return err
	}
	if err := run("go", "test", "-count=1", "-covermode=atomic", "-coverprofile=coverage/cover.out", "./..."); err != nil {
		return err
	}
	if err := run("go", "tool", "cover", "-html=coverage/cover.out", "-o", "coverage/index.html"); err != nil {
		return err
	}
	return run("go", "tool", "cover", "-func=coverage/cover.out")
}

// fuzz runs every fuzz test with new random inputs. `test` only replays the
// seeds and the inputs saved under testdata/fuzz.
func fuzz() error {
	fuzztime := os.Getenv("BILGE_PUMP_CI_FUZZTIME")
	if fuzztime == "" {
		fuzztime = "20s"
	}
	pkgs, err := output("go", "list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}", "./...")
	if err != nil {
		return fmt.Errorf("%w: %s", err, pkgs)
	}
	ran := 0
	for _, pkg := range strings.Fields(pkgs) {
		out, err := output("go", "test", "-list", "^Fuzz", pkg)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		for _, name := range strings.Fields(out) {
			if !strings.HasPrefix(name, "Fuzz") {
				continue
			}
			// go test fuzzes one target of one package at a time.
			fmt.Printf("--- %s %s\n", pkg, name)
			if err := run("go", "test", "-run=^$", "-fuzz=^"+name+"$", "-fuzztime="+fuzztime, pkg); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			ran++
		}
	}
	if ran == 0 {
		return errors.New("no fuzz tests found")
	}
	return nil
}

func integration() error {
	if !have("docker") {
		return errors.New("docker is required for integration tests")
	}
	compose := filepath.Join("deploy", "docker", "compose.test.yaml")
	if err := run("docker", "compose", "-f", compose, "up", "-d", "--wait"); err != nil {
		return err
	}
	defer func() { _ = run("docker", "compose", "-f", compose, "down", "-v") }()
	env := map[string]string{
		"BILGE_PUMP_IT_S3_ENDPOINT":    "http://127.0.0.1:9000",
		"BILGE_PUMP_IT_AZURE_ENDPOINT": "http://127.0.0.1:10000/devstoreaccount1",
		"BILGE_PUMP_IT_GCS_ENDPOINT":   "http://127.0.0.1:4443/storage/v1/",
		"BILGE_PUMP_IT_SFTP_ADDR":      "127.0.0.1:2222",
		"BILGE_PUMP_IT_WEBDAV_URL":     "http://127.0.0.1:8081/",
		"BILGE_PUMP_IT_POSTGRES_DSN":   "postgres://bilge-pump:bilge-pump-test-only@127.0.0.1:5432/bilge-pump?sslmode=disable",
	}
	for k, v := range env {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	return run("go", "test", "-count=1", "-tags=integration", "-timeout=30m", "./...")
}

func secrets() error {
	if !have("gitleaks") {
		return errors.New("gitleaks not found; install: https://github.com/gitleaks/gitleaks#installing")
	}
	// Scan exactly what git would commit (tracked plus untracked, not
	// ignored files), so local caches, build output and test scratch data
	// under ignored directories are not reported.
	stage, err := stageCommittable()
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	cfg, err := filepath.Abs(".gitleaks.toml")
	if err != nil {
		return err
	}
	if err := run("gitleaks", "dir", stage, "--redact", "--no-banner", "--config", cfg); err != nil {
		return fmt.Errorf("working tree: %w", err)
	}
	if err := run("gitleaks", "git", ".", "--redact", "--no-banner", "--config", ".gitleaks.toml"); err != nil {
		return fmt.Errorf("history: %w", err)
	}
	return nil
}

func ldflags() string {
	ver := os.Getenv("BILGE_PUMP_VERSION")
	if ver == "" {
		if out, err := output("git", "describe", "--tags", "--always", "--dirty"); err == nil {
			ver = strings.TrimSpace(out)
		} else {
			ver = "dev"
		}
	}
	commit, _ := output("git", "rev-parse", "HEAD")
	date := time.Now().UTC().Format(time.RFC3339)
	pkg := "github.com/bogware/bilge-pump/internal/version"
	return fmt.Sprintf("-s -w -X %s.Version=%s -X %s.Commit=%s -X %s.Date=%s", pkg, ver, pkg, strings.TrimSpace(commit), pkg, date)
}

func build() error {
	out := filepath.Join("bin", "bilge-pump")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	os.Setenv("CGO_ENABLED", "0")
	return run("go", "build", "-trimpath", "-ldflags", ldflags(), "-o", out, "./cmd/bilge-pump")
}

func cross() error {
	platforms := []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"}
	for _, p := range platforms {
		goos, goarch, _ := strings.Cut(p, "/")
		out := filepath.Join("dist", "bilge_pump_"+goos+"_"+goarch, "bilge-pump")
		if goos == "windows" {
			out += ".exe"
		}
		fmt.Printf("  building %s\n", p)
		cmd := exec.CommandContext(context.Background(), "go", "build", "-trimpath", "-ldflags", ldflags(), "-o", out, "./cmd/bilge-pump")
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

// goDirs lists the project's package directories. Unlike walking ".", it
// skips hidden and underscore directories such as .cache (a local module
// cache may live there) and testdata.
func goDirs() ([]string, error) {
	out, err := output("go", "list", "-e", "-f", "{{.Dir}}", "./...")
	if err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, out)
	}
	return strings.Fields(out), nil
}

func gofmt(flag string) error {
	dirs, err := goDirs()
	if err != nil {
		return err
	}
	return run("gofmt", append([]string{flag, "-s"}, dirs...)...)
}

// stageCommittable copies every file git would commit into a temporary
// directory and returns its path.
func stageCommittable() (string, error) {
	out, err := output("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("git ls-files: %w: %s", err, out)
	}
	dir, err := os.MkdirTemp("", "bilge-pump-secrets-")
	if err != nil {
		return "", err
	}
	for _, name := range strings.Split(out, "\x00") {
		if name == "" {
			continue
		}
		data, err := os.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted in the working tree
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}
