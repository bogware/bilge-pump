package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Inline secrets in configuration documents.
//
// Secret references such as env:NAME or aws-sm:... are shown as written:
// they name a secret, they are not one. Everything that is a secret value is
// masked before configuration is shown to any role: plain: references,
// literal values in secret fields, credentials in URLs and known token
// shapes. The console and API show the same masked view, and a masked value
// posted back is replaced with the stored value it stands for (see
// restoreMasked), so editing never overwrites a secret with the mask.

var (
	secretRefType = reflect.TypeFor[config.SecretRef]()
	configType    = reflect.TypeFor[config.Config]()
)

// maskSecretRef masks the value of a secret-reference field.
func maskSecretRef(s string) string {
	if s == "" {
		return s
	}
	scheme, _, ok := strings.Cut(s, ":")
	switch {
	case ok && scheme == "plain":
		return "plain:" + redact.Mask
	case ok && slices.Contains(config.SecretSchemes, scheme):
		return redact.String(s)
	default:
		// A literal secret (invalid, but it must not be shown either).
		return redact.Mask
	}
}

// maskString masks a string of type t (nil when the field is unknown).
func maskString(s string, t reflect.Type) string {
	if t == secretRefType || strings.HasPrefix(s, "plain:") {
		return maskSecretRef(s)
	}
	return redact.String(s)
}

// fieldType returns the type of the field of struct type t whose JSON name
// is key, or nil.
func fieldType(t reflect.Type, key string) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			name = f.Name
		}
		if name == key {
			return f.Type
		}
	}
	return nil
}

// childType returns the type of the value under key (a map key, a struct
// field or "" for slice elements) of a value of type t.
func childType(t reflect.Type, key string) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		return fieldType(t, key)
	case reflect.Map, reflect.Slice, reflect.Array:
		return t.Elem()
	}
	return nil
}

// maskTree returns a copy of the generic JSON value v (of configuration
// type t) with inline secrets masked.
func maskTree(v any, t reflect.Type) any {
	switch x := v.(type) {
	case string:
		return maskString(x, t)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[redact.String(k)] = maskTree(e, childType(t, k))
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = maskTree(e, childType(t, ""))
		}
		return out
	}
	return v
}

// maskedConfig returns cfg as a generic JSON object with inline secrets
// masked.
func maskedConfig(cfg *config.Config) (map[string]any, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	m, _ := maskTree(doc, configType).(map[string]any)
	return m, nil
}

// yamlTree decodes a YAML (or JSON) document into a generic JSON value.
func yamlTree(text string) (any, error) {
	j, err := yaml.YAMLToJSON([]byte(text))
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(j, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// maskConfigText returns a configuration document for display with inline
// secrets masked. When nothing in the document's values needs masking the
// text is returned as written (comments included); otherwise the masked
// document is re-encoded, which drops comments. Text that is not valid
// YAML is masked line by line as a best effort.
func maskConfigText(text string) string {
	tree, err := yamlTree(text)
	if err != nil {
		lines := strings.Split(text, "\n")
		for i, l := range lines {
			if k, v, ok := strings.Cut(l, "plain:"); ok && v != "" {
				l = k + "plain:" + redact.Mask
			}
			lines[i] = redact.String(l)
		}
		return strings.Join(lines, "\n")
	}
	masked := maskTree(tree, configType)
	if reflect.DeepEqual(masked, tree) {
		return redact.String(text)
	}
	b, err := json.Marshal(masked)
	if err != nil {
		return redact.Mask
	}
	y, err := yaml.JSONToYAML(b)
	if err != nil {
		return redact.Mask
	}
	return string(y)
}

// errMaskedValue reports a masked value that cannot be matched to a stored
// one (moved, edited or new).
func errMaskedValue(path string) *apiError {
	return &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid_config",
		Message:  fmt.Sprintf("%s contains the masked placeholder %s, which does not match the stored value; enter the secret reference again", path, redact.Mask),
		Problems: []string{fmt.Sprintf("%s: contains the masked placeholder %s; enter the secret reference again", path, redact.Mask)}}
}

// restoreMasked replaces masked values in a submitted document with the
// stored values they stand for, matching by position (list items by name
// when they have one). Values that still contain the mask afterwards are
// refused. Documents without the mask are returned unchanged.
func restoreMasked(submitted, stored string) (string, error) {
	if !strings.Contains(submitted, redact.Mask) {
		return submitted, nil
	}
	sub, err := yamlTree(submitted)
	if err != nil {
		return "", errBadRequest("configuration is not valid YAML: %v", err)
	}
	cur, _ := yamlTree(stored) // nil when unreadable: nothing can be restored
	out, err := unmaskTree(sub, cur, configType, "")
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	y, err := yaml.JSONToYAML(b)
	return string(y), err
}

func unmaskTree(sub, cur any, t reflect.Type, path string) (any, error) {
	switch x := sub.(type) {
	case string:
		if !strings.Contains(x, redact.Mask) {
			return x, nil
		}
		if c, ok := cur.(string); ok && maskString(c, t) == x {
			return c, nil
		}
		return nil, errMaskedValue(displayPath(path))
	case map[string]any:
		cm, _ := cur.(map[string]any)
		out := make(map[string]any, len(x))
		for k, e := range x {
			key := k
			if strings.Contains(k, redact.Mask) {
				key = ""
				for ck := range cm {
					if redact.String(ck) == k {
						key = ck
						break
					}
				}
				if key == "" {
					return nil, errMaskedValue(displayPath(path + "." + k))
				}
			}
			v, err := unmaskTree(e, cm[key], childType(t, key), path+"."+key)
			if err != nil {
				return nil, err
			}
			out[key] = v
		}
		return out, nil
	case []any:
		cl, _ := cur.([]any)
		out := make([]any, len(x))
		for i, e := range x {
			v, err := unmaskTree(e, matchItem(e, cl, i), childType(t, ""), fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	}
	return sub, nil
}

// matchItem finds the stored counterpart of a submitted list item: the item
// with the same name, or the item at the same index when items are unnamed.
func matchItem(item any, stored []any, i int) any {
	if m, ok := item.(map[string]any); ok {
		if name, ok := m["name"].(string); ok {
			for _, c := range stored {
				if cm, ok := c.(map[string]any); ok && cm["name"] == name {
					return cm
				}
			}
			return nil
		}
	}
	if i < len(stored) {
		return stored[i]
	}
	return nil
}

func displayPath(p string) string {
	if p = strings.TrimPrefix(p, "."); p == "" {
		return "document"
	}
	return p
}
