package hostclient

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Models go into Paseo's config in its own schema: a label always, the default level marked on
// the level itself, and nothing empty.
func TestPaseoModels(t *testing.T) {
	got, err := json.Marshal(PaseoModels([]Model{
		{ID: "claude-opus-5-6", Label: "Opus 5.6", Description: "Newest", Default: true, Thinking: []string{"low", "medium"}, DefaultThinking: "medium"},
		{ID: ""},
		{ID: "claude-plain", DefaultThinking: "high"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"id":"claude-opus-5-6","label":"Opus 5.6","description":"Newest","thinkingOptions":[{"id":"low","label":"low"},{"id":"medium","label":"medium","isDefault":true}]},` +
		`{"id":"claude-plain","label":"claude-plain"}]`
	if string(got) != want {
		t.Errorf("models = %s\nwant     %s", got, want)
	}
	if m := PaseoModels(nil); len(m) != 0 {
		t.Errorf("no models = %+v", m)
	}
}

// The Claude models in a create command (a run's, or a container bot's turn's) reach the
// container; a command without them, from an older server, starts one as before.
func TestContainerCommandsCarryTheClaudeModels(t *testing.T) {
	img := "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64)
	const models = `,"claudeModels":[{"id":"claude-opus-5-6","label":"Opus 5.6","thinking":["low","medium"],"defaultThinking":"medium"}]`
	create := func(models string) Command {
		return Command{ID: "c1", Kind: RunContainerCreateKind, Args: json.RawMessage(`{"runId":"` + rcRun + `","generation":0,"image":"` + img +
			`","repo":"https://github.com/acme/app","branch":"wf-1"` + models + `}`)}
	}
	turn := func(models string) Command {
		return Command{ID: "c2", Kind: BotTurnStartKind, Args: json.RawMessage(`{"botId":"` + rcRun + `","turnId":"` + rcRun +
			`","provider":"claude","prompt":"Hi","container":{"image":"` + img + `"` + models + `}}`)}
	}
	for name, cmd := range map[string]func(string) Command{"run": create, "bot turn": turn} {
		f := &fakeBotContainers{dir: t.TempDir(), paseoErr: errors.New("no daemon")}
		w := &Watcher{RunContainers: f}
		// The fake has no Paseo daemon: a bot turn fails there, once its container was created.
		_, _ = w.Execute(t.Context(), cmd(models))
		_, _ = w.Execute(t.Context(), cmd(""))
		if len(f.created) != 2 {
			t.Fatalf("%s: %d containers created, want 2", name, len(f.created))
		}
		if m := f.created[0].ClaudeModels; len(m) != 1 || m[0].ID != "claude-opus-5-6" || len(m[0].ThinkingOptions) != 2 || !m[0].ThinkingOptions[1].IsDefault {
			t.Errorf("%s: container models = %+v", name, m)
		}
		if m := f.created[1].ClaudeModels; len(m) != 0 {
			t.Errorf("%s with no models: container models = %+v", name, m)
		}
	}

	// Empty, the field is not sent: an older host refuses one it does not know.
	for _, v := range []any{RunContainerCreateArgs{RunID: rcRun}, BotContainerSpec{Image: img}} {
		if b, err := json.Marshal(v); err != nil || strings.Contains(string(b), "claudeModels") {
			t.Errorf("%T = %s (%v)", v, b, err)
		}
	}
}
