package wizard

import (
	"encoding/json"

	"sigs.k8s.io/yaml"

	"github.com/bogware/bilge-pump/internal/config"
)

// decodeMinimal decodes YAML into a Config without applying defaults, so
// re-encoding preserves only what the document set.
func decodeMinimal(b []byte) (*config.Config, error) {
	j, err := yaml.YAMLToJSON(b)
	if err != nil {
		return nil, err
	}
	var cfg config.Config
	if err := json.Unmarshal(j, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}
