package workflow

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
		{[]string{"create", "--slug", "chief", "--name", "Chief", "--provider", "claude", "--model", "claude-opus-5-5", "--bg-provider", "claude", "--bg-model", "claude-haiku-5-5", "--template", "chief-of-staff"},
			"", "POST", "/api/bots", "Bearer iapt_test", map[string]any{"slug": "chief", "bgModel": "claude-haiku-5-5", "template": "chief-of-staff"}},
		{[]string{"message", "chief", "--text", "-"}, "What is on today?", "POST", "/api/bots/chief/messages", "Bearer iapt_test", map[string]any{"text": "What is on today?"}},
		{[]string{"file", "put", "chief", "--path", "USER.md", "--content", "Works mornings."}, "", "PUT", "/api/bots/chief/files", "Bearer iapt_test", map[string]any{"path": "USER.md", "content": "Works mornings."}},
		{[]string{"file", "rm", "chief", "--path", "USER.md"}, "", "DELETE", "/api/bots/chief/files", "Bearer iapt_test", map[string]any{"path": "USER.md"}},
		{[]string{"routine", "create", "chief", "--name", "Morning", "--instructions", "Brief me.", "--cron", "0 7 * * *", "--tz", "America/New_York", "--max-failures", "2"},
			"", "POST", "/api/bots/chief/routines", "Bearer iapt_test", map[string]any{"cron": "0 7 * * *", "tz": "America/New_York", "maxConsecutiveFailures": float64(2)}},
		{[]string{"routine", "run", "chief", testTurn}, "", "POST", "/api/bots/chief/routines/" + testTurn + "/run", "Bearer iapt_test", nil},
		{[]string{"reply", "--turn", testTurn, "--text", "Done."}, "", "POST", "/api/bot-turns/" + testTurn + "/reply", "Bearer test-host-key", map[string]any{"text": "Done."}},
		{[]string{"quiet", "--turn", testTurn, "--summary", "Nothing new."}, "", "POST", "/api/bot-turns/" + testTurn + "/quiet", "Bearer test-host-key", map[string]any{"summary": "Nothing new."}},
		{[]string{"notify", "--turn", testTurn, "--title", "Site down", "--body", "502s", "--urgency", "urgent"}, "", "POST", "/api/bot-turns/" + testTurn + "/notify", "Bearer test-host-key", map[string]any{"urgency": "urgent"}},
		{[]string{"file", "write", "--turn", testTurn, "--path", "state/last.json", "--content", "{}"}, "", "POST", "/api/bot-turns/" + testTurn + "/files", "Bearer test-host-key", map[string]any{"op": "write", "content": "{}"}},
		{[]string{"file", "search", "--turn", testTurn, "zebra", "crossing"}, "", "POST", "/api/bot-turns/" + testTurn + "/files", "Bearer test-host-key", map[string]any{"op": "search", "query": "zebra crossing"}},
		{[]string{"done", "--turn", testTurn, "--summary", "ok"}, "", "POST", "/api/bot-turns/" + testTurn + "/done", "Bearer test-host-key", nil},
		{[]string{"fail", "--turn", testTurn, "--error", "broke"}, "", "POST", "/api/bot-turns/" + testTurn + "/fail", "Bearer test-host-key", map[string]any{"error": "broke"}},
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
			if got.body[k] != v {
				t.Errorf("%v: body %s = %#v, want %#v", c.args, k, got.body[k], v)
			}
		}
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
	if code, _, errOut := run("", "reply", "--turn", testTurn, "--text", ""); code != 2 {
		t.Errorf("reply without text: exit %d (%s), want 2", code, errOut)
	}
}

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
	for _, args := range [][]string{{"reply", "--text", "hi"}, {"quiet"}, {"file", "read", "--path", "MEMORY.md"}, {"done"}} {
		if code := run(args...); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
	want := []string{"POST /v2/bot-turns/" + testTurn + "/reply", "POST /v2/bot-turns/" + testTurn + "/quiet",
		"POST /v2/bot-turns/" + testTurn + "/files", "POST /v2/bot-turns/" + testTurn + "/done"}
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
	// Nothing but its turn's commands: no bot management, no SQL.
	for _, args := range [][]string{{"ls"}, {"message", "chief", "--text", "x"}, {"create", "--slug", "x"}} {
		if code := run(args...); code == 0 {
			t.Fatalf("%v ran inside the container", args)
		}
	}
	if len(paths) != len(want) {
		t.Fatalf("refused commands reached the socket: %v", paths)
	}
}
