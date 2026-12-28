package web

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// confirmLandingRig is a queue rig whose server is set up for releases, with a check of the login that is good.
// It returns the binding that the owner confirms.
func confirmLandingRig(t *testing.T) (*queueRig, string) {
	t.Helper()
	g := newQueueRig(t)
	e := g.engine()
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	e.SecretBox = box
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared"}
	s := workflow.ReleaseSettings{Account: g.acct(), Repo: queueRepo, Branch: "main", AppID: "42", Rules: rules, Hosts: []workflow.ReleaseHost{{Name: "host-1", Signer: &fleet.TrainSigner{Key: key,
		Target: runner.TrainTarget{Account: g.acct(), Repo: queueRepo, Host: "host-1", Version: e.Version, Branch: "main", Lane: "shared", GitHubRepoID: 7, Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}}}}}
	if err := e.BindReleases(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	g.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')`, g.acct(), queueRepo)
	if err := e.SaveReleaseCheck(t.Context(), workflow.QueueActor{Account: g.acct(), Username: "someone", SessionID: "a session"}, queueRepo, secretbroker.ReleaseAppCheck{OK: true, Binding: s.Binding()}); err != nil {
		t.Fatal(err)
	}
	status, err := e.ReleaseStatus(t.Context(), g.acct(), queueRepo)
	if err != nil {
		t.Fatal(err)
	}
	return g, status.Binding
}

func (g *queueRig) gate() workflow.ReleaseGate {
	g.t.Helper()
	gate, err := g.engine().ReleaseGate(g.t.Context(), g.acct(), queueRepo)
	if err != nil {
		g.t.Fatal(err)
	}
	return gate
}

func landBody(password, binding string) string {
	b, _ := json.Marshal(map[string]string{"repo": queueRepo, "mode": "land", "password": password, "landBinding": binding})
	return string(b)
}

// settings posts body to the owner's settings route from their browser.
func (g *queueRig) settings(body string, want int, says string) {
	g.t.Helper()
	if rec := call(g.t, g.h, http.MethodPost, "/api/queue/settings", body, sameOriginFetch); rec.Code != want || !strings.Contains(rec.Body.String(), says) {
		g.t.Errorf("%d %s, want %d with %q", rec.Code, rec.Body, want, says)
	}
}

func TestOnlyTheOwnersPasswordTurnsLandingOn(t *testing.T) {
	t.Parallel()
	g, binding := confirmLandingRig(t)
	const wrong = "a-made-up-password"
	g.settings(`{"repo":"`+queueRepo+`","mode":"land"}`, http.StatusForbidden, "with their password")
	g.settings(landBody("", binding), http.StatusForbidden, "with their password")
	g.settings(landBody(wrong, binding), http.StatusForbidden, "The password was not accepted.")
	g.settings(landBody(testPassword, "x"), http.StatusConflict, "The release setup changed. Reload the page.")
	g.exec(`UPDATE repo_queue_settings SET land_checked_at = land_checked_at - interval '11 minutes'`)
	g.settings(landBody(testPassword, binding), http.StatusConflict, "Check the release login first.")
	g.exec(`UPDATE repo_queue_settings SET land_checked_at = land_checked_at + interval '11 minutes'`)
	if g.gate() != workflow.ReleasesOff {
		t.Fatal("a refusal turned it on")
	}

	// No one but the owner's browser gets as far as the password.
	key := keyOf(t, g.h, "host-1")
	_, token := issueAgentToken(t, g.h, key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"tests"}`)
	_, mcp := mintMCP(t, g.h)
	_, apiKey := issueAPIKey(t, g.h, g.wf, "example-ci")
	hosts := `{"repo":"` + queueRepo + `","unwalledHostAllowlist":{"host-1":["host-2"]}}`
	for who, hdr := range map[string]map[string]string{"an agent token": {"Authorization": "Bearer " + token}, "a host": {"Authorization": "Bearer " + key},
		"an MCP token": {"Authorization": "Bearer " + mcp}, "a workflow key": {"Authorization": "Bearer " + apiKey}, "no one": sameOriginFetch} {
		for _, body := range []string{landBody(testPassword, binding), hosts} {
			if rec := call(t, anon(g.h), http.MethodPost, "/api/queue/settings", body, hdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
			}
		}
	}
	const named = "SELECT unwalled_host_allowlist::text FROM repo_queue_settings"
	if got := g.one(named); got != "{}" {
		t.Fatalf("a refused change named hosts: %s", got)
	}
	// A session beside a token does not help, nor does another site.
	for who, hdr := range map[string]map[string]string{"a token beside the session": {"Authorization": "Bearer " + token, "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"},
		"another site": {"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"}} {
		if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", landBody(testPassword, binding), hdr); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
		}
	}
	g.exec(`UPDATE repo_queue_settings SET mode = 'land', updated_by = 'account:someone'`)
	if g.gate() != workflow.ReleasesOff {
		t.Fatal("a write to the database turned it on")
	}

	g.settings(landBody(testPassword, binding), http.StatusOK, "Done.")
	if g.gate() != workflow.ReleasesLand {
		t.Fatal("it is not on")
	}
	g.settings(hosts, http.StatusOK, "Done.")
	if got := g.one(named); got != `{"host-1": ["host-2"]}` || g.gate() != workflow.ReleasesLand {
		t.Fatalf("the owner's hosts are %s", got)
	}
	for _, p := range []string{wrong, testPassword} {
		if n := g.count(`SELECT (SELECT count(*) FROM repo_queue_events WHERE strpos(text, $1) > 0) + (SELECT count(*) FROM audit_events WHERE strpos(summary::text, $1) > 0)`, p); n != 0 {
			t.Error("a password was kept")
		}
	}
	g.settings(`{"repo":"`+queueRepo+`","mode":"shadow"}`, http.StatusOK, "Done.")
	if g.gate() != workflow.ReleasesOff {
		t.Fatal("it is still on")
	}
}

func TestWrongPasswordsForLandingAreCounted(t *testing.T) {
	t.Parallel()
	g, binding := confirmLandingRig(t)
	for range confirmTries {
		g.settings(landBody("a-made-up-password", binding), http.StatusForbidden, "The password was not accepted.")
	}
	for _, p := range []string{"a-made-up-password", testPassword} {
		g.settings(landBody(p, binding), http.StatusTooManyRequests, "Too many tries. Wait 15 minutes.")
	}
	if n := g.count(`SELECT count(*) FROM audit_events WHERE action = 'merge_queue.confirm' AND result = 'refused'`); n != confirmTries || g.gate() != workflow.ReleasesOff {
		t.Fatalf("%d refusals are kept", n)
	}
	// Turning it off never takes a password.
	g.settings(`{"repo":"`+queueRepo+`","mode":"off"}`, http.StatusOK, "Done.")
}

func TestABotStopsButNeverStartsLanding(t *testing.T) {
	t.Parallel()
	g, binding := confirmLandingRig(t)
	_, turn, _ := setupBotWithSession(t, g.h, keyOf(t, g.h, "host-1"), "stopper", "stopper", g.wf, []string{"input"}, "7d")
	g.settings(`{"repo":"`+queueRepo+`","stopBotSlugs":["stopper"]}`, http.StatusOK, "Done.")
	repo := `{"repo":"` + queueRepo + `","why":"a rollback"}`
	as := func(action string, want int, says string) {
		t.Helper()
		if code, said := queuePost(t, g, "host-1", turn, action, repo); code != want || !strings.Contains(said, says) {
			t.Errorf("%s: %d %s, want %d", action, code, said, want)
		}
	}
	as("stop", http.StatusOK, "")
	as("start", http.StatusOK, "")
	g.settings(landBody(testPassword, binding), http.StatusOK, "Done.")
	as("start", http.StatusForbidden, "Only the owner starts the queue while it lands.")
	as("stop", http.StatusOK, "")
	if g.gate() != workflow.ReleasesOff {
		t.Fatal("it lands while it is stopped")
	}
	as("start", http.StatusForbidden, "Only the owner starts the queue while it lands.")
	as("settings", http.StatusNotFound, "")
	if rec := call(t, g.h, http.MethodPost, "/api/queue/start", repo, sameOriginFetch); rec.Code != http.StatusOK || g.gate() != workflow.ReleasesLand {
		t.Fatalf("the owner's start: %d %s", rec.Code, rec.Body)
	}
}

func TestSettlingAStuckReleaseIsTheOwners(t *testing.T) {
	t.Parallel()
	g, _ := confirmLandingRig(t)
	a := g.h.(*testServer).srv
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/queue/trains/{id}/resolve", a.queueWrite(a.resolveStuckTrain))
	const path = "/api/queue/trains/00000000-0000-4000-8000-000000000001/resolve"
	send := func(hdr map[string]string, cookie bool) int {
		t.Helper()
		req, w := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"why":"the machine is gone"}`)), httptest.NewRecorder()
		req.Header.Set("Content-Type", "application/json")
		for name, value := range hdr {
			req.Header.Set(name, value)
		}
		if cookie {
			req.AddCookie(g.h.(*testServer).cookie)
		}
		mux.ServeHTTP(w, req)
		return w.Code
	}
	key := map[string]string{"Authorization": "Bearer " + keyOf(t, g.h, "host-1")}
	if code := send(key, false); code != http.StatusForbidden {
		t.Errorf("a host: %d", code)
	}
	if code := send(key, true); code != http.StatusForbidden {
		t.Errorf("a host beside a session: %d", code)
	}
	if code := send(sameOriginFetch, false); code != http.StatusUnauthorized {
		t.Errorf("no one: %d", code)
	}
	if code := send(sameOriginFetch, true); code != http.StatusNotFound { // the owner gets through, to a release that is not there
		t.Errorf("the owner: %d", code)
	}
}

// Settings that say land with no confirmation plan as shadow does, also on a server set up for releases.
func TestLandWithoutAConfirmationPlansAsShadow(t *testing.T) {
	t.Parallel()
	g, _ := confirmLandingRig(t)
	g.main(map[string]string{runner.QueueFile: "mode land\n"})
	g.exec(`UPDATE repo_queue_settings SET mode = 'land', file_mode = 'land'`)
	one := g.signed(map[string]string{"one.txt": "1\n"})
	g.plan()
	g.wantTrain(1, one)
	if err := g.engine().ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := g.count(`SELECT (SELECT count(*) FROM repo_merge_trains WHERE mode <> 'shadow') + (SELECT count(*) FROM repo_land_requests) + (SELECT count(*) FROM repo_land_leases)`); n != 0 || g.gate() != workflow.ReleasesOff {
		t.Fatal("old settings turned landing on")
	}
}
