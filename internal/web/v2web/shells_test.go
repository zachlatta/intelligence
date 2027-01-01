package v2web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
)

type shellRig struct {
	t *testing.T
	h *testServer
	d dbtest.DB
	b *secretbroker.Broker // what the server asks as a shell opens, as the broker's role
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
	g := shellRig{t: t, b: &secretbroker.Broker{}}
	g.h, g.d = app.DBServer(t, func(c *Config) {
		c.GitHubAccess, c.SecretRequests, c.PublicURL = demoAccess{}, g.b, "https://intelligence.example.com"
	})
	webtest.ConfigurePDW(t, g.b, g.d, g.h.Account.ID)
	return g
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

// A shell that opens asks for PDW and the secrets it names. The owner sees what each opens with SQL, and
// decides in their browser alone: not with a host's key, not another account, and not once it has ended.
func TestShellAccessIsTheOwnersToDecide(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	key := keyOf(t, g.h, "host-a")
	publishTestImage(t, g.d, testImageDigest)
	if s := g.open(key, ""); len(s.Access) != 0 || s.ApproveAt != "https://intelligence.example.com/shells" {
		t.Errorf("an account with no PDW: %+v", s)
	}
	browser := func(path, body string, want int) string {
		t.Helper()
		rec := call(t, g.h, http.MethodPost, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("POST %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	browser("/api/secret-catalog", `{"name":"pdw","engine":"pdw","sensitivity":"high"}`, http.StatusCreated)
	browser("/api/proxy-secrets", `{"name":"acme/BILLING_API","vault_item_id":"4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f","host":"api.billing.example.com","path_prefix":"/v1/invoices","methods":["GET"],"header_name":"Authorization","header_scheme":"Bearer"}`, http.StatusCreated)
	openWith := func(body string) (s runner.ShellSession) {
		t.Helper()
		if err := json.Unmarshal([]byte(g.post(key, "/api/v2/shells", body, http.StatusCreated)), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	g.post(key, "/api/v2/shells", `{"secrets":["two words"]}`, http.StatusBadRequest)
	first := openWith(`{"repo":"","secrets":["acme/BILLING_API","acme/NONE"]}`)
	if fmt.Sprint(first.Access) != "[{pdw true awaiting_approval} {acme/BILLING_API false awaiting_approval} {acme/NONE false unknown}]" {
		t.Errorf("access %v", first.Access)
	}
	second := openWith(`{"repo":"","secrets":["acme/BILLING_API"]}`)

	approval := func(shell, name string) (id string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM shell_approval_status WHERE shell_id = $1 AND catalog_name = $2`, shell, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	query := `{"query":"SELECT catalog_name, proxy_host, proxy_path, proxy_methods, effective_status FROM shell_approval_status WHERE shell_id = '` + first.ID + `' ORDER BY 1"}`
	rows := g.post(key, "/api/sql", query, http.StatusOK)
	for _, want := range []string{"api.billing.example.com", "/v1/invoices", "GET", `"pending"`} {
		if !strings.Contains(rows, want) {
			t.Errorf("SQL has no %s: %s", want, rows)
		}
	}
	if strings.Contains(rows, "4f1c2b8e") || strings.Contains(rows, "Bearer") {
		t.Errorf("SQL shows more than what it opens: %s", rows)
	}
	secret := "/api/secret-approvals/" + approval(first.ID, "acme/BILLING_API")
	g.post(key, secret+"/approve", "{}", http.StatusUnauthorized) // the shell's own host
	other := webtest.OtherAccountCookie(t, g.h, "other")
	if rec := call(t, g.h, http.MethodPost, secret+"/approve", "{}", sameOriginFetch, other); rec.Code != http.StatusNotFound {
		t.Errorf("another account: %d", rec.Code)
	}
	browser(secret+"/approve", "{}", http.StatusNoContent)
	browser(secret+"/deny", "{}", http.StatusNotFound)
	browser("/api/secret-approvals/"+approval(first.ID, "pdw")+"/deny", "{}", http.StatusNoContent)
	var left int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM shell_approval_status WHERE shell_id = $1 AND actionable`, second.ID).Scan(&left); err != nil || left != 2 {
		t.Errorf("the other shell waits for %d, want its own 2 (%v)", left, err)
	}
	g.post(key, "/api/v2/shells/"+second.ID+"/end", `{"reason":"exit","exit_code":0}`, http.StatusOK)
	if msg := browser("/api/secret-approvals/"+approval(second.ID, "pdw")+"/approve", "{}", http.StatusConflict); !strings.Contains(msg, "shell has ended") {
		t.Errorf("after its end: %s", msg)
	}
	var run int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM secret_approval_status) + (SELECT count(*) FROM pending_review_requests)`).Scan(&run); err != nil || run != 0 {
		t.Errorf("%d of them show as a run's (%v)", run, err)
	}
	if rec := call(t, g.h, http.MethodGet, "/shells", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/shells.js") {
		t.Errorf("page: %d", rec.Code)
	}
}

// slowBroker holds the server's question for a session until release, as a broker that is slow does.
type slowBroker struct {
	*secretbroker.Broker
	asked, release chan struct{}
}

func (b slowBroker) Evaluate(ctx context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error) {
	b.asked <- struct{}{}
	<-b.release
	return b.Broker.Evaluate(ctx, account, o, reqs)
}

// A host that got no answer as it opened a session ends it by the id it chose, whether the server has
// made the session yet or not, and then nothing of it waits for the owner.
func TestShellEndedAsItOpensAsksForNothing(t *testing.T) {
	t.Parallel()
	slow := slowBroker{&secretbroker.Broker{}, make(chan struct{}, 1), make(chan struct{})}
	g := shellRig{t: t, b: slow.Broker}
	g.h, g.d = app.DBServer(t, func(c *Config) { c.SecretRequests = slow })
	webtest.ConfigurePDW(t, g.b, g.d, g.h.Account.ID)
	key, other := keyOf(t, g.h, "host-a"), keyOf(t, g.h, "host-b")
	publishTestImage(t, g.d, testImageDigest)
	if rec := call(t, g.h, http.MethodPost, "/api/secret-catalog", `{"name":"pdw","engine":"pdw","sensitivity":"high"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	actionable := func() (n int) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM shell_approval_status WHERE actionable`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const during, before, normal = "00000000-0000-4000-8000-0000000000c1", "00000000-0000-4000-8000-0000000000c2", "00000000-0000-4000-8000-0000000000c3"
	opened := make(chan int, 1)
	open := func(id string) {
		rec := call(t, anon(g.h), http.MethodPost, "/api/v2/shells", `{"id":"`+id+`","repo":""}`, map[string]string{"Authorization": "Bearer " + key})
		opened <- rec.Code
	}
	go open(during)
	select {
	case <-slow.asked:
	case code := <-opened:
		t.Fatalf("open = %d, before the broker was asked", code)
	}
	g.post(key, "/api/v2/shells/"+during+"/end", `{"reason":"failed"}`, http.StatusOK)
	close(slow.release)
	<-opened
	if n := actionable(); n != 0 {
		t.Errorf("a session ended as it opened waits for %d approvals", n)
	}

	// The end overtakes the opening: the session never opens.
	g.post(key, "/api/v2/shells/"+before+"/end", `{"reason":"failed"}`, http.StatusOK)
	g.post(key, "/api/v2/shells/"+before+"/end", `{"reason":"lost"}`, http.StatusOK)
	if open(before); <-opened != http.StatusConflict || actionable() != 0 {
		t.Error("a session opened after its end")
	}

	if open(normal); <-opened != http.StatusCreated || actionable() != 1 {
		t.Errorf("an ordinary one waits for %d approvals, want 1", actionable())
	}
	if open(normal); <-opened != http.StatusConflict {
		t.Error("one id opened twice")
	}
	g.post(other, "/api/v2/shells/"+normal+"/end", `{"reason":"failed"}`, http.StatusNotFound)
	g.post(key, "/api/v2/shells/"+normal+"/end", `{"reason":"exit","exit_code":0}`, http.StatusOK)
	if actionable() != 0 {
		t.Error("it still waits after its end")
	}
	g.post(key, "/api/v2/shells", `{"id":"nope","repo":""}`, http.StatusBadRequest)
}
