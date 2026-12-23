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
	"strings"
	"sync"
	"testing"
)

func TestBotCLIOwnerRules(t *testing.T) {
	t.Parallel()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(sessionFile, []byte("owner-sess-val\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	type reqRec struct {
		method, path, auth, cookie string
		body                       map[string]any
	}
	var mu sync.Mutex
	var calls []reqRec
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		calls = append(calls, reqRec{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Cookie"), body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"content":"- Always cite sources.\n","sha256":"abc123","revision":1}`))
		case http.MethodPut:
			_, _ = w.Write([]byte(`{"content":"- New rule.","sha256":"def456","revision":2}`))
		}
	}))
	t.Cleanup(srv.Close)
	getenv := func(k string) string {
		switch k {
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		}
		return ""
	}

	// get (plain text, host key)
	var out, errBuf bytes.Buffer
	code := BotCLI(context.Background(), []string{"owner-rules", "get"}, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	if code != 0 || out.String() != "- Always cite sources.\n" {
		t.Fatalf("get = %d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// get --json
	out.Reset()
	errBuf.Reset()
	code = BotCLI(context.Background(), []string{"owner-rules", "get", "--json"}, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	if code != 0 || !strings.Contains(out.String(), `"sha256": "abc123"`) {
		t.Fatalf("get --json = %d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// set without an owner session fails cleanly before sending any request.
	out.Reset()
	errBuf.Reset()
	code = BotCLI(context.Background(), []string{"owner-rules", "set", "--content", "- New rule."}, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	if code == 0 || !strings.Contains(errBuf.String(), "owner") {
		t.Fatalf("set without owner session = %d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// set with the owner's session and --expect sends its cookie, and no key or token
	out.Reset()
	errBuf.Reset()
	code = BotCLI(context.Background(), []string{"owner-rules", "set", "--session-file", sessionFile, "--content", "- New rule.", "--expect", "abc123"}, getenv, strings.NewReader(""), &out, &errBuf, srv.Client())
	if code != 0 || !strings.Contains(out.String(), `"revision": 2`) {
		t.Fatalf("set = %d out=%q err=%q", code, out.String(), errBuf.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(calls))
	}
	if calls[2].method != http.MethodPut || calls[2].path != "/api/bots/owner-rules" || calls[2].auth != "" ||
		calls[2].cookie != "intelligence_session=owner-sess-val" ||
		calls[2].body["content"] != "- New rule." || calls[2].body["expectSha256"] != "abc123" {
		t.Fatalf("put call = %+v", calls[2])
	}
}
