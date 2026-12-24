package paseo

// ModelConfig is a model as the daemon's config.json takes it
// (agents.providers.<name>.additionalModels): each is added to the provider's own list, or
// replaces its entry there.
type ModelConfig struct {
	ID              string           `json:"id"`
	Label           string           `json:"label"` // the daemon refuses an empty one
	Description     string           `json:"description,omitempty"`
	ThinkingOptions []ThinkingConfig `json:"thinkingOptions,omitempty"`
}

// ThinkingConfig is one thinking level of a ModelConfig; its default is the one marked.
type ThinkingConfig struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	IsDefault bool   `json:"isDefault,omitempty"`
}
