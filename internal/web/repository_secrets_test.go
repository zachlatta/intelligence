package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

const demoRepo = "github.com/example/demo"

// downSecretRequests is a secret broker that does not answer.
type downSecretRequests struct{ calls int }

func (f *downSecretRequests) Evaluate(context.Context, int64, secretbroker.Owner, []secretbroker.Requested) ([]secretbroker.Decision, error) {
	f.calls++
	return nil, errors.New("connection refused")
}

// pinRig is a server with container runs in github.com/example/demo that pin their environment
// through the host's routes.
type pinRig struct {
	t   *testing.T
	d   dbtest.DB
	h   *testServer
	key string
	wf  string
}

func newPinRig(t *testing.T, opts ...func(*Config)) *pinRig {
	t.Helper()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		for _, o := range opts {
			o(c)
		}
	})
	publishTestImage(t, d, testImageDigest)
	g := &pinRig{t: t, d: d, h: h, key: keyOf(t, h, "host-a")}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'task', 1, now(), now()) RETURNING id::text`, h.fixture.acct.ID).Scan(&g.wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, $2, '{"steps":[],"runtime":"v2"}'::jsonb, now())`, g.wf, h.fixture.acct.ID); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *pinRig) run() string {
	g.t.Helper()
	var id string
	if err := g.d.Owner.QueryRow(g.t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo, repo_url)
		VALUES ($1, $2, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', 'https://github.com/Example/Demo', $3) RETURNING id::text`,
		g.h.fixture.acct.ID, g.wf, demoRepo).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(g.t.Context(), `INSERT INTO run_placements (run_id, account_id, pool, host, req_cpus, req_mem, req_disk, queued_at, placed_at)
		VALUES ($1, $2, 'default', 'host-a', 1, 1 << 30, 1 << 30, now(), now())`, id, g.h.fixture.acct.ID); err != nil {
		g.t.Fatal(err)
	}
	return id
}

// admit mints run's credential for a container of generation gen.
func (g *pinRig) admit(run string, gen int) string {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/credentials",
		fmt.Sprintf(`{"container_id":"c%d","generation":%d,"image_digest":"%s"}`, gen, gen, testImageDigest), map[string]string{"Authorization": "Bearer " + g.key})
	var c credentialJSON
	if _ = json.Unmarshal(rec.Body.Bytes(), &c); rec.Code != http.StatusCreated || c.Token == "" {
		g.t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	return c.Token
}

func (g *pinRig) pin(run, root string, gen int, file string) {
	g.t.Helper()
	b, _ := json.Marshal(map[string]any{"container_id": fmt.Sprintf("c%d", gen), "generation": gen, "found": file != "", "commit": strings.Repeat("a", 40), "source": file})
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/environment", string(b), map[string]string{"Authorization": "Bearer " + g.key, runTokenHeader: root})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("pin: %d %s", rec.Code, rec.Body)
	}
}

const demoEnvironment = "version: 1\nsecrets:\n  - {name: example/MAPS_KEY, why: the map tests call the live service}\n  - {name: search-key, why: search runs against staging}\n"

// A pinned environment.yaml asks the secret broker for its secrets, as the repository's, by proxy
// and with its reasons: when it is pinned and when a later container of the run is admitted,
// always from the file the run pinned first. A file with none, or no file, asks for nothing.
func TestPinnedEnvironmentRequestsItsSecrets(t *testing.T) {
	t.Parallel()
	f := &fakeSecretRequests{}
	g := newPinRig(t, func(c *Config) { c.SecretRequests = f })
	want := []secretbroker.Requested{
		{Name: "example/MAPS_KEY", Source: "repo", Delivery: "proxy", Why: "the map tests call the live service"},
		{Name: "search-key", Source: "repo", Delivery: "proxy", Why: "search runs against staging"},
	}
	check := func(run string, times int) {
		t.Helper()
		got := f.Of(run)
		if len(got) != times*len(want) {
			t.Fatalf("asked for %+v, want %d times both", got, times)
		}
		for i, r := range got {
			if r != want[i%len(want)] {
				t.Fatalf("request %d: %+v, want %+v", i, r, want[i%len(want)])
			}
		}
	}
	run := g.run()
	root := g.admit(run, 0)
	check(run, 0) // nothing is pinned yet
	g.pin(run, root, 0, demoEnvironment)
	check(run, 1)
	// A later container, which finds another file, asks for the pinned one's.
	root = g.admit(run, 1)
	check(run, 2)
	g.pin(run, root, 1, "version: 1\nsecrets: [{name: other, why: a branch changed the file}]\n")
	check(run, 3)

	for _, file := range []string{"", "version: 1\ncheck: make test\n"} {
		plain := g.run()
		g.pin(plain, g.admit(plain, 0), 0, file)
		g.admit(plain, 1)
		check(plain, 0)
	}
	long := g.run()
	g.pin(long, g.admit(long, 0), 0, "version: 1\nsecrets: [{name: k, why: "+strings.Repeat("é", 400)+"}]\n")
	if got := f.Of(long); len(got) != 1 || got[0].Why != strings.Repeat("é", 250) {
		t.Fatalf("a long reason is sent as %d bytes: %+v", len(got[0].Why), got)
	}
}

// A run started without its environment asks for no repository secret, whatever its host pins or an
// environment kept for it lists, and the server's own answer to its host has no file.
func TestARunWithoutItsEnvironmentRequestsNoRepositorySecret(t *testing.T) {
	t.Parallel()
	f := &fakeSecretRequests{}
	g := newPinRig(t, func(c *Config) { c.SecretRequests = f })
	without := func(run string) {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET without_environment = true WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
	}
	run := g.run()
	without(run)
	g.pin(run, g.admit(run, 0), 0, demoEnvironment)
	g.admit(run, 1)
	if got := f.Of(run); len(got) != 0 {
		t.Errorf("it asked for %+v", got)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM run_environments WHERE run_id = $1`, run); n != 0 {
		t.Errorf("it pinned %d environments", n)
	}
	kept := g.run()
	g.pin(kept, g.admit(kept, 0), 0, demoEnvironment)
	if got := f.Of(kept); len(got) != 2 {
		t.Fatalf("a run with its environment asked for %+v", got)
	}
	without(kept)
	g.admit(kept, 1)
	if got := f.Of(kept); len(got) != 2 {
		t.Errorf("a later container of it asked again: %+v", got)
	}
}

// grantingRequests is a secret broker that says a repository may have full PDW, and a workflow read.
type grantingRequests struct{ fakeSecretRequests }

func (f *grantingRequests) Evaluate(ctx context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error) {
	ds, err := f.fakeSecretRequests.Evaluate(ctx, account, o, reqs)
	for i, r := range reqs {
		ds[i] = secretbroker.Decision{Name: r.Name, Status: "granted", Access: "read"}
		if r.Source == "repo" {
			ds[i].Access, ds[i].StandingFull = "write", true
		}
	}
	return ds, err
}

// A run's PDW access is recorded from its workflow's own request only: an answer to its repository's
// request of the same name changes nothing, whatever it says.
func TestARepositorysRequestNeverRecordsPDWAccess(t *testing.T) {
	t.Parallel()
	f := &grantingRequests{}
	g := newPinRig(t, func(c *Config) { c.SecretRequests = f })
	if rec := call(t, g.h, http.MethodPost, "/api/secret-catalog", `{"name":"pdw","engine":"pdw","sensitivity":"low"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body)
	}
	run := g.run()
	if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO secret_requests (account_id, run_id, name, delivery, source, why, access)
		VALUES ($1, $2, 'pdw', 'proxy', 'workflow', 'The workflow reads PDW.', 'read')`, g.h.fixture.acct.ID, run); err != nil {
		t.Fatal(err)
	}
	admitted := func(when string) {
		t.Helper()
		if n := countRows(t, g.d, `SELECT count(*) FROM secret_requests WHERE run_id = $1 AND name = 'pdw' AND admitted_access = 'read'`, run); n != 1 {
			t.Errorf("%s: the run is not recorded with read", when)
		}
	}
	root := g.admit(run, 0)
	admitted("admitted")
	g.pin(run, root, 0, "version: 1\nsecrets: [{name: pdw, why: the tests read it}]\n")
	admitted("its repository asked")
	g.admit(run, 1)
	admitted("a later container")
	sources := map[string]int{}
	for _, r := range f.Of(run) {
		sources[r.Source]++
	}
	if sources["repo"] != 2 || sources["workflow"] != 2 {
		t.Errorf("asked %v", sources)
	}
}

// With no broker, or one that does not answer, the pin and the later admission work as ever, and
// the run's page says what the repository asks for and links to where it is granted.
func TestPinnedEnvironmentWithoutABroker(t *testing.T) {
	t.Parallel()
	down := &downSecretRequests{}
	for name, broker := range map[string]SecretRequests{"none": nil, "down": down} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newPinRig(t, func(c *Config) { c.SecretRequests = broker })
			run := g.run()
			g.pin(run, g.admit(run, 0), 0, demoEnvironment)
			g.admit(run, 1)
			if broker != nil && down.calls != 2 {
				t.Fatalf("asked %d times", down.calls)
			}
			page := call(t, g.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
			for _, want := range []string{`id="run-missing-secrets"`, "2 secrets", "example/MAPS_KEY", "the map tests call the live service", "not registered yet",
				`href="/proxy-secrets?repo=github.com%2Fexample%2Fdemo#repos"`} {
				if !strings.Contains(page, want) {
					t.Errorf("the page lacks %q", want)
				}
			}
			if strings.Contains(page, "Not applied yet") {
				t.Error("the page says the secrets are not applied")
			}
		})
	}
}

// The server's log has the names and statuses of what was asked for, never the file's reasons or
// the run's credential.
func TestRepositorySecretRequestsLogNamesOnly(t *testing.T) {
	t.Parallel()
	logs := captureServerLog(t)
	g := newPinRig(t, func(c *Config) { c.SecretRequests = &fakeSecretRequests{} })
	run := g.run()
	root := g.admit(run, 0)
	g.pin(run, root, 0, strings.Replace(demoEnvironment, "the live service", "the reason-marker service", 1))
	if out := logs(); !strings.Contains(out, "run "+run+": secret example/MAPS_KEY is ungranted") || strings.Contains(out, "reason-marker") || strings.Contains(out, root) {
		t.Fatalf("logged:\n%s", out)
	}
}

// The owner grants a secret a repository asked for from a signed-in browser, sees it on the run's
// page and in SQL, and revokes it. No key, token or signed-out request can, and nothing answered
// repeats what was sent.
func TestRepositorySecretGrantRoutes(t *testing.T) {
	t.Parallel()
	g := newPinRig(t, func(c *Config) { c.SecretRequests = &fakeSecretRequests{} })
	run := g.run()
	g.pin(run, g.admit(run, 0), 0, demoEnvironment)
	browser := func(method, path, body string, want int) map[string]any {
		t.Helper()
		rec := call(t, g.h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		if strings.Contains(rec.Body.String(), "synthetic-marker") {
			t.Fatalf("%s %s repeats its input: %s", method, path, rec.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	rows := func(q string) [][]any {
		t.Helper()
		var out struct{ Rows [][]any }
		if err := json.Unmarshal([]byte(sqlQuery(t, g.h, q)), &out); err != nil {
			t.Fatal(err)
		}
		return out.Rows
	}
	status := func() string {
		t.Helper()
		return fmt.Sprint(rows(`SELECT name, declared, catalog_status, why FROM repository_secret_requests WHERE repo = '` + demoRepo + `' ORDER BY name`))
	}
	if got := status(); got != "[[example/MAPS_KEY true not_registered the map tests call the live service] [search-key true not_registered search runs against staging]]" {
		t.Fatalf("asked for: %s", got)
	}
	p := browser(http.MethodPost, "/api/proxy-secrets", strings.Replace(proxyTestSpec, "acme/BILLING_API", "example/MAPS_KEY", 1), http.StatusCreated)
	id, _ := p["catalog_id"].(string)
	if got := status(); !strings.Contains(got, "example/MAPS_KEY true eligible") {
		t.Fatalf("registered: %s", got)
	}
	digest := func() string {
		t.Helper()
		got := rows(`SELECT review_digest FROM proxy_secret_repo_access WHERE catalog_id = '` + id + `' AND repo = '` + demoRepo + `'`)
		if len(got) != 1 {
			t.Fatalf("digest: %v", got)
		}
		s, _ := got[0][0].(string)
		return s
	}
	until := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	body := func(repo, until, digest string) string {
		return `{"repo":"` + repo + `","expires_at":"` + until + `","review_digest":"` + digest + `"}`
	}
	grants := "/api/proxy-secrets/" + id + "/repo-grants"
	reviewed := digest()
	good := body(demoRepo, until, reviewed)
	for name, hd := range map[string]map[string]string{
		"signed out":  nil,
		"host key":    {"Authorization": "Bearer " + g.key},
		"agent token": {"Authorization": "Bearer iapt_" + strings.Repeat("a", 43)},
		"api key":     {"Authorization": "Bearer iwk_" + strings.Repeat("a", 43)},
	} {
		if rec := call(t, anon(g.h), http.MethodPost, grants, good, hd); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s grants: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := call(t, g.h, http.MethodPost, grants, good, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site grant: %d", rec.Code)
	}
	browser(http.MethodPost, grants, body(demoRepo, time.Now().Add(30*24*time.Hour).UTC().Format(time.RFC3339), reviewed), http.StatusBadRequest)
	browser(http.MethodPost, grants, body("synthetic-marker", until, reviewed), http.StatusBadRequest)
	browser(http.MethodPost, grants, strings.Replace(good, `"repo"`, `"value":"synthetic-marker","repo"`, 1), http.StatusBadRequest)
	browser(http.MethodPost, grants, body("github.com/example/unknown", until, reviewed), http.StatusNotFound)
	browser(http.MethodPost, grants, body(demoRepo, until, strings.Repeat("0", 32)), http.StatusConflict)
	out := browser(http.MethodPost, grants, good, http.StatusOK)
	grant, _ := out["grant_id"].(string)
	if out["state"] != "granted" || out["repo"] != demoRepo || out["grant_delivery"] != "proxy" || out["grant_approval"] != "per_run" || grant == "" {
		t.Fatalf("granted: %v", out)
	}
	browser(http.MethodPost, grants, good, http.StatusConflict) // the same review again
	if got := fmt.Sprint(rows(`SELECT name, state FROM run_repository_secrets WHERE run_id = '` + run + `' ORDER BY position`)); got != "[[example/MAPS_KEY granted] [search-key not_registered]]" {
		t.Fatalf("the run's: %s", got)
	}
	if page := call(t, g.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String(); !strings.Contains(page, `data-secret-state="granted"`) || !strings.Contains(page, "1 secret this run does not get") {
		t.Error("the run's page does not say one is granted and one is not")
	}
	// A workflow's routes neither see nor end a repository's grant, nor these a workflow's.
	browser(http.MethodDelete, "/api/proxy-secrets/"+id+"/grants/"+grant, "", http.StatusNotFound)
	if rec := call(t, anon(g.h), http.MethodDelete, grants+"/"+grant, "", map[string]string{"Authorization": "Bearer " + g.key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key revokes: %d", rec.Code)
	}
	if out := browser(http.MethodDelete, grants+"/"+grant, "", http.StatusOK); out["state"] != "none" {
		t.Fatalf("revoked: %v", out)
	}
	browser(http.MethodDelete, grants+"/"+grant, "", http.StatusNotFound)
	if got := fmt.Sprint(rows(`SELECT action FROM audit_events WHERE object_id = '` + grant + `' ORDER BY id`)); got != "[[proxy_secret.grant] [proxy_secret.revoke]]" {
		t.Fatalf("audited: %s", got)
	}
	audit := call(t, g.h, http.MethodGet, "/audit", "", nil).Body.String()
	for _, want := range []string{"let a repository use a proxy secret", "stopped a repository from using a proxy secret"} {
		if !strings.Contains(audit, want) {
			t.Errorf("the audit page lacks %q", want)
		}
	}

	// An entry that is not proxy-only is refused, whatever the review.
	call(t, g.h, http.MethodPost, "/api/secret-catalog", `{"name":"search-key","vault_item_id":"`+proxyTestItem+`","delivery_default":"exec_env","sensitivity":"high"}`, sameOriginFetch)
	if got := status(); !strings.Contains(got, "search-key true ineligible") {
		t.Fatalf("ineligible: %s", got)
	}
	got := rows(`SELECT catalog_id, review_digest FROM proxy_secret_repo_access WHERE catalog_name = 'search-key'`)
	browser(http.MethodPost, fmt.Sprintf("/api/proxy-secrets/%v/repo-grants", got[0][0]), body(demoRepo, until, fmt.Sprint(got[0][1])), http.StatusBadRequest)
}

// The file's own parser takes the names the catalog does.
func TestEnvironmentTakesCatalogNames(t *testing.T) {
	t.Parallel()
	e, err := runner.ParseEnvironment([]byte(demoEnvironment))
	if err != nil || len(e.Secrets) != 2 || e.Secrets[0].Name != "example/MAPS_KEY" {
		t.Fatalf("%+v %v", e, err)
	}
}
