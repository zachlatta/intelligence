package hostclient

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// antigravityEntry is an Antigravity catalog as Paseo 0.17 lists it: one model with thinking
// levels where Paseo 0.15 listed one model per level ("gemini-4-neon-medium").
func antigravityEntry() map[string]any {
	thinking := []any{map[string]any{"id": "low"}, map[string]any{"id": "medium"}, map[string]any{"id": "high"}}
	return map[string]any{"provider": "antigravity", "status": "ready", "enabled": true, "label": "Antigravity",
		"defaultModeId": "full-access",
		"models": []any{
			map[string]any{"id": "gemini-4-neon", "label": "Gemini 4 Neon", "thinkingOptions": thinking, "defaultThinkingOptionId": "high"},
			map[string]any{"id": "gpt-oss-120b-medium", "label": "GPT-OSS 120B (Medium)"},
		}}
}

// TestAntigravityListsFlatThinkingModels: a host whose Paseo lists Antigravity models with
// thinking levels also lists each level as its own model, the way older Paseo daemons do, so a
// plan that names "gemini-4-neon-medium" is eligible on every host.
func TestAntigravityListsFlatThinkingModels(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetCatalog(paseotest.CatalogEntry("claude"), antigravityEntry())
	d.SetStatusProviders("claude", "antigravity")
	w := watcher(t, d)
	s := eventually(t, w, "a catalog", func(s PaseoStatus) bool { return len(s.Providers) == 2 && len(s.Providers[1].Models) > 0 })
	var ids []string
	for _, m := range s.Providers[1].Models {
		ids = append(ids, m.ID)
		if m.ID == "gemini-4-neon-medium" && (len(m.Thinking) != 0 || m.Label != "Gemini 4 Neon (medium)") {
			t.Errorf("flat model = %+v, want no thinking levels", m)
		}
	}
	want := []string{"gemini-4-neon", "gpt-oss-120b-medium", "gemini-4-neon-low", "gemini-4-neon-medium", "gemini-4-neon-high"}
	if !slices.Equal(ids, want) {
		t.Errorf("antigravity models = %v, want %v", ids, want)
	}
	if n := len(s.Providers[0].Models); n != 2 {
		t.Errorf("claude has %d models: only Antigravity gets flat ones", n)
	}
}

// TestAntigravityFlatModelStartsAsModelAndThinking: an agent or schedule asked for on a flat
// model starts on the model and thinking level the daemon lists; a model the daemon lists itself
// is passed through.
func TestAntigravityFlatModelStartsAsModelAndThinking(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetCatalog(paseotest.CatalogEntry("claude"), antigravityEntry())
	d.SetStatusProviders("claude", "antigravity")
	w := watcher(t, d)
	eventually(t, w, "a catalog", func(s PaseoStatus) bool { return len(s.Providers) == 2 && len(s.Providers[1].Models) > 0 })
	if _, err := execute(t, w, CreateAgentKind, `{"cwd":"/w/app","provider":"antigravity","model":"gemini-4-neon-medium","prompt":"go"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, CreateWorkspaceKind, `{"cwd":"/w/app","agent":{"provider":"antigravity","model":"gpt-oss-120b-medium","prompt":"go"}}`); err != nil {
		t.Fatal(err)
	}
	reqs := d.Requests("agent.create.request")
	if len(reqs) != 2 {
		t.Fatalf("%d agent requests", len(reqs))
	}
	if cfg := reqs[0]["config"].(map[string]any); cfg["model"] != "gemini-4-neon" || cfg["thinkingOptionId"] != "medium" {
		t.Errorf("config = %v, want gemini-4-neon at medium", cfg)
	}
	if cfg := reqs[1]["config"].(map[string]any); cfg["model"] != "gpt-oss-120b-medium" || cfg["thinkingOptionId"] != nil {
		t.Errorf("config = %v, want the listed model as it is", cfg)
	}

	if _, err := execute(t, w, CreateScheduleKind, `{"prompt":"go","every":"30m","agent":{"provider":"antigravity","cwd":"/w","model":"gemini-4-neon-high"}}`); err != nil {
		t.Fatal(err)
	}
	sreqs := d.Requests("schedule/create")
	if len(sreqs) != 1 {
		t.Fatalf("%d schedule requests", len(sreqs))
	}
	if cfg := sreqs[0]["target"].(map[string]any)["config"].(map[string]any); cfg["model"] != "gemini-4-neon" || cfg["thinkingOptionId"] != "high" {
		t.Errorf("schedule config = %v, want gemini-4-neon at high", cfg)
	}
}

// TestFlatAgentModel: a running Antigravity agent on a model and thinking level the daemon lists
// is reported on its flat model, so it matches plans; other agents are reported as they are.
func TestFlatAgentModel(t *testing.T) {
	t.Parallel()
	cat := map[string]paseo.ProviderEntry{"antigravity": {Models: []paseo.Model{{ID: "gemini-4-neon",
		ThinkingOptions: []paseo.Option{{ID: "low"}, {ID: "medium"}}}}}}
	for _, c := range []struct{ provider, model, thinking, wantModel, wantThinking string }{
		{"antigravity", "gemini-4-neon", "medium", "gemini-4-neon-medium", ""},
		{"antigravity", "gemini-4-neon", "xhigh", "gemini-4-neon", "xhigh"},
		{"antigravity", "gemini-4-neon-medium", "", "gemini-4-neon-medium", ""},
		{"claude", "gemini-4-neon", "medium", "gemini-4-neon", "medium"},
	} {
		m, th := flatAgentModel(cat, c.provider, c.model, c.thinking)
		if m != c.wantModel || th != c.wantThinking {
			t.Errorf("flatAgentModel(%s, %s, %s) = %s, %s; want %s, %s", c.provider, c.model, c.thinking, m, th, c.wantModel, c.wantThinking)
		}
	}
}

// antigravityFlatEntry is an Antigravity catalog as Paseo 0.15 lists it: one model per thinking
// level, no thinking levels.
func antigravityFlatEntry() map[string]any {
	return map[string]any{"provider": "antigravity", "status": "ready", "enabled": true, "label": "Antigravity",
		"defaultModeId": "full-access",
		"models": []any{
			map[string]any{"id": "gemini-4-neon-low", "label": "Gemini 4 Neon (Low)"},
			map[string]any{"id": "gemini-4-neon-high", "label": "Gemini 4 Neon (High)"},
			map[string]any{"id": "gemini-4-neon-medium", "label": "Gemini 4 Neon (Medium)"},
			map[string]any{"id": "claude-opus-5-5-high", "label": "Claude Opus 5.5 (High)"},
			map[string]any{"id": "claude-opus-5-5-max", "label": "Claude Opus 5.5 (Max)"},
			map[string]any{"id": "gpt-oss-120b", "label": "GPT-OSS 120B"},
		}}
}

// catalogOffers is model_group_candidates' catalog predicate ('Model or thinking unavailable' when false)
// over a provider's listed models: a model with that id, and either no thinking levels and none
// asked for, or the level asked for among its levels.
func catalogOffers(models []Model, id, thinking string) bool {
	for _, m := range models {
		if m.ID == id && ((len(m.Thinking) == 0 && thinking == "") || slices.Contains(m.Thinking, thinking)) {
			return true
		}
	}
	return false
}

// TestFlatDaemonListsBaseModels: a host whose Paseo (0.15) lists only flat Antigravity models also
// lists a base model for each, with the levels its flat models name, so a plan that names
// "gemini-4-neon" at "medium" passes model_group_candidates' catalog check on it as on a newer daemon. The
// flat models stay as they are.
func TestFlatDaemonListsBaseModels(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetCatalog(paseotest.CatalogEntry("claude"), antigravityFlatEntry())
	d.SetStatusProviders("claude", "antigravity")
	w := watcher(t, d)
	s := eventually(t, w, "a catalog", func(s PaseoStatus) bool { return len(s.Providers) == 2 && len(s.Providers[1].Models) > 0 })
	models := s.Providers[1].Models
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	want := []string{"gemini-4-neon-low", "gemini-4-neon-high", "gemini-4-neon-medium", "claude-opus-5-5-high",
		"claude-opus-5-5-max", "gpt-oss-120b", "gemini-4-neon", "claude-opus-5-5"}
	if !slices.Equal(ids, want) {
		t.Fatalf("antigravity models = %v, want %v", ids, want)
	}
	neon, opus := models[6], models[7]
	if !slices.Equal(neon.Thinking, []string{"low", "medium", "high"}) || neon.Label != "Gemini 4 Neon" {
		t.Errorf("base model = %+v, want Gemini 4 Neon at low, medium, high", neon)
	}
	if !slices.Equal(opus.Thinking, []string{"high", "max"}) || opus.Label != "Claude Opus 5.5" {
		t.Errorf("base model = %+v, want Claude Opus 5.5 at high, max", opus)
	}
	for _, c := range []struct {
		id, thinking string
		want         bool
	}{
		{"gemini-4-neon", "medium", true},
		{"gemini-4-neon", "high", true},
		{"claude-opus-5-5", "max", true},
		{"gemini-4-neon-medium", "", true},
		{"gpt-oss-120b", "", true},
		{"gemini-4-neon", "", false},
		{"gemini-4-neon", "xhigh", false},
		{"claude-opus-5-5", "low", false},
		{"gpt-oss", "120b", false},
	} {
		if got := catalogOffers(models, c.id, c.thinking); got != c.want {
			t.Errorf("catalog offers %s at %q = %v, want %v", c.id, c.thinking, got, c.want)
		}
	}
	if n := len(s.Providers[0].Models); n != 2 {
		t.Errorf("claude has %d models: only Antigravity gets base ones", n)
	}
}

// TestBaseModelsLeaveThinkingDaemonAlone: a daemon (0.18) that lists thinking levels itself gets
// no base models, even for a model whose id ends in a level.
func TestBaseModelsLeaveThinkingDaemonAlone(t *testing.T) {
	t.Parallel()
	models := []Model{{ID: "gemini-4-neon", Label: "Gemini 4 Neon", Thinking: []string{"low", "high"}},
		{ID: "gpt-oss-120b-medium", Label: "GPT-OSS 120B (Medium)"}}
	got := withBaseModels("antigravity", models)
	if len(got) != len(models) {
		t.Errorf("withBaseModels = %+v, want the daemon's models as they are", got)
	}
	flat := []Model{{ID: "claude-opus-5-5-high"}}
	if got := withBaseModels("claude", flat); len(got) != 1 {
		t.Errorf("withBaseModels(claude) = %+v, want only Antigravity to get base models", got)
	}
}

// TestBaseModelStartsAsFlatModel: on a 0.15 daemon an agent or schedule asked for on a base model
// and thinking level starts on the flat model the daemon lists, with no thinking level; a level
// with no flat model, and every request on a 0.18 daemon, is passed through.
func TestBaseModelStartsAsFlatModel(t *testing.T) {
	t.Parallel()
	flat := map[string]paseo.ProviderEntry{"antigravity": {Models: []paseo.Model{
		{ID: "gemini-4-neon-low"}, {ID: "gemini-4-neon-medium"}, {ID: "claude-opus-5-5-max"}, {ID: "gpt-oss-120b"}}}}
	thinking := map[string]paseo.ProviderEntry{"antigravity": {Models: []paseo.Model{{ID: "gemini-4-neon",
		ThinkingOptions: []paseo.Option{{ID: "low"}, {ID: "medium"}}}}}}
	for _, c := range []struct {
		catalog                                            map[string]paseo.ProviderEntry
		provider, model, thinking, wantModel, wantThinking string
	}{
		{flat, "antigravity", "gemini-4-neon", "medium", "gemini-4-neon-medium", ""},
		{flat, "antigravity", "claude-opus-5-5", "max", "claude-opus-5-5-max", ""},
		{flat, "antigravity", "gemini-4-neon-low", "", "gemini-4-neon-low", ""},
		{flat, "antigravity", "gemini-4-neon", "xhigh", "gemini-4-neon", "xhigh"},
		{flat, "claude", "gemini-4-neon", "medium", "gemini-4-neon", "medium"},
		{thinking, "antigravity", "gemini-4-neon", "medium", "gemini-4-neon", "medium"},
		{thinking, "antigravity", "gemini-4-neon-medium", "", "gemini-4-neon", "medium"},
	} {
		m, th := startModel(c.catalog, c.provider, c.model, c.thinking)
		if m != c.wantModel || th != c.wantThinking {
			t.Errorf("startModel(%s, %s, %s) = %s, %s; want %s, %s", c.provider, c.model, c.thinking, m, th, c.wantModel, c.wantThinking)
		}
	}

	// round trip: every base model and level the 0.15 catalog reports starts on the flat model
	// it came from
	d := daemon(t)
	d.SetCatalog(paseotest.CatalogEntry("claude"), antigravityFlatEntry())
	d.SetStatusProviders("claude", "antigravity")
	w := watcher(t, d)
	s := eventually(t, w, "a catalog", func(s PaseoStatus) bool { return len(s.Providers) == 2 && len(s.Providers[1].Models) > 0 })
	n := 0
	for _, m := range s.Providers[1].Models {
		for _, level := range m.Thinking {
			n++
			if got, th := w.startModel("antigravity", m.ID, level); got != m.ID+"-"+level || th != "" {
				t.Errorf("start %s at %s = %s, %s; want %s-%s", m.ID, level, got, th, m.ID, level)
			}
		}
	}
	if n != 5 {
		t.Errorf("%d base model levels, want 5", n)
	}
	if _, err := execute(t, w, CreateAgentKind, `{"cwd":"/w/app","provider":"antigravity","model":"gemini-4-neon","thinking":"medium","prompt":"go"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, CreateScheduleKind, `{"prompt":"go","every":"30m","agent":{"provider":"antigravity","cwd":"/w","model":"claude-opus-5-5","thinking":"high"}}`); err != nil {
		t.Fatal(err)
	}
	reqs := d.Requests("agent.create.request")
	if len(reqs) != 1 {
		t.Fatalf("%d agent requests", len(reqs))
	}
	if cfg := reqs[0]["config"].(map[string]any); cfg["model"] != "gemini-4-neon-medium" || cfg["thinkingOptionId"] != nil {
		t.Errorf("config = %v, want gemini-4-neon-medium with no thinking level", cfg)
	}
	sreqs := d.Requests("schedule/create")
	if len(sreqs) != 1 {
		t.Fatalf("%d schedule requests", len(sreqs))
	}
	if cfg := sreqs[0]["target"].(map[string]any)["config"].(map[string]any); cfg["model"] != "claude-opus-5-5-high" || cfg["thinkingOptionId"] != nil {
		t.Errorf("schedule config = %v, want claude-opus-5-5-high with no thinking level", cfg)
	}
}
