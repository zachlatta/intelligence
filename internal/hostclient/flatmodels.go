package hostclient

import (
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// flatThinkingProviders are the providers whose Paseo daemons before 0.17 list each thinking
// level as a model of its own ("gemini-4-neon-medium", no thinking levels), where 0.17 lists one
// model with thinking levels ("gemini-4-neon", thinking "medium"). Plans and workflows name the
// flat models, so a host on a newer daemon lists them too and starts one as the model and level
// the daemon knows; hosts on either daemon then offer the same models.
var flatThinkingProviders = map[string]bool{"antigravity": true}

// withFlatModels is models with, for a flat-thinking provider, a flat model for each thinking
// level of each model that has them, after the daemon's own (none repeats one the daemon lists).
func withFlatModels(provider string, models []Model) []Model {
	if !flatThinkingProviders[provider] {
		return models
	}
	listed := map[string]bool{}
	for _, m := range models {
		listed[m.ID] = true
	}
	out := models
	for _, m := range models {
		for _, level := range m.Thinking {
			id := m.ID + "-" + level
			if listed[id] {
				continue
			}
			listed[id] = true
			out = append(out, Model{ID: id, Label: m.Label + " (" + level + ")", Description: m.Description})
		}
	}
	return out
}

// flatLevels are the thinking levels a flat model's id can end in ("gemini-4-neon-high"), in the
// order base models list them.
var flatLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// withBaseModels is models with, for a flat-thinking provider whose daemon lists no thinking
// levels at all (Paseo 0.15), a base model for each id its flat models share ("gemini-4-neon"
// for "gemini-4-neon-low" and "gemini-4-neon-high") with their levels as its thinking levels,
// after the daemon's own (none repeats one the daemon lists). Plans that name the base model and
// a level then fit hosts on either daemon. Any other daemon's models are passed as they are.
func withBaseModels(provider string, models []Model) []Model {
	if !flatThinkingProviders[provider] {
		return models
	}
	listed := map[string]bool{}
	for _, m := range models {
		if len(m.Thinking) > 0 {
			return models
		}
		listed[m.ID] = true
	}
	bases := []Model{}
	index := map[string]int{}
	for _, m := range models {
		base, level, ok := splitFlatModel(m.ID)
		if !ok || listed[base] {
			continue
		}
		i, seen := index[base]
		if !seen {
			i = len(bases)
			index[base] = i
			bases = append(bases, Model{ID: base, Label: baseLabel(m.Label, level, base), Description: m.Description})
		}
		bases[i].Thinking = append(bases[i].Thinking, level)
	}
	out := models
	for _, b := range bases {
		slices.SortFunc(b.Thinking, func(x, y string) int { return slices.Index(flatLevels, x) - slices.Index(flatLevels, y) })
		out = append(out, b)
	}
	return out
}

// splitFlatModel is a flat model id's base model and thinking level ("gemini-4-neon", "high"),
// and whether it ends in a level at all.
func splitFlatModel(id string) (string, string, bool) {
	for _, level := range flatLevels {
		if base, ok := strings.CutSuffix(id, "-"+level); ok && base != "" {
			return base, level, true
		}
	}
	return "", "", false
}

// baseLabel is a flat model's label without its level ("Gemini 4 Neon" for "Gemini 4 Neon
// (High)"), or the base id when the label does not end in the level.
func baseLabel(label, level, base string) string {
	suffix := " (" + level + ")"
	if n := len(label) - len(suffix); n > 0 && strings.EqualFold(label[n:], suffix) {
		return label[:n]
	}
	return base
}

// startModel is the model and thinking level to start an agent of provider on, given the ones
// asked for: a flat model the daemon does not list itself becomes its model and thinking level,
// and a model and level the daemon lists only as a flat model (Paseo 0.15) becomes that model.
func startModel(catalog map[string]paseo.ProviderEntry, provider, model, thinking string) (string, string) {
	if !flatThinkingProviders[provider] || model == "" {
		return model, thinking
	}
	e := catalog[provider]
	if thinking != "" {
		for _, m := range e.Models {
			if m.ID == model && slices.ContainsFunc(m.ThinkingOptions, func(o paseo.Option) bool { return o.ID == thinking }) {
				return model, thinking
			}
		}
		for _, m := range e.Models {
			if m.ID == model+"-"+thinking && len(m.ThinkingOptions) == 0 {
				return m.ID, ""
			}
		}
		return model, thinking
	}
	for _, m := range e.Models {
		if m.ID == model {
			return model, thinking
		}
	}
	for _, m := range e.Models {
		for _, o := range m.ThinkingOptions {
			if m.ID+"-"+o.ID == model {
				return m.ID, o.ID
			}
		}
	}
	return model, thinking
}

// flatAgentModel is the model and thinking level to report a running agent on: for a
// flat-thinking provider, the flat model of a model and level the daemon lists, so the agent
// matches the plans that name it.
func flatAgentModel(catalog map[string]paseo.ProviderEntry, provider, model, thinking string) (string, string) {
	if !flatThinkingProviders[provider] || thinking == "" {
		return model, thinking
	}
	for _, m := range catalog[provider].Models {
		if m.ID != model {
			continue
		}
		for _, o := range m.ThinkingOptions {
			if o.ID == thinking {
				return model + "-" + thinking, ""
			}
		}
	}
	return model, thinking
}

// startModel is startModel on the watcher's last catalog.
func (w *Watcher) startModel(provider, model, thinking string) (string, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return startModel(w.catalog, provider, model, thinking)
}

// withStartModel is parsed with a schedule's agent on its start model (see startModel). An update
// that leaves the provider unchanged is passed as it is.
func (w *Watcher) withStartModel(parsed any) any {
	a, ok := parsed.(ScheduleArgs)
	if !ok || a.Agent == nil {
		return parsed
	}
	ag := *a.Agent
	ag.Model, ag.Thinking = w.startModel(ag.Provider, ag.Model, ag.Thinking)
	a.Agent = &ag
	return a
}
