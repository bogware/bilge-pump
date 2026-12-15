package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// System is the Engine backed by the git executable.
type System struct {
	bin     string
	extra   map[string]string
	sshCmd  string
	timeout time.Duration
	lfsWant bool

	lfsOnce sync.Once
	lfsOK   bool

	hooksOnce sync.Once
	hooksDir  string
}

// NewSystem returns the system git engine. It fails if git is not found.
func NewSystem(cfg config.Git) (*System, error) {
	bin, err := findGit(cfg.Binary)
	if err != nil {
		return nil, err
	}
	return &System{
		bin:     bin,
		extra:   cfg.ExtraConfig,
		sshCmd:  cfg.SSHCommand,
		timeout: timeoutOf(cfg),
		lfsWant: config.BoolOr(cfg.LFS, true),
	}, nil
}

// Name implements Engine.
func (s *System) Name() string { return "system" }

// Capabilities implements Engine.
func (s *System) Capabilities() Capabilities {
	return Capabilities{LFS: s.lfsAvailable(), Bundle: true, FsckFull: true, SHA256: true}
}

func (s *System) lfsAvailable() bool {
	if !s.lfsWant {
		return false
	}
	s.lfsOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := s.output(ctx, "", "lfs", "version")
		s.lfsOK = err == nil
	})
	return s.lfsOK
}

// gitCmd describes one invocation.
type gitCmd struct {
	dir   string
	creds *Credentials
	// remote is the URL the credentials are for. Credentials are only
	// offered to that host: askpass refuses prompts for any other host, and
	// a bearer header is scoped to the remote's origin.
	remote   string
	args     []string
	stdin    io.Reader
	stdout   io.Writer
	progress io.Writer
	env      []string
	// config are extra key=value pairs passed via GIT_CONFIG_* environment
	// variables (never argv).
	config [][2]string
}

// stderrTail keeps the last part of stderr for error messages.
type stderrTail struct {
	buf bytes.Buffer
	max int
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if t.buf.Len() > t.max {
		b := t.buf.Bytes()
		keep := append([]byte(nil), b[len(b)-t.max:]...)
		t.buf.Reset()
		t.buf.Write(keep)
	}
	return len(p), nil
}

// shellQuote quotes a path for GIT_SSH_COMMAND, which git runs through a
// POSIX shell (also on Windows, via Git for Windows' sh).
func shellQuote(p string) string {
	p = filepath.ToSlash(p)
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		uk := strings.ToUpper(k)
		if strings.HasPrefix(uk, "GIT_CONFIG_") || uk == "GIT_ASKPASS" || uk == "SSH_ASKPASS" ||
			uk == "GIT_SSH_COMMAND" || uk == "GIT_DIR" || uk == "GIT_WORK_TREE" || uk == "GIT_INDEX_FILE" ||
			uk == "GIT_OBJECT_DIRECTORY" || uk == "GIT_TERMINAL_PROMPT" || strings.HasPrefix(uk, "BILGE_PUMP_ASKPASS") ||
			uk == "LC_ALL" || uk == "GIT_LFS_SKIP_SMUDGE" {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func (s *System) run(ctx context.Context, c gitCmd) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	args := []string{"-c", "credential.helper=", "-c", "core.askPass=", "-c", "lfs.locksverify=false"}
	keys := make([]string, 0, len(s.extra))
	for k := range s.extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-c", k+"="+s.extra[k])
	}
	args = append(args, s.hardeningConfig()...)
	args = append(args, c.args...)

	cmd := exec.CommandContext(ctx, s.bin, args...)
	cmd.Dir = c.dir
	cmd.WaitDelay = 10 * time.Second
	env := cleanEnv()
	env = append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GCM_INTERACTIVE=never", "GIT_PROGRESS_DELAY=0")
	env = append(env, c.env...)

	cfgPairs := append([][2]string(nil), c.config...)
	var cleanup []func()
	defer func() {
		for _, f := range cleanup {
			f()
		}
	}()

	sshCmd := s.sshCmd
	if c.creds != nil {
		cr := *c.creds
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locating askpass helper: %w", err)
		}
		switch {
		case cr.Bearer != "":
			origin, err := httpOrigin(c.remote)
			if err != nil {
				return fmt.Errorf("bearer credentials: %w", err)
			}
			cfgPairs = append(cfgPairs, [2]string{"http." + origin + ".extraHeader", "Authorization: Bearer " + cr.Bearer})
		case cr.Username != "" || cr.Password != "":
			user := cr.Username
			if user == "" {
				user = "bilge-pump"
			}
			env = append(env, "GIT_ASKPASS="+exe, envAskpass+"=1", envAskpassUsername+"="+user, envAskpassPassword+"="+cr.Password,
				envAskpassHost+"="+remoteHost(c.remote))
		}
		if len(cr.SSHKey) > 0 {
			f, err := os.CreateTemp("", "bilge-pump-ssh-key-*")
			if err != nil {
				return fmt.Errorf("writing ssh key: %w", err)
			}
			keyPath := f.Name()
			cleanup = append(cleanup, func() { _ = os.Remove(keyPath) })
			_ = f.Chmod(0o600)
			key := cr.SSHKey
			if !bytes.HasSuffix(key, []byte("\n")) {
				key = append(append([]byte(nil), key...), '\n')
			}
			if _, err := f.Write(key); err != nil {
				f.Close()
				return fmt.Errorf("writing ssh key: %w", err)
			}
			if err := f.Close(); err != nil {
				return fmt.Errorf("writing ssh key: %w", err)
			}
			base := sshCmd
			if base == "" {
				base = "ssh"
			}
			parts := []string{base, "-i", shellQuote(keyPath), "-o", "IdentitiesOnly=yes"}
			if cr.KnownHostsFile != "" {
				parts = append(parts, "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+shellQuote(cr.KnownHostsFile))
			} else {
				parts = append(parts, "-o", "StrictHostKeyChecking=accept-new")
			}
			if cr.SSHKeyPassphrase != "" {
				env = append(env, "SSH_ASKPASS="+exe, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=bilge-pump:0",
					envAskpass+"=1", envAskpassPassword+"="+cr.SSHKeyPassphrase)
			} else {
				parts = append(parts, "-o", "BatchMode=yes")
			}
			sshCmd = strings.Join(parts, " ")
		}
	}
	if sshCmd != "" {
		env = append(env, "GIT_SSH_COMMAND="+sshCmd)
	}
	if len(cfgPairs) > 0 {
		env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(cfgPairs)))
		for i, p := range cfgPairs {
			env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p[1]))
		}
	}
	cmd.Env = env
	cmd.Stdin = c.stdin
	if c.stdout != nil {
		cmd.Stdout = c.stdout
	}
	tail := &stderrTail{max: 32 << 10}
	if c.progress != nil {
		cmd.Stderr = io.MultiWriter(tail, c.progress)
	} else {
		cmd.Stderr = tail
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git %s: %w", firstArg(c.args), ctx.Err())
		}
		msg := strings.TrimSpace(tail.buf.String())
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return &CommandError{Args: redactArgs(c.args), ExitCode: ee.ExitCode(), Stderr: redact.String(msg)}
		}
		return fmt.Errorf("running git %s: %s", firstArg(c.args), redact.Error(err))
	}
	return nil
}

func firstArg(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return a[0]
}

func redactArgs(a []string) []string {
	out := make([]string, len(a))
	for i, s := range a {
		if strings.Contains(s, "://") {
			out[i] = redact.URL(s)
		} else {
			out[i] = redact.String(s)
		}
	}
	return out
}

// CommandError is a failed git invocation. Stderr is redacted.
type CommandError struct {
	Args     []string
	ExitCode int
	Stderr   string
}

func (e *CommandError) Error() string {
	s := compactStderr(e.Stderr)
	if len(s) > 2000 {
		s = "..." + s[len(s)-2000:]
	}
	return fmt.Sprintf("git %s failed (exit %d): %s", strings.Join(e.Args, " "), e.ExitCode, s)
}

// output runs a local git command and returns its standard output.
func (s *System) output(ctx context.Context, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	err := s.run(ctx, gitCmd{dir: dir, args: args, stdout: &out})
	return out.String(), err
}

// hardeningConfig is passed to every git invocation, after any user
// configuration, so that neither a repository's own config (which may come
// from backup storage or a source) nor its content can make git run
// programs or send traffic elsewhere: hooks are disabled, the ext and fd
// transports (which run commands) are refused, and fsmonitor is off.
func (s *System) hardeningConfig() []string {
	return []string{
		"-c", "core.hooksPath=" + s.noHooksDir(),
		"-c", "core.fsmonitor=false",
		"-c", "protocol.ext.allow=never",
		"-c", "protocol.fd.allow=never",
	}
}

// noHooksDir returns an empty directory for core.hooksPath.
func (s *System) noHooksDir() string {
	s.hooksOnce.Do(func() {
		dir, err := os.MkdirTemp("", "bilge-pump-no-hooks-")
		if err != nil {
			// A path that does not exist disables hooks just as well.
			dir = filepath.Join(os.TempDir(), "bilge-pump-no-hooks-missing")
		}
		s.hooksDir = filepath.ToSlash(dir)
	})
	return s.hooksDir
}

// Version implements Engine.
func (s *System) Version(ctx context.Context) (string, error) {
	out, err := s.output(ctx, "", "version")
	return strings.TrimSpace(out), err
}

func isBareRepo(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || st.IsDir() {
		return false
	}
	st, err = os.Stat(filepath.Join(dir, "objects"))
	return err == nil && st.IsDir()
}

func fetchRefSpecs(opts MirrorOptions) []string {
	specs := opts.RefSpecs
	if len(specs) == 0 {
		specs = []string{"+refs/*:refs/*"}
	}
	specs = append([]string(nil), specs...)
	for _, p := range opts.ExcludeRefPrefixes {
		specs = append(specs, "^"+strings.TrimSuffix(p, "/")+"/*")
	}
	return specs
}

// Mirror implements Engine.
func (s *System) Mirror(ctx context.Context, url, dir string, opts MirrorOptions) error {
	creds := &opts.Credentials
	if !isBareRepo(dir) {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("removing incomplete mirror: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return err
		}
		tmp := dir + ".clone-tmp"
		_ = os.RemoveAll(tmp)
		args := []string{"clone", "--mirror", "--progress", "-c", "gc.auto=0", "-c", "gc.pruneExpire=never", "-c", "core.logAllRefUpdates=false"}
		for _, p := range opts.ExcludeRefPrefixes {
			args = append(args, "-c", "remote.origin.fetch=^"+strings.TrimSuffix(p, "/")+"/*")
		}
		args = append(args, "--", url, tmp)
		if err := s.run(ctx, gitCmd{creds: creds, remote: url, args: args, progress: opts.Progress}); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("cloning mirror of %s: %w", redact.URL(url), err)
		}
		if err := os.Rename(tmp, dir); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("finalizing mirror: %w", err)
		}
		if len(opts.RefSpecs) > 0 {
			if err := s.setFetchSpecs(ctx, dir, opts); err != nil {
				return err
			}
			if err := s.fetch(ctx, url, dir, opts); err != nil {
				return err
			}
		}
	} else {
		for _, kv := range [][2]string{{"gc.auto", "0"}, {"gc.pruneExpire", "never"}, {"remote.origin.mirror", "true"}} {
			if _, err := s.output(ctx, dir, "config", kv[0], kv[1]); err != nil {
				return err
			}
		}
		if err := s.setFetchSpecs(ctx, dir, opts); err != nil {
			return err
		}
		if err := s.fetch(ctx, url, dir, opts); err != nil {
			return err
		}
	}
	if err := s.dropExcluded(ctx, dir, opts.ExcludeRefPrefixes); err != nil {
		return err
	}
	s.syncHead(ctx, url, dir, creds)
	refs, err := s.ListRefs(ctx, dir)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return ErrEmptyRepository
	}
	return nil
}

func (s *System) setFetchSpecs(ctx context.Context, dir string, opts MirrorOptions) error {
	// --unset-all exits 5 when the key is absent; ignore.
	_ = s.run(ctx, gitCmd{dir: dir, args: []string{"config", "--unset-all", "remote.origin.fetch"}})
	for _, spec := range fetchRefSpecs(opts) {
		if _, err := s.output(ctx, dir, "config", "--add", "remote.origin.fetch", spec); err != nil {
			return fmt.Errorf("configuring refspecs: %w", err)
		}
	}
	return nil
}

func (s *System) fetch(ctx context.Context, url, dir string, opts MirrorOptions) error {
	if _, err := s.output(ctx, dir, "config", "remote.origin.url", url); err != nil {
		return fmt.Errorf("setting remote url: %w", err)
	}
	err := s.run(ctx, gitCmd{dir: dir, creds: &opts.Credentials, remote: url, progress: opts.Progress,
		args: []string{"fetch", "--prune", "--prune-tags", "--force", "--update-head-ok", "--progress", "origin"}})
	if err != nil {
		return fmt.Errorf("fetching %s: %w", redact.URL(url), err)
	}
	return nil
}

func (s *System) dropExcluded(ctx context.Context, dir string, prefixes []string) error {
	if len(prefixes) == 0 {
		return nil
	}
	refs, err := s.ListRefs(ctx, dir)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, r := range refs {
		for _, p := range prefixes {
			if strings.HasPrefix(r.Name, p) {
				fmt.Fprintf(&b, "delete %s\n", r.Name)
				break
			}
		}
	}
	if b.Len() == 0 {
		return nil
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"update-ref", "--stdin"}, stdin: strings.NewReader(b.String())}); err != nil {
		return fmt.Errorf("removing excluded refs: %w", err)
	}
	return nil
}

// syncHead points HEAD at the remote's default branch (best effort).
func (s *System) syncHead(ctx context.Context, url, dir string, creds *Credentials) {
	var buf bytes.Buffer
	err := s.run(ctx, gitCmd{dir: dir, creds: creds, remote: url, args: []string{"ls-remote", "--symref", "origin", "HEAD"}, stdout: &buf})
	out := buf.String()
	if err != nil {
		return
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "ref: ") {
			target, _, _ := strings.Cut(strings.TrimPrefix(line, "ref: "), "\t")
			if strings.HasPrefix(target, "refs/") {
				_ = s.SetHead(ctx, dir, strings.TrimSpace(target))
			}
			return
		}
	}
}

// IsAncestor implements Engine.
func (s *System) IsAncestor(ctx context.Context, dir, old, now string) (bool, error) {
	err := s.run(ctx, gitCmd{dir: dir, args: []string{"merge-base", "--is-ancestor", "--end-of-options", old, now}})
	var ce *CommandError
	if errors.As(err, &ce) && ce.ExitCode == 1 {
		return false, nil
	}
	return err == nil, err
}

// ListRefs implements Engine.
func (s *System) ListRefs(ctx context.Context, dir string) ([]Ref, error) {
	out, err := s.output(ctx, dir, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, fmt.Errorf("listing refs: %w", err)
	}
	var refs []Ref
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		refs = append(refs, Ref{Name: name, Target: oid})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// Commits implements Engine.
func (s *System) Commits(ctx context.Context, dir string, refPrefixes []string, fn func(Commit) error) error {
	out, err := s.output(ctx, dir, "for-each-ref", "--format=%(objectname) %(objecttype) %(*objecttype) %(refname)")
	if err != nil {
		return fmt.Errorf("listing refs: %w", err)
	}
	var tips strings.Builder
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		name := f[len(f)-1]
		if !HasRefPrefix(name, refPrefixes) {
			continue
		}
		// "<oid> commit <name>" or "<oid> tag <type the tag points at> <name>".
		switch {
		case f[1] == "commit" || (len(f) == 4 && f[2] == "commit"):
			tips.WriteString(name + "\n")
		case len(f) == 4 && f[2] == "tag":
			// A tag of a tag: peel it fully (rare, so one call each).
			if oid, err := s.output(ctx, dir, "--no-replace-objects", "rev-parse", "--verify", "-q", name+"^{commit}"); err == nil && strings.TrimSpace(oid) != "" {
				tips.WriteString(strings.TrimSpace(oid) + "\n")
			}
		}
	}
	if tips.Len() == 0 {
		return nil
	}
	w := &commitRecordWriter{fn: fn}
	// The pushed objects are the originals: ignore refs/replace. Records
	// are NUL-separated (-z); a message cannot hold a NUL in practice.
	err = s.run(ctx, gitCmd{dir: dir, stdin: strings.NewReader(tips.String()), stdout: w,
		args: []string{"--no-replace-objects", "log", "-z", "--stdin", "--format=%H%n%ae%n%ce%n%B"}})
	if w.err != nil {
		return w.err
	}
	if err != nil {
		return fmt.Errorf("reading commit messages: %w", err)
	}
	return w.flush()
}

// commitRecordWriter splits "git log -z --format=%H%n%ae%n%ce%n%B" output
// into commits as it streams.
type commitRecordWriter struct {
	fn   func(Commit) error
	buf  []byte
	err  error
	last Commit // the previous record, without its message
}

func (w *commitRecordWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, 0)
		if i < 0 {
			return len(p), nil
		}
		rec := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if err := w.emit(rec); err != nil {
			w.err = err
			return 0, err
		}
	}
}

func (w *commitRecordWriter) emit(rec string) error {
	rec = strings.TrimLeft(rec, "\n")
	oid, rest, _ := strings.Cut(rec, "\n")
	if !isObjectID(oid) {
		// A NUL inside a message split it: the rest belongs to the
		// previous commit, and is still scanned.
		if w.last.OID == "" || rec == "" {
			return nil
		}
		c := w.last
		c.Message = rec
		return w.fn(c)
	}
	author, rest, _ := strings.Cut(rest, "\n")
	committer, msg, _ := strings.Cut(rest, "\n")
	w.last = Commit{OID: oid, AuthorEmail: author, CommitterEmail: committer}
	c := w.last
	c.Message = msg
	return w.fn(c)
}

// isObjectID reports whether s is a SHA-1 or SHA-256 object name.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (w *commitRecordWriter) flush() error {
	if rest := strings.TrimSpace(string(w.buf)); rest != "" {
		return w.emit(rest)
	}
	return nil
}

// HasRefPrefix reports whether name starts with one of prefixes.
func HasRefPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Head implements Engine.
func (s *System) Head(ctx context.Context, dir string) (string, error) {
	out, err := s.output(ctx, dir, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		var ce *CommandError
		if errors.As(err, &ce) && ce.ExitCode == 1 {
			return "", nil // detached
		}
		return "", fmt.Errorf("reading HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// SetHead implements Engine.
func (s *System) SetHead(ctx context.Context, dir, ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("invalid HEAD target %q", ref)
	}
	_, err := s.output(ctx, dir, "symbolic-ref", "HEAD", ref)
	return err
}

// ObjectFormat implements Engine.
func (s *System) ObjectFormat(ctx context.Context, dir string) (string, error) {
	out, err := s.output(ctx, dir, "rev-parse", "--show-object-format")
	if err != nil {
		return "sha1", nil //nolint:nilerr // old git without --show-object-format only supports sha1
	}
	f := strings.TrimSpace(out)
	if f == "" {
		f = "sha1"
	}
	return f, nil
}

// Fsck implements Engine.
func (s *System) Fsck(ctx context.Context, dir string) (FsckResult, error) {
	// git writes stdout and stderr from separate goroutines; both go to
	// one buffer, so serialize the writes.
	var out lockedBuffer
	err := s.run(ctx, gitCmd{dir: dir, args: []string{"fsck", "--full", "--no-progress", "--no-dangling"}, stdout: &out, progress: &out})
	res := FsckResult{Output: redact.String(out.String())}
	for _, line := range strings.Split(res.Output, "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(l, "error") || strings.HasPrefix(l, "missing") || strings.HasPrefix(l, "broken") ||
			strings.HasPrefix(l, "bad") || strings.HasPrefix(l, "fatal") || strings.Contains(l, "corrupt") {
			res.Problems = append(res.Problems, strings.TrimSpace(line))
		}
	}
	if err != nil {
		var ce *CommandError
		if errors.As(err, &ce) {
			if len(res.Problems) == 0 {
				res.Problems = append(res.Problems, ce.Stderr)
			}
			return res, nil
		}
		return res, err
	}
	res.OK = len(res.Problems) == 0
	return res, nil
}

func pushRefSpecs(opts PushOptions) ([]string, error) {
	prefixes := opts.RefPrefixes
	if len(prefixes) == 0 {
		prefixes = []string{"refs/heads/", "refs/tags/", "refs/notes/"}
	}
	plus := ""
	if opts.Force {
		plus = "+"
	}
	var specs []string
	for _, p := range prefixes {
		if !strings.HasPrefix(p, "refs/") || !strings.HasSuffix(p, "/") {
			return nil, fmt.Errorf("invalid ref prefix %q (must look like refs/heads/)", p)
		}
		if _, renamed := opts.Rename[p]; renamed {
			continue
		}
		if p == "refs/pull/" || strings.HasPrefix(p, "refs/pull/") {
			return nil, errors.New("refusing to push refs/pull/*: hosting providers reject them; use Rename to map them (e.g. to refs/bilge-pump/pull/)")
		}
		specs = append(specs, plus+p+"*:"+p+"*")
	}
	keys := make([]string, 0, len(opts.Rename))
	for k := range opts.Rename {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, src := range keys {
		dst := opts.Rename[src]
		if !strings.HasSuffix(src, "/") || !strings.HasSuffix(dst, "/") || !strings.HasPrefix(dst, "refs/") {
			return nil, fmt.Errorf("invalid rename %q -> %q", src, dst)
		}
		if strings.HasPrefix(dst, "refs/pull/") {
			return nil, errors.New("refusing to push into refs/pull/")
		}
		specs = append(specs, plus+src+"*:"+dst+"*")
	}
	return specs, nil
}

// Push implements Engine.
func (s *System) Push(ctx context.Context, dir, url string, opts PushOptions) error {
	specs, err := pushRefSpecs(opts)
	if err != nil {
		return err
	}
	args := []string{"push", "--progress", "--porcelain"}
	if opts.Prune {
		args = append(args, "--prune")
	}
	args = append(args, url)
	args = append(args, specs...)
	if err := s.run(ctx, gitCmd{dir: dir, creds: &opts.Credentials, remote: url, args: args, stdout: io.Discard, progress: opts.Progress}); err != nil {
		return fmt.Errorf("pushing to %s: %w", redact.URL(url), err)
	}
	return nil
}

// InitBare implements Engine.
func (s *System) InitBare(ctx context.Context, dir, objectFormat string) error {
	args := []string{"init", "--bare", "--quiet"}
	if objectFormat != "" && objectFormat != "sha1" {
		args = append(args, "--object-format="+objectFormat)
	}
	args = append(args, dir)
	if err := s.run(ctx, gitCmd{args: args}); err != nil {
		return fmt.Errorf("initializing bare repository: %w", err)
	}
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"gc.pruneExpire", "never"}} {
		if _, err := s.output(ctx, dir, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// UpdateRefs implements Engine.
func (s *System) UpdateRefs(ctx context.Context, dir string, refs []Ref, prune bool) error {
	want := map[string]bool{}
	var b strings.Builder
	for _, r := range refs {
		if !strings.HasPrefix(r.Name, "refs/") || strings.ContainsAny(r.Name, " \n") || strings.ContainsAny(r.Target, " \n") {
			return fmt.Errorf("invalid ref %q", r.Name)
		}
		want[r.Name] = true
		fmt.Fprintf(&b, "update %s %s\n", r.Name, r.Target)
	}
	if prune {
		cur, err := s.ListRefs(ctx, dir)
		if err != nil {
			return err
		}
		for _, r := range cur {
			if !want[r.Name] {
				fmt.Fprintf(&b, "delete %s\n", r.Name)
			}
		}
	}
	if b.Len() == 0 {
		return nil
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"update-ref", "--stdin"}, stdin: strings.NewReader(b.String())}); err != nil {
		return fmt.Errorf("updating refs: %w", err)
	}
	return nil
}

// existingObjects filters oids to those present in the repository.
func (s *System) existingObjects(ctx context.Context, dir string, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, o := range oids {
		in.WriteString(o + "\n")
	}
	var out bytes.Buffer
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"cat-file", "--batch-check"}, stdin: strings.NewReader(in.String()), stdout: &out}); err != nil {
		return nil, err
	}
	var keep []string
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[1] != "missing" {
			keep = append(keep, f[0])
		}
	}
	return keep, sc.Err()
}

// BundleCreate implements Engine.
func (s *System) BundleCreate(ctx context.Context, dir string, basis []string, w io.Writer) error {
	refs, err := s.ListRefs(ctx, dir)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return ErrEmptyBundle
	}
	seen := map[string]bool{}
	var uniq []string
	for _, b := range basis {
		if b != "" && !seen[b] {
			seen[b] = true
			uniq = append(uniq, b)
		}
	}
	basis, err = s.existingObjects(ctx, dir, uniq)
	if err != nil {
		return fmt.Errorf("checking bundle basis: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "bilge-pump-bundle-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	path := filepath.Join(tmpDir, "repo.bundle")
	args := []string{"bundle", "create", "--quiet", path, "--all"}
	var stdin io.Reader
	if len(basis) > 0 {
		// Pass exclusions via stdin to avoid argv length limits.
		args = append(args, "--stdin")
		var b strings.Builder
		for _, o := range basis {
			b.WriteString("^" + o + "\n")
		}
		stdin = strings.NewReader(b.String())
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: args, stdin: stdin}); err != nil {
		var ce *CommandError
		if errors.As(err, &ce) && strings.Contains(strings.ToLower(ce.Stderr), "empty bundle") {
			return ErrEmptyBundle
		}
		return fmt.Errorf("creating bundle: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(w, f); err != nil {
		return fmt.Errorf("writing bundle: %w", err)
	}
	return nil
}

// BundleUnbundle implements Engine.
func (s *System) BundleUnbundle(ctx context.Context, dir, bundlePath string) error {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return err
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"fetch", "--quiet", "--force", "--update-head-ok", "--no-write-fetch-head", abs, "+refs/*:refs/*"}}); err != nil {
		return fmt.Errorf("unbundling: %w", err)
	}
	return nil
}

// BundleVerify implements Engine.
func (s *System) BundleVerify(ctx context.Context, dir, bundlePath string) error {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return err
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"bundle", "verify", "--quiet", abs}}); err != nil {
		return fmt.Errorf("verifying bundle: %w", err)
	}
	return nil
}

func lfsStats(lfsDir string) (LFSStats, error) {
	var st LFSStats
	root := filepath.Join(lfsDir, "objects")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			st.Objects++
			st.Bytes += info.Size()
		}
		return nil
	})
	return st, err
}

// LFSFetchAll implements Engine.
func (s *System) LFSFetchAll(ctx context.Context, dir, url, lfsDir string, creds Credentials) (LFSStats, error) {
	if !s.lfsAvailable() {
		return LFSStats{}, fmt.Errorf("git-lfs: %w", ErrUnsupported)
	}
	abs, err := filepath.Abs(lfsDir)
	if err != nil {
		return LFSStats{}, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return LFSStats{}, err
	}
	// lfs.storage is written to the repository's own config: passing it via
	// GIT_CONFIG_* would also apply to git-lfs' view of local file remotes.
	if _, err := s.output(ctx, dir, "config", "lfs.storage", abs); err != nil {
		return LFSStats{}, err
	}
	cfg := append([][2]string{{"remote.bilgepumpsrc.url", url}}, lfsEndpointConfig(url)...)
	var files bytes.Buffer
	if err := s.run(ctx, gitCmd{dir: dir, config: cfg, args: []string{"lfs", "ls-files", "--all", "--name-only"}, stdout: &files}); err != nil {
		return LFSStats{}, fmt.Errorf("listing LFS files: %w", err)
	}
	if strings.TrimSpace(files.String()) != "" {
		if err := s.run(ctx, gitCmd{dir: dir, creds: &creds, remote: url, config: cfg, args: []string{"lfs", "fetch", "--all", "bilgepumpsrc"}}); err != nil {
			return LFSStats{}, fmt.Errorf("fetching LFS objects from %s: %w", redact.URL(url), err)
		}
	}
	return lfsStats(abs)
}

// LFSPushAll implements Engine.
func (s *System) LFSPushAll(ctx context.Context, dir, url, lfsDir string, creds Credentials) error {
	if !s.lfsAvailable() {
		return fmt.Errorf("git-lfs: %w", ErrUnsupported)
	}
	abs, err := filepath.Abs(lfsDir)
	if err != nil {
		return err
	}
	st, err := lfsStats(abs)
	if err != nil {
		return err
	}
	if st.Objects == 0 {
		return nil
	}
	if _, err := s.output(ctx, dir, "config", "lfs.storage", abs); err != nil {
		return err
	}
	cfg := append([][2]string{{"remote.bilgepumptarget.url", url}}, lfsEndpointConfig(url)...)
	if err := s.run(ctx, gitCmd{dir: dir, creds: &creds, remote: url, config: cfg, args: []string{"lfs", "push", "--all", "bilgepumptarget"}}); err != nil {
		return fmt.Errorf("pushing LFS objects to %s: %w", redact.URL(url), err)
	}
	return nil
}

// LFSCheckout implements Engine.
func (s *System) LFSCheckout(ctx context.Context, worktree, lfsDir string) error {
	if !s.lfsAvailable() {
		return fmt.Errorf("git-lfs: %w", ErrUnsupported)
	}
	abs, err := filepath.Abs(lfsDir)
	if err != nil {
		return err
	}
	if _, err := s.output(ctx, worktree, "config", "lfs.storage", abs); err != nil {
		return err
	}
	if err := s.run(ctx, gitCmd{dir: worktree, args: []string{"lfs", "install", "--local", "--skip-smudge"}}); err != nil {
		return fmt.Errorf("configuring git-lfs: %w", err)
	}
	if err := s.run(ctx, gitCmd{dir: worktree, args: []string{"lfs", "checkout"}}); err != nil {
		return fmt.Errorf("checking out LFS files: %w", err)
	}
	return nil
}

// CatFile implements Engine.
func (s *System) CatFile(ctx context.Context, dir, rev, path string, w io.Writer) error {
	p := strings.TrimPrefix(filepath.ToSlash(path), "/")
	if rev == "" || strings.HasPrefix(rev, "-") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: []string{"cat-file", "blob", rev + ":" + p}, stdout: w}); err != nil {
		return fmt.Errorf("reading %s at %s: %w", p, rev, err)
	}
	return nil
}

// Archive implements Engine.
func (s *System) Archive(ctx context.Context, dir, rev string, paths []string, w io.Writer) error {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	args := []string{"archive", "--format=tar", rev}
	if len(paths) > 0 {
		args = append(args, "--")
		for _, p := range paths {
			args = append(args, filepath.ToSlash(p))
		}
	}
	if err := s.run(ctx, gitCmd{dir: dir, args: args, stdout: w}); err != nil {
		return fmt.Errorf("archiving %s: %w", rev, err)
	}
	return nil
}

// defaultBranch returns head if it resolves, else main, master or the first
// branch (HEAD can dangle in mirrors of repositories whose default branch
// was deleted).
func (s *System) defaultBranch(ctx context.Context, dir, head string) string {
	candidates := []string{head, "refs/heads/main", "refs/heads/master"}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := s.output(ctx, dir, "rev-parse", "--verify", "--quiet", c); err == nil {
			return c
		}
	}
	if refs, err := s.ListRefs(ctx, dir); err == nil {
		for _, r := range refs {
			if strings.HasPrefix(r.Name, "refs/heads/") {
				return r.Name
			}
		}
	}
	return "HEAD"
}

// Checkout implements Engine.
func (s *System) Checkout(ctx context.Context, dir, dst, rev string) error {
	src, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if rev != "" && strings.HasPrefix(rev, "-") {
		return fmt.Errorf("invalid revision %q", rev)
	}
	env := []string{"GIT_LFS_SKIP_SMUDGE=1"}
	if err := s.run(ctx, gitCmd{env: env, args: []string{"clone", "--quiet", "--no-checkout", "--config", "core.autocrlf=false", "--", src, dst}}); err != nil {
		return fmt.Errorf("cloning working tree: %w", err)
	}
	if rev == "" {
		head, err := s.Head(ctx, dir)
		if err != nil {
			return err
		}
		rev = s.defaultBranch(ctx, dir, head)
	}
	branch := strings.TrimPrefix(rev, "refs/heads/")
	if _, err := s.output(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		if err := s.run(ctx, gitCmd{dir: dst, env: env, args: []string{"checkout", "--quiet", branch}}); err != nil {
			return fmt.Errorf("checking out %s: %w", branch, err)
		}
		return nil
	}
	// Tags, pull refs and commits: resolve in the source and check out detached.
	sha, err := s.output(ctx, dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolving %s: %w", rev, err)
	}
	if err := s.run(ctx, gitCmd{dir: dst, env: env, args: []string{"-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", strings.TrimSpace(sha)}}); err != nil {
		return fmt.Errorf("checking out %s: %w", rev, err)
	}
	return nil
}

var _ Engine = (*System)(nil)

// compactStderr drops repeated lines (servers often repeat the same refusal
// for every rejected commit) so the reason fits in an error message.
func compactStderr(s string) string {
	var out []string
	count := map[string]int{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if count[line]++; count[line] == 1 {
			out = append(out, line)
		}
	}
	for i, line := range out {
		if n := count[line]; n > 1 {
			out[i] = fmt.Sprintf("%s (x%d)", line, n)
		}
	}
	return strings.Join(out, "\n")
}

// lockedBuffer is a bytes.Buffer that is safe for concurrent writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
