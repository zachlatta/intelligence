package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

// requestList runs `bot request --file` against a server that has settled
// nothing yet, refuses request 7 and remembers the rest.
type requestList struct {
	t       *testing.T
	client  *http.Client
	handler http.Handler
	mu      sync.Mutex
	getenv  func(string) string
	bodies  []string
	paths   map[string]bool
	drop    bool // the connection breaks at request 3
}

func newRequestList(t *testing.T) *requestList {
	t.Helper()
	l := &requestList{t: t, paths: map[string]bool{}}
	settled := map[int64]bool{}
	l.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		l.mu.Lock()
		defer l.mu.Unlock()
		var in struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(b, &in)
		l.bodies, l.paths[r.URL.Path] = append(l.bodies, string(b)), true
		switch {
		case l.drop && in.ID == 3:
			panic(http.ErrAbortHandler)
		case in.ID == 0:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"which request?"}`)
		case in.ID == 7:
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"request 7 is open"}`)
		case settled[in.ID]:
			_, _ = fmt.Fprintf(w, `{"id":%d,"already":true}`, in.ID)
		default:
			settled[in.ID] = true
			_, _ = fmt.Fprintf(w, `{"id":%d}`, in.ID)
		}
	})
	srv := httptest.NewServer(l.handler)
	t.Cleanup(srv.Close)
	l.client = srv.Client()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir(), "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile}
	l.getenv = func(k string) string { return env[k] }
	return l
}

func (l *requestList) run(stdin string, args ...string) (int, string, string) {
	l.t.Helper()
	var out, errBuf bytes.Buffer
	code := BotCLI(context.Background(), append([]string{"request"}, args...), l.getenv, strings.NewReader(stdin), &out, &errBuf, l.client)
	return code, out.String(), errBuf.String()
}

func TestBotRequestFile(t *testing.T) {
	t.Parallel()
	l := newRequestList(t)
	file := filepath.Join(t.TempDir(), "old.json")
	const list = `[
 {"op": "first", "id": 1, "answer": 57},
 {"op": "second", "id": 2, "carrier": "ops", "why": "Never done"},
 {"op": "third", "id": 7, "why": "Small talk", "old": false},
 "nonsense",
 null,
 {"op": "first"},
 {"op": "third", "id": 9, "why": "Small talk", "Old": false},
 {"op": "third", "id": 3, "why": "Small talk"}
]`
	if err := os.WriteFile(file, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	// Each item stands alone: what is wrong with one stops no other. The server says what a command takes.
	want := func(result string) []string {
		return []string{"1 first: " + result, "2 second: " + result, "7 third: refused: request 7 is open (409)", "item 4: refused: ",
			"item 5: refused: ", "item 6: refused: which request? (400)", "item 7: refused: ", "3 third: " + result}
	}
	for _, result := range []string{"ok", "already so"} {
		code, out, errOut := l.run("", "--turn", testTurn, "--file", file)
		if code != 1 || !strings.Contains(errOut, "5 of 8") {
			t.Fatalf("exit %d, %q", code, errOut)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		for i, prefix := range want(result) {
			if len(lines) != 8 || !strings.HasPrefix(lines[i], prefix) {
				t.Fatalf("line %d is not %q:\n%s", i, prefix, out)
			}
		}
	}
	if len(l.bodies) != 10 || len(l.paths) != 1 || !l.paths["/api/bot-turns/"+testTurn+"/request"] {
		t.Fatalf("sent %q to %v", l.bodies, l.paths)
	}
	// Whatever an item says, it is sent as one about an old request.
	for _, body := range l.bodies {
		var sent map[string]any
		if err := json.Unmarshal([]byte(body), &sent); err != nil || sent["old"] != true {
			t.Fatalf("sent %s (%v)", body, err)
		}
		if sent["id"] == 2.0 && (len(sent) != 5 || sent["op"] != "second" || sent["carrier"] != "ops" || sent["why"] != "Never done") {
			t.Fatalf("sent %s", body)
		}
	}

	// All good, from standard input: exit 0.
	code, out, errOut := l.run(`[{"op":"link","id":1,"answer":57},{"op":"done","id":9,"why":"Small talk"}]`, "--file", "-", "--turn", testTurn)
	if code != 0 || out != "1 link: already so\n9 done: ok\n" || errOut != "" {
		t.Fatalf("exit %d: %q %q", code, out, errOut)
	}
}

func TestBotRequestFileThatIsNoList(t *testing.T) {
	t.Parallel()
	l := newRequestList(t)
	item := `{"op":"done","id":1,"why":"Small talk"}`
	for name, c := range map[string]struct {
		stdin string
		args  []string
	}{
		"an object":      {item, []string{"--file", "-"}},
		"cut off":        {"[" + item, []string{"--file", "-"}},
		"two lists":      {"[" + item + "][]", []string{"--file", "-"}},
		"empty":          {"[]", []string{"--file", "-"}},
		"null":           {"null", []string{"--file", "-"}},
		"too many":       {"[" + strings.Repeat(item+",", maxRequestItems) + item + "]", []string{"--file", "-"}},
		"too large":      {"[" + strings.Repeat(" ", maxTextFlagBytes) + item + "]", []string{"--file", "-"}},
		"no such file":   {"", []string{"--file", filepath.Join(t.TempDir(), "none.json")}},
		"no file named":  {"", []string{"--file", ""}},
		"with an op":     {"[" + item + "]", []string{"done", "--file", "-"}},
		"with one's own": {"[" + item + "]", []string{"--file", "-", "--id", "1"}},
		"no op named":    {"[" + item + "]", []string{"", "--file", "-"}},
	} {
		if code, _, _ := l.run(c.stdin, append(slices.Clone(c.args), "--turn", testTurn)...); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if len(l.bodies) != 0 {
		t.Fatalf("sent %q", l.bodies)
	}
}

// All that is said of a request is in the list: any other flag is refused, given empty or not, and so is a list
// that names no file beside a whole command.
func TestBotRequestFileTakesNothingElse(t *testing.T) {
	t.Parallel()
	l := newRequestList(t)
	const list = `[{"op":"done","id":1,"why":"Small talk"}]`
	for flag, value := range map[string]string{"--id": "1", "--why": "x", "--answer": "57", "--carrier": "ops"} {
		for _, v := range []string{"", value} {
			for _, file := range []string{"-", ""} {
				if code, _, _ := l.run(list, "--turn", testTurn, "--file", file, flag, v); code != 2 {
					t.Errorf("--file %q %s %q: exit %d, want 2", file, flag, v, code)
				}
			}
		}
	}
	for _, stray := range []string{"x", "", "-", "done", "open"} {
		for _, args := range [][]string{{stray, "--file", "-"}, {"--file", "-", stray}, {"--file", "-", "--", stray}, {"--turn", testTurn, stray, "--file", "-"}, {"--file", "-", stray, "--turn", testTurn}} {
			if code, _, _ := l.run(list, append([]string{"--turn", testTurn}, args...)...); code != 2 {
				t.Errorf("%q: exit %d, want 2", args, code)
			}
			if code, _, _ := l.run(list, append(slices.Clone(args), "--turn", testTurn)...); code != 2 {
				t.Errorf("%q --turn: exit %d, want 2", args, code)
			}
		}
	}
	for op := range requestOps {
		if code, _, _ := l.run(list, op, "--turn", testTurn, "--file", "-"); code != 2 {
			t.Errorf("%s --file: exit %d, want 2", op, code)
		}
	}
	if len(l.bodies) != 0 {
		t.Fatalf("sent %q", l.bodies)
	}
}

// With the server out of reach there is no use in trying each of the rest.
func TestBotRequestFileStopsWithoutServer(t *testing.T) {
	t.Parallel()
	l := newRequestList(t)
	l.drop = true
	code, out, _ := l.run(`[{"op":"done","id":1,"why":"a"},{"op":"done","id":3,"why":"b"},{"op":"done","id":4,"why":"c"}]`, "--file", "-", "--turn", testTurn)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 1 || len(lines) != 3 || lines[0] != "1 done: ok" || !strings.HasPrefix(lines[1], "3 done: no answer: ") || lines[2] != "4 done: not sent" {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// In a container the list is read there, and each item goes through the turn's socket.
func TestBotRequestFileInContainer(t *testing.T) {
	t.Parallel()
	l := newRequestList(t)
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: l.handler} //nolint:gosec // a test's own socket
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	env := map[string]string{"HOME": t.TempDir(), runner.EnvAgentSock: sock, "INTELLIGENCE_BOT_TURN_ID": testTurn}
	l.getenv, l.client = func(k string) string { return env[k] }, nil
	code, out, errOut := l.run(`[{"op":"done","id":1,"why":"a"},{"op":"open","id":2,"carrier":"ops","why":"b"}]`, "--file", "-")
	if code != 0 || out != "1 done: ok\n2 open: ok\n" || !l.paths["/v2/bot-turns/"+testTurn+"/request"] {
		t.Fatalf("exit %d: %q %q %v", code, out, errOut, l.paths)
	}
}
