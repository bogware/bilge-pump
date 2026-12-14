package cli

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/invopop/jsonschema"

	"github.com/bogware/bilge-pump/internal/config"
)

// SchemaID is the canonical $id of the configuration schema.
const SchemaID = "https://raw.githubusercontent.com/bogware/bilge-pump/main/schema/bilge-pump.schema.json"

var (
	durationType  = reflect.TypeOf(config.Duration(0))
	secretRefType = reflect.TypeOf(config.SecretRef(""))
)

// GenerateSchema returns the JSON Schema (draft 2020-12) for config files.
// Fields whose JSON tag lacks omitempty/omitzero are required.
func GenerateSchema() ([]byte, error) {
	r := &jsonschema.Reflector{
		RequiredFromJSONSchemaTags: true, // we compute "required" ourselves below
		Mapper: func(t reflect.Type) *jsonschema.Schema {
			switch t {
			case durationType:
				s := &jsonschema.Schema{
					Type:        "string",
					Pattern:     `^-?([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h|d|w|y))+$|^0$`,
					Description: "Duration such as 90s, 36h, 30d, 2w or 1y.",
				}
				return s
			case secretRefType:
				return &jsonschema.Schema{
					Type:        "string",
					Pattern:     `^(env|file|keyring|vault|aws-sm|aws-ssm|azure-kv|gcp-sm|plain):.+`,
					Description: "Secret reference (env:NAME, file:PATH, keyring:SERVICE/ACCOUNT, vault:PATH#FIELD, aws-sm:ID#FIELD, aws-ssm:/NAME, azure-kv:VAULT/NAME, gcp-sm:RESOURCE). Literal secrets are not allowed.",
				}
			}
			return nil
		},
	}
	s := r.Reflect(&config.Config{})
	s.ID = jsonschema.ID(SchemaID)
	s.Title = "bilge-pump configuration"
	s.Description = "Configuration file for bilge-pump (bilge-pump.yaml / bilge-pump.toml / bilge-pump.json)."
	applyRequired(s, reflect.TypeOf(config.Config{}), map[reflect.Type]bool{})
	return json.MarshalIndent(s, "", "  ")
}

// applyRequired walks the config types and sets Required on their schema
// definitions based on JSON tags.
func applyRequired(root *jsonschema.Schema, t reflect.Type, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] || t.PkgPath() != durationType.PkgPath() {
		return
	}
	seen[t] = true
	def, ok := root.Definitions[t.Name()]
	if !ok {
		return
	}
	var req []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if !strings.Contains(opts, "omitempty") && !strings.Contains(opts, "omitzero") {
			req = append(req, name)
		}
		applyRequired(root, f.Type, seen)
	}
	def.Required = req
}
