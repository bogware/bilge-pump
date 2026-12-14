// Package objkey holds helpers shared by storage backends: key validation,
// prefix handling, a reversible portable path encoding, sidecar metadata,
// error wrapping and retries.
package objkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/storage"
)

// Reserved top-level directories used by backends without native support
// for metadata or atomic writes. They are hidden from List.
const (
	MetaDir = ".bilge-pump-meta"
	TmpDir  = ".bilge-pump-tmp"
)

// ErrInvalidKey is returned for malformed keys.
var ErrInvalidKey = errors.New("invalid object key")

// Validate checks that key is a relative slash path without empty, "." or
// ".." segments.
func Validate(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	}
	if strings.ContainsRune(key, 0) {
		return fmt.Errorf("%w: NUL byte in key", ErrInvalidKey)
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return fmt.Errorf("%w: %q must be relative and must not end with '/'", ErrInvalidKey, key)
	}
	if len(key) >= 2 && key[1] == ':' && ((key[0] >= 'a' && key[0] <= 'z') || (key[0] >= 'A' && key[0] <= 'Z')) && (len(key) == 2 || key[2] == '\\' || key[2] == '/') {
		return fmt.Errorf("%w: %q looks like an absolute Windows path", ErrInvalidKey, key)
	}
	for _, seg := range strings.Split(key, "/") {
		switch seg {
		case "":
			return fmt.Errorf("%w: %q contains an empty segment", ErrInvalidKey, key)
		case ".", "..":
			return fmt.Errorf("%w: %q contains a %q segment", ErrInvalidKey, key, seg)
		}
	}
	return nil
}

// ValidatePrefix checks a List prefix (may be empty or end mid-segment).
func ValidatePrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if strings.HasPrefix(prefix, "/") || strings.ContainsRune(prefix, 0) {
		return fmt.Errorf("%w: list prefix %q must be relative", ErrInvalidKey, prefix)
	}
	for _, seg := range strings.Split(prefix, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: list prefix %q contains '..'", ErrInvalidKey, prefix)
		}
	}
	return nil
}

// NormalizePrefix converts a configured Storage.Prefix to "" or "a/b/".
func NormalizePrefix(p string) (string, error) {
	p = strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/")
	if p == "" {
		return "", nil
	}
	if err := Validate(p); err != nil {
		return "", fmt.Errorf("storage prefix: %w", err)
	}
	return p + "/", nil
}

// IsInternal reports whether a relative key lives in a reserved directory.
func IsInternal(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	return first == MetaDir || first == TmpDir
}

// ----------------------------------------------------------------------------
// Portable path encoding
// ----------------------------------------------------------------------------

var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

func needsEscape(c byte) bool {
	switch c {
	case '%', '\\', ':', '*', '?', '"', '<', '>', '|':
		return true
	}
	return c < 0x20 || c == 0x7f
}

func escByte(b *strings.Builder, c byte) {
	const hex = "0123456789ABCDEF"
	b.WriteByte('%')
	b.WriteByte(hex[c>>4])
	b.WriteByte(hex[c&0xf])
}

// EncodeSegment maps a key segment to a file name that is valid on Windows,
// macOS and Linux filesystems (and SFTP/WebDAV servers backed by them). The
// mapping is reversible with DecodeSegment and identical on every OS, so a
// backup directory can be moved between platforms.
func EncodeSegment(s string) string {
	var b strings.Builder
	n := len(s)
	base := strings.ToUpper(s)
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	reserved := windowsReserved[base]
	for i := 0; i < n; i++ {
		c := s[i]
		switch {
		case needsEscape(c):
			escByte(&b, c)
		case i == 0 && reserved:
			escByte(&b, c)
		case i == 0 && c == '.' && strings.HasPrefix(s, ".bilge-pump"):
			escByte(&b, c)
		case i == n-1 && (c == '.' || c == ' '):
			escByte(&b, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

// DecodeSegment reverses EncodeSegment.
func DecodeSegment(s string) (string, error) {
	if !strings.Contains(s, "%") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		h, ok1 := unhex(s[i+1])
		l, ok2 := unhex(s[i+2])
		if !ok1 || !ok2 {
			return "", fmt.Errorf("bad escape in %q", s)
		}
		b.WriteByte(h<<4 | l)
		i += 2
	}
	return b.String(), nil
}

// EncodePath encodes every segment of a slash key.
func EncodePath(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = EncodeSegment(s)
	}
	return strings.Join(segs, "/")
}

// DecodePath reverses EncodePath.
func DecodePath(p string) (string, error) {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		d, err := DecodeSegment(s)
		if err != nil {
			return "", err
		}
		segs[i] = d
	}
	return strings.Join(segs, "/"), nil
}

// ListDir returns the deepest complete directory of a list prefix
// ("a/b/c" -> "a/b", "a/b/" -> "a/b", "abc" -> "").
func ListDir(prefix string) string {
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		return prefix[:i]
	}
	return ""
}

// ----------------------------------------------------------------------------
// Sidecar metadata
// ----------------------------------------------------------------------------

// Sidecar is per-object metadata stored next to objects by backends without
// native metadata or retention support.
type Sidecar struct {
	ContentType string                `json:"contentType,omitempty"`
	Metadata    map[string]string     `json:"metadata,omitempty"`
	RetainUntil time.Time             `json:"retainUntil,omitzero"`
	Retention   storage.RetentionMode `json:"retention,omitempty"`
	LegalHold   bool                  `json:"legalHold,omitempty"`
}

// Empty reports whether nothing needs to be stored.
func (s Sidecar) Empty() bool {
	return s.ContentType == "" && len(s.Metadata) == 0 && s.RetainUntil.IsZero() && s.Retention == "" && !s.LegalHold
}

// Locked reports whether the object may not be deleted at now.
func (s Sidecar) Locked(now time.Time) bool {
	return s.LegalHold || (!s.RetainUntil.IsZero() && s.RetainUntil.After(now))
}

// SidecarFromPut builds a sidecar from put options.
func SidecarFromPut(o storage.PutOptions) Sidecar {
	return Sidecar{ContentType: o.ContentType, Metadata: o.Metadata, RetainUntil: o.RetainUntil, Retention: o.Retention, LegalHold: o.LegalHold}
}

// Apply copies sidecar fields into info.
func (s Sidecar) Apply(info *storage.ObjectInfo) {
	info.ContentType = s.ContentType
	info.Metadata = s.Metadata
	info.RetainUntil = s.RetainUntil
	info.Retention = s.Retention
	info.LegalHold = s.LegalHold
}

// MarshalSidecar encodes a sidecar.
func MarshalSidecar(s Sidecar) ([]byte, error) { return json.Marshal(s) }

// UnmarshalSidecar decodes a sidecar.
func UnmarshalSidecar(b []byte) (Sidecar, error) {
	var s Sidecar
	err := json.Unmarshal(b, &s)
	return s, err
}

// SidecarKey returns the reserved key holding metadata for rel.
func SidecarKey(rel string) string { return MetaDir + "/" + rel + ".json" }

// CheckRetentionChange enforces WORM semantics for SetRetention on backends
// that emulate retention: compliance locks can never be shortened or
// downgraded while active.
func CheckRetentionChange(cur Sidecar, mode storage.RetentionMode, until time.Time, now time.Time) error {
	active := !cur.RetainUntil.IsZero() && cur.RetainUntil.After(now)
	if active && cur.Retention == storage.RetentionCompliance {
		if until.Before(cur.RetainUntil) || mode != storage.RetentionCompliance {
			return fmt.Errorf("compliance retention cannot be shortened or downgraded: %w", storage.ErrImmutable)
		}
	}
	return nil
}

// ----------------------------------------------------------------------------
// Errors, retries, listing
// ----------------------------------------------------------------------------

type opError struct {
	msg string
	err error
}

func (e *opError) Error() string { return e.msg }
func (e *opError) Unwrap() error { return e.err }

// Wrap annotates err with backend, operation and key. The message is
// redacted; errors.Is/As still see the original chain.
func Wrap(backend, op, key string, err error) error {
	if err == nil {
		return nil
	}
	var msg string
	if key != "" {
		msg = fmt.Sprintf("%s storage: %s %q: %v", backend, op, key, err)
	} else {
		msg = fmt.Sprintf("%s storage: %s: %v", backend, op, err)
	}
	return &opError{msg: redact.String(msg), err: err}
}

// Mark returns an error whose chain contains both sentinel and cause, so
// errors.Is works for the sentinel while the cause message is preserved.
func Mark(sentinel, cause error) error {
	if cause == nil {
		return sentinel
	}
	return fmt.Errorf("%w: %w", sentinel, cause)
}

// Retry runs fn up to attempts times with jittered exponential backoff while
// transient(err) is true.
func Retry(ctx context.Context, attempts int, transient func(error) bool, fn func() error) error {
	if attempts < 1 {
		attempts = 1
	}
	delay := 200 * time.Millisecond
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil || !transient(err) || i == attempts-1 {
			return err
		}
		d := delay + time.Duration(rand.Int64N(int64(delay))) //nolint:gosec // backoff jitter, not security
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(d):
		}
		if delay < 10*time.Second {
			delay *= 2
		}
	}
	return err
}

// EmitSorted sorts items by key and calls fn for each.
func EmitSorted(items []storage.ObjectInfo, fn func(storage.ObjectInfo) error) error {
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	for _, it := range items {
		if err := fn(it); err != nil {
			return err
		}
	}
	return nil
}

// JoinRemote joins slash path parts, ignoring empty parts.
func JoinRemote(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p = strings.Trim(p, "/"); p != "" {
			keep = append(keep, p)
		}
	}
	return path.Join(keep...)
}
