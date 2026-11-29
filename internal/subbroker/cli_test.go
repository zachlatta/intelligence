package subbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer is the enroll route: it keeps what each enrollment sent.
type fakeServer struct {
	mu   sync.Mutex
	got  []map[string]string
	auth string
	srv  *httptest.Server
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path != "/api/broker/logins" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		f.auth = r.Header.Get("Authorization")
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.got = append(f.got, req)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Login{Provider: req["provider"], Login: req["login"], Status: "active",
			AccessExpiresAt: time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC), NextRefreshAt: time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// hostEnv is a host's environment: its home with the host key and the server's address.
func hostEnv(t *testing.T, server string) (func(string) string, string) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "host.key"), []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := t.TempDir()
	env := map[string]string{"HOME": home, "HOST_SERVER": server, "XDG_RUNTIME_DIR": runtime}
	return func(k string) string { return env[k] }, runtime
}

func envOf(env []string, k string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, k+"="); ok {
			return v
		}
	}
	return ""
}

// Enrolling signs in inside a throwaway directory (never the host's own login), sends the
// credential file it produced to the server, and wipes the directory.
func TestEnrollSignsInInAThrowawayDir(t *testing.T) {
	t.Parallel()
	srv := newFakeServer(t)
	getenv, runtime := hostEnv(t, srv.srv.URL)
	cases := []struct {
		provider, login string
		want            []string // the command
		file            func(env []string) string
		content         string
	}{
		{Claude, "first@example.com", []string{"claude", "auth", "login", "--claudeai", "--email", "first@example.com"},
			func(env []string) string { return filepath.Join(envOf(env, "CLAUDE_CONFIG_DIR"), ".credentials.json") },
			`{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`},
		{Codex, "first@example.com", []string{"codex", "login", "-c", `cli_auth_credentials_store="file"`},
			func(env []string) string { return filepath.Join(envOf(env, "CODEX_HOME"), "auth.json") },
			`{"auth_mode":"chatgpt","tokens":{"access_token":"a","refresh_token":"r","id_token":""}}`},
		{Antigravity, "agy@example.com", []string{"agy"},
			func(env []string) string {
				return filepath.Join(envOf(env, "HOME"), ".gemini", "antigravity-cli", "antigravity-oauth-token")
			},
			`{"access_token":"a","refresh_token":"r","expiry":"2026-11-29T21:00:00Z"}`},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			var ran []string
			var throwaway string
			run := func(_ context.Context, env []string, name string, args ...string) error {
				ran = append([]string{name}, args...)
				path := tc.file(env)
				throwaway = path
				if !strings.HasPrefix(path, runtime) {
					t.Errorf("signed in outside the throwaway directory: %s", path)
				}
				if home := envOf(env, "HOME"); tc.provider != Antigravity && home != getenv("HOME") {
					t.Errorf("HOME changed: %s", home)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					return err
				}
				return os.WriteFile(path, []byte(tc.content), 0o600)
			}
			var out, errOut bytes.Buffer
			code := CLI(t.Context(), []string{"enroll", tc.provider, "--login", tc.login}, getenv, strings.NewReader(""), &out, &errOut, srv.srv.Client(), run)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut.String())
			}
			if strings.Join(ran, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("ran %q", ran)
			}
			last := srv.got[len(srv.got)-1]
			if last["provider"] != tc.provider || last["login"] != tc.login || last["file"] != tc.content || srv.auth != "Bearer hk_test" {
				t.Fatalf("sent %v (%s)", last, srv.auth)
			}
			if _, err := os.Stat(throwaway); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("throwaway credential left behind: %v", err)
			}
			if es, _ := os.ReadDir(runtime); len(es) != 0 {
				t.Fatalf("throwaway directory left behind: %v", es)
			}
			if strings.Contains(out.String()+errOut.String(), `"r"`) {
				t.Fatalf("printed a token: %s %s", out.String(), errOut.String())
			}
		})
	}
}

func TestEnrollFromFile(t *testing.T) {
	t.Parallel()
	srv := newFakeServer(t)
	getenv, _ := hostEnv(t, srv.srv.URL)
	noRun := func(context.Context, []string, string, ...string) error { t.Fatal("ran a sign-in"); return nil }
	path := filepath.Join(t.TempDir(), "cred.json")
	content := `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := CLI(t.Context(), []string{"enroll", "claude", "--login", "first@example.com", "--from-file", path}, getenv, nil, io.Discard, &errOut, srv.srv.Client(), noRun); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if srv.got[0]["file"] != content {
		t.Fatalf("sent %v", srv.got[0])
	}
	// a host's own live login is never enrolled: the broker refreshing it would race the host
	live := filepath.Join(getenv("HOME"), ".claude", ".credentials.json")
	_ = os.MkdirAll(filepath.Dir(live), 0o700)
	_ = os.WriteFile(live, []byte(content), 0o600)
	errOut.Reset()
	if code := CLI(t.Context(), []string{"enroll", "claude", "--login", "first@example.com", "--from-file", live}, getenv, nil, io.Discard, &errOut, srv.srv.Client(), noRun); code == 0 ||
		!strings.Contains(errOut.String(), "live") {
		t.Fatalf("enrolled the host's live login: %d %s", code, errOut.String())
	}
	link := filepath.Join(t.TempDir(), "link.json")
	_ = os.Symlink(live, link)
	if code := CLI(t.Context(), []string{"enroll", "claude", "--login", "first@example.com", "--from-file", link}, getenv, nil, io.Discard, &errOut, srv.srv.Client(), noRun); code == 0 {
		t.Fatal("enrolled the live login through a symlink")
	}
}

// A Codex sign-in names its email: enrolling it as another login is refused.
func TestEnrollChecksTheLogin(t *testing.T) {
	t.Parallel()
	srv := newFakeServer(t)
	getenv, _ := hostEnv(t, srv.srv.URL)
	id := fakeJWT(t, map[string]any{"email": "other@example.com"})
	path := filepath.Join(t.TempDir(), "auth.json")
	_ = os.WriteFile(path, []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"a","refresh_token":"r","id_token":"`+id+`"}}`), 0o600)
	var errOut bytes.Buffer
	code := CLI(t.Context(), []string{"enroll", "codex", "--login", "first@example.com", "--from-file", path}, getenv, nil, io.Discard, &errOut, srv.srv.Client(), nil)
	if code == 0 || !strings.Contains(errOut.String(), "other@example.com") || len(srv.got) != 0 {
		t.Fatalf("enrolled another login: %d %s", code, errOut.String())
	}
	for _, args := range [][]string{{"enroll", "muse", "--login", "x@example.com"}, {"enroll", "claude"}, {"nonsense"}} {
		if code := CLI(t.Context(), args, getenv, nil, io.Discard, io.Discard, srv.srv.Client(), nil); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

func TestWipeCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "codex-auth.json"), []byte("token"), 0o600)
	var errOut bytes.Buffer
	if code := CLI(t.Context(), []string{"wipe", "--dir", dir}, func(string) string { return "" }, nil, io.Discard, &errOut, nil, nil); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("left %v", es)
	}
}
