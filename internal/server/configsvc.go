package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/server/store"
)

// Config sections editable through the API, keyed by URL segment.
var configSections = []string{"sources", "destinations", "policies", "notifications"}

// displayConfig parses configuration text WITHOUT expanding environment
// variables, so values of the server's environment are never revealed
// through the console or API: ${VAR} stays literal text. It fails when the
// text only validates after expansion.
func displayConfig(raw string) (*config.Config, error) {
	return config.Parse([]byte(strings.ReplaceAll(raw, "$", "$$")), config.YAML)
}

// errExpandedInvalid is returned when a document is valid as written but not
// once environment variables are expanded. The problems are not shown:
// they could quote the values of the server's environment.
var errExpandedInvalid = errors.New("the configuration is valid as written but not once environment variables are expanded; check the values of the ${VAR} references it uses (details are withheld so that variable values are not revealed)")

// parseRuntimeConfig parses a stored or submitted document for use,
// expanding environment variables. Its errors never quote expanded text:
// when the expanded document is invalid, the problems reported are those of
// the document as written, the names of unset variables, or
// errExpandedInvalid.
func parseRuntimeConfig(text string) (*config.Config, error) {
	cfg, err := config.Parse([]byte(text), config.YAML)
	if err == nil {
		return cfg, nil
	}
	if _, rerr := displayConfig(text); rerr != nil {
		return nil, rerr
	}
	if _, eerr := config.ExpandEnv(text, os.LookupEnv); eerr != nil {
		return nil, eerr // names the unset variables only
	}
	return nil, errExpandedInvalid
}

// configView is returned by GET /api/v1/config.
type configView struct {
	Mode       string         `json:"mode"`
	Version    int64          `json:"version,omitempty"`
	YAML       string         `json:"yaml"`
	Effective  map[string]any `json:"effective,omitempty"`
	ParseError string         `json:"parseError,omitempty"`
	EngineErr  string         `json:"engineError,omitempty"`
	ReadOnly   bool           `json:"readOnly"`
}

func (s *Server) configView() configView {
	rt := s.current()
	v := configView{Mode: s.ConfigMode(), Version: rt.version, YAML: maskConfigText(rt.raw), ReadOnly: s.ConfigMode() == "file"}
	if cfg, err := displayConfig(rt.raw); err == nil {
		if v.Effective, err = maskedConfig(cfg); err != nil {
			v.ParseError = redact.Error(err)
		}
	} else {
		v.ParseError = redact.Error(err)
	}
	if rt.engErr != nil {
		v.EngineErr = redact.Error(rt.engErr)
	}
	return v
}

// sectionItems returns the items of a section as generic JSON objects with
// inline secrets masked, from the effective (unexpanded) config when it
// parses, otherwise from the raw document.
func (s *Server) sectionItems(section string) ([]map[string]any, error) {
	rt := s.current()
	var doc map[string]any
	if cfg, err := displayConfig(rt.raw); err == nil {
		if doc, err = maskedConfig(cfg); err != nil {
			return nil, err
		}
	} else {
		tree, err := yamlTree(rt.raw)
		if err != nil {
			return nil, err
		}
		doc, _ = maskTree(tree, configType).(map[string]any)
	}
	arr, _ := doc[section].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, it := range arr {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// editSection inserts/replaces (item != nil) or deletes (item == nil) the
// named entry of a section and returns the new YAML document. The document
// is edited generically so defaults are not materialized into it.
// Comments in the stored YAML are not preserved by section edits.
func editSection(raw, section, name string, item map[string]any) (string, error) {
	j, err := yaml.YAMLToJSON([]byte(raw))
	if err != nil {
		return "", errBadRequest("current configuration is not valid YAML: %v", err)
	}
	doc := map[string]any{}
	if string(j) != "null" {
		if err := json.Unmarshal(j, &doc); err != nil {
			return "", err
		}
	}
	arr, _ := doc[section].([]any)
	found := false
	var out []any
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if ok && m["name"] == name {
			found = true
			if item != nil {
				out = append(out, item)
			}
			continue
		}
		out = append(out, it)
	}
	if !found {
		if item == nil {
			return "", errNotFound(strings.TrimSuffix(section, "s") + " " + name)
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		delete(doc, section)
	} else {
		doc[section] = out
	}
	if _, ok := doc["version"]; !ok {
		doc["version"] = config.CurrentVersion
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	y, err := yaml.JSONToYAML(b)
	return string(y), err
}

// saveConfig validates and stores a new configuration version (database
// mode), activates it and reloads the engine and schedules. Masked inline
// secrets in yamlText are replaced with the stored values they stand for.
// The text is stored unexpanded: ${VAR} references are expanded only to
// build the runtime configuration.
func (s *Server) saveConfig(ctx context.Context, actor, ip, yamlText, comment string) (*store.ConfigVersion, error) {
	if s.ConfigMode() != "database" {
		return nil, errDBMode
	}
	yamlText, err := restoreMasked(yamlText, s.current().raw)
	if err != nil {
		return nil, err
	}
	cfg, err := parseRuntimeConfig(yamlText)
	if err != nil {
		return nil, configInvalid(err)
	}
	if err := s.checkHostCommands(cfg); err != nil {
		return nil, err
	}
	v := &store.ConfigVersion{YAML: yamlText, Author: actor, Comment: comment}
	if err := s.store.SaveConfigVersion(ctx, v, true); err != nil {
		return nil, err
	}
	s.mergeBootstrap(cfg)
	s.swap(s.buildRuntime(ctx, cfg, yamlText, v.ID))
	s.audit(ctx, actor, "config.save", fmt.Sprintf("version:%d", v.ID), map[string]any{"comment": comment}, ip)
	return v, nil
}

// activateConfig rolls back/forward to a stored version.
func (s *Server) activateConfig(ctx context.Context, actor, ip string, id int64) error {
	if s.ConfigMode() != "database" {
		return errDBMode
	}
	v, err := s.store.GetConfigVersion(ctx, id)
	if err != nil {
		return err
	}
	cfg, err := parseRuntimeConfig(v.YAML)
	if err != nil {
		return configInvalid(err)
	}
	if err := s.checkHostCommands(cfg); err != nil {
		return err
	}
	if err := s.store.ActivateConfig(ctx, id); err != nil {
		return err
	}
	s.mergeBootstrap(cfg)
	s.swap(s.buildRuntime(ctx, cfg, v.YAML, v.ID))
	s.audit(ctx, actor, "config.activate", fmt.Sprintf("version:%d", id), nil, ip)
	return nil
}

func configInvalid(err error) *apiError {
	ae := &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid_config", Message: redact.Error(err)}
	var ve *config.ValidationError
	if errors.As(err, &ve) {
		ae.Message = "configuration is invalid:\n- " + redact.String(strings.Join(ve.Problems, "\n- "))
		for _, p := range ve.Problems {
			ae.Problems = append(ae.Problems, redact.String(p))
		}
	} else {
		ae.Problems = []string{ae.Message}
	}
	return ae
}

// validateConfigText reports problems without saving. The document is
// checked as written, without expanding environment variables, so the
// result never reveals the server's environment; ${VAR} references are
// validated as literal text.
func validateConfigText(text string) []string {
	_, err := displayConfig(text)
	if err == nil {
		return nil
	}
	var ve *config.ValidationError
	if errors.As(err, &ve) {
		out := make([]string, len(ve.Problems))
		for i, p := range ve.Problems {
			out[i] = redact.String(p)
		}
		return out
	}
	return []string{redact.Error(err)}
}

// ---------------------------------------------------------------------------
// Line diff
// ---------------------------------------------------------------------------

// diffLine is one line of a unified-style diff.
type diffLine struct {
	Op   string `json:"op"` // " " | "+" | "-"
	Text string `json:"text"`
}

// lineDiff computes an LCS-based line diff. Very large inputs fall back to
// a whole-document replacement to bound memory.
func lineDiff(a, b string) []diffLine {
	al := strings.Split(strings.TrimRight(a, "\n"), "\n")
	bl := strings.Split(strings.TrimRight(b, "\n"), "\n")
	if len(al)*len(bl) > 4_000_000 {
		out := make([]diffLine, 0, len(al)+len(bl))
		for _, l := range al {
			out = append(out, diffLine{"-", l})
		}
		for _, l := range bl {
			out = append(out, diffLine{"+", l})
		}
		return out
	}
	n, m := len(al), len(bl)
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var out []diffLine
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case al[i] == bl[j]:
			out = append(out, diffLine{" ", al[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, diffLine{"-", al[i]})
			i++
		default:
			out = append(out, diffLine{"+", bl[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffLine{"-", al[i]})
	}
	for ; j < m; j++ {
		out = append(out, diffLine{"+", bl[j]})
	}
	return out
}
