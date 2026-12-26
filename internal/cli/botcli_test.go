package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

const testTurn = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

// botCLIServer records the bot CLI's requests and answers each with a small JSON body.
func botCLIServer(t *testing.T) (func() []cliCall, func(string) string, *httptest.Server) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []cliCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, cliCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/sql":
			_, _ = w.Write([]byte(`{"columns":[{"name":"slug","type":"text"},{"name":"status","type":"text"}],"rows":[["chief","active"]],"rowCount":1}`))
		case strings.HasSuffix(r.URL.Path, "/files") && body["op"] == "read":
			_, _ = w.Write([]byte(`{"path":"MEMORY.md","content":"# Memory\n"}`))
		case strings.HasSuffix(r.URL.Path, "/test-gate") && body["gateCommand"] == "false":
			_, _ = w.Write([]byte(`{"ok":false,"validJson":false,"wakeAgent":false,"exitCode":1,"error":"gate exited 1"}`))
		case strings.HasSuffix(r.URL.Path, "/test-gate"):
			_, _ = w.Write([]byte(`{"ok":true,"validJson":true,"wakeAgent":false,"exitCode":0,"error":""}`))
		case strings.HasSuffix(r.URL.Path, "/reply") && body["text"] == "":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"the message is empty"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"x","status":"ok"}`))
		}
	}))
	t.Cleanup(srv.Close)
	getenv := func(k string) string {
		switch k {
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		case "INTELLIGENCE_AGENT_TOKEN":
			return "iapt_test"
		case "HOME":
			return t.TempDir()
		}
		return ""
	}
	return func() []cliCall { mu.Lock(); defer mu.Unlock(); return append([]cliCall(nil), calls...) }, getenv, srv
}

func TestBotCLISendsEachCommandWithTheRightCredential(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		code := BotCLI(context.Background(), args, getenv, strings.NewReader(stdin), &out, &errBuf, srv.Client())
		return code, out.String(), errBuf.String()
	}
	cases := []struct {
		args       []string
		stdin      string
		method     string
		path, auth string
		body       map[string]any
	}{
		{[]string{"ls"}, "", "POST", "/api/sql", "Bearer test-host-key", nil},
		{[]string{"proposals", "approve", "--turn", testTurn, "--proposal", "abcdef12", "--revision", "3"}, "", "POST", "/api/bot-turns/" + testTurn + "/proposals/abcdef12/approve", "Bearer test-host-key", map[string]any{"revision": 3.0}},
		{[]string{"proposals", "reject", "--turn", testTurn, "--proposal", "abcdef12", "--revision", "3", "--why", "Try again"}, "", "POST", "/api/bot-turns/" + testTurn + "/proposals/abcdef12/reject", "Bearer test-host-key", map[string]any{"revision": 3.0, "reason": "Try again"}},
		{[]string{"queue", "stop", "--turn", testTurn, "--repo", "github.com/Acme/app", "--why", "-"}, "a rollback", "POST", "/api/bot-turns/" + testTurn + "/queue/stop", "Bearer test-host-key",
			map[string]any{"repo": "github.com/acme/app", "why": "a rollback"}},
		{[]string{"queue", "remove", "--turn", testTurn, "--run", "0123abcd"}, "", "POST", "/api/bot-turns/" + testTurn + "/queue/items/0123abcd/remove", "Bearer test-host-key", map[string]any{"undo": false}},
		{[]string{"queue", "undo", "--turn", testTurn, "--run", "0123abcd"}, "", "POST", "/api/bot-turns/" + testTurn + "/queue/items/0123abcd/remove", "Bearer test-host-key", map[string]any{"undo": true}},
		{[]string{"queue", "first", "--turn", testTurn, "--run", "0123abcd"}, "", "POST", "/api/bot-turns/" + testTurn + "/queue/items/0123abcd/prioritize", "Bearer test-host-key", map[string]any{}},
		{[]string{"create", "--slug", "chief", "--name", "Chief", "--provider", "claude", "--model", "claude-opus-5-5", "--bg-provider", "claude", "--bg-model", "claude-haiku-5-5", "--template", "chief-of-staff"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "chief", "bgModel": "claude-haiku-5-5", "template": "chief-of-staff"}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--bg-model-group", "Claude Opus 5.5"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "scout", "modelGroup": "frontier_models_model", "bgModelGroup": "Claude Opus 5.5", "provider": "", "ownerMain": nil}},
		{[]string{"create", "--slug", "fern", "--name", "Fern", "--model-group", "main", "--shape", "clover", "--color", "emerald", "--owner-main"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "fern", "avatarShape": "clover", "avatarColor": "emerald", "ownerMain": true}},
		{[]string{"update", "fern", "--shape", "", "--color", "pink"},
			"", "PUT", "/api/bots/fern", "Bearer iapt_test", map[string]any{"avatarShape": "", "avatarColor": "pink"}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--owner-main=false"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "scout", "ownerMain": false}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--owner-main"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "scout", "ownerMain": true}},
		{[]string{"create", "--slug", "canary", "--name", "Canary", "--model-group", "frontier_models_model", "--max-turns", "1"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "canary", "maxTurns": 1.0}},
		{[]string{"update", "chief", "--name", "Chief 2", "--model-group", "frontier_models_model", "--runtime", "container", "--primary=true"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"name": "Chief 2", "modelGroup": "frontier_models_model", "runtime": "container", "primary": true}},
		{[]string{"create", "--slug", "chief", "--name", "Chief", "--provider", "claude", "--model", "m", "--model-group", "main", "--prefer-model"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"model": "m", "modelGroup": "main", "preferModel": true, "bgPreferModel": nil}},
		{[]string{"update", "chief", "--prefer-model=false", "--bg-prefer-model"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"preferModel": false, "bgPreferModel": true}},
		{[]string{"update", "chief", "--max-turns", "1"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"maxTurns": 1.0}},
		{[]string{"update", "chief", "--turn-limit", "45"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"turnLimitMinutes": 45.0}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--provider", "claude", "--model", "m", "--turn-limit", "30"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"turnLimitMinutes": 30.0}},
		{[]string{"update", "chief", "--max-goals", "3"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"maxGoals": 3.0, "maxTurns": nil}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--provider", "claude", "--model", "m", "--max-goals", "1"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"maxGoals": 1.0}},
		{[]string{"update", "chief", "--owner-main"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"ownerMain": true}},
		{[]string{"update", "chief", "--owner-main=false"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"ownerMain": false}},
		{[]string{"update", "chief", "--keep-host=false"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"keepHost": false}},
		{[]string{"update", "chief", "--reflect=true", "--reflect-every", "12"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"reflectEnabled": true, "reflectEveryHours": 12.0}},
		{[]string{"update", "chief", "--reflect=false"},
			"", "PUT", "/api/bots/chief", "Bearer iapt_test", map[string]any{"reflectEnabled": false, "reflectEveryHours": nil}},
		{[]string{"create", "--slug", "scout", "--name", "Scout", "--provider", "claude", "--model", "m", "--reflect=false"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"reflectEnabled": false}},
		{[]string{"reflect", "chief"}, "", "POST", "/api/bots/chief/reflect", "Bearer iapt_test", nil},
		{[]string{"message", "chief", "--text", "Your line for the meeting?", "--urgent", "--no-answer"},
			"", "POST", "/api/bots/chief/messages", "Bearer iapt_test", map[string]any{"urgent": true, "noAnswer": true}},
		{[]string{"delegate", "--turn", testTurn, "--to", "ops", "--text", "Your line?", "--urgent", "--no-answer"},
			"", "POST", "/api/bot-turns/" + testTurn + "/delegate", "Bearer test-host-key", map[string]any{"to": "ops", "urgent": true, "noAnswer": true}},
		{[]string{"routine", "create", "chief", "--name", "Review", "--instructions", "Review the day.", "--cron", "0 18 * * *", "--posts-to-main"},
			"", "POST", "/api/bots/chief/routines", "Bearer iapt_test", map[string]any{"postsToMain": true}},
		{[]string{"delete", "chief"},
			"", "DELETE", "/api/bots/chief", "Bearer iapt_test", nil},
		{[]string{"propose", "create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--summary", "Create scout"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_create", "summary": "Create scout"}},
		{[]string{"propose", "create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--owner-main=false", "--summary", "Create scout shared"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_create", "summary": "Create scout shared"}},
		{[]string{"propose", "update", "chief", "--model-group", "frontier_models_model", "--summary", "Switch model"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_update", "botId": "chief", "summary": "Switch model"}},
		{[]string{"propose", "update", "chief", "--max-turns", "3", "--summary", "Chat while it works"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_update", "botId": "chief", "summary": "Chat while it works"}},
		{[]string{"propose", "update", "chief,ops,scout", "--max-turns", "3", "--summary", "Chat while they work"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_update", "botIds": []any{"chief", "ops", "scout"}, "botId": nil, "summary": "Chat while they work"}},
		{[]string{"propose", "update", "chief", "--allow-emergency", "--summary", "Allow emergency notices"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_update", "botId": "chief", "summary": "Allow emergency notices"}},
		{[]string{"propose", "delete", "chief", "--summary", "Archive chief", "--check", testTurn},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_delete", "botId": "chief", "summary": "Archive chief", "check": testTurn}},
		{[]string{"unarchive", "chief"},
			"", "POST", "/api/bots/chief/unarchive", "Bearer iapt_test", map[string]any{"slug": nil}},
		{[]string{"unarchive", testTurn, "--slug", "chief-2"},
			"", "POST", "/api/bots/" + testTurn + "/unarchive", "Bearer iapt_test", map[string]any{"slug": "chief-2"}},
		{[]string{"propose", "unarchive", "chief", "--summary", "Bring chief back"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_unarchive", "botId": "chief", "summary": "Bring chief back", "bot": nil}},
		{[]string{"propose", "create", "--slug", "scout", "--name", "Scout", "--model-group", "frontier_models_model", "--summary", "Create scout", "--check", testWorkflow},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_create", "check": testWorkflow}},
		{[]string{"propose", "update", "chief", "--max-turns", "3", "--summary", "Chat while it works", "--check", testWorkflow},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_update", "check": testWorkflow}},
		{[]string{"propose", "unarchive", "chief", "--summary", "Bring chief back", "--check", testWorkflow},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_unarchive", "check": testWorkflow}},
		{[]string{"propose", "delete", "chief", "--summary", "Archive chief", "--reason", "Asked in chat"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_delete", "check": nil}},
		{[]string{"propose", "unarchive", "chief", "--slug", "chief-2", "--summary", "Bring chief back"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_unarchive", "bot": map[string]any{"slug": "chief-2"}}},
		{[]string{"propose", "post", "--channel", "#general", "--topic", "Feed", "--text", "-", "--summary", "Ask", "--ref", "run:" + testTurn, "--ref", "owner_message:m12", "--owner", "chief"}, "@chief why?",
			"POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "channel_post", "summary": "Ask", "post": map[string]any{
				"channel": "general", "topic": "Feed", "text": "@chief why?", "owner": "chief", "refs": []any{map[string]any{"kind": "run", "id": testTurn}, map[string]any{"kind": "owner_message", "id": "m12"}}}}},
		{[]string{"propose", "post", "--channel", "general", "--topic", "Feed", "--text", "@chief why is it late?", "--summary", "Ask"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "channel_post", "post": map[string]any{"channel": "general", "topic": "Feed", "text": "@chief why is it late?"}}},
		{[]string{"propose", "post", "--topic-id", testTurn, "--text", "Yes", "--summary", "Answer", "--check", testWorkflow},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "channel_post", "check": testWorkflow, "post": map[string]any{"topicId": testTurn, "text": "Yes"}}},
		{[]string{"propose", "routine", "pause", "chief", testTurn, "--summary", "Pause it"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_routine_update", "botId": "chief", "routineId": testTurn, "summary": "Pause it", "routine": map[string]any{"status": "paused"}}},
		{[]string{"propose", "routine", "update", "chief", testTurn, "--every", "2h", "--gate", "", "--summary", "Less often"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_routine_update", "routine": map[string]any{"every": "2h", "gateCommand": ""}}},
		{[]string{"propose", "routine", "create", "chief", "--name", "Morning", "--instructions", "Brief me.", "--every", "24h", "--summary", "A brief"},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"operation": "bot_routine_create", "botId": "chief", "routineId": nil, "routine": map[string]any{"name": "Morning", "instructions": "Brief me.", "every": "24h"}}},
		{[]string{"propose", "routine", "delete", "chief", testTurn, "--summary", "Drop it", "--check", testWorkflow},
			"", "POST", "/api/workflow-proposals", "Bearer test-host-key", map[string]any{"check": testWorkflow, "operation": "bot_routine_delete", "botId": "chief", "routineId": testTurn, "routine": nil}},
		{[]string{"message", "chief", "--text", "-"}, "What is on today?", "POST", "/api/bots/chief/messages", "Bearer iapt_test", map[string]any{"text": "What is on today?"}},
		{[]string{"file", "put", "chief", "--path", "USER.md", "--content", "Works mornings."}, "", "PUT", "/api/bots/chief/files", "Bearer iapt_test", map[string]any{"path": "USER.md", "content": "Works mornings."}},
		{[]string{"file", "rm", "chief", "--path", "USER.md"}, "", "DELETE", "/api/bots/chief/files", "Bearer iapt_test", map[string]any{"path": "USER.md"}},
		{[]string{"routine", "create", "chief", "--name", "Morning", "--instructions", "Brief me.", "--cron", "0 7 * * *", "--tz", "America/New_York", "--max-failures", "2"},
			"", "POST", "/api/bots/chief/routines", "Bearer iapt_test", map[string]any{"cron": "0 7 * * *", "tz": "America/New_York", "maxConsecutiveFailures": float64(2)}},
		{[]string{"routine", "run", "chief", testTurn}, "", "POST", "/api/bots/chief/routines/" + testTurn + "/run", "Bearer iapt_test", nil},
		{[]string{"routine", "test-gate", "chief", testTurn}, "", "POST", "/api/bots/chief/routines/" + testTurn + "/test-gate", "Bearer iapt_test", nil},
		{[]string{"routine", "test-gate", "chief", "--gate", "./check-prs"}, "", "POST", "/api/bots/chief/test-gate", "Bearer iapt_test", map[string]any{"gateCommand": "./check-prs"}},
		{[]string{"routine", "ls", "--turn", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "list"}},
		{[]string{"routine", "create", "--turn", testTurn, "--name", "Check", "--instructions", "Check queue.", "--every", "1h"},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "create", "name": "Check", "every": "1h"}},
		{[]string{"routine", "update", "--turn", testTurn, testTurn, "--every", "2h"},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "every": "2h"}},
		{[]string{"routine", "create", "chief", "--name", "Once", "--instructions", "Do it.", "--at", "2026-12-21T09:00:00Z", "--too-late-after", "2026-12-21T10:00:00Z"},
			"", "POST", "/api/bots/chief/routines", "Bearer iapt_test", map[string]any{"at": "2026-12-21T09:00:00Z", "tooLateAfter": "2026-12-21T10:00:00Z"}},
		{[]string{"routine", "create", "--turn", testTurn, "--name", "Once", "--instructions", "Do it.", "--at", "2026-12-21T09:00:00Z", "--too-late-after", "2026-12-21T10:00:00Z"},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "create", "tooLateAfter": "2026-12-21T10:00:00Z"}},
		{[]string{"routine", "update", "--turn", testTurn, testTurn, "--too-late-after", "2026-12-21T11:00:00Z"},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "tooLateAfter": "2026-12-21T11:00:00Z"}},
		{[]string{"routine", "update", "--turn", testTurn, testTurn, "--too-late-after", ""},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "tooLateAfter": ""}},
		{[]string{"routine", "create", "chief", "--name", "Check", "--instructions", "Look.", "--every", "1h", "--host", "attic-box"},
			"", "POST", "/api/bots/chief/routines", "Bearer iapt_test", map[string]any{"host": "attic-box"}},
		{[]string{"routine", "create", "--turn", testTurn, "--name", "Check", "--instructions", "Look.", "--every", "1h", "--host", "attic-box"},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "create", "host": "attic-box"}},
		{[]string{"routine", "update", "--turn", testTurn, testTurn, "--host", ""},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "host": ""}},
		{[]string{"routine", "update", "chief", testTurn, "--host", "attic-box"},
			"", "PUT", "/api/bots/chief/routines/" + testTurn, "Bearer iapt_test", map[string]any{"host": "attic-box", "op": nil}},
		{[]string{"routine", "update", "chief", testTurn, "--host", ""},
			"", "PUT", "/api/bots/chief/routines/" + testTurn, "Bearer iapt_test", map[string]any{"host": "", "name": nil}},
		{[]string{"routine", "pause", "--turn", testTurn, testTurn},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "status": "paused"}},
		{[]string{"routine", "resume", "--turn", testTurn, testTurn},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "update", "id": testTurn, "status": "active"}},
		{[]string{"routine", "rm", "--turn", testTurn, testTurn},
			"", "POST", "/api/bot-turns/" + testTurn + "/routines", "Bearer test-host-key", map[string]any{"op": "delete", "id": testTurn}},
		{[]string{"request", "done", "--turn", testTurn, "--id", "42", "--why", "Complete"}, "", "POST", "/api/bot-turns/" + testTurn + "/request", "Bearer test-host-key", map[string]any{"op": "done", "id": 42.0, "why": "Complete"}},
		{[]string{"request", "drop", "--turn", testTurn, "--id", "42", "--why", "Replaced"}, "", "POST", "/api/bot-turns/" + testTurn + "/request", "Bearer test-host-key", map[string]any{"op": "drop", "id": 42.0, "why": "Replaced"}},
		{[]string{"reply", "--turn", testTurn, "--text", "Done."}, "", "POST", "/api/bot-turns/" + testTurn + "/reply", "Bearer test-host-key", map[string]any{"text": "Done."}},
		{[]string{"reply", "--turn", testTurn, "--ack", "--text", "Checking now."}, "", "POST", "/api/bot-turns/" + testTurn + "/reply", "Bearer test-host-key", map[string]any{"text": "Checking now.", "ack": true, "later": nil}},
		{[]string{"reply", "--turn", testTurn, "--later", "2h", "--text", "Back by noon."}, "", "POST", "/api/bot-turns/" + testTurn + "/reply", "Bearer test-host-key", map[string]any{"text": "Back by noon.", "later": "2h", "ack": nil}},
		{[]string{"advise", "--turn", testTurn, "--id", testWorkflow, "--revision", "2", "--verdict", "approve", "--reason", "Looks safe and bounded."},
			"", "POST", "/api/bot-turns/" + testTurn + "/advise", "Bearer test-host-key", map[string]any{"id": testWorkflow, "revision": 2.0, "verdict": "approve", "reason": "Looks safe and bounded."}},
		{[]string{"advise", "--turn", testTurn, testWorkflow, "--verdict", "look_first", "--reason", "Check the target repo first."},
			"", "POST", "/api/bot-turns/" + testTurn + "/advise", "Bearer test-host-key", map[string]any{"id": testWorkflow, "revision": 0.0, "verdict": "look_first", "reason": "Check the target repo first."}},
		{[]string{"advise", "--turn", testTurn, "--id", testWorkflow, "--revision", "1", "--withdraw"},
			"", "POST", "/api/bot-turns/" + testTurn + "/advise", "Bearer test-host-key", map[string]any{"id": testWorkflow, "revision": 1.0, "withdraw": true}},
		{[]string{"quiet", "--turn", testTurn, "--summary", "Nothing new."}, "", "POST", "/api/bot-turns/" + testTurn + "/quiet", "Bearer test-host-key", map[string]any{"summary": "Nothing new."}},
		{[]string{"notify", "--turn", testTurn, "--title", "Which day?", "--body", "Friday, or Monday?", "--reason", "decision", "--about", "12, 15"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"reason": "decision", "about": []any{12.0, 15.0}}},
		{[]string{"notify", "--turn", testTurn, "--title", "Which day?", "--body", "Friday?", "--reason", "decision", "--check", testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"reason": "decision", "check": testWorkflow}},
		{[]string{"check", "--turn", testTurn, "--ask", "Which day?", "--request", testWorkflow, "--queue", "example.com/acme/widget", "--mode", "land"}, "", "POST", "/api/bot-turns/" + testTurn + "/checks", "Bearer test-host-key",
			map[string]any{"ask": "Which day?", "requests": []any{testWorkflow}, "queue": map[string]any{"repo": "example.com/acme/widget", "mode": "land"}}},
		{[]string{"runs", "escalate", "--turn", testTurn, "--run", testWorkflow, "--check", testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/runs/" + testWorkflow + "/escalate", "Bearer test-host-key", map[string]any{"check": testWorkflow}},
		{[]string{"notify", "--turn", testTurn, "--title", "Booked", "--reason", "asked", "--asked", "7"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"reason": "asked", "asked": 7.0}},
		{[]string{"notify", "--turn", testTurn, "--withdraw", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"withdraw": testTurn}},
		{[]string{"notify", "--turn", testTurn, "--withdraw", testTurn, "--why", "Already done"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"withdraw": testTurn, "withdrawReason": "Already done"}},
		{[]string{"notify", "--turn", testTurn, "--pass-on", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"passOn": testTurn}},
		{[]string{"notify", "--turn", testTurn, "--settle", testWorkflow, "--ref", "owner_message:m12"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"settle": testWorkflow, "ref": map[string]any{"kind": "owner_message", "id": "m12"}}},
		{[]string{"notify", "--turn", testTurn, "--join", testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"join": testWorkflow}},
		{[]string{"notify", "--turn", testTurn, "--title", "Which day?", "--body", "Friday, or Monday?", "--reason", "decision", "--kind", "money", "--new"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"reason": "decision", "kind": "money", "new": true}},
		{[]string{"comms", "post", "--turn", testTurn, "--topic", "Fence", "--text", "Cedar or pine?", "--escalate", "--kind", "money", "--new"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/post", "Bearer test-host-key", map[string]any{"topic": "Fence", "escalate": true, "kind": "money", "new": true}},
		{[]string{"notify", "--turn", testTurn, "--title", "Site down", "--body", "502s", "--urgency", "urgent"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"urgency": "urgent"}},
		{[]string{"notify", "--turn", testTurn, "--title", "Guest locked out", "--body", "Keypad dead", "--urgency", "emergency"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"urgency": "emergency"}},
		{[]string{"notify", "--turn", testTurn, "--title", "May I start?", "--body", "It is ready", "--reason", "decision", "--request", testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key",
			map[string]any{"reason": "decision", "request": testWorkflow, "urgency": ""}},
		{[]string{"notify", "--turn", testTurn, "--title", "Let me in?", "--body", "A guest waits", "--reason", "decision", "--request", testWorkflow, "--urgency", "emergency"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key",
			map[string]any{"reason": "decision", "request": testWorkflow, "urgency": "emergency"}},
		{[]string{"file", "write", "--turn", testTurn, "--path", "state/last.json", "--content", "{}"}, "", "POST", "/api/bot-turns/" + testTurn + "/files", "Bearer test-host-key", map[string]any{"op": "write", "content": "{}"}},
		{[]string{"file", "search", "--turn", testTurn, "zebra", "crossing"}, "", "POST", "/api/bot-turns/" + testTurn + "/files", "Bearer test-host-key", map[string]any{"op": "search", "query": "zebra crossing"}},
		{[]string{"comms", "channels", "--turn", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/channels", "Bearer test-host-key", nil},
		{[]string{"comms", "topics", "--turn", testTurn, "--channel", "#general", "--status", "all"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/topics", "Bearer test-host-key",
			map[string]any{"channel": "general", "status": "all"}},
		{[]string{"comms", "read", "--turn", testTurn, testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/read", "Bearer test-host-key", map[string]any{"topic": testWorkflow}},
		{[]string{"comms", "post", "--turn", testTurn, "--channel", "general", "--topic", "Late feed", "--text", "-", "--escalate", "--owner", "@beta-bot"}, "@beta-bot look", "POST",
			"/api/bot-turns/" + testTurn + "/comms/post", "Bearer test-host-key", map[string]any{"channel": "general", "topic": "Late feed", "text": "@beta-bot look", "escalate": true, "owner": "beta-bot"}},
		{[]string{"comms", "react", "--turn", testTurn, "m12", "✅"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/react", "Bearer test-host-key", map[string]any{"message": 12.0, "emoji": "✅", "remove": false}},
		{[]string{"comms", "resolve", "--turn", testTurn, testWorkflow, "--decision", "Restarted"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/resolve", "Bearer test-host-key",
			map[string]any{"topic": testWorkflow, "decision": "Restarted"}},
		{[]string{"comms", "withdraw", "--turn", testTurn, testWorkflow, "--why", "No longer needed", "--question", "m12"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/withdraw", "Bearer test-host-key",
			map[string]any{"topic": testWorkflow, "why": "No longer needed", "question": 12.0}},
		{[]string{"comms", "settle", "--turn", testTurn, testWorkflow, "--ref", "owner_message:7"}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/settle", "Bearer test-host-key",
			map[string]any{"topic": testWorkflow, "ref": map[string]any{"kind": "owner_message", "id": "7"}, "question": 0.0}},
		{[]string{"comms", "turns", "--turn", testTurn, testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/comms/turns", "Bearer test-host-key", map[string]any{"topic": testWorkflow}},
		{[]string{"page", "read", "--turn", testTurn, "beta-bot", "pages/plan.md"}, "", "POST", "/api/bot-turns/" + testTurn + "/peer-page", "Bearer test-host-key", map[string]any{"bot": "beta-bot", "path": "pages/plan.md"}},
		{[]string{"done", "--turn", testTurn, "--summary", "ok"}, "", "POST", "/api/bot-turns/" + testTurn + "/done", "Bearer test-host-key", nil},
		{[]string{"fail", "--turn", testTurn, "--error", "broke"}, "", "POST", "/api/bot-turns/" + testTurn + "/fail", "Bearer test-host-key", map[string]any{"error": "broke"}},
		// About you (README, Bots: About you): the primary bot's changes, another bot's note, and whoever reads it
		{[]string{"profile", "append", "--turn", testTurn, "--text", "Prefers metric units.", "--reason", "Said so"}, "", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key",
			map[string]any{"op": "append", "text": "Prefers metric units.", "reason": "Said so", "evidenceMessage": nil, "notes": nil}},
		{[]string{"profile", "append", "--turn", testTurn, "--text", "-", "--reason", "Told ops", "--note", "3, 4", "--evidence-message", "12"}, "Likes tea.", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key",
			map[string]any{"text": "Likes tea.", "notes": []any{3.0, 4.0}, "evidenceMessage": 12.0}},
		{[]string{"profile", "write", "--turn", testTurn, "--content", "", "--expect", "abc", "--reason", "Cleared"}, "", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key",
			map[string]any{"op": "write", "content": "", "expectSha256": "abc", "reason": "Cleared"}},
		{[]string{"profile", "note", "--turn", testTurn, "--text", "Likes tea.", "--owner-message", "12"}, "", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key",
			map[string]any{"op": "note", "text": "Likes tea.", "ownerMessage": 12.0}},
		{[]string{"profile", "note", "--turn", testTurn, "--dismiss", "3"}, "", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key",
			map[string]any{"op": "dismiss", "notes": []any{3.0}}},
		{[]string{"profile", "get", "--turn", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/owner-profile", "Bearer test-host-key", map[string]any{"op": "get"}},
		{[]string{"profile", "get"}, "", "GET", "/api/bots/profile", "Bearer test-host-key", nil},
		// its agent session (README, Bots: Agent sessions), with the host's key, for the turn
		{[]string{"session", "request", "--turn", testTurn, "--workflow", testWorkflow, "--actions", "approve,deny,input,launch", "--ttl", "7d", "--reason", "Manage the docs runs"},
			"", "POST", "/api/bot-turns/" + testTurn + "/agent-session", "Bearer test-host-key",
			map[string]any{"op": "request", "scope": "workflow", "scopeValue": testWorkflow, "ttl": "7d", "reason": "Manage the docs runs"}},
		{[]string{"session", "request", "--turn", testTurn, "--scope", "all", "--actions", "approve"}, "", "POST", "/api/bot-turns/" + testTurn + "/agent-session", "Bearer test-host-key",
			map[string]any{"op": "request", "scope": "all", "ttl": "1h"}},
		{[]string{"session", "status", "--turn", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/agent-session", "Bearer test-host-key", map[string]any{"op": "status"}},
		{[]string{"session", "revoke", "--turn", testTurn}, "", "POST", "/api/bot-turns/" + testTurn + "/agent-session", "Bearer test-host-key", map[string]any{"op": "revoke"}},
		{[]string{"runs", "approve", "--turn", testTurn, "--run", "0123abcd", "--text", "Approved."}, "", "POST", "/api/bot-turns/" + testTurn + "/runs/0123abcd/approve", "Bearer test-host-key", map[string]any{"text": "Approved."}},
		{[]string{"runs", "input", "--turn", testTurn, "--run", "0123abcd", "--text", "-"}, "Also fix the README.", "POST", "/api/bot-turns/" + testTurn + "/runs/0123abcd/input", "Bearer test-host-key", map[string]any{"text": "Also fix the README."}},
		{[]string{"runs", "cancel", "--turn", testTurn, "--run", "0123abcd", "--replaced-by", testWorkflow}, "", "POST", "/api/bot-turns/" + testTurn + "/runs/0123abcd/cancel", "Bearer test-host-key", map[string]any{"replaced_by": testWorkflow}},
		{[]string{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "Fix the docs", "--repo", "/w/app", "--idempotency-key", "docs-1"},
			"", "POST", "/api/bot-turns/" + testTurn + "/workflows/" + testWorkflow + "/runs", "Bearer test-host-key", map[string]any{"input": "Fix the docs", "repo": "/w/app", "separateJob": nil}},
		{[]string{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "Fix the docs", "--after", "0123ABCD", "--after", testWorkflow, "--after-condition", "on_any_finish"},
			"", "POST", "/api/bot-turns/" + testTurn + "/workflows/" + testWorkflow + "/runs", "Bearer test-host-key",
			map[string]any{"dependsOn": []any{"0123abcd", testWorkflow}, "dependencyCondition": "on_any_finish"}},
		{[]string{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "Fix the docs", "--separate-job"},
			"", "POST", "/api/bot-turns/" + testTurn + "/workflows/" + testWorkflow + "/runs", "Bearer test-host-key", map[string]any{"input": "Fix the docs", "separateJob": true}},
	}
	for _, c := range cases {
		before := len(calls())
		code, _, errOut := run(c.stdin, c.args...)
		if code != 0 {
			t.Errorf("%v: exit %d: %s", c.args, code, errOut)
			continue
		}
		cs := calls()
		if len(cs) != before+1 {
			t.Errorf("%v: %d calls", c.args, len(cs)-before)
			continue
		}
		got := cs[len(cs)-1]
		if got.method != c.method || got.path != c.path || got.auth != c.auth {
			t.Errorf("%v: sent %s %s %s, want %s %s %s", c.args, got.method, got.path, got.auth, c.method, c.path, c.auth)
		}
		for k, v := range c.body {
			if !reflect.DeepEqual(got.body[k], v) {
				t.Errorf("%v: body %s = %#v, want %#v", c.args, k, got.body[k], v)
			}
		}
	}

	// What a profile command lacks is said, with the help of profile alone, and nothing is sent.
	for _, c := range []struct{ args, want string }{
		{"append --text Tea", "--reason"}, {"append --reason Why", "--text"}, {"write --content x --reason Why", "--expect"},
		{"write --expect new --reason Why", "--content"}, {"append --text Tea --reason Why --note x", "--note 12,15"},
		{"note", "--text"}, {"note --dismiss 0", "--dismiss 12,15"}, {"set", "--content"}, {"rm", "want get"},
	} {
		before := len(calls())
		code, _, errOut := run("", append([]string{"profile"}, strings.Fields(c.args+" --turn "+testTurn)...)...)
		if first, _, _ := strings.Cut(errOut, "\n"); code != 2 || !strings.Contains(first, c.want) || strings.Contains(errOut, "intelligence bot create") || len(calls()) != before {
			t.Errorf("profile %s = %d %q, want its help and %q", c.args, code, first, c.want)
		}
	}

	// A create proposal carries --owner-main in its bot, and leaves the default to the server without it.
	for flag, want := range map[string]any{"--owner-main=false": false, "--owner-main": true, "": nil} {
		args := []string{"propose", "create", "--slug", "scout", "--name", "Scout", "--model-group", "main", "--summary", "Create scout"}
		if flag != "" {
			args = append(args, flag)
		}
		if code, _, errOut := run("", args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
		cs := calls()
		if b, ok := cs[len(cs)-1].body["bot"].(map[string]any); !ok || b["ownerMain"] != want {
			t.Errorf("propose create %s: bot = %v, want ownerMain %v", flag, cs[len(cs)-1].body["bot"], want)
		}
	}

	// A gate test that is not OK prints its answer and exits 1; it needs the routine or --gate.
	if code, out, _ := run("", "routine", "test-gate", "chief", "--gate", "false"); code != 1 || !strings.Contains(out, `"error": "gate exited 1"`) {
		t.Errorf("failing gate test = %d %q", code, out)
	}
	if code, _, _ := run("", "routine", "test-gate", "chief"); code != 2 {
		t.Errorf("gate test with neither routine nor --gate: exit %d, want 2", code)
	}
	if code, _, _ := run("", "routine", "test-gate", "chief", testTurn, "--gate", "true"); code != 2 {
		t.Errorf("gate test with both routine and --gate: exit %d, want 2", code)
	}
	// read prints the content itself.
	if code, out, _ := run("", "file", "read", "--turn", testTurn, "--path", "MEMORY.md"); code != 0 || out != "# Memory\n" {
		t.Errorf("file read = %d %q", code, out)
	}
	// show reads three relations through SQL; a bad ref never reaches the server.
	before := len(calls())
	if code, _, _ := run("", "show", "chief"); code != 0 || len(calls()) != before+3 {
		t.Errorf("show: exit %d, %d calls", code, len(calls())-before)
	}
	if code, _, _ := run("", "show", "x'; DROP TABLE bots; --"); code != 2 {
		t.Errorf("show with an injected ref: exit %d, want 2", code)
	}
	if code, _, _ := run("", "reply", "--turn", "not-a-turn", "--text", "x"); code != 2 {
		t.Errorf("reply with a bad turn: exit %d, want 2", code)
	}
	if code, _, _ := run("", "reply", "--turn", testTurn, "--ack", "--later", "2h", "--text", "x"); code != 2 {
		t.Errorf("an ack that promises: exit %d, want 2", code)
	}
	if code, _, errOut := run("", "reply", "--turn", testTurn, "--text", ""); code != 2 {
		t.Errorf("reply without text: exit %d (%s), want 2", code, errOut)
	}
	// A bad run, action or workflow never reaches the server.
	before = len(calls())
	for _, args := range [][]string{
		{"runs", "approve", "--turn", testTurn, "--run", "../x"},
		{"runs", "merge", "--turn", testTurn, "--run", "0123abcd"},
		{"runs", "launch", "--turn", testTurn, "--workflow", "nope", "--input", "x"},
		{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow},
		// an empty --after (an unset variable, say) must not start the run at once
		{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "x", "--after", ""},
		{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "x", "--after", "../x"},
		{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "x", "--after-condition", "on_any_finish"},
		{"runs", "launch", "--turn", testTurn, "--workflow", testWorkflow, "--input", "x", "--after", "0123abcd", "--after-condition", "whenever"},
		{"session", "request", "--turn", testTurn},
		{"session", "claim", "--turn", testTurn},
	} {
		if code, _, _ := run("", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if len(calls()) != before {
		t.Errorf("refused commands reached the server: %+v", calls()[before:])
	}
}

// The help says how a bot lines runs up.
func TestBotCLIHelpNamesAfter(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"--after <run id or prefix>", "--after-condition on_success|on_any_finish"} {
		if !strings.Contains(BotCLIUsage, want) {
			t.Errorf("the help lacks %q", want)
		}
	}
}

// routine create sends isolatedSession only when --isolated is given, so a new routine runs in a
// session of its own by default (the server's default); --isolated=false asks to share the bot's.
func TestBotCLIRoutineCreateIsIsolatedUnlessAskedToShare(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	send := func(args ...string) map[string]any {
		t.Helper()
		var out, errBuf bytes.Buffer
		if code := BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errBuf.String())
		}
		cs := calls()
		return cs[len(cs)-1].body
	}
	for _, base := range [][]string{
		{"routine", "create", "chief", "--name", "Sweep", "--instructions", "Sweep.", "--every", "1h"},
		{"routine", "create", "--turn", testTurn, "--name", "Sweep", "--instructions", "Sweep.", "--every", "1h"},
	} {
		if body := send(base...); body["isolatedSession"] != nil {
			t.Errorf("%v: sent isolatedSession %#v without --isolated", base, body["isolatedSession"])
		}
		if body := send(append(slices.Clone(base), "--isolated=false")...); body["isolatedSession"] != false {
			t.Errorf("%v --isolated=false: isolatedSession %#v", base, body["isolatedSession"])
		}
		if body := send(append(slices.Clone(base), "--isolated")...); body["isolatedSession"] != true {
			t.Errorf("%v --isolated: isolatedSession %#v", base, body["isolatedSession"])
		}
	}
	if !strings.Contains(BotCLIUsage, "--isolated=false") {
		t.Error("the usage does not say how to share the bot's session")
	}
}

const testWorkflow = "cccccccc-bbbb-4ccc-8ddd-eeeeeeeeeeee"

func TestBotCLIFindsTheCurrentTurnInsideABotDirectory(t *testing.T) {
	t.Parallel()
	calls, base, srv := botCLIServer(t)
	dir := t.TempDir()
	const fresh = "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	env := map[string]string{}
	getenv := func(k string) string {
		if v, ok := env[k]; ok {
			return v
		}
		return base(k)
	}
	run := func(args ...string) int {
		var out, errBuf bytes.Buffer
		return BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	}
	// a warm agent keeps the env of the turn that started it: the directory's .turn names the current one
	env["INTELLIGENCE_BOT_TURN_ID"] = testTurn
	if code := run("reply", "--text", "hi"); code != 0 || calls()[len(calls())-1].path != "/api/bot-turns/"+testTurn+"/reply" {
		t.Fatalf("from env: exit %d, %+v", code, calls())
	}
	if err := os.WriteFile(filepath.Join(dir, ".turn"), []byte(fresh+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env["INTELLIGENCE_BOT_DIR"] = dir
	if code := run("quiet"); code != 0 || calls()[len(calls())-1].path != "/api/bot-turns/"+fresh+"/quiet" {
		t.Fatalf("from .turn: exit %d, %+v", code, calls())
	}
	if code := run("done", "--turn", testTurn); code != 0 || calls()[len(calls())-1].path != "/api/bot-turns/"+testTurn+"/done" {
		t.Fatalf("--turn wins: exit %d", code)
	}
}

// Inside a container bot's turn, `intelligence bot` reaches the server only through the
// container's agent socket, and only for its turn's commands: the host adds its key and the
// turn's run credential there.
func TestBotCLIInsideABotContainerUsesTheAgentSocket(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var paths, auths []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths, auths = append(paths, r.Method+" "+r.URL.Path), append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".turn"), []byte(testTurn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir(), runner.EnvAgentSock: sock, "INTELLIGENCE_BOT_DIR": dir}
	getenv := func(k string) string { return env[k] }
	run := func(args ...string) int {
		var out, errBuf bytes.Buffer
		return BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errBuf, nil)
	}
	for _, args := range [][]string{{"profile", "get"}, {"reply", "--text", "hi"}, {"delegate", "--to", "ops", "--text", "check disk"}, {"quiet"}, {"file", "read", "--path", "MEMORY.md"},
		{"routine", "ls"}, {"routine", "pause", testTurn}, {"session", "status"},
		{"proposals", "approve", "--proposal", testWorkflow, "--revision", "3"},
		{"proposals", "reject", "--proposal", testWorkflow, "--revision", "3", "--why", "Already handled"},
		{"proposals", "pass", "--proposal", testWorkflow, "--revision", "3", "--why", "Needs review"},
		{"runs", "approve", "--run", "0123abcd"}, {"queue", "stop", "--repo", "github.com/acme/app"}, {"queue", "undo", "--run", "0123abcd"}, {"comms", "read", testWorkflow}, {"page", "read", "beta-bot", "pages/plan.md"},
		{"request", "done", "--id", "42", "--why", "Complete"}, {"done"}} {
		if code := run(args...); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
	want := []string{"POST /v2/bot-turns/" + testTurn + "/owner-profile", "POST /v2/bot-turns/" + testTurn + "/reply", "POST /v2/bot-turns/" + testTurn + "/delegate", "POST /v2/bot-turns/" + testTurn + "/quiet",
		"POST /v2/bot-turns/" + testTurn + "/files", "POST /v2/bot-turns/" + testTurn + "/routines",
		"POST /v2/bot-turns/" + testTurn + "/routines", "POST /v2/bot-turns/" + testTurn + "/agent-session",
		"POST /v2/bot-turns/" + testTurn + "/proposals/" + testWorkflow + "/approve",
		"POST /v2/bot-turns/" + testTurn + "/proposals/" + testWorkflow + "/reject",
		"POST /v2/bot-turns/" + testTurn + "/proposals/" + testWorkflow + "/pass",
		"POST /v2/bot-turns/" + testTurn + "/runs/0123abcd/approve", "POST /v2/bot-turns/" + testTurn + "/queue/stop", "POST /v2/bot-turns/" + testTurn + "/queue/items/0123abcd/remove", "POST /v2/bot-turns/" + testTurn + "/comms/read", "POST /v2/bot-turns/" + testTurn + "/peer-page",
		"POST /v2/bot-turns/" + testTurn + "/request", "POST /v2/bot-turns/" + testTurn + "/done"}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("paths %v", paths)
	}
	for _, a := range auths {
		if strings.TrimPrefix(a, "Bearer ") != "" {
			t.Fatalf("a credential left the container: %q", a)
		}
	}
	// No bot management, and a .turn file alone cannot enable SQL.
	for _, args := range [][]string{{"ls"}, {"message", "chief", "--text", "x"}, {"create", "--slug", "x"}} {
		if code := run(args...); code == 0 {
			t.Fatalf("%v ran inside the container", args)
		}
	}
	if len(paths) != len(want) {
		t.Fatalf("refused commands reached the socket: %v", paths)
	}
}

// Two turns of one bot use the CLI at once: each agent's commands go to its own turn, by its folder,
// and one left from the folder's earlier turn never acts as the turn there now.
func TestBotCLIOfTwoTurnsAtOnce(t *testing.T) {
	t.Parallel()
	calls, base, srv := botCLIServer(t)
	main := t.TempDir()
	lane := filepath.Join(main, "threads", "22222222-2222-4333-8444-555555555555")
	const laneTurn, earlier = "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee", "dddddddd-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for p, c := range map[string]string{filepath.Join(main, ".turn"): testTurn, filepath.Join(lane, ".turn"): laneTurn, filepath.Join(main, ".turns", "agent-left"): earlier,
		filepath.Join(main, ".turns", "agent-main"): testTurn, filepath.Join(lane, ".turns", "agent-lane"): laneTurn} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	agents := []struct{ agent, dir, turn string }{{"agent-main", main, testTurn}, {"agent-lane", lane, laneTurn}, {"agent-left", main, earlier},
		{"agent-sub", lane, laneTurn}, {"../.turn", lane, laneTurn}}
	verbs := [][]string{{"reply", "--text", "x"}, {"quiet"}, {"request", "done", "--id", "42", "--why", "Complete"},
		{"goal", "checkpoint", "--id", testWorkflow, "--decision", "continue", "--progress", "x"}, {"done"}}
	var wg sync.WaitGroup
	for _, a := range agents {
		wg.Go(func() {
			getenv := func(k string) string {
				switch k {
				case "INTELLIGENCE_BOT_DIR":
					return a.dir
				case "PASEO_AGENT_ID":
					return a.agent
				case "INTELLIGENCE_BOT_TURN_ID":
					return "eeeeeeee-bbbb-4ccc-8ddd-eeeeeeeeeeee" // the turn that started a warm agent
				}
				return base(k)
			}
			if got := currentBotTurn(getenv); got != a.turn {
				t.Errorf("%s in %s acts as %s, want %s", a.agent, a.dir, got, a.turn)
			}
			for _, v := range verbs {
				var out, errBuf bytes.Buffer
				if code := BotCLI(context.Background(), v, getenv, strings.NewReader(""), &out, &errBuf, srv.Client()); code != 0 {
					t.Errorf("%s %v: exit %d: %s", a.agent, v, code, errBuf.String())
				}
			}
		})
	}
	wg.Wait()
	got := map[string]int{}
	for _, c := range calls() {
		for _, id := range []string{testTurn, laneTurn, earlier} {
			if strings.HasPrefix(c.path, "/api/bot-turns/"+id+"/") {
				got[id]++
			}
		}
	}
	if n := len(verbs); got[testTurn] != n || got[laneTurn] != 3*n || got[earlier] != n {
		t.Errorf("commands per turn = %v", got)
	}
}

func TestBotCLIProposeForSeveralBotsRefusesWhatIsUnclear(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	for says, args := range map[string][]string{
		"chief,,ops": {"chief,,ops", "--max-turns", "3"},
		"no spaces":  {"chief,", "ops", "--max-turns", "3"},
		"one bot":    {"chief,ops", "--max-turns", "3", "--base-updated-at", "2026-01-02T03:04:05Z"},
		"field flag": {"chief,ops"},
	} {
		var out, errBuf bytes.Buffer
		args = append([]string{"propose", "update", "--summary", "Tidy up"}, args...)
		if code := BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errBuf, srv.Client()); code == 0 || !strings.Contains(errBuf.String(), says) {
			t.Errorf("%v = %d %q, want a refusal that says %q", args, code, errBuf.String(), says)
		}
	}
	if n := len(calls()); n != 0 {
		t.Errorf("%d calls were made", n)
	}
}

func TestBotCLIProposeReasonAndUnknownAskerNote(t *testing.T) {
	t.Parallel()
	calls, base, srv := botCLIServer(t)
	run := func(extraEnv map[string]string, args ...string) (int, string, string, map[string]any) {
		t.Helper()
		getenv := func(k string) string {
			if v, ok := extraEnv[k]; ok {
				return v
			}
			return base(k)
		}
		before := len(calls())
		var out, errBuf bytes.Buffer
		code := BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
		var body map[string]any
		if cs := calls(); len(cs) > before {
			body = cs[len(cs)-1].body
		}
		return code, out.String(), errBuf.String(), body
	}

	// Neither who nor why known: still files (backward compatible), and stderr explains how to add them.
	code, _, errOut, body := run(nil, "propose", "update", "fern", "--max-turns", "3", "--summary", "Chat while it works")
	if code != 0 {
		t.Fatalf("propose without who/why exit = %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "--reason") || !strings.Contains(errOut, "--run") || !strings.Contains(errOut, "--proposed-by") {
		t.Errorf("expected stderr note on missing who/why, got %q", errOut)
	}
	if body["operation"] != "bot_update" {
		t.Errorf("body = %#v", body)
	}

	// With --reason and --proposed-by: no warning, both sent.
	code, _, errOut, body = run(nil, "propose", "update", "fern", "--max-turns", "3", "--summary", "Chat while it works",
		"--reason", "Owner asked to upgrade garden bots", "--proposed-by", "Garden helper")
	if code != 0 {
		t.Fatalf("propose with reason/proposed-by exit = %d: %s", code, errOut)
	}
	if strings.Contains(errOut, "neither who asked") {
		t.Errorf("unexpected unknown-asker warning when reason given: %q", errOut)
	}
	if body["reason"] != "Owner asked to upgrade garden bots" || body["proposedBy"] != "Garden helper" {
		t.Errorf("body = %#v", body)
	}

	// With INTELLIGENCE_RUN_ID env: automatically populates runId and suppresses unknown-asker warning.
	code, _, errOut, body = run(map[string]string{"INTELLIGENCE_RUN_ID": testWorkflow},
		"propose", "update", "fern", "--max-turns", "3", "--summary", "Chat while it works")
	if code != 0 {
		t.Fatalf("propose with INTELLIGENCE_RUN_ID exit = %d: %s", code, errOut)
	}
	if strings.Contains(errOut, "neither who asked") {
		t.Errorf("unexpected unknown-asker warning when INTELLIGENCE_RUN_ID set: %q", errOut)
	}
	if body["runId"] != testWorkflow {
		t.Errorf("runId = %#v, want %q", body["runId"], testWorkflow)
	}
}

func TestBotCLICreateLeavesChannelsToTheServer(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	var out bytes.Buffer
	if code := BotCLI(t.Context(), []string{"create", "--slug", "fern", "--name", "Fern", "--model-group", "main"}, getenv, strings.NewReader(""), &out, &out, srv.Client()); code != 0 {
		t.Fatalf("create = %d %s", code, out.String())
	}
	sent := calls()
	if len(sent) != 1 || sent[0].path != "/api/bots" {
		t.Fatalf("create sent %v", sent)
	}
	if _, named := sent[0].body["commsWakesEnabled"]; named {
		t.Error("create sent an owner-only setting")
	}
	if !strings.Contains(BotCLIUsage, "New bots are let into Channels") {
		t.Error("create help omits the Channels default")
	}
}

// The old prompt is gone: asking for it is refused before anything is sent, and --legacy-prompt=false, which a
// script may still say, sends nothing of it.
func TestBotCLIRefusesTheOldPrompt(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	run := func(args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		return BotCLI(context.Background(), args, getenv, strings.NewReader(""), &out, &errOut, srv.Client()), errOut.String()
	}
	for _, flag := range []string{"--legacy-prompt", "--legacy-prompt=true", "--legacy-prompt=maybe"} {
		for _, args := range [][]string{
			{"propose", "update", "fern", "--summary", "Go back", flag},
			{"propose", "create", "--slug", "fern", "--name", "Fern", "--summary", "A bot", flag},
			{"update", "fern", flag},
			{"create", "--slug", "fern", "--name", "Fern", flag},
		} {
			if code, errOut := run(args...); code != 2 || !strings.Contains(errOut, "the old prompt is gone") {
				t.Errorf("%v = %d %q, want it refused, as the old prompt is gone", args, code, errOut)
			}
		}
	}
	if n := len(calls()); n != 0 {
		t.Fatalf("%d requests were sent", n)
	}
	if code, errOut := run("propose", "update", "fern", "--summary", "Chat while it works", "--max-turns", "3", "--legacy-prompt=false"); code != 0 {
		t.Fatalf("with --legacy-prompt=false = %d %s", code, errOut)
	}
	sent := calls()
	patch, _ := sent[len(sent)-1].body["bot"].(map[string]any)
	if _, named := patch["legacyPrompt"]; named || patch["maxTurns"] != 3.0 {
		t.Errorf("sent %v, want only maxTurns", patch)
	}
	if strings.Contains(BotCLIUsage, "legacy-prompt") {
		t.Error("the help still speaks of the old prompt")
	}
}

// A file over the limit is refused before it is sent, in words that name the limit and its size, however
// large it is; so is one that is not text, which JSON would change on the way.
func TestBotCLIRefusesAFileThatCannotBeSaved(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	at := filepath.Join(t.TempDir(), "note.md")
	for name, c := range map[string]struct {
		content string
		want    []string
	}{
		"one byte over":       {strings.Repeat("x", 256<<10+1), []string{"256 KiB", "256.1 KiB", "MEMORY.md"}},
		"over any text flag":  {strings.Repeat("x", 3<<20), []string{"256 KiB", "3072.0 KiB", "MEMORY.md"}},
		"not UTF-8":           {"caf\xe9", []string{"UTF-8", "MEMORY.md"}},
		"binary":              {"a\x00b", []string{"NUL", "MEMORY.md"}},
		"exactly at the most": {strings.Repeat("x", 256<<10), nil},
	} {
		if err := os.WriteFile(at, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"file", "write", "--turn", testTurn}, {"file", "put", "chief"}} {
			before := len(calls())
			var out, errBuf bytes.Buffer
			code := BotCLI(context.Background(), append(args, "--path", "MEMORY.md", "--content", "@"+at), getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
			sent := len(calls()) - before
			if c.want == nil {
				if code != 0 || sent != 1 {
					t.Errorf("%s: %v = %d with %d calls (%s), want it sent", name, args, code, sent, errBuf.String())
				}
				continue
			}
			if code != 1 || sent != 0 || strings.Contains(errBuf.String(), "intelligence bot create") {
				t.Errorf("%s: %v = %d with %d calls, want one clear line and nothing sent: %.300s", name, args, code, sent, errBuf.String())
			}
			for _, w := range c.want {
				if !strings.Contains(errBuf.String(), w) {
					t.Errorf("%s: %v said %.300q, want %q in it", name, args, errBuf.String(), w)
				}
			}
		}
	}
}

// The help of reply says, as a turn's prompt does, that what is checked may go before a long step, and is not the answer.
func TestReplyHelpSaysACheckedPartMayGoFirst(t *testing.T) {
	t.Parallel()
	help := strings.Join(strings.Fields(BotCLIUsage), " ")
	for _, want := range []string{"the part of the answer you have already checked", "over 20 s", "once per request at most", "at most 60 words", "only facts that no later step should change",
		"what you are still checking", "Skip it when the full answer is seconds away", "your final answer is still complete, but does not repeat that part at length", "If a later check does change it, say so first",
		"An urgent step (an alert, heat, a lockout) always goes first", "After only an ack or this part, never end with NO_REPLY: the full answer is still owed"} {
		if !strings.Contains(help, want) {
			t.Errorf("the help of reply lacks %q", want)
		}
	}
}
