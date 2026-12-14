package wizard

import (
	_ "embed"
	"fmt"

	"github.com/bogware/bilge-pump/internal/config"
)

//go:embed templates/bilge-pump.example.yaml
var exampleYAML []byte

// ExampleConfig returns a commented example configuration in the requested
// encoding. YAML keeps the explanatory comments; TOML and JSON are converted
// from it (comments cannot be preserved).
func ExampleConfig(enc config.Encoding) ([]byte, error) {
	if enc == config.YAML || enc == "" {
		return append([]byte(nil), exampleYAML...), nil
	}
	cfg, err := exampleParsed()
	if err != nil {
		return nil, err
	}
	return Render(cfg, enc)
}

// exampleParsed decodes the example without applying defaults.
func exampleParsed() (*config.Config, error) {
	// Parse validates (and applies defaults to) a copy; then decode again
	// minimally by marshalling only what the template sets.
	if _, err := config.Parse(exampleYAML, config.YAML); err != nil {
		return nil, fmt.Errorf("embedded example config is invalid: %w", err)
	}
	return decodeMinimal(exampleYAML)
}
