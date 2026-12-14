// Package examples_test keeps the example configurations valid: every
// bilge-pump.yaml / bilge-pump.toml under examples/ must load with the real config
// loader.
package examples_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format/kopia"
)

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-[^}]*)?\}`)

func TestExamplesLoad(t *testing.T) {
	var files []string
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch filepath.Ext(p) {
		case ".yaml", ".yml", ".toml", ".json":
			if strings.HasPrefix(filepath.Base(p), "bilge-pump.") {
				files = append(files, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 9 {
		t.Fatalf("expected at least 9 example configs, found %d", len(files))
	}
	for _, f := range files {
		t.Run(filepath.ToSlash(f), func(t *testing.T) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			// Provide values for ${VAR} references without defaults.
			for _, m := range envRef.FindAllStringSubmatch(string(b), -1) {
				if m[2] == "" {
					t.Setenv(m[1], "example-value")
				}
			}
			cfg, err := config.Load(f)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if len(cfg.Policies) == 0 && cfg.Server.Auth.OIDC == nil {
				t.Errorf("example defines neither policies nor a server configuration")
			}
		})
	}
}

func TestTOMLMatchesYAML(t *testing.T) {
	y, err := config.Load(filepath.Join("minimal-local", "bilge-pump.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tm, err := config.Load(filepath.Join("minimal-local", "bilge-pump.toml"))
	if err != nil {
		t.Fatal(err)
	}
	yb, _ := config.Marshal(y, config.JSON)
	tb, _ := config.Marshal(tm, config.JSON)
	if string(yb) != string(tb) {
		t.Errorf("TOML and YAML minimal-local examples differ:\nYAML: %s\nTOML: %s", yb, tb)
	}
}

// TestExamplesUseSupportedKopiaAuth catches examples that load fine but
// cannot run: the kopia format supports only some Azure auth methods.
func TestExamplesUseSupportedKopiaAuth(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("*", "bilge-pump.yaml"))
	for _, f := range files {
		cfg, err := config.Load(f)
		if err != nil {
			continue // reported by TestExamplesLoad
		}
		for _, d := range cfg.Destinations {
			if d.Format == "kopia" && d.Storage.Type == "azure" && d.Storage.Azure != nil && !kopia.AzureAuthSupported(d.Storage.Azure.Auth.Method) {
				t.Errorf("%s: destination %s uses kopia with azure auth %q, which the kopia format does not support", f, d.Name, d.Storage.Azure.Auth.Method)
			}
		}
	}
}
