package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

var testClaudeModels = []paseo.ModelConfig{
	{ID: "claude-opus-5-6", Label: "Opus 5.6", Description: "Newest", ThinkingOptions: []paseo.ThinkingConfig{
		{ID: "low", Label: "low"}, {ID: "medium", Label: "medium", IsDefault: true}}},
	{ID: "claude-plain", Label: "claude-plain"},
}

// wantClaudeModels is testClaudeModels as Paseo's config schema has it.
const wantClaudeModels = `[
	{"id":"claude-opus-5-6","label":"Opus 5.6","description":"Newest","thinkingOptions":[{"id":"low","label":"low"},{"id":"medium","label":"medium","isDefault":true}]},
	{"id":"claude-plain","label":"claude-plain"}]`

func jsonOf(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return v
}

func assertJSONFile(t *testing.T, name, want string) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(jsonOf(t, string(b)), jsonOf(t, want)) {
		t.Errorf("%s holds %s, want %s", filepath.Base(name), b, want)
	}
	if fi, err := os.Stat(name); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%s mode = %v (%v), want 0600", filepath.Base(name), fi.Mode().Perm(), err)
	}
}

// giveModels leaves models in c's io directory, as the host does.
func giveModels(t *testing.T, c *Config, models []paseo.ModelConfig) {
	t.Helper()
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.IO, ClaudeModelsName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// paseoConfigAtStart runs c until ready with a fake daemon and returns the config.json the daemon
// found in its home as it started ("" for none).
func paseoConfigAtStart(t *testing.T, c *Config) string {
	t.Helper()
	daemon := paseotest.New(t, "tok_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	u, err := url.Parse(daemon.URL())
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	c.Paseo = true
	c.StartPaseo = func(_ context.Context, home string, _ []string) error {
		b, err := os.ReadFile(filepath.Join(home, "config.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		found = string(b)
		if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+u.Host+`"}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(home, "local-credential"), []byte("tok_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"), 0o600)
	}
	c.StopPaseo = func(context.Context, string, []string) error { return nil }
	superviseUntilReady(t, c)
	return found
}

// The run's Paseo daemon starts with the permanent hosts' Claude models in its config, so it
// starts an agent on one its own list lacks. A restarted container, whose Paseo home is still
// there, keeps everything else in it.
func TestSuperviseGivesPaseoTheClaudeModels(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "")
	giveModels(t, c, testClaudeModels)
	atStart := paseoConfigAtStart(t, c)
	name := filepath.Join(c.Work, ".paseo", "config.json")
	// With no config of its own the daemon would write one with its relay off; one that does not
	// say so turns the relay on.
	fresh := `{"version":1,"daemon":{"relay":{"enabled":false}},"agents":{"providers":{"claude":{"additionalModels":` + wantClaudeModels + `}}}}`
	assertJSONFile(t, name, fresh)
	if atStart == "" || !reflect.DeepEqual(jsonOf(t, atStart), jsonOf(t, fresh)) {
		t.Errorf("the daemon started with config %q", atStart)
	}

	// The container restarts on a home with the daemon's state and a config changed since.
	state := filepath.Join(c.Work, ".paseo", "agents", "a1.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte(`{"id":"a1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(`{"version":1,"daemon":{"relay":{"enabled":true},"auth":{"password":"hash"}},"log":{"level":"info"},"agents":{
		"catalogRefreshTimeoutMs":9007199254740993,"providers":{"codex":{"enabled":false},"claude":{"env":{"A":"b"},"additionalModels":[
			{"id":"claude-plain","label":"Old label"},{"id":"claude-own","label":"Own"}]}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	paseoConfigAtStart(t, c)
	merged := `{"version":1,"daemon":{"relay":{"enabled":true},"auth":{"password":"hash"}},"log":{"level":"info"},"agents":{
		"catalogRefreshTimeoutMs":9007199254740993,"providers":{"codex":{"enabled":false},"claude":{"env":{"A":"b"},"additionalModels":[
			{"id":"claude-plain","label":"claude-plain"},{"id":"claude-own","label":"Own"},` + strings.TrimPrefix(strings.Split(wantClaudeModels, ",\n")[0], "[") + `]}}}}`
	assertJSONFile(t, name, merged)
	if b, err := os.ReadFile(name); err != nil || !strings.Contains(string(b), "9007199254740993") {
		t.Errorf("a number changed: %s (%v)", b, err)
	}
	if b, err := os.ReadFile(state); err != nil || string(b) != `{"id":"a1"}` {
		t.Errorf("the daemon's state = %q (%v)", b, err)
	}
	// Once more changes nothing.
	paseoConfigAtStart(t, c)
	assertJSONFile(t, name, merged)
}

// With no models (none on the permanent hosts, or a server or host from before them) the runner
// writes no config, and leaves one that is there as it is.
func TestSuperviseWithoutClaudeModelsLeavesPaseosConfig(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "")
	if got := paseoConfigAtStart(t, c); got != "" {
		t.Fatalf("the daemon started with config %s, want none", got)
	}
	const own = `{ "version": 1 }`
	name := filepath.Join(c.Work, ".paseo", "config.json")
	if err := os.WriteFile(name, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	giveModels(t, c, nil)
	if got := paseoConfigAtStart(t, c); got != own {
		t.Fatalf("the daemon started with config %q, want %q", got, own)
	}
}

// A config that is not one Paseo takes is not written over: Paseo refuses it too, and the run's
// error names it.
func TestSuperviseKeepsAConfigItCannotRead(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{`{"version":1`, `[]`, `null`, `{"agents":[]}`, `{"agents":{"providers":{"claude":{"additionalModels":{}}}}}`} {
		c := testConfig(t, "")
		giveModels(t, c, testClaudeModels)
		name := filepath.Join(c.Work, ".paseo", "config.json")
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		c.Paseo = true
		c.StartPaseo = func(context.Context, string, []string) error {
			t.Errorf("%s: the daemon started", bad)
			return errors.New("started")
		}
		if err := Supervise(t.Context(), c); err == nil || !strings.Contains(err.Error(), "config.json") {
			t.Errorf("%s: %v, want an error naming config.json", bad, err)
		}
		if b, err := os.ReadFile(name); err != nil || string(b) != bad {
			t.Errorf("config %s became %q (%v)", bad, b, err)
		}
	}
}

// The host leaves the models in the container's io directory, and nothing there without any: a
// later generation with none does not find an earlier one's.
func TestCreateLeavesTheClaudeModelsInIO(t *testing.T) {
	rig := newStartRig(t)
	rig.eng.up = map[int]bool{0: true, 1: true}
	name := filepath.Join(rig.dir, "io", ClaudeModelsName)
	spec := startSpec(0)
	spec.ClaudeModels = testClaudeModels
	if _, err := rig.m.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	assertJSONFile(t, name, wantClaudeModels)
	if _, err := rig.m.Create(t.Context(), startSpec(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a container with no models has %s (%v)", ClaudeModelsName, err)
	}
}
