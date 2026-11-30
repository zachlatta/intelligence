package grimm

import (
	"bytes"
	"encoding/json"

	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLISendsEachCommandAsTheCallingAgent(t *testing.T) {
	t.Parallel()
	var got []Call
	var agents, auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != AgentPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var c Call
		_ = json.NewDecoder(r.Body).Decode(&c)
		got = append(got, c)
		agents = append(agents, r.Header.Get(AgentHeader))
		auth = append(auth, r.Header.Get("Authorization"))
		if c.Verb == "stop" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "hermes is not running"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "ok " + c.Verb})
	}))
	defer srv.Close()
	dir := t.TempDir()
	key := filepath.Join(dir, "host.key")
	if err := os.WriteFile(key, []byte("hostkey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": dir, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "PASEO_AGENT_ID": "agent-7"}
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := CLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(stdin), &out, &errb, srv.Client())
		return code, out.String(), errb.String()
	}
	if code, out, _ := run("", "ctl", "quota"); code != 0 || out != "ok quota\n" {
		t.Fatalf("quota: %d %q", code, out)
	}
	if code, _, e := run("Build the parser.\nWith tests.\n", "ctl", "hire", "--role", "builder", "--name", "ash", "--provider", "codex", "-"); code != 0 {
		t.Fatalf("hire: %d %s", code, e)
	}
	if code, _, e := run("", "ctl", "say", "ash", "use", "tabs"); code != 0 {
		t.Fatalf("say: %d %s", code, e)
	}
	if code, _, e := run("", "ctl", "--state-dir", "/x", "peek", "ash", "--lines", "5"); code != 0 {
		t.Fatalf("peek: %d %s", code, e)
	}
	if code, _, e := run("", "ctl", "wait", "ash", "iris", "--timeout", "30"); code != 0 {
		t.Fatalf("wait: %d %s", code, e)
	}
	if code, _, e := run("", "ctl", "directive", "add", "--from", "ash", "Always", "run", "go", "vet"); code != 0 {
		t.Fatalf("directive: %d %s", code, e)
	}
	if code, _, e := run("Parser done.\n", "bus", "post", "--from", "ash", "--to", "grimm", "--kind", "result", "-"); code != 0 {
		t.Fatalf("post: %d %s", code, e)
	}
	if code, _, e := run("", "bus", "read", "--limit", "10"); code != 0 {
		t.Fatalf("read: %d %s", code, e)
	}
	if code, _, e := run("", "ctl", "stop", "hermes"); code != 1 || !strings.Contains(e, "hermes is not running") {
		t.Fatalf("a refusal: %d %q", code, e)
	}
	if code, _, _ := run("", "ctl", "frobnicate"); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
	want := []Call{
		{Verb: "quota"},
		{Verb: "hire", Role: "builder", Name: "ash", Provider: "codex", Text: "Build the parser.\nWith tests."},
		{Verb: "say", Args: []string{"ash"}, Text: "use tabs"},
		{Verb: "peek", Args: []string{"ash"}, Lines: 5},
		{Verb: "wait", Args: []string{"ash", "iris"}, Timeout: 30},
		{Verb: "directive", Args: []string{"add"}, Text: "Always run go vet"},
		{Verb: "bus-post", To: "grimm", Kind: "result", Text: "Parser done."},
		{Verb: "bus-read", Lines: 10},
		{Verb: "stop", Args: []string{"hermes"}},
	}
	if len(got) != len(want) {
		t.Fatalf("calls = %+v", got)
	}
	for i := range want {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		if string(g) != string(w) {
			t.Errorf("call %d = %s, want %s", i, g, w)
		}
		if agents[i] != "agent-7" || auth[i] != "Bearer hostkey" {
			t.Errorf("call %d as %q with %q", i, agents[i], auth[i])
		}
	}
	env["PASEO_AGENT_ID"] = ""
	if code, _, e := run("", "ctl", "roster"); code != 1 || !strings.Contains(e, "PASEO_AGENT_ID") {
		t.Fatalf("outside an agent: %d %q", code, e)
	}
}

func TestCLIPostsAResultWithASummaryAndArtifactsAndShowsOneMessage(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"bus", "post", "--to", "grimm", "--kind", "result", "--summary", "Parser fixed.",
		"--artifact", "work/report.md@abc1234", "--artifact=notes.md", "-"}, strings.NewReader("The full body.\n"))
	if err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(c)
	w, _ := json.Marshal(Call{Verb: "bus-post", To: "grimm", Kind: "result", Summary: "Parser fixed.", Artifacts: []string{"work/report.md@abc1234", "notes.md"}, Text: "The full body."})
	if string(g) != string(w) {
		t.Errorf("post = %s, want %s", g, w)
	}
	c, err = ParseCLI([]string{"bus", "show", "#12"}, strings.NewReader(""))
	if err != nil || c.Verb != "bus-show" || len(c.Args) != 1 || c.Args[0] != "12" {
		t.Errorf("show = %+v, %v", c, err)
	}
	for _, bad := range [][]string{{"bus", "show"}, {"bus", "show", "a", "b"}, {"bus", "post", "--to", "grimm", "--artifact"}} {
		if _, err := ParseCLI(bad, strings.NewReader("")); err == nil {
			t.Errorf("%v was allowed", bad)
		}
	}
	if !strings.Contains(CLIUsage, "bus show <id>") || !strings.Contains(CLIUsage, "--artifact PATH[@commit]") {
		t.Error("usage does not document bus show and --artifact")
	}
	c, err = ParseCLI([]string{"bus", "post", "--to", "grimm", "--kind", "blocker", "Blocked on credentials."}, strings.NewReader(""))
	if err != nil || c.Verb != "bus-post" || c.To != "grimm" || c.Kind != "blocker" || c.Text != "Blocked on credentials." {
		t.Errorf("blocker post = %+v, %v", c, err)
	}
	if !strings.Contains(CLIUsage, "chat|handoff|question|blocker|result") {
		t.Error("usage does not document blocker kind")
	}
}
