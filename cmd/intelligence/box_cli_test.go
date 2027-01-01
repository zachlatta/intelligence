package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestRemoteBoxCLI(t *testing.T) {
	t.Parallel()
	id := uuid.NewString()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("test-host"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-host" {
			t.Error("missing host auth")
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/sql":
			if r.Header.Get(boxwire.ReadHeader) == "" {
				t.Error("unscoped read")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rows": [][]any{{id, 1, "github.com/acme/repo", "main", "host-b", "running", "", "today", nil, nil, nil, nil, []string{}, "image", ""}}})
		case "/api/boxes/" + id + "/exec":
			var in boxwire.Action
			if json.NewDecoder(r.Body).Decode(&in) != nil || strings.Join(in.Args, " ") != "echo hello" || in.Generation != 1 {
				t.Error("exec args")
			}
			_ = json.NewEncoder(w).Encode(boxwire.Ticket{Token: "ticket", Terminal: "term"})
		case boxwire.DisplayPath:
			if r.Header.Get(boxwire.TicketHeader) != "ticket" || r.URL.RawQuery != "" {
				t.Error("ticket")
			}
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.CloseNow()
			_, _ = boxwire.Receive(r.Context(), c, false)
			_ = boxwire.Send(r.Context(), c, boxwire.Frame(boxwire.Output, []byte("hello")))
			_ = boxwire.Send(r.Context(), c, boxwire.Number(boxwire.Exit, 9))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key}
	if code, out, msg := shellCommand(t, env, nil, "list"); code != 0 || !strings.Contains(out, id) {
		t.Fatalf("list %d %s", code, msg)
	}
	if code, out, msg := shellCommand(t, env, nil, "exec", id, "--", "echo", "hello"); code != 9 || out != "hello" {
		t.Fatalf("exec %d %q %s", code, out, msg)
	}
	if code, _, _ := shellCommand(t, env, nil, "remove", id); code == 0 {
		t.Fatal("silent removal")
	}
}
