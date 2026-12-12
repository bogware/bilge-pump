package secret

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
)

// FuzzResolveRef parses arbitrary secret references. References accepted by
// config validation must name a registered backend; plain: values must be
// returned verbatim; nothing may panic. Only the plain backend and
// unregistered schemes are actually resolved, so the fuzzer never reads the
// environment, files or remote secret managers.
func FuzzResolveRef(f *testing.F) {
	for _, s := range []string{
		"", "plain:x", "plain:", "plain::", "env:X", "file:/x", "nope:x", "noscheme", ":", ":x",
		"vault:kv/data/x#k", "aws-sm:arn:aws:secretsmanager:x", "PLAIN:x", "plain:a\x00b",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ref string) {
		scheme, value, hasScheme := strings.Cut(ref, ":")
		if config.ValidateSecretRef(config.SecretRef(ref)) == nil && ref != "" && !slices.Contains(Schemes(), scheme) {
			t.Fatalf("config accepts scheme %q but no backend is registered for it", scheme)
		}
		if hasScheme && scheme != "plain" && slices.Contains(Schemes(), scheme) {
			return
		}
		if scheme == "plain" && len(strings.TrimSpace(value)) >= 6 {
			// Keep the global redaction registry small during fuzzing.
			return
		}
		r := NewResolver()
		got, err := r.Resolve(context.Background(), config.SecretRef(ref))
		switch {
		case ref == "":
			if err != nil || got != "" {
				t.Fatalf("empty ref: %q %v", got, err)
			}
		case !hasScheme:
			if err == nil {
				t.Fatalf("Resolve(%q) without scheme succeeded", ref)
			}
		case scheme == "plain":
			if err != nil || got != value {
				t.Fatalf("Resolve(%q) = %q, %v; want %q", ref, got, err, value)
			}
		default:
			if err == nil {
				t.Fatalf("Resolve(%q) with unregistered scheme succeeded", ref)
			}
		}
	})
}

func TestConfigSchemesAreRegistered(t *testing.T) {
	for _, s := range config.SecretSchemes {
		if !slices.Contains(Schemes(), s) {
			t.Errorf("config.SecretSchemes lists %q but no backend is registered", s)
		}
	}
}
