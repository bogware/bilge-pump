package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	"sigs.k8s.io/yaml"
)

// Encoding is a config file encoding.
type Encoding string

// Supported encodings.
const (
	YAML Encoding = "yaml"
	TOML Encoding = "toml"
	JSON Encoding = "json"
)

// DefaultFileNames are searched (in order) when no config path is given.
var DefaultFileNames = []string{"bilge-pump.yaml", "bilge-pump.yml", "bilge-pump.toml", "bilge-pump.json"}

// EncodingForPath infers the encoding from a file extension (default YAML).
func EncodingForPath(path string) Encoding {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		return TOML
	case ".json":
		return JSON
	default:
		return YAML
	}
}

// ErrNoConfigFile is returned by Find when no configuration file exists in
// any of the default locations.
var ErrNoConfigFile = errors.New("no configuration file found (looked for bilge-pump.yaml/.toml/.json in the working directory, the user config dir and, on Unix, /etc/bilge-pump); run `bilge-pump init` to create one, or pass -c / set BILGE_PUMP_CONFIG")

// Find locates a config file: explicit path, $BILGE_PUMP_CONFIG, then the
// default names in the working directory and the user config directory.
func Find(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if env := os.Getenv("BILGE_PUMP_CONFIG"); env != "" {
		return env, nil
	}
	var dirs []string
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if ucd, err := os.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(ucd, "bilge-pump"))
	}
	if os.PathSeparator == '/' {
		dirs = append(dirs, "/etc/bilge-pump")
	}
	for _, d := range dirs {
		for _, n := range DefaultFileNames {
			p := filepath.Join(d, n)
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", ErrNoConfigFile
}

// Load reads, parses, defaults and validates a configuration file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg, err := Parse(b, EncodingForPath(path))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes, expands environment variables, applies defaults and
// validates a configuration document.
func Parse(data []byte, enc Encoding) (*Config, error) {
	expanded, err := ExpandEnv(string(data), os.LookupEnv)
	if err != nil {
		return nil, err
	}
	jsonDoc, err := toJSON([]byte(expanded), enc)
	if err != nil {
		return nil, err
	}
	if jsonDoc, err = normalizeAliases(jsonDoc); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(jsonDoc))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decoding config: %w", err)
	}
	if cfg.Version == 0 {
		cfg.Version = CurrentVersion
	}
	if cfg.Version > CurrentVersion {
		return nil, fmt.Errorf("config version %d is newer than supported version %d; upgrade bilge-pump", cfg.Version, CurrentVersion)
	}
	ApplyDefaults(&cfg)
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func toJSON(data []byte, enc Encoding) ([]byte, error) {
	switch enc {
	case JSON:
		return data, nil
	case TOML:
		var m map[string]any
		if err := toml.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("parsing TOML: %w", err)
		}
		return json.Marshal(m)
	default:
		j, err := yaml.YAMLToJSON(data)
		if err != nil {
			return nil, fmt.Errorf("parsing YAML: %w", err)
		}
		return j, nil
	}
}

// Marshal encodes cfg in the requested encoding (used by the wizard and
// `bilge-pump config export`). Zero values are omitted.
func Marshal(cfg *Config, enc Encoding) ([]byte, error) {
	j, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	switch enc {
	case JSON:
		var out bytes.Buffer
		if err := json.Indent(&out, j, "", "  "); err != nil {
			return nil, err
		}
		out.WriteByte('\n')
		return out.Bytes(), nil
	case TOML:
		var m map[string]any
		if err := json.Unmarshal(j, &m); err != nil {
			return nil, err
		}
		return toml.Marshal(m)
	default:
		return yaml.JSONToYAML(j)
	}
}

// ExpandEnv replaces ${VAR} and ${VAR:-default} in s. "$$" escapes a
// literal "$". A bare $VAR (without braces) is left untouched so values such
// as bcrypt hashes survive. Referencing an unset variable without a default
// is an error, which surfaces typos early.
func ExpandEnv(s string, lookup func(string) (string, bool)) (string, error) {
	var b strings.Builder
	var missing []string
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '{':
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				b.WriteByte(c)
				continue
			}
			expr := s[i+2 : i+2+end]
			name, def, hasDef := strings.Cut(expr, ":-")
			if v, ok := lookup(name); ok && (v != "" || !hasDef) {
				b.WriteString(v)
			} else if hasDef {
				b.WriteString(def)
			} else {
				missing = append(missing, name)
			}
			i += 2 + end
		default:
			b.WriteByte(c)
		}
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("config references unset environment variables: %s", strings.Join(missing, ", "))
	}
	return b.String(), nil
}

// normalizeAliases rewrites deprecated or ambiguous keys before strict
// decoding. Currently: notifications[].on (and the boolean key "true" that a
// YAML 1.1 parser produces for a bare `on:`) become "events".
func normalizeAliases(doc []byte) ([]byte, error) {
	var root map[string]json.RawMessage
	if json.Unmarshal(doc, &root) != nil {
		return doc, nil //nolint:nilerr // the strict decoder reports the real problem
	}
	raw, ok := root["notifications"]
	if !ok {
		return doc, nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return doc, nil //nolint:nilerr // the strict decoder reports the real problem
	}
	changed := false
	for _, it := range items {
		for _, alias := range []string{"on", "true"} {
			if v, ok := it[alias]; ok {
				if _, dup := it["events"]; dup {
					return nil, fmt.Errorf("notification has both %q and \"events\"; use \"events\"", alias)
				}
				it["events"] = v
				delete(it, alias)
				changed = true
			}
		}
	}
	if !changed {
		return doc, nil
	}
	nb, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	root["notifications"] = nb
	return json.Marshal(root)
}
