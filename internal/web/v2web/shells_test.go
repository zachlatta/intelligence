package v2web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
)

type shellRig struct {
	t *testing.T
	h *testServer
	d dbtest.DB
}

// demoAccess is the secret broker's access check: the App reaches github.com/example/demo alone.
type demoAccess struct{}

func (demoAccess) GitHubAccess(_ context.Context, _ int64, repo string) (secretbroker.GitHubAccess, error) {
	out := secretbroker.GitHubAccess{Repo: repo, Status: secretbroker.GitHubAllowed}
	if repo != "github.com/example/demo" {
		out.Status, out.Reason = secretbroker.GitHubDenied, "Its installation does not include "+repo+"."
	}
	return out, nil
}

func newShellRig(t *testing.T) shellRig {
	t.Helper()
	h, d := app.DBServer(t, func(c *Config) { c.GitHubAccess = demoAccess{} })
	return shellRig{t, h, d}
}

func (g shellRig) post(key, path, body string, want int) string {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, path, body, map[string]string{"Authorization": "Bearer " + key})
	if rec.Code != want {
		g.t.Fatalf("POST %s %s: %d %s, want %d", path, body, rec.Code, rec.Body, want)
	}
	return rec.Body.String()
}

func (g shellRig) open(key, repo string) runner.ShellSession {
	g.t.Helper()
	var s runner.ShellSession
	b, _ := json.Marshal(map[string]string{"repo": repo})
	if err := json.Unmarshal([]byte(g.post(key, "/api/v2/shells", string(b), http.StatusCreated)), &s); err != nil || s.ID == "" {
		g.t.Fatalf("%+v %v", s, err)
	}
	return s
}

// A host opens a shell, gets a credential for its container and ends it, each seen with SQL and in the
// audit log; its credential ends with it, and no other host can touch it.
func TestShellSessionRoutes(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	key, other := keyOf(t, g.h, "host-a"), keyOf(t, g.h, "host-b")
	if msg := g.post(key, "/api/v2/shells", `{"repo":""}`, http.StatusConflict); !strings.Contains(msg, "runtime image") {
		t.Errorf("with no image: %s", msg)
	}
	ref := publishTestImage(t, g.d, testImageDigest)
	s := g.open(key, "")
	if s.Image != ref || s.Repo != "" || len(s.Providers) == 0 {
		t.Fatalf("session %+v", s)
	}
	mint := `{"container_id":"ir-s-g0","generation":0,"image_digest":"` + testImageDigest + `"}`
	path := "/api/v2/shells/" + s.ID
	g.post(other, path+"/credentials", mint, http.StatusForbidden)
	g.post(key, path+"/credentials", `{"container_id":"ir-s-g0","generation":0,"image_digest":"sha256:other"}`, http.StatusForbidden)
	var cred struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(g.post(key, path+"/credentials", mint, http.StatusCreated)), &cred); err != nil || !strings.HasPrefix(cred.Token, "irt_") {
		t.Fatalf("credential: %v", err)
	}
	g.post(other, path+"/end", `{"reason":"exit","exit_code":0}`, http.StatusNotFound)
	g.post(key, path+"/end", `{"reason":"bored"}`, http.StatusBadRequest)
	g.post(key, "/api/v2/shells/nope/end", `{"reason":"lost"}`, http.StatusNotFound)
	g.post(key, path+"/end", `{"reason":"exit","exit_code":3}`, http.StatusOK)
	g.post(key, path+"/end", `{"reason":"lost"}`, http.StatusOK) // the first word stands
	g.post(key, path+"/credentials", mint, http.StatusConflict)

	var reason string
	var code, live, trail int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT end_reason, exit_code,
		(SELECT count(*) FROM run_credentials WHERE shell_id = s.id AND revoked_at IS NULL),
		(SELECT count(*) FROM audit_events WHERE object_type = 'shell' AND object_id = s.id::text AND actor_kind = 'host_key' AND actor_id = 'host-a')
		FROM shell_sessions s WHERE id = $1`, s.ID).Scan(&reason, &code, &live, &trail); err != nil || reason != "exit" || code != 3 || live != 0 || trail != 2 {
		t.Errorf("ended %q %d, %d live credentials, %d audit events (%v)", reason, code, live, trail, err)
	}
	if rows := g.post(key, "/api/sql", `{"query":"SELECT host, end_reason FROM shell_sessions"}`, http.StatusOK); !strings.Contains(rows, "host-a") {
		t.Errorf("not readable with SQL: %s", rows)
	}
}

func TestShellSessionRepositories(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	key := keyOf(t, g.h, "host-a")
	publishTestImage(t, g.d, testImageDigest)
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen) VALUES ('host-a', now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	report := func(dir, origin string) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET projects = coalesce(projects, '[]'::jsonb) ||
			jsonb_build_array(jsonb_build_object('kind', 'git', 'name', $1::text, 'directory', $1::text, 'originUrl', $2::text)) WHERE name = 'host-a'`, dir, origin); err != nil {
			t.Fatal(err)
		}
	}
	report("/srv/demo", "git"+"@github.com:Example/Demo.git")
	for _, name := range []string{"Example/Demo", "https://github.com/Example/Demo.git", "github.com/Example/Demo", "git" + "@github.com:Example/Demo.git", "demo", "/srv/demo"} {
		if s := g.open(key, name); !strings.EqualFold(s.Repo, "https://github.com/example/demo") {
			t.Errorf("%s: %q", name, s.Repo)
		}
	}
	report("/srv/one", "https://github.com/one/twin")
	report("/srv/two", "https://github.com/two/twin")
	for name, want := range map[string]struct {
		code int
		msg  string
	}{
		"twin":                             {http.StatusBadRequest, "name one"},
		"missing":                          {http.StatusBadRequest, "<owner>/<repo>"},
		"example/demo; rm":                 {http.StatusBadRequest, "names no GitHub repository"},
		"--upload-pack=x":                  {http.StatusBadRequest, "names no GitHub repository"},
		"../etc":                           {http.StatusBadRequest, "names no GitHub repository"},
		"/srv/none":                        {http.StatusBadRequest, "/srv/none"},
		"https://git.example.com/acme/app": {http.StatusBadRequest, "not a GitHub repository"},
		"example/private":                  {http.StatusConflict, "does not include"},
	} {
		b, _ := json.Marshal(map[string]string{"repo": name})
		if msg := g.post(key, "/api/v2/shells", string(b), want.code); !strings.Contains(msg, want.msg) && !strings.Contains(strings.ReplaceAll(strings.ReplaceAll(msg, `\u003c`, "<"), `\u003e`, ">"), want.msg) {
			t.Errorf("%s: %s, want %q", name, msg, want.msg)
		}
	}
	// A burst devbox's key reaches only the work placed on it.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET ephemeral = true WHERE name = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	g.post(key, "/api/v2/shells", `{"repo":""}`, http.StatusForbidden)
}
