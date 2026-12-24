package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// writeClaudeModels adds the Claude models the host left in ioDir (ClaudeModelsName) to the config
// of the Paseo daemon that will start in home (agents.providers.claude.additionalModels), so it
// starts agents on models its own list lacks. With none it changes nothing.
//
// A restarted container's home has a config already: all else in it stays, and so do models of its
// own; one with the id of a host's is replaced. One that is not a config Paseo takes is an error
// (the daemon would not start on it either), never written over.
func writeClaudeModels(ioDir, home string) error {
	b, err := os.ReadFile(filepath.Join(ioDir, ClaudeModelsName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var models []paseo.ModelConfig
	if err := json.Unmarshal(b, &models); err != nil {
		return fmt.Errorf("%s: %w", ClaudeModelsName, err)
	}
	if len(models) == 0 {
		return nil
	}
	name := filepath.Join(home, "config.json")
	cfg, err := readPaseoConfig(name)
	if err != nil {
		return err
	}
	claude := cfg
	for _, key := range []string{"agents", "providers", "claude"} {
		v, ok := claude[key]
		if !ok {
			v = map[string]any{}
			claude[key] = v
		}
		if claude, ok = v.(map[string]any); !ok {
			return fmt.Errorf("%s: %s is not an object", name, key)
		}
	}
	var list []any
	if v, ok := claude["additionalModels"]; ok {
		if list, ok = v.([]any); !ok {
			return fmt.Errorf("%s: additionalModels is not a list", name)
		}
	}
	ours, placed := map[string]paseo.ModelConfig{}, map[string]bool{}
	for _, m := range models {
		ours[m.ID] = m
	}
	for i, v := range list {
		if have, ok := v.(map[string]any); ok {
			id, _ := have["id"].(string)
			if m, ok := ours[id]; ok {
				list[i], placed[id] = m, true
			}
		}
	}
	for _, m := range models {
		if !placed[m.ID] {
			list = append(list, m)
		}
	}
	claude["additionalModels"] = list
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(name, append(out, '\n'), 0o600)
}

// readPaseoConfig is the Paseo config at name, its numbers as written. With no file it is what
// matters of the one the daemon would write itself: its relay is off there, but on under a config
// that does not say.
func readPaseoConfig(name string) (map[string]any, error) {
	b, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"version": 1, "daemon": map[string]any{"relay": map[string]any{"enabled": false}}}, nil
	}
	if err != nil {
		return nil, err
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // Paseo takes a byte order mark too
	if !json.Valid(b) {
		return nil, fmt.Errorf("%s is not JSON", name)
	}
	var cfg map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&cfg); err != nil || cfg == nil {
		return nil, fmt.Errorf("%s is not a JSON object", name)
	}
	return cfg, nil
}
