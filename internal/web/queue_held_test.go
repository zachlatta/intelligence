package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var holdCardRe = regexp.MustCompile(`(?s)<section class="card" data-hold=.*?</section>`)

// /queue shows who has the branch, why and until when, and lets the owner clear a landing with an unknown
// result. The control is the account's own, in its browser: nobody else sees it, and nobody else's press
// clears anything.
func TestQueueClearsAHeldLanding(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	srv := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.WorkflowContainerRuntime = true
		c.SecretBox = testSecretBox(t)
		c.RunCheckpoints = newFakeS3(t).store()
		c.Releases = ReleaseConfig{Broker: &fakeRepoCheckerBroker{resp: secretbroker.GitHubRepoCheck{}}}
	})
	tip, down := strings.Repeat("d4", 20), false
	srv.srv.wf.Delivery.Tip = func(_ context.Context, _, _, _ string) (workflow.BranchTip, error) {
		if down {
			return workflow.BranchTip{}, errors.New("no answer")
		}
		return workflow.BranchTip{Branch: "main", Tip: tip}, nil
	}
	lease := webtest.SeedHeldLand(t, d, srv.acct.ID)
	rules, _ := json.Marshal(runner.ReleaseRules{Branch: "main", Lane: "shared", Preflight: "true", Suite: "true"})
	webtest.Exec(t, d, "UPDATE repo_queue_settings SET observed_release_rules = $1, land_rules = $1", rules)
	card := func() string { return holdCardRe.FindString(get(t, srv, "/queue/releases", nil).Body.String()) }
	says := func(control bool, parts ...string) {
		t.Helper()
		got := card()
		for _, part := range parts {
			if !strings.Contains(got, part) {
				t.Errorf("it does not say %q:\n%s", part, got)
			}
		}
		if strings.Contains(got, `name="why"`) != control {
			t.Errorf("the control is there: %v, want %v", !control, control)
		}
	}
	says(false, "Round totals on invoices", "Not known if it landed", "git reported no outcome", "Since <time", "until <time", "wait until it ends, then go in the order they asked", "Stop the queue first.")
	webtest.Exec(t, d, "UPDATE repo_queue_settings SET stopped = true, stopped_at = now()")
	webtest.Exec(t, d, "UPDATE commands SET status = 'running', finished_at = NULL")
	says(false, "while its host may still run it")
	webtest.Exec(t, d, "UPDATE commands SET status = 'succeeded', finished_at = now()")
	says(true, `data-clear="`+lease+`"`, `data-tip="`+tip+`"`, "Only you can do this.")

	// Everyone else.
	key := keyOf(t, srv, "host-1")
	_, token := issueAgentToken(t, srv, key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"tests"}`)
	_, mcp := mintMCP(t, srv)
	other := map[string]string{"Authorization": "Bearer " + otherAccountToken(t, srv, "somebody"), "Content-Type": "application/json"}
	body := clearBody(lease, tip)
	for who, hdr := range map[string]map[string]string{
		"an agent token": {"Authorization": "Bearer " + token, "Content-Type": "application/json"}, "a host": {"Authorization": "Bearer " + key, "Content-Type": "application/json"},
		"an MCP token": {"Authorization": "Bearer " + mcp, "Content-Type": "application/json"}, "another account's token": other, "no one": sameOriginFetch,
	} {
		if rec := call(t, anon(srv), http.MethodPost, "/api/queue/settings", body, hdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
		}
		if rec := call(t, anon(srv), http.MethodGet, "/queue/releases", "", hdr); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), lease) {
			t.Errorf("%s sees the page: %d", who, rec.Code)
		}
	}
	says(true)

	press := func(tip string, want int, says string) {
		t.Helper()
		if rec := call(t, srv, http.MethodPost, "/api/queue/settings", clearBody(lease, tip), sameOriginFetch); rec.Code != want || !strings.Contains(rec.Body.String(), says) {
			t.Errorf("%d %s, want %d with %q", rec.Code, rec.Body, want, says)
		}
	}
	press(strings.Repeat("a1", 20), http.StatusConflict, "The branch moved to")
	down = true
	press(tip, http.StatusConflict, "could not be read")
	down = false
	press(tip, http.StatusOK, "Done.")
	press(tip, http.StatusConflict, "ended already")
	if got := card(); got != "" {
		t.Errorf("it is still shown:\n%s", got)
	}
}

// A landing that goes on, and a worktree's reservation, are shown and cannot be cleared; a lease that ended
// is not shown.
func TestQueueShowsWhoHasTheBranch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change string
		says   string // "": not shown
	}{
		"landing": {"UPDATE repo_land_requests SET status = 'landing', finished_at = NULL", "being checked and pushed"},
		"a worktree": {`WITH q AS (DELETE FROM repo_land_requests) UPDATE repo_land_leases SET worker_run_id = run_id, run_id = NULL, worker_base = repeat('a', 40), worker_head = repeat('b', 40)`,
			"Another worktree waits ten minutes for it"},
		"released": {"UPDATE repo_land_leases SET released_at = now()", ""},
		"expired":  {"UPDATE repo_land_leases SET expires_at = now() - interval '1 second'", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedHeldLand(t, d, h.(*testServer).acct.ID)
			webtest.Exec(t, d, tc.change)
			card := holdCardRe.FindString(queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesLand, Binding: "b1"}))
			if (card != "") != (tc.says != "") || !strings.Contains(card, tc.says) || strings.Contains(card, "data-clear") {
				t.Errorf("it shows:\n%s", card)
			}
		})
	}
}

// Tip reads the default branch when none is named, and an answer that proves nothing is an error.
func TestGitHubTip(t *testing.T) {
	t.Parallel()
	tip, gone := strings.Repeat("d4", 20), strings.Repeat("e5", 20)
	answers := map[string]string{
		"/repos/acme/app":                 `{"default_branch":"trunk"}`,
		"/repos/acme/app/branches/trunk":  `{"commit":{"sha":"` + tip + `"}}`,
		"/repos/acme/app/commits/" + gone: `{"message":"No commit found for SHA: ` + gone + `"}`,
	}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if strings.Contains(r.URL.Path, "/commits/") {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(gh.Close)
	g := PublicGitHub{API: gh.URL}
	if got, err := g.Tip(t.Context(), queueRepo, "", tip); err != nil || got != (workflow.BranchTip{Branch: "trunk", Tip: tip, Contains: true}) {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := g.Tip(t.Context(), queueRepo, "trunk", gone); err != nil || got.Contains || got.Tip != tip {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := g.Tip(t.Context(), queueRepo, "main", tip); err == nil {
		t.Errorf("a branch that is not there: %+v", got)
	}
	answers["/repos/acme/app"] = `{}`
	if got, err := g.Tip(t.Context(), queueRepo, "", tip); err == nil {
		t.Errorf("no default branch: %+v", got)
	}
}

// A landing whose host's answer contradicts itself about the branch says so, not that the branch cannot be read.
func TestQueueHoldOnAContradictoryBranch(t *testing.T) {
	t.Parallel()
	h, q := queueHoldView{}, queueRepoView{}
	h.Status, h.Over, q.Stopped = "uncertain", true, true
	if why := h.waitsFor(q); why != "" {
		t.Fatalf("a branch that is known: %q", why)
	}
	h.OtherBranch = true
	if why := h.CannotClear(q); !strings.Contains(why, "contradicts itself about the branch") {
		t.Fatalf("%q", why)
	}
}
