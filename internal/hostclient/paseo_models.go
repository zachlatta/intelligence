package hostclient

import (
	"cmp"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// PaseoModels are models as Paseo's config takes them (paseo.ModelConfig), but for any without an
// id, which it refuses.
func PaseoModels(models []Model) []paseo.ModelConfig {
	var out []paseo.ModelConfig
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		p := paseo.ModelConfig{ID: m.ID, Label: cmp.Or(m.Label, m.ID), Description: m.Description}
		for _, th := range m.Thinking {
			p.ThinkingOptions = append(p.ThinkingOptions, paseo.ThinkingConfig{ID: th, Label: th, IsDefault: th == m.DefaultThinking})
		}
		out = append(out, p)
	}
	return out
}
