package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	prodApp    = "aaaaaaaaaaaaaaaaaaaaaaaa"
	prodFailed = "bbbbbbbbbbbbbbbbbbbbbbbb"
	prodBuild  = "cccccccccccccccccccccccc"
	prodOld    = "3333333333333333333333333333333333333333"
	prodTools  = "/srv/example/tools"
)

// prodLab is fixedLab with an app at a deployment provider, and a second bot that clears its rebuilds.
type prodLab struct {
	*fixedLab
	clearer, clearerTurn string
	main, ci, live       string
	health               string // status
	newest, failed       string // of the app's newest deployment before the rebuild
	builds, busy         int
	build                string // the rebuild's status, "" while there is none
	since                time.Time
	denied               bool
}

func newProdLab(t *testing.T) *prodLab {
	t.Helper()
	p := &prodLab{fixedLab: newFixedLab(t), main: fixedCommit, ci: "success", live: prodOld, health: "ok", newest: prodFailed, failed: "failed", builds: 1}
	b, turn := startedBotTurn(t, p.h, "bot-clearer")
	p.clearer, p.clearerTurn = b.ID, turn
	p.setUp = func(f *hostclient.FixedActions) {
		f.Exec, f.ProductionTools = p.exec, prodTools
		f.Health = func(context.Context, string) ([]byte, error) {
			return []byte(fmt.Sprintf(`{"status":%q,"version":%q}`, p.health, p.live)), nil
		}
	}
	if rec := call(t, p.h, http.MethodPost, "/api/bots/bot-clearer/clears", `{"name":"example-app","providerId":"`+prodApp+`","repo":"acme/app","branch":"main",
		"healthUrl":"https://example.com/healthz","claim":"acme/app deploy","watchMinutes":30}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("clears = %d %s", rec.Code, rec.Body)
	}
	return p
}

func (p *prodLab) exec(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	last := args[len(args)-1]
	say := func(v any) ([]byte, []byte, error) {
		b, err := json.Marshal(v)
		return b, nil, err
	}
	switch {
	case name == filepath.Join(prodTools, "coolify-tinker"):
		if got := strings.Join(args, " "); got != "deploy "+prodApp+" --commit "+fixedCommit {
			p.t.Errorf("the provider was told %q", got)
		}
		if p.granted != nil {
			p.granted()
		}
		if p.denied {
			return []byte(`queued deployment ` + prodBuild + ` force_rebuild=false {"status":"skipped","message":"Deployment already queued"}`), nil, nil
		}
		p.writes++
		p.build, p.since = "in_progress", time.Now()
		if p.loses {
			return nil, []byte("connection closed"), errors.New("exit status 255")
		}
		return []byte("application example-app server=example\nqueued deployment " + prodBuild + " force_rebuild=false {}\n"), nil, nil
	case name == filepath.Join(prodTools, "coolify-sql") && strings.Contains(last, "'newest'"):
		return say(map[string]any{"newest": p.newest, "status": p.failed, "commit": fixedCommit, "builds": p.builds, "busy": p.busy})
	case name == filepath.Join(prodTools, "coolify-sql"):
		list := []any{}
		if p.build != "" {
			list = append(list, map[string]any{"id": prodBuild, "status": p.build, "since": p.since.Unix()})
		}
		return say(list)
	case name == "gh" && strings.HasSuffix(last, "/commits/main"):
		return say(map[string]string{"sha": p.main})
	case name == "gh" && strings.Contains(last, "head_sha="):
		status := "completed"
		if p.ci == "" {
			status = "in_progress"
		}
		return say(map[string]any{"total_count": 1, "workflow_runs": []any{map[string]any{"id": 7, "status": status, "conclusion": p.ci}}})
	}
	return p.fixedLab.exec(ctx, stdin, name, args...)
}

const prodRequest = `{"kind":"production_retry","reason":"One unrelated test failed.","production":{"app":"example-app","release":"release-7","commit":"` + fixedCommit + `","deployment":"` + prodFailed + `"}}`
const prodClearance = `{"app":"example-app","release":"release-7","commit":"` + fixedCommit + `","deployment":"` + prodFailed + `","owner":"bot-alpha","reason":"The test is unrelated."}`

func (p *prodLab) clears(body string) (int, string) {
	p.t.Helper()
	rec := call(p.t, anon(p.h), http.MethodPost, "/api/bot-turns/"+p.clearerTurn+"/production-clearances", body, hostJSON(p.key))
	return rec.Code, rec.Body.String()
}

func (p *prodLab) cleared() {
	p.t.Helper()
	if code, raw := p.clears(prodClearance); code != http.StatusOK {
		p.t.Fatalf("clear = %d %s", code, raw)
	}
}

// step has the host carry out its next command.
func (p *prodLab) step() { p.t.Helper(); p.report(p.does(p.next())) }

// The fourth thing that was done in a turn: a failed production build started again.
func TestProductionRetryBuildsOnceAndWatches(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	p.cleared()
	run := p.started(prodRequest)
	p.step()
	if p.writes != 1 || p.action(run, "dispatched_at") == "" {
		t.Fatalf("%d builds started: %s", p.writes, p.action(run, "summary"))
	}
	p.step() // still building
	if p.action(run, "live_at") != "" || p.status(run) != "running" {
		t.Fatal("it is live before the build is over")
	}
	p.build, p.live = "finished", fixedCommit
	p.step()
	if p.action(run, "live_at") == "" || p.action(run, "state") != "granted" {
		t.Fatal("the commit went live and no watch began")
	}
	p.step() // live, and the watch is not over
	if p.action(run, "state") != "granted" || p.status(run) != "running" {
		t.Fatal("the watch ended at once")
	}
	if n := p.scalar(`SELECT count(*)::text FROM workflow_run_claims c JOIN workflow_runs r ON r.id = c.run_id WHERE c.deliverable = 'acme/app deploy' AND r.finished_at IS NULL`); n != "1" {
		t.Errorf("%s live runs hold the deploy claim during the watch", n)
	}
	p.watched(run, time.Minute)
	p.settle(run)
	if p.action(run, "outcome") != "succeeded" || p.status(run) != "succeeded" || p.writes != 1 {
		t.Fatalf("%s, run %s: %s", p.action(run, "outcome"), p.status(run), p.action(run, "summary"))
	}
	wantAll(t, "summary", p.action(run, "summary"), fixedCommit, "whole watch of 30 minutes")
	wantAll(t, "receipt", p.action(run, "receipt"), prodBuild, prodOld)
	if got := p.scalar(`SELECT (used_by_run::text = $1)::text FROM production_clearances`, run); got != "true" {
		t.Error("the clearance does not say which run used it")
	}
	p.wantNoAgent()
	if runs, _ := p.counts(); runs != 1 {
		t.Errorf("%d runs", runs)
	}
	// Asked again, it is that run. The commit is never cleared or built again.
	if code, a, _ := p.ask(prodRequest); code != http.StatusOK || a.RunID != run {
		t.Errorf("asked again = %d %+v", code, a)
	}
	if code, raw := p.clears(prodClearance); code != http.StatusConflict {
		t.Errorf("cleared again = %d %s", code, raw)
	}
}

// watched makes run's watch as old as it has to be, last looked at ago before now, and has the next look see that.
func (p *prodLab) watched(run string, ago time.Duration) {
	p.t.Helper()
	if _, err := p.d.Owner.Exec(p.t.Context(), `UPDATE workflow_fixed_actions SET live_at = now() - interval '31 minutes',
		receipt = receipt || jsonb_build_object('watchedAt', $2::text) WHERE run_id = $1`, run, time.Now().Add(-ago).UTC().Format(time.RFC3339)); err != nil {
		p.t.Fatal(err)
	}
	// The queued look has the times from before: it is lost, and the one after it has these.
	c := p.next()
	p.report(hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed, Error: "the host restarted"})
	if _, err := p.d.Owner.Exec(p.t.Context(), `UPDATE workflow_fixed_actions SET next_look_at = now() - interval '1 second' WHERE run_id = $1`, run); err != nil {
		p.t.Fatal(err)
	}
	if err := p.engine().ReconcileFixedActions(p.t.Context()); err != nil {
		p.t.Fatal(err)
	}
}

func TestProductionRetryNeedsItsClearance(t *testing.T) {
	t.Parallel()
	replace := func(from, to string) string { return strings.Replace(prodClearance, from, to, 1) }
	for name, c := range map[string]struct {
		clearance, sql, says string
	}{
		"none":                  {"", "", "no clearance"},
		"of another release":    {replace("release-7", "release-8"), "", "release-8"},
		"of another deployment": {replace(prodFailed, prodBuild), "", prodBuild},
		"of another commit":     {replace(fixedCommit, prodOld), "", "no clearance"},
		"expired":               {prodClearance, `UPDATE production_clearances SET expires_at = now() - interval '1 second'`, "expired"},
		"for another bot":       {prodClearance, `UPDATE production_clearances SET release_owner_bot_id = cleared_by_bot_id`, "another bot"},
		"by a bot that clears it no more": {prodClearance, `UPDATE production_apps SET clearer_bot_id = (SELECT id FROM bots WHERE slug = 'bot-alpha')`,
			"not given by"},
		"for an app nobody recorded": {prodClearance, `DELETE FROM production_apps`, "not an app"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			if c.clearance != "" {
				if code, raw := p.clears(c.clearance); code != http.StatusOK {
					t.Fatalf("clear = %d %s", code, raw)
				}
			}
			if c.sql != "" {
				if _, err := p.d.Owner.Exec(t.Context(), c.sql); err != nil {
					t.Fatal(err)
				}
			}
			if code, _, raw := p.ask(prodRequest); code != http.StatusForbidden || !strings.Contains(raw, c.says) {
				t.Errorf("ask = %d %s, want 403 saying %q", code, raw, c.says)
			}
			if runs, writes := p.counts(); runs != 0 || writes != 0 {
				t.Errorf("%d runs, %d builds", runs, writes)
			}
		})
	}
}

func TestProductionClearanceIsOnlyTheClearersWord(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	// The release owner cannot clear its own rebuild, and the clearer cannot clear one for itself.
	if rec := call(t, anon(p.h), http.MethodPost, "/api/bot-turns/"+p.turn+"/production-clearances", prodClearance, hostJSON(p.key)); rec.Code != http.StatusForbidden {
		t.Errorf("the release owner clears = %d %s", rec.Code, rec.Body)
	}
	if code, raw := p.clears(strings.Replace(prodClearance, "bot-alpha", "bot-clearer", 1)); code != http.StatusForbidden {
		t.Errorf("the clearer clears for itself = %d %s", code, raw)
	}
	if code, raw := p.clears(strings.Replace(prodClearance, `"reason":"The test is unrelated."`, `"reason":" "`, 1)); code != http.StatusBadRequest {
		t.Errorf("no reason = %d %s", code, raw)
	}
	// Taken back, it counts for nothing.
	p.cleared()
	if code, raw := p.clears(strings.Replace(prodClearance, `"reason"`, `"withdraw":true,"reason"`, 1)); code != http.StatusOK {
		t.Fatalf("withdraw = %d %s", code, raw)
	}
	if code, _, _ := p.ask(prodRequest); code != http.StatusForbidden {
		t.Errorf("ask after it was taken back = %d", code)
	}
	if n := p.scalar(`SELECT count(*)::text FROM audit_events WHERE action IN ('production.clearance', 'production.clearance_withdraw', 'bot.clears_production')`); n != "3" {
		t.Errorf("%s audit records, want 3", n)
	}
	// Taken back after the request, the host is not let act.
	p.cleared()
	run := p.started(prodRequest)
	if code, _ := p.clears(strings.Replace(prodClearance, `"reason"`, `"withdraw":true,"reason"`, 1)); code != http.StatusOK {
		t.Fatal("withdraw")
	}
	p.settle(run)
	if p.writes != 0 || p.action(run, "outcome") != "refused" {
		t.Errorf("%d builds, outcome %s", p.writes, p.action(run, "outcome"))
	}
}

func TestProductionRetryStopsWhenThingsChanged(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(p *prodLab)
		says   string
	}{
		"main moved":           {func(p *prodLab) { p.main = prodOld }, "superseded"},
		"CI is running":        {func(p *prodLab) { p.ci = "" }, "not finished"},
		"CI failed":            {func(p *prodLab) { p.ci = "failure" }, "did not pass"},
		"CI only skipped":      {func(p *prodLab) { p.ci = "skipped" }, "cannot be told"},
		"it is live already":   {func(p *prodLab) { p.live = fixedCommit }, "live already"},
		"production is down":   {func(p *prodLab) { p.health = "down" }, "not healthy"},
		"another deployment":   {func(p *prodLab) { p.newest = prodBuild }, "another one"},
		"it did not fail":      {func(p *prodLab) { p.failed = "finished" }, "has not failed"},
		"it had its one retry": {func(p *prodLab) { p.builds = 2 }, "retry is used"},
		"the queue is busy":    {func(p *prodLab) { p.busy = 1 }, "Busy"},
		"a release is on its way": {func(p *prodLab) {
			p.sql(`INSERT INTO repo_merge_trains (account_id, repo, state, mode, release_phase, base_sha, created_at)
				SELECT account_id, 'github.com/acme/app', 'releasing', 'land', 'watching', repeat('3', 40), now() FROM production_apps`)
		}, "on its way"},
		"a dev box is being set up": {func(p *prodLab) {
			p.sql(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, hard_expires_at)
				SELECT account_id, 'example-box', 'example', 1, 'provisioning', now(), now() + interval '1 day' FROM production_apps`)
		}, "dev box"},
		"the claim is gone": {func(p *prodLab) { p.sql(`DELETE FROM workflow_run_claims`) }, "claim"},
		"no tools here": {func(p *prodLab) {
			with := p.setUp
			p.setUp = func(f *hostclient.FixedActions) { with(f); f.ProductionTools = "" }
		}, "HOST_PRODUCTION_TOOLS"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			p.cleared()
			run := p.started(prodRequest)
			c.change(p)
			p.settle(run)
			if p.writes != 0 || p.action(run, "outcome") != "refused" || !strings.Contains(p.action(run, "summary"), c.says) {
				t.Errorf("%d builds, %s: %s", p.writes, p.action(run, "outcome"), p.action(run, "summary"))
			}
			if p.scalar(`SELECT count(*)::text FROM production_clearances WHERE used_at IS NOT NULL`) != "0" {
				t.Error("a rebuild that never started used the clearance")
			}
		})
	}
}

// A release can start after the rebuild was requested. The host must still be refused
// at grant time, including while a container is checking before it gets a push lease.
func TestProductionRetryRefusesActiveRelease(t *testing.T) {
	t.Parallel()
	for _, train := range []struct{ runtime, phase string }{
		{"container", "checking"}, {"container", "pushing"}, {"container", "uncertain"},
		{"", "assembling"}, {"", "testing"}, {"", "checking"}, {"", "triage"}, {"", "ready"},
		{"host", "reserved"}, {"host", "pushing"}, {"host", "uncertain"}, {"host", "deploying"}, {"host", "watching"},
	} {
		t.Run(strings.TrimPrefix(train.runtime+"-"+train.phase, "-"), func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			p.cleared()
			run := p.started(prodRequest)
			if _, err := p.d.Owner.Exec(t.Context(), `INSERT INTO repo_merge_trains
				(account_id, repo, state, mode, runtime, release_phase, created_at)
				SELECT account_id, 'github.com/acme/app', 'releasing', 'land', $1, $2, now() FROM production_apps`,
				train.runtime, train.phase); err != nil {
				t.Fatal(err)
			}
			p.step()
			if p.writes != 0 || p.action(run, "outcome") != "refused" || !strings.Contains(p.action(run, "summary"), "on its way") {
				t.Errorf("%d builds, %s: %s", p.writes, p.action(run, "outcome"), p.action(run, "summary"))
			}
			if p.scalar(`SELECT count(*)::text FROM production_clearances WHERE used_at IS NOT NULL`) != "0" {
				t.Error("refusal used the clearance")
			}
		})
	}
}

func TestProductionRetryIgnoresInactiveAndUnrelatedTrains(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	p.cleared()
	run := p.started(prodRequest)
	// A stopped train still holds a lane and has state releasing. Shadow plans
	// and an active release of a different repository do not deploy this app.
	p.sql(`INSERT INTO repo_merge_trains (account_id, repo, mode, runtime, state, release_phase, created_at, ended_at)
		SELECT account_id, 'github.com/acme/' || project, mode, runtime, state, phase, now(), ended
		FROM production_apps CROSS JOIN (VALUES
			('app', 'land', 'container', 'superseded', 'closed', now()),
			('app', 'land', 'container', 'failed', 'restarted', now()),
			('app', 'land', '', 'failed', 'blocked', now()),
			('app', 'land', '', 'releasing', 'stopped', NULL),
			('app', 'shadow', '', 'assembling', NULL, NULL),
			('other', 'land', 'container', 'releasing', 'checking', NULL)
		) AS trains(project, mode, runtime, state, phase, ended)`)
	p.step()
	if p.writes != 1 || p.action(run, "dispatched_at") == "" {
		t.Fatalf("%d builds started: %s", p.writes, p.action(run, "summary"))
	}
}

func (p *prodLab) sql(q string) {
	p.t.Helper()
	if _, err := p.d.Owner.Exec(p.t.Context(), q); err != nil {
		p.t.Fatal(err)
	}
}

func TestProductionRetryAndTheDeployClaim(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		owner string // of the live run that holds it
		code  int
	}{
		"the release owner's own run holds it": {"bot-alpha", http.StatusCreated},
		"another bot's run holds it":           {"bot-clearer", http.StatusConflict},
		"the owner's run holds it":             {"", http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			p.cleared()
			holder, _ := p.launch("--input", "Land the release")
			p.sql(`UPDATE workflow_runs SET owner_bot_id = (SELECT id FROM bots WHERE slug = '` + c.owner + `')`)
			p.sql(`INSERT INTO workflow_run_claims (run_id, account_id, deliverable, claimed_at) SELECT id, account_id, 'acme/app deploy', now() FROM workflow_runs`)
			code, a, raw := p.ask(prodRequest)
			if code != c.code {
				t.Fatalf("ask = %d %s", code, raw)
			}
			if code == http.StatusConflict && !strings.Contains(raw, holder) {
				t.Errorf("the refusal does not name the holder: %s", raw)
			}
			if code == http.StatusCreated {
				if n := p.scalar(`SELECT count(*)::text FROM workflow_run_claims WHERE run_id = $1 AND deliverable = 'acme/app deploy'`, a.RunID); n != "1" {
					t.Error("the rebuild's run does not hold the claim too, so it would be free once the other ends")
				}
			}
			if p.writes != 0 {
				t.Errorf("%d builds", p.writes)
			}
		})
	}
}

func TestProductionRetryEndsThatAreNoSuccess(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		play    func(p *prodLab, run string)
		outcome string
		says    string
		writes  int
	}{
		"the build fails": {func(p *prodLab, _ string) { p.step(); p.build = "failed" }, "failed", "The build failed", 1},
		"the provider does not queue it": {func(p *prodLab, _ string) { p.denied = true; p.step() }, "failed",
			"did not queue", 0},
		"the watch fails": {func(p *prodLab, _ string) {
			p.step()
			p.build, p.live = "finished", fixedCommit
			p.step()
			p.health = "down"
		}, "failed", "the watch failed", 1},
		"another version comes during the watch": {func(p *prodLab, _ string) {
			p.step()
			p.build, p.live = "finished", fixedCommit
			p.step()
			p.live = prodOld
		}, "failed", "the watch failed", 1},
		"nobody watched for a while": {func(p *prodLab, run string) {
			p.step()
			p.build, p.live = "finished", fixedCommit
			p.step()
			p.watched(run, 25*time.Minute)
		}, "unknown", "watch is not complete", 1},
		"the answer was lost and the build failed": {func(p *prodLab, _ string) {
			p.loses = true
			p.step()
			p.build = "failed"
		}, "failed", "The build failed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			p.cleared()
			run := p.started(prodRequest)
			c.play(p, run)
			p.settle(run)
			if p.writes != c.writes || p.action(run, "outcome") != c.outcome || p.status(run) != "failed" || !strings.Contains(p.action(run, "summary"), c.says) {
				t.Errorf("%d builds, %s, run %s: %s", p.writes, p.action(run, "outcome"), p.status(run), p.action(run, "summary"))
			}
			if code, a, _ := p.ask(prodRequest); code != http.StatusOK || a.RunID != run {
				t.Errorf("asked again = %d %+v: a commit has one retry", code, a)
			}
		})
	}
}

// The deploy claim is not free while a build or its watch goes on, whoever would cancel the run, and is once they
// have ended. The release owner hears how it ended.
func TestProductionRetryCanceledAfterDispatchKeepsTheDeployClaim(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		watching bool
		end      func(p *prodLab)
		says     string
	}{
		"while it builds":  {false, func(p *prodLab) { p.build = "failed" }, "The build failed"},
		"while it watches": {true, func(p *prodLab) { p.health = "down" }, "the watch failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProdLab(t)
			p.cleared()
			run := p.started(prodRequest)
			p.step()
			if c.watching {
				p.build, p.live = "finished", fixedCommit
				p.step()
			}
			if code, raw := p.cancel(run); code != http.StatusConflict {
				t.Errorf("cancel = %d %s", code, raw)
			}
			claims := p.another()
			if code, msg := claims("acme/app deploy"); code != http.StatusConflict || !strings.Contains(msg, run) || p.action(run, "state") != "granted" {
				t.Errorf("a second claim while it is %s = %d %s", p.action(run, "state"), code, msg)
			}
			c.end(p)
			for p.action(run, "state") != "ended" {
				if cmd := p.host.command(); cmd.Kind == hostclient.FixedActionKind {
					p.report(p.does(cmd))
				}
			}
			if code, msg := claims("acme/app deploy"); code != http.StatusOK {
				t.Errorf("the claim once it ended = %d %s", code, msg)
			}
			if p.writes != 1 || p.status(run) != "failed" {
				t.Errorf("%d builds, the run %s", p.writes, p.status(run))
			}
			wantAll(t, "the wake", p.wokenWith(run), c.says, "Handed back to the release owner")
		})
	}
}

func TestProductionRetryCanceledBeforeTheGrantKeepsTheClearance(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	p.cleared()
	p.canceledBeforeTheGrant(prodRequest)
	if p.scalar(`SELECT count(*)::text FROM production_clearances WHERE used_at IS NOT NULL`) != "0" {
		t.Error("a rebuild that never started used the clearance")
	}
}

// The host dies after it started the build, and gets the command again.
func TestProductionRetryCrashAfterDispatch(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	p.cleared()
	run := p.started(prodRequest)
	c := p.next()
	p.does(c)
	p.newest, p.builds, p.busy = prodBuild, 2, 1 // as the provider now has it
	p.report(p.does(c))
	p.build, p.live = "finished", fixedCommit
	p.step()
	if p.writes != 1 || p.action(run, "live_at") == "" {
		t.Fatalf("%d builds, live at %q: %s", p.writes, p.action(run, "live_at"), p.action(run, "summary"))
	}
	// The app's record is what the watch reads: it stays until that is over.
	if rec := call(t, p.h, http.MethodPost, "/api/bots/bot-clearer/clears", `{"name":"example-app","remove":true}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("removed during a watch = %d %s", rec.Code, rec.Body)
	}
}

// Only through the bot that clears an app is it removed: an answer that it was, and is not, would be believed.
func TestProductionAppIsRemovedThroughItsClearer(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	remove := func(slug string) (int, string) {
		rec := call(t, p.h, http.MethodPost, "/api/bots/"+slug+"/clears", `{"name":"example-app","remove":true}`, sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	if code, raw := remove("bot-alpha"); code != http.StatusConflict || !strings.Contains(raw, "does not clear") {
		t.Errorf("removed through another bot = %d %s", code, raw)
	}
	if n := p.scalar(`SELECT count(*)::text FROM production_apps`); n != "1" {
		t.Fatalf("%s apps, want the one", n)
	}
	if code, raw := remove("bot-clearer"); code != http.StatusOK {
		t.Errorf("removed through its clearer = %d %s", code, raw)
	}
	if n := p.scalar(`SELECT count(*)::text FROM production_apps`); n != "0" {
		t.Errorf("%s apps, want none", n)
	}
	if n := p.scalar(`SELECT count(*)::text FROM audit_events WHERE action = 'bot.clears_production'`); n != "2" {
		t.Errorf("%s audit records, want one for each change", n)
	}
}

func TestProductionRetryFromTheCommandLine(t *testing.T) {
	t.Parallel()
	p := newProdLab(t)
	env := map[string]string{"HOST_SERVER": p.srv.URL, "HOST_KEY_FILE": p.hostKeyFile, "HOME": t.TempDir()}
	cli := func(in string, args ...string) (int, string) {
		var out strings.Builder
		code := cli.BotCLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(in), &out, &out, p.srv.Client())
		return code, out.String()
	}
	if code, out := cli(prodClearance, "runs", "clear", "--turn", p.clearerTurn, "--input", "-"); code != 0 || !strings.Contains(out, "has not started") {
		t.Fatalf("clear: exit %d %s", code, out)
	}
	if code, out := cli(prodRequest, "runs", "action", "--turn", p.turn, "--workflow", p.wf, "--input", "-"); code != 0 || !strings.Contains(out, "with no agent") {
		t.Fatalf("action: exit %d %s", code, out)
	}
	target := strings.Replace(prodRequest, `"app"`, `"target":{"providerId":"`+prodBuild+`"},"app"`, 1)
	if code, _, raw := p.ask(target); code != http.StatusBadRequest {
		t.Errorf("a request that brings its own target = %d %s", code, raw)
	}
}
