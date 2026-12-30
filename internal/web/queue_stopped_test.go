package web

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var releaseCardRe = regexp.MustCompile(`(?s)<section class="card" data-release=.*?</section>`)

func releaseCard(t *testing.T, d dbtest.DB) string {
	t.Helper()
	card := releaseCardRe.FindString(queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesDraining, Binding: "b1"}))
	if card == "" {
		t.Fatal("no release is shown")
	}
	return card
}

// /queue says what is known now of a stopped release that holds its lease, each with when it was read, and
// calls what is missing, old or unread not known. The control is there only when the facts allow it.
func TestQueueSaysWhatIsKnownOfAStoppedRelease(t *testing.T) {
	t.Parallel()
	const (
		has, lacks, unread = "It is at d4d4d4d4d4d4, and has the release.", "It is at d4d4d4d4d4d4, and does not have the release.", "Not known."
		green, notGreen    = "Every job it needs is green.", "Not green."
		over               = "No. The time in which its push could be taken is over."
		blind              = "while the server does not know what the branch has"
	)
	for name, tc := range map[string]struct {
		contains, unit string
		age            time.Duration
		change         string // of the rows, after
		says, not      []string
		clear          bool
	}{
		"CI is green now":      {"pass", "pass", time.Minute, "", []string{has, green, over}, []string{unread, notGreen, "unit:"}, true},
		"CI is still red":      {"pass", "fail", time.Minute, "", []string{has, notGreen, "unit: failed", over}, []string{green, "lint:"}, true},
		"CI has not passed":    {"pass", "waiting", time.Minute, "", []string{has, notGreen, "unit: has not passed"}, []string{green}, true},
		"a job is not known":   {"pass", "unknown", time.Minute, "", []string{has, "Not known for every job.", "unit: not known"}, []string{green, notGreen}, true},
		"CI was never read":    {"pass", "", time.Minute, "", []string{has, unread, "Never read."}, []string{green, notGreen}, true},
		"the branch lost it":   {"fail", "pass", time.Minute, "", []string{lacks, green}, []string{has}, true},
		"history not known":    {"unknown", "pass", time.Minute, "", []string{"Whether it has the release is not known.", blind}, []string{has, lacks}, false},
		"nothing was read":     {"", "", time.Minute, "", []string{unread, "Never read.", blind}, []string{has, green, notGreen}, false},
		"what was read is old": {"pass", "pass", 11 * time.Minute, "", []string{unread, blind}, []string{has, green}, false},
		"it may be on its way": {"pass", "pass", time.Minute, "UPDATE repo_merge_trains SET release_until = now() + interval '20 seconds'",
			[]string{has, "Yes, its push may still be under way.", "while something may still send it"}, []string{over}, false},
		"no end of its push": {"pass", "pass", time.Minute, "UPDATE repo_merge_trains SET release_until = NULL",
			[]string{"Nothing says when its push was over.", "while something may still send it"}, []string{over}, false},
		"the queue runs": {"pass", "pass", time.Minute, "UPDATE repo_queue_settings SET stopped = false, stopped_at = NULL", []string{has, "Stop the queue first."}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "stopped")
			lease := webtest.SeedStoppedLease(t, d, tc.contains, tc.unit, tc.age)
			if tc.change != "" {
				webtest.Exec(t, d, tc.change)
			}
			card := releaseCard(t, d)
			for _, part := range append(tc.says, "Why it stopped: failed deployment check: ci:unit.", "It stopped <time", "The queue stays stopped.",
				"does not mark the release as passed", `data-clear="`+lease+`"`) {
				if !strings.Contains(card, part) {
					t.Errorf("it does not say %q", part)
				}
			}
			for _, part := range tc.not {
				if strings.Contains(card, part) {
					t.Errorf("it says %q", part)
				}
			}
			if got := strings.Contains(card, `name="why"`); got != tc.clear {
				t.Errorf("it can be cleared: %v, want %v", got, tc.clear)
			}
			if tc.clear && !strings.Contains(card, `data-tip="`+webtest.StoppedBranchTip+`"`) {
				t.Error("the control does not have the tip that the page shows")
			}
			if facts := strings.Count(card, "<dt>"); facts != 3 || strings.Count(card, ">Read <time")+strings.Count(card, "Never read.") != facts {
				t.Error("a fact does not say when it was read")
			}
		})
	}
}

// When the branch is not read, the page says the true reason and what to do, and offers no press that the
// server would refuse. Landing that is only switched off is no such reason.
func TestQueueSaysWhyAStoppedReleaseIsNotRead(t *testing.T) {
	t.Parallel()
	need := func(code string) []workflow.ReleaseNeed {
		return []workflow.ReleaseNeed{{Code: code, Text: "Something is missing.", Who: "setup"}}
	}
	const often, setup, host = "It reads the branch every few minutes", "This server is not set up for releases", "Bring a release host back"
	for name, tc := range map[string]struct {
		needs []workflow.ReleaseNeed
		age   time.Duration
		says  string // "": it can be cleared
	}{
		"switched off, and read":        {need("confirm"), time.Minute, ""},
		"switched off, not read yet":    {need("confirm"), time.Hour, often},
		"no server settings":            {need("server_setup"), time.Hour, setup},
		"no server settings since then": {need("server_setup"), time.Minute, setup},
		"no host":                       {need("no_host"), time.Hour, host},
		"no signed connection":          {need("proxy"), time.Hour, host},
		"the host just went away":       {need("no_host"), time.Minute, ""}, // the press says so if it is still away
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "stopped")
			webtest.SeedStoppedLease(t, d, "pass", "pass", tc.age)
			webtest.Exec(t, d, "UPDATE repo_queue_settings SET mode = 'off'")
			card := releaseCardRe.FindString(queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesDraining, Binding: "b1", Needs: tc.needs}))
			for _, reason := range []string{often, setup, host} {
				if got := strings.Contains(card, reason); got != (reason == tc.says) {
					t.Errorf("it says %q: %v", reason, got)
				}
			}
			if got := strings.Contains(card, `name="why"`); got != (tc.says == "") {
				t.Errorf("it can be cleared: %v", got)
			}
		})
	}
}

// The queue's own card says that a release is still watched only when one is: a stopped one waits for the
// owner, and once it is cleared, with the gate off, nothing is watched.
func TestQueueSaysOnlyOfAWatchedReleaseThatItIsWatched(t *testing.T) {
	t.Parallel()
	const watched, waits, before = "still watched to the end", "It is not watched any more, and waits for you", "from before releases were turned off"
	for name, tc := range map[string]struct {
		phase   string
		gate    workflow.ReleaseGate
		cleared bool
		says    string
	}{
		"being watched":     {"watching", workflow.ReleasesDraining, false, watched},
		"being deployed":    {"deploying", workflow.ReleasesDraining, false, watched},
		"not known to land": {"uncertain", workflow.ReleasesDraining, false, watched},
		"stopped":           {"stopped", workflow.ReleasesDraining, false, waits},
		"stopped, cleared":  {"stopped", workflow.ReleasesOff, true, before},
		"passed its watch":  {"closed", workflow.ReleasesOff, false, before},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, tc.phase)
			if tc.phase == "stopped" {
				webtest.SeedStoppedLease(t, d, "pass", "pass", time.Minute)
			}
			if tc.cleared {
				webtest.SeedCleared(t, d, true)
			}
			page := queueAs(t, d, workflow.ReleaseStatus{Gate: tc.gate, Binding: "b1"})
			card := page[strings.Index(page, `<section class="card" data-queue=`):strings.Index(page, `<section class="card" data-release=`)]
			for _, part := range []string{watched, waits, before} {
				if got := strings.Contains(card, part); got != (part == tc.says) {
					t.Errorf("it says %q: %v", part, got)
				}
			}
		})
	}
}

// Only a stopped release that holds its lease has the control: the three phases of the other one do not.
func TestQueueClearsOnlyStoppedReleases(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"pushing", "uncertain", "deploying", "stopped"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, phase)
			webtest.Exec(t, d, "UPDATE repo_merge_trains SET release_until = now() - interval '20 minutes'")
			card := releaseCard(t, d)
			if strings.Contains(card, "data-clear") {
				t.Error("it can be cleared")
			}
			if got := strings.Contains(card, `data-act="resolve"`); got != (phase != "stopped") {
				t.Errorf("it can be resolved: %v", got)
			}
		})
	}
}

// A release that was cleared is not said to be off a branch that has it, nor to have passed its watch.
func TestQueueSaysHowAStoppedReleaseWasCleared(t *testing.T) {
	t.Parallel()
	for landed, says := range map[bool][]string{
		true:  {"Landed, then stopped", "The base branch had it when you cleared it, but it did not pass its watch.", "had the release. CI on its commit was green."},
		false: {"Stopped, not on the branch", "did not have the release. CI on its commit was still red: unit."},
	} {
		t.Run(map[bool]string{true: "on the branch", false: "not on it"}[landed], func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "stopped")
			webtest.SeedStoppedLease(t, d, "pass", "pass", time.Minute)
			webtest.SeedCleared(t, d, landed)
			card := releaseCard(t, d)
			for _, part := range append(says, "Why it stopped: failed deployment check: ci:unit.", "It stopped <time", "By account:owner.", "Reason: the job passed when it ran again", "Cleared by the owner") {
				if !strings.Contains(card, part) {
					t.Errorf("it does not say %q", part)
				}
			}
			for _, part := range []string{"will not land", "passed the watch", "badge green", "✓ Watch", "data-clear=", "Landed, not checked", "Left out"} {
				if strings.Contains(card, part) {
					t.Errorf("it says %q", part)
				}
			}
		})
	}
}

func clearBody(lease, tip string) string {
	b, _ := json.Marshal(map[string]any{"repo": queueRepo, "resolveLease": lease, "observedTip": tip, "sendersDrained": true, "resolution": "another change is on top"})
	return string(b)
}

// No one but the owner's browser reaches the recovery, whatever they send.
func TestClearingAReleaseIsTheOwners(t *testing.T) {
	t.Parallel()
	g, _ := confirmLandingRig(t)
	key := keyOf(t, g.h, "host-1")
	_, token := issueAgentToken(t, g.h, key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"tests"}`)
	_, mcp := mintMCP(t, g.h)
	_, turn, _ := setupBotWithSession(t, g.h, key, "stopper", "stopper", g.wf, []string{"input"}, "7d")
	g.settings(`{"repo":"`+queueRepo+`","stopBotSlugs":["stopper"]}`, http.StatusOK, "Done.")
	body := clearBody("00000000-0000-4000-8000-000000000001", strings.Repeat("d4", 20))
	bearer := func(secret string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + secret, "Content-Type": "application/json"}
	}
	for who, hdr := range map[string]map[string]string{"an agent token": bearer(token), "a host": bearer(key), "an MCP token": bearer(mcp), "no one": sameOriginFetch} {
		if rec := call(t, anon(g.h), http.MethodPost, "/api/queue/settings", body, hdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", who, rec.Code, rec.Body)
		}
	}
	for who, secret := range map[string]string{"an agent token": token, "a host": key} {
		hdr := bearer(secret)
		hdr["Sec-Fetch-Site"] = "same-origin"
		if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", body, hdr); rec.Code != http.StatusForbidden {
			t.Errorf("%s beside a session: %d %s", who, rec.Code, rec.Body)
		}
	}
	if code, said := queuePost(t, g, "host-1", turn, "settings", body); code != http.StatusNotFound {
		t.Errorf("a bot from its turn: %d %s", code, said)
	}
	g.settings(body, http.StatusConflict, "not held here") // the owner gets through, to a lease that is not there
}

// The whole way, with a signed host: a later commit stops the watch, the host reads the branch again, the
// page shows it, and the owner's press clears the release once.
func TestReleaseStoppedAndCleared(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.release()
	g.phase("deploying")
	dir := t.TempDir()
	e2eGit(t, dir, "clone", "-q", g.forge.remote, ".")
	e2eGit(t, dir, "commit", "--allow-empty", "-qm", "later")
	e2eGit(t, dir, "push", "-q", "origin", "HEAD:main")
	g.phase("stopped")
	g.exec("UPDATE repo_merge_trains SET release_until = now() - interval '2 minutes'")
	g.exec("UPDATE commands SET expires_at = now() - interval '2 minutes' WHERE args->>'op' = 'push'")
	g.until("the branch is read again", func() bool {
		g.tick()
		return g.one("SELECT coalesce(release_samples->'now:contains'->>'Result', '') FROM repo_merge_trains") == "pass"
	})
	tip, lease := g.forge.main(), g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL")
	card := releaseCardRe.FindString(get(t, g.h, "/queue/releases", nil).Body.String())
	for _, part := range []string{`data-clear="` + lease + `"`, `data-tip="` + tip + `"`, `name="why"`, "and has the release.", "checks: has not passed"} {
		if !strings.Contains(card, part) {
			t.Errorf("the page does not say %q", part)
		}
	}
	press := func(tip string, want int, says string) {
		t.Helper()
		if rec := g.browser("/api/queue/settings", clearBody(lease, tip)); rec.Code != want || !strings.Contains(rec.Body.String(), says) {
			t.Errorf("%d %s, want %d with %q", rec.Code, rec.Body, want, says)
		}
	}
	host := map[string]string{"Authorization": "Bearer " + g.hostKey, "Content-Type": "application/json"}
	if rec := call(t, anon(g.h), http.MethodPost, "/api/queue/settings", clearBody(lease, tip), host); rec.Code != http.StatusForbidden {
		t.Errorf("a host: %d", rec.Code)
	}
	press(g.base, http.StatusConflict, "The branch moved to")
	if n := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"); n != "1" {
		t.Fatal("a refusal released it")
	}
	press(tip, http.StatusOK, "Done.")
	press(tip, http.StatusConflict, "cleared already")
	if got := g.one(`SELECT concat_ws(' ', t.release_phase, s.stopped, l.released_at IS NOT NULL, q.status, v.status) FROM repo_merge_trains t
			JOIN repo_queue_settings s USING (account_id, repo) JOIN repo_land_leases l ON l.id = t.release_lease
			JOIN repo_land_requests q ON q.train_id = t.id JOIN repo_deploy_verifications v ON v.land_request_id = q.id`); got != "closed t t failed failed" {
		t.Errorf("it is %s", got)
	}
	card = releaseCardRe.FindString(get(t, g.h, "/queue/releases", nil).Body.String())
	if !strings.Contains(card, "Landed, then stopped") || strings.Contains(card, "will not land") || strings.Contains(card, "passed the watch") {
		t.Errorf("the page says %s", card)
	}
	if _, pushes := g.forge.counts(); pushes != 1 || g.forge.main() != tip {
		t.Errorf("%d pushes", pushes)
	}
}
