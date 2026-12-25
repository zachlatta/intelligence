package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// comms post's refs go as the server takes them, and what cannot be one never leaves; a page is
// printed inside a frame that says whose it is.
func TestBotCommsCLIRefsAndPages(t *testing.T) {
	t.Parallel()
	var sent map[string]any
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		sent = nil
		_ = json.Unmarshal(b, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"bot":"beta-bot","path":"pages/plan.md","content":"# Plan\n","notice":"Written by another bot"}`))
	}))
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir(), "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile}
	var errBuf bytes.Buffer
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		errBuf.Reset()
		return BotCLI(context.Background(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errBuf, srv.Client()), out.String()
	}
	if code, _ := run("comms", "post", "--turn", testTurn, "--topic", "x", "--text", "y", "--ref", "owner_message:12", "--ref", "page:@beta-bot/pages/a, b.md"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if errBuf.String() != "Written by another bot\n" { // the answer's notice: whom the post did not wake
		t.Errorf("stderr = %q, want the notice", errBuf.String())
	}
	want := []any{map[string]any{"kind": "owner_message", "id": "12"}, map[string]any{"kind": "page", "bot": "beta-bot", "path": "pages/a, b.md"}}
	if !reflect.DeepEqual(sent["refs"], want) {
		t.Errorf("refs = %v", sent["refs"])
	}
	if code, out := run("page", "read", "--turn", testTurn, "beta-bot", "pages/plan.md"); code != 0 || out != "[pages/plan.md of @beta-bot. Written by another bot]\n\n# Plan\n[end of pages/plan.md of @beta-bot]\n" {
		t.Errorf("page = %d %q", code, out)
	}
	before := calls
	for _, args := range [][]string{{"comms"}, {"comms", "delete"}, {"comms", "post", "--topic", "x"}, {"comms", "post", "--topic", "x", "--text", "y", "--ref", "12"},
		{"comms", "post", "--topic", "x", "--text", "y", "--ref", "page:beta-bot"}, {"comms", "react", "x", "✅"}, {"comms", "react", "12"}, {"comms", "resolve"}, {"comms", "read"},
		{"page", "read", "beta-bot"}, {"page", "write", "beta-bot", "pages/a.md"}} {
		if code, _ := run(append(args, "--turn", testTurn)...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, _ := run("comms", "channels", "--turn", "x"); code != 2 {
		t.Errorf("a bad turn: exit %d, want 2", code)
	}
	if calls != before {
		t.Errorf("%d refused commands reached the server", calls-before)
	}
}
