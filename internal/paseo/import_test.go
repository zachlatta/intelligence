package paseo_test

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const importedID = "11111111-2222-4333-8444-555555555555"

func TestImportAgent(t *testing.T) {
	t.Parallel()
	d := paseotest.New(t, token)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := dial(t, d)
	d.OnImport(func(msg map[string]any) (map[string]any, []map[string]any, string) {
		if strings.Contains(msg["providerHandleId"].(string), "99999999") {
			return nil, nil, "no such session"
		}
		return nil, []map[string]any{paseotest.Entry(1, 1, paseotest.Message("user_message", "hello")),
			paseotest.Entry(2, 4, paseotest.Message("assistant_message", "hi"))}, ""
	})
	for _, provider := range []string{"claude", "codex", "antigravity"} { // Antigravity's daemon refuses a bare id
		ag, err := c.ImportAgent(ctx, ImportAgent{WorkspaceID: "wks_1", Cwd: "/work/bot", Provider: provider, SessionID: importedID, Labels: map[string]string{"a": "b"}})
		if err != nil || ag.NativeSessionID() != importedID || ag.Labels["a"] != "b" || ag.Cwd != "/work/bot" {
			t.Fatalf("%s: imported %+v, %v", provider, ag, err)
		}
		if err := c.SetAgentModel(ctx, ag.ID, "m-1"); err != nil {
			t.Fatal(err)
		}
		if err := c.SetAgentThinking(ctx, ag.ID, "high"); err != nil {
			t.Fatal(err)
		}
		if err := c.SetAgentMode(ctx, ag.ID, "full"); err != nil {
			t.Fatal(err)
		}
		got, err := c.InspectAgent(ctx, ag.ID)
		if err != nil || got.Model != "m-1" || got.ThinkingOptionID != "high" || got.CurrentModeID != "full" {
			t.Fatalf("%s: set %+v, %v", provider, got, err)
		}
		tl, err := c.Timeline(ctx, ag.ID, nil)
		if err != nil || !tl.HasMessage() || tl.End() == nil || tl.End().Seq != 4 {
			t.Fatalf("%s: timeline %+v, %v", provider, tl, err)
		}
		if after, err := c.Timeline(ctx, ag.ID, tl.End()); err != nil || after.HasMessage() || len(after.Entries) != 0 {
			t.Fatalf("%s: after its end %+v, %v", provider, after, err)
		}
	}
	if _, err := c.ImportAgent(ctx, ImportAgent{WorkspaceID: "wks_1", Cwd: "/work/bot", Provider: "codex", SessionID: "99999999-2222-4333-8444-555555555555"}); !Refused(err) {
		t.Fatalf("a refused import: %v", err)
	}
	if (Timeline{}).End() != nil {
		t.Fatal("an empty timeline has an end")
	}
}
