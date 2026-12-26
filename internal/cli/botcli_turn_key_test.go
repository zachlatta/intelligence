package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// In a turn, intelligence bot shows the turn's key with what it does to the bot's routines, and only then.
func TestBotCLIShowsItsTurnsKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, content := range map[string]string{".turn": testTurn + "\n", ".turn-keys/" + testTurn: "k1\n", "host.key": "test-host-key"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get(workflow.BotTurnHeader) + " " + r.Header.Get(workflow.BotTurnKeyHeader)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "host.key"), "INTELLIGENCE_BOT_DIR": dir, "HOME": dir}
	for args, want := range map[string]string{
		"routine pause " + testWorkflow:                                testTurn + " k1",
		"propose routine pause scout " + testWorkflow + " --summary X": testTurn + " k1",
		"routine pause --turn " + testWorkflow + " " + testWorkflow:    " ",
		"quiet": " ",
	} {
		var out bytes.Buffer
		if code := BotCLI(context.Background(), strings.Fields(args), func(k string) string { return env[k] }, strings.NewReader(""), &out, &out, srv.Client()); code != 0 {
			t.Fatalf("%s = %d %s", args, code, out.String())
		}
		if sent := <-got; sent != want {
			t.Errorf("%s shows %q, want %q", args, sent, want)
		}
	}
}
