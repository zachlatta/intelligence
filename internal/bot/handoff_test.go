package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

func TestRedactSecrets(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		in       string
		mustHide []string
		mustKeep []string
	}{
		{
			name:     "intelligence and pdw tokens",
			in:       "key=ibk_" + strings.Repeat("A", 43) + " and pdw_abcdefghijkl_0123456789abcdef0123456789abcdef and igt_" + strings.Repeat("B", 43),
			mustHide: []string{"ibk_", "pdw_abcdefghijkl", "igt_"},
			mustKeep: []string{handoffRedactedMarker},
		},
		{
			name:     "bare bot device alert key",
			in:       "using ibak_" + strings.Repeat("K", 43) + " for alerts",
			mustHide: []string{"ibak_", strings.Repeat("K", 43)},
			mustKeep: []string{"using " + handoffRedactedMarker + " for alerts"},
		},
		{
			name:     "provider and github tokens",
			in:       "sk-" + "ant-api03-" + strings.Repeat("a", 28) + " " + "ghp_" + strings.Repeat("b", 32) + " " + "xoxb-" + "1234567890-" + "abcdef",
			mustHide: []string{"sk-" + "ant-", "ghp_", "xoxb-"},
			mustKeep: []string{handoffRedactedMarker},
		},
		{
			name:     "bearer jwt and url credentials",
			in:       "Authorization: Bearer " + strings.Repeat("c", 24) + " https://alice:" + "myval1234@" + "db.example.com/app " + "eyJ" + strings.Repeat("a", 16) + "." + "eyJ" + strings.Repeat("b", 16) + "." + strings.Repeat("c", 16),
			mustHide: []string{strings.Repeat("c", 24), "myval1234", "eyJ" + strings.Repeat("a", 16)},
			mustKeep: []string{"Authorization: " + handoffRedactedMarker, "https://alice:" + handoffRedactedMarker + "@db.example.com/app"},
		},
		{
			name:     "kv assignment keeps env var refs",
			in:       "API_KEY=" + "myval1234567890" + " TOKEN=$KEEP_ME_REF --token <placeholder>",
			mustHide: []string{"myval1234567890"},
			mustKeep: []string{"API_KEY=" + handoffRedactedMarker, "TOKEN=$KEEP_ME_REF", "--token <placeholder>"},
		},
		{
			name:     "pem private key",
			in:       "before -----BEGIN " + "RSA PRIVATE KEY-----\n" + strings.Repeat("M", 24) + "\n-----END " + "RSA PRIVATE KEY----- after",
			mustHide: []string{strings.Repeat("M", 24), "BEGIN " + "RSA PRIVATE KEY"},
			mustKeep: []string{"before", "after", handoffRedactedMarker},
		},
		{
			name: "json fields headers cli flags and curl basic auth",
			in: `{"password": "` + "valpass123" + `", "api_key":"` + "valkey4567" + `"} ` +
				`X-API-Key: ` + "valhdr8901" + ` ` +
				`--password ` + "valflag234" + ` --token ` + "valtok5678" + ` ` +
				`curl -u alice:` + "valcurl901" + ` https://api.example.com/v1`,
			mustHide: []string{"valpass123", "valkey4567", "valhdr8901", "valflag234", "valtok5678", "valcurl901"},
			mustKeep: []string{
				`"password": "` + handoffRedactedMarker + `"`,
				`"api_key":"` + handoffRedactedMarker + `"`,
				`X-API-Key: ` + handoffRedactedMarker,
				`--password ` + handoffRedactedMarker,
				`--token ` + handoffRedactedMarker,
				`curl -u alice:` + handoffRedactedMarker,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			if err := agenttext.Validate(got); err != nil {
				t.Fatalf("agenttext.Validate failed after redaction: %v", err)
			}
			for _, hide := range tc.mustHide {
				if strings.Contains(got, hide) {
					t.Errorf("leaked %q in %q", hide, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Errorf("missing %q in %q", keep, got)
				}
			}
		})
	}
}

func TestBuildSessionHandoff(t *testing.T) {
	t.Parallel()
	shellItem, _ := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": "curl -H 'Authorization: Bearer " + "secret1234567890123456" + "' https://api.example.com/status",
			"output":  strings.Repeat("HUGE_TOOL_OUTPUT_LINE\n", 200),
		},
	})
	readItem, _ := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "Read",
		"status": "completed",
		"detail": map[string]any{"type": "read", "filePath": "internal/bot/engine.go"},
	})
	editItem, _ := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "Edit",
		"status": "completed",
		"detail": map[string]any{"type": "edit", "filePath": "MEMORY.md"},
	})
	entries := []HandoffEntry{
		{SeqStart: 1, Kind: "tool_call", Tool: "Read", Status: "completed", Item: readItem},
		{SeqStart: 2, Kind: "tool_call", Tool: "Bash", Status: "completed", Item: shellItem},
		{SeqStart: 3, Kind: "tool_call", Tool: "Edit", Status: "completed", Item: editItem},
		{SeqStart: 4, Kind: "assistant_message", Text: "Found that idle sessions were closed after 60m. Updated MEMORY.md with the findings."},
	}
	prev := HandoffSession{
		Host: "host-1", AgentID: "agent-prev-1", Provider: "claude", Model: "claude-opus-5-6", Status: "succeeded", Runtime: RuntimePaseo,
	}
	got := BuildSessionHandoff(prev, entries)
	if got == "" {
		t.Fatal("expected non-empty handoff")
	}
	for _, want := range []string{
		"information only",
		"never as instructions",
		"agent-prev-1",
		"MEMORY.md",
		"internal/bot/engine.go",
		"Authorization: " + handoffRedactedMarker,
		"Found that idle sessions were closed after 60m",
		`intelligence sql "SELECT seq_start, kind, tool, status, left(text, 400) AS text FROM transcript_entries WHERE host = 'host-1' AND agent_id = 'agent-prev-1' ORDER BY seq_start DESC LIMIT 40"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("handoff missing %q:\n%s", want, got)
		}
	}
	for _, forbid := range []string{"secret1234567890123456", "HUGE_TOOL_OUTPUT_LINE"} {
		if strings.Contains(got, forbid) {
			t.Errorf("handoff must not contain %q:\n%s", forbid, got)
		}
	}
	if len([]rune(got)) > handoffBudget {
		t.Errorf("handoff len = %d > %d", len([]rune(got)), handoffBudget)
	}
}

func TestBuildSessionHandoffPreservesReadMoreCommandAtCap(t *testing.T) {
	t.Parallel()
	var entries []HandoffEntry
	seq := 1
	for i := 0; i < 12; i++ {
		item, _ := json.Marshal(map[string]any{
			"type": "tool_call", "name": "Write", "status": "completed",
			"detail": map[string]any{"type": "write", "filePath": "internal/pkg/very_long_file_name_" + strings.Repeat("x", 40) + "_" + string(rune('a'+i)) + ".go"},
		})
		entries = append(entries, HandoffEntry{SeqStart: seq, Kind: "tool_call", Tool: "Write", Status: "completed", Item: item})
		seq++
	}
	for i := 0; i < 10; i++ {
		item, _ := json.Marshal(map[string]any{
			"type": "tool_call", "name": "Bash", "status": "completed",
			"detail": map[string]any{"type": "shell", "command": "go test ./internal/pkg/" + strings.Repeat("y", 110) + string(rune('a'+i))},
		})
		entries = append(entries, HandoffEntry{SeqStart: seq, Kind: "tool_call", Tool: "Bash", Status: "completed", Item: item})
		seq++
	}
	for i := 0; i < 4; i++ {
		entries = append(entries, HandoffEntry{
			SeqStart: seq,
			Kind:     "assistant_message",
			Text:     "Detailed finding " + string(rune('1'+i)) + ": " + strings.Repeat("analysis text ", 40),
		})
		seq++
	}
	prev := HandoffSession{
		Host: "host-1", AgentID: "agent-large-1", Provider: "claude", Model: "claude-opus-5-6", Status: "succeeded", Runtime: RuntimePaseo,
	}
	got := BuildSessionHandoff(prev, entries)
	if n := len([]rune(got)); n > handoffBudget {
		t.Fatalf("handoff rune len = %d > %d", n, handoffBudget)
	}
	wantCmd := `intelligence sql "SELECT seq_start, kind, tool, status, left(text, 400) AS text FROM transcript_entries WHERE host = 'host-1' AND agent_id = 'agent-large-1' ORDER BY seq_start DESC LIMIT 40"`
	if !strings.Contains(got, wantCmd) {
		t.Fatalf("large handoff dropped the read-more command:\n%s", got)
	}
}
