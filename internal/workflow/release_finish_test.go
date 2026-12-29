package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// ciAttempt is an attempt of a CI job on a commit, "" for the delivered one.
type ciAttempt struct{ commit, name, status, conclusion string }

func green() []ciAttempt {
	return []ciAttempt{{name: "checks", status: "completed", conclusion: "success"}}
}

// finishRig is a release that was delivered, and what the server reads of it when its run finishes. The
// branch is the rig's own repository, and CI is read by the reader that release hosts have.
type finishRig struct {
	*releaseRig
	id, landed string
	attempts   []ciAttempt   // in the order they were made
	ciStatus   int           // of the answer, 0 for 200
	ciMore     int           // attempts that the answer counts and does not show
	ciAge      time.Duration // how old its answer is
	live       string
	liveErr    error
	branchErr  error
	during     func() // after everything was read
	reads      int
}

// deliveredRig has its release delivered, on a branch where all is well with it.
func deliveredRig(t *testing.T, folder string) *finishRig {
	t.Helper()
	g := &finishRig{releaseRig: releaseFixture(t, "true"), attempts: green()}
	g.id = g.add(folder, "one", "new")
	g.hand(g.id)
	g.until("deploying")
	g.landed = g.one("SELECT landed_sha FROM repo_land_requests")
	g.live = g.landed
	return g
}

// stoppedOnCI has the release stop as a CI job failed, and the run's live check recorded after that.
func stoppedOnCI(t *testing.T) *finishRig {
	t.Helper()
	g := deliveredRig(t, "first")
	g.stopOnCI()
	g.liveCheck()
	return g
}

func (g *finishRig) stopOnCI() {
	g.t.Helper()
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "ci:") {
			return sha, "fail"
		}
		return sha, "waiting"
	}
	g.until("stopped")
	g.now = g.now.Add(5 * time.Minute)
	if got := g.one("SELECT q.detail||'; '||v.detail FROM repo_land_requests q JOIN repo_deploy_verifications v ON v.land_request_id=q.id"); got != "failed deployment check: ci:checks; failed deployment check: ci:checks" {
		g.t.Fatalf("it stopped for %q", got)
	}
}

func (g *finishRig) commits() *FinishReport {
	return &FinishReport{Unlanded: runner.Unlanded{BaseRef: "origin/stable", Head: g.landed, Landed: []string{g.landed}}}
}

func (g *finishRig) liveCheck() {
	g.t.Helper()
	if _, err := g.engine().RecordLiveCheck(g.t.Context(), "builder", g.id, LiveCheck{Done: "it works", Finish: g.commits()}); err != nil {
		g.t.Fatal(err)
	}
}

// idleTransactions names the transactions that are open and wait for their client.
const idleTransactions = `SELECT ARRAY(SELECT pid||' '||xact_start FROM pg_stat_activity
 WHERE datname=current_database() AND pid<>pg_backend_pid() AND state LIKE 'idle in transaction%')::text`

// reader is an engine that can read what became of the release. No transaction is open while it reads.
func (g *finishRig) reader() *Engine {
	g.t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(g.checkRuns))
	g.t.Cleanup(srv.Close)
	e := g.engine()
	e.Now = func() time.Time { return g.now }
	read := func() {
		g.reads++
		// Other work of the server goes on beside a read, and has short transactions of its own. One that
		// the reader has stays open for as long as it reads, so wait for those of now to end.
		open := g.one(idleTransactions)
		for deadline := time.Now().Add(10 * time.Second); open != "{}"; time.Sleep(5 * time.Millisecond) {
			if open = g.one("SELECT ARRAY(SELECT unnest($1::text[]) INTERSECT SELECT unnest(("+idleTransactions+")::text[]))::text", open); open != "{}" && time.Now().After(deadline) {
				g.t.Errorf("transactions %s are open while the server reads", open)
				return
			}
		}
	}
	e.Delivery = DeliveryReads{
		Branch: func(_ context.Context, repo, branch, base, commit string) (BranchReading, error) {
			read()
			if repo != g.k.repo || branch != "stable" || base != g.base || commit != g.landed {
				g.t.Errorf("asked of %s %s %s..%s", repo, branch, base, commit)
			}
			return g.branch(base, commit), g.branchErr
		},
		CI: func(repo string) func(context.Context, string, string) (hostclient.TrainObservation, error) {
			read()
			if repo != g.k.repo {
				g.t.Errorf("CI of %s", repo)
			}
			return hostclient.ReleaseChecks(hostclient.ReleaseCheckOptions{Repo: "github.com/acme/app", API: srv.URL, Now: func() time.Time { return g.now.Add(-g.ciAge) }})
		},
		Live: func(_ context.Context, health string) (string, error) {
			read()
			if health != "app" {
				g.t.Errorf("health of %s", health)
			}
			if g.during != nil {
				g.during()
			}
			return g.live, g.liveErr
		},
	}
	return e
}

// checkRuns is GitHub's list of a commit's check runs: with filter=latest, the newest of each name.
func (g *finishRig) checkRuns(w http.ResponseWriter, r *http.Request) {
	if g.ciStatus != 0 {
		w.WriteHeader(g.ciStatus)
		return
	}
	runs := []map[string]string{}
	for _, a := range g.attempts {
		if a.commit == "" {
			a.commit = g.landed
		}
		if r.URL.Path != "/repos/acme/app/commits/"+a.commit+"/check-runs" {
			continue
		}
		if r.URL.Query().Get("filter") == "latest" {
			runs = slices.DeleteFunc(runs, func(old map[string]string) bool { return old["name"] == a.name })
		}
		runs = append(runs, map[string]string{"name": a.name, "head_sha": a.commit, "status": a.status, "conclusion": a.conclusion})
	}
	total := len(runs) + g.ciMore
	if r.URL.Query().Get("page") != "1" {
		runs = runs[:0]
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"total_count": total, "check_runs": runs})
}

func (g *finishRig) branch(base, commit string) BranchReading {
	g.t.Helper()
	remote := g.a.host.Remote
	b := BranchReading{Tip: g.tip()}
	b.Contains = slices.Contains(strings.Fields(g.git(remote, "rev-list", b.Tip)), commit)
	if !b.Contains {
		return b
	}
	between := func(from, to string) (all []BranchCommit) {
		for _, one := range strings.Split(g.git(remote, "log", "--format=%H%x00%P%x00%B%x01", from+".."+to), "\x01") {
			if part := strings.SplitN(strings.TrimSpace(one), "\x00", 3); len(part) == 3 {
				all = append(all, BranchCommit{SHA: part[0], Parents: strings.Fields(part[1]), Message: part[2]})
			}
		}
		return all
	}
	files := func(at string) map[string]string {
		found := map[string]string{}
		for _, line := range strings.Split(g.git(remote, "ls-tree", "-r", at), "\n") {
			what, path, _ := strings.Cut(line, "\t")
			found[path] = what
		}
		return found
	}
	b.Own, b.Since = between(base, commit), between(commit, b.Tip)
	if len(b.Since) > 0 {
		b.Before, b.After, b.Now = files(base), files(commit), files(b.Tip)
	}
	return b
}

// later changes the branch by an ordinary push, and gives its tip.
func (g *finishRig) later(change func(dir string)) string {
	g.t.Helper()
	dir := g.t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	change(dir)
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	return g.tip()
}

func (g *finishRig) commit(name, body, message string) func(string) {
	return func(dir string) {
		putReleaseFile(g.t, dir, name, body)
		g.git(dir, "add", ".")
		g.git(dir, "commit", "-qm", message)
	}
}

func (g *finishRig) move(e *Engine, m Move) (string, error) {
	return e.MoveRun(WithCallerAgentID(g.t.Context(), "operator"), "builder", g.id, m)
}

func (g *finishRig) next() error {
	_, err := g.move(g.reader(), Move{Move: "next", Finish: g.commits()})
	return err
}

// The release, its lease, the queue and what it says of the change, but for what a run was last told and
// what the server read of a stopped release since (now:, for /queue).
const releaseRecords = `SELECT concat_ws(E'\n',(SELECT string_agg((to_jsonb(t)||jsonb_build_object('release_samples',
	(SELECT jsonb_object_agg(key,value) FROM jsonb_each(t.release_samples) WHERE NOT starts_with(key,'now:'))))::text,';' ORDER BY id) FROM repo_merge_trains t),(SELECT string_agg((to_jsonb(q)-'release_told')::text,';' ORDER BY id) FROM repo_land_requests q),
	(SELECT string_agg(to_jsonb(v)::text,';' ORDER BY id) FROM repo_deploy_verifications v),(SELECT string_agg(to_jsonb(l)::text,';' ORDER BY id) FROM repo_land_leases l),
	(SELECT string_agg(to_jsonb(s)::text,';') FROM repo_queue_settings s),(SELECT count(*) FROM repo_queue_events),(SELECT count(*) FROM repo_merge_train_steps),(SELECT count(*) FROM commands),
	(SELECT count(*) FROM workflow_run_events WHERE kind IN ('landed','land_landed','deploy_verified','deploy_failed','signoff_approved')))`

const finishEvents = "SELECT count(*)::text FROM workflow_run_events WHERE kind='finished_after_failed_release'"

func (g *finishRig) standing() string {
	g.t.Helper()
	return g.one("SELECT status||' '||step FROM workflow_runs WHERE id=$1", g.id)
}

func (g *finishRig) clearRelease() {
	g.t.Helper()
	if err := g.engine().StopQueue(g.t.Context(), releaseOwner(), g.k.repo, true, "review"); err != nil {
		g.t.Fatal(err)
	}
	c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL"), ObservedTip: g.tip(), SendersDrained: true, Resolution: "looked at the deployment"}
	if err := g.engine().SetQueue(g.t.Context(), releaseOwner(), c); err != nil {
		g.t.Fatal(err)
	}
}

func (g *finishRig) autoClearRelease() {
	g.t.Helper()
	g.now = g.now.Add(4 * time.Minute)
	if err := g.reader().ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	g.waitWorker()
	if got := g.one("SELECT concat_ws(' ',release_phase,(SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL), (SELECT stopped FROM repo_queue_settings)) FROM repo_merge_trains"); got != "closed 0 f" {
		g.t.Fatalf("expected auto-clear via DeliveryReads, got %s", got)
	}
}

// A run finishes on what the server reads now, once, and the release's record stays as it was.
func TestFinishAfterAReleaseThatStoppedOnCI(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*finishRig){
		"the commit itself is live": func(*finishRig) {},
		"the owner cleared it":      func(g *finishRig) { g.clearRelease() },
		"auto-cleared when green":   func(g *finishRig) { g.autoClearRelease() },
		"a newer version is live":   func(g *finishRig) { g.live = g.later(g.commit("two", "2", "another change")) },
		"the branch went on past the live version": func(g *finishRig) {
			g.live = g.later(g.commit("two", "2", "another change"))
			g.later(g.commit("three", "3", "one more"))
		},
		"a merge that has it is live": func(g *finishRig) {
			g.live = g.later(func(dir string) {
				g.git(dir, "checkout", "-q", "-b", "side", g.base)
				g.commit("two", "2", "a side branch")(dir)
				g.git(dir, "checkout", "-q", "stable")
				g.git(dir, "merge", "-q", "--no-ff", "-m", "merge the side branch", "side")
			})
		},
		"another change was reverted": func(g *finishRig) {
			g.live = g.later(func(dir string) {
				g.commit("two", "2", "another change")(dir)
				g.git(dir, "revert", "--no-edit", "HEAD")
			})
		},
		"its file changed again": func(g *finishRig) { g.live = g.later(g.commit("one", "newer", "go on with it")) },
		"a second attempt passed": func(g *finishRig) {
			g.attempts = []ciAttempt{{name: "checks", status: "completed", conclusion: "failure"}, {name: "checks", status: "completed", conclusion: "success"}}
		},
		"a reading since the stop failed": func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_samples=release_samples||jsonb_build_object('now:contains',jsonb_build_object('Head',$1::text,'Result','fail','At',$2::timestamptz))`, g.landed, g.now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := stoppedOnCI(t)
			set(g)
			before, tip := g.one(releaseRecords), g.tip()
			if err := g.next(); err != nil {
				t.Fatal(err)
			}
			if got := g.standing(); got != "succeeded 1" {
				t.Errorf("the run is %s", got)
			}
			if after := g.one(releaseRecords); after != before || g.tip() != tip {
				t.Errorf("finishing changed\n%s\nto\n%s", before, after)
			}
			text := g.one("SELECT string_agg(text,'|') FROM workflow_run_events WHERE kind='finished_after_failed_release' AND step=1")
			for _, part := range []string{"failed deployment check: ci:checks", "stays failed", g.landed, "stable, which was at " + tip, "live version " + g.live, "checks.",
				g.now.Format(time.RFC3339), g.one(`SELECT to_char(finished_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM repo_land_requests`)} {
				if strings.Count(text, part) == 0 {
					t.Errorf("the record %q does not say %q", text, part)
				}
			}
			if strings.Contains(text, "verified") || strings.Contains(text, "clean") {
				t.Errorf("the record %q calls the release good", text)
			}
			// Once more: the run is over, and nothing is read or recorded again.
			events, reads := g.one("SELECT count(*)::text FROM workflow_run_events"), g.reads
			if err := g.next(); err == nil || !strings.Contains(err.Error(), "This run is over") {
				t.Errorf("a second finish: %v", err)
			}
			if g.one("SELECT count(*)::text FROM workflow_run_events") != events || g.one(finishEvents) != "1" || g.reads != reads || g.one(releaseRecords) != before {
				t.Error("a second finish did something")
			}
		})
	}
}

// Each condition refuses by itself, says which it is, and changes nothing.
func TestFinishAfterAFailedReleaseRefuses(t *testing.T) {
	t.Parallel()
	stop := func(why string) func(*finishRig) {
		return func(g *finishRig) {
			g.exec("UPDATE repo_land_requests SET detail=$1", why)
			g.exec("UPDATE repo_deploy_verifications SET detail=$1", why)
		}
	}
	sample := func(name, result string) func(*finishRig) {
		return func(g *finishRig) {
			g.exec("UPDATE repo_merge_trains SET release_samples=jsonb_set(release_samples,ARRAY[$1,'Result'],to_jsonb($2::text))", name, result)
		}
	}
	ci := func(attempts ...ciAttempt) func(*finishRig) { return func(g *finishRig) { g.attempts = attempts } }
	const past, open = "completed", "in_progress"
	for name, tc := range map[string]struct {
		set  func(*finishRig)
		want string
	}{
		"not on the branch":           {func(g *finishRig) { g.git(g.a.host.Remote, "update-ref", "refs/heads/stable", g.base) }, "is not on stable"},
		"the branch cannot be read":   {func(g *finishRig) { g.branchErr = errors.New("no answer") }, "the branch stable could not be read"},
		"the server can read nothing": {nil, "cannot read the branch"},

		"git revert": {func(g *finishRig) { g.live = g.later(func(dir string) { g.git(dir, "revert", "--no-edit", g.landed) }) }, "reverts"},
		"git revert, and its file changed after": {func(g *finishRig) {
			g.live = g.later(func(dir string) {
				g.git(dir, "revert", "--no-edit", g.landed)
				g.commit("one", "something else", "start over")(dir)
			})
		}, "reverts"},
		"reverted and put back": {func(g *finishRig) {
			g.live = g.later(func(dir string) {
				g.git(dir, "revert", "--no-edit", g.landed)
				g.git(dir, "revert", "--no-edit", "HEAD")
			})
		}, "reverts"},
		"reverted by title alone": {func(g *finishRig) {
			g.live = g.later(g.commit("one", "something else", `Revert "change" (#12)`))
		}, "reverts"},
		"the land service's revert": {func(g *finishRig) {
			// As the runner makes it (runner/verify.go): the tree that was there before.
			g.live = g.later(func(dir string) {
				g.git(dir, "read-tree", "-u", "--reset", g.base)
				g.git(dir, "commit", "-qm", "Revert "+g.base[:12]+".."+g.landed[:12]+": the deploy failed its verification")
			})
		}, "reverts"},
		"the merge queue's take-back": {func(g *finishRig) {
			// As the queue makes it (runner/queue_inverse.go): its message names nothing.
			g.live = g.later(func(dir string) {
				g.git(dir, "revert", "-n", g.landed)
				g.git(dir, "commit", "-qm", "Revert approved change")
			})
		}, "does not say of what"},
		"taken back without a word of it": {func(g *finishRig) {
			g.live = g.later(func(dir string) {
				g.git(dir, "rm", "-q", "one")
				g.git(dir, "commit", "-qm", "tidy up")
			})
		}, "one is again as it was"},
		"the land service recorded a revert": {func(g *finishRig) { g.exec("UPDATE repo_deploy_verifications SET revert_sha=$1", g.base) }, "took it back"},

		"the version before it is live": {func(g *finishRig) { g.live = g.base }, "does not have"},
		"an unknown version is live":    {func(g *finishRig) { g.live = strings.Repeat("e", 40) }, "does not have"},
		"a side branch without it is live": {func(g *finishRig) {
			g.later(func(dir string) {
				g.git(dir, "checkout", "-q", "-b", "side", g.base)
				g.commit("two", "2", "a side branch")(dir)
				g.live = g.git(dir, "rev-parse", "HEAD")
				g.git(dir, "checkout", "-q", "stable")
				g.git(dir, "merge", "-q", "--no-ff", "-m", "merge the side branch", "side")
			})
		}, "does not have"},
		"the live version is unhealthy": {func(g *finishRig) { g.liveErr = errors.New("database unreachable") }, "not healthy"},
		"the live version is no commit": {func(g *finishRig) { g.live = "dev" }, "not healthy, or could not be read"},

		"CI is red":                   {ci(ciAttempt{"", "checks", past, "failure"}), "is red"},
		"CI goes on":                  {ci(ciAttempt{"", "checks", open, ""}), "is not green"},
		"no such CI job":              {ci(ciAttempt{"", "other", past, "success"}), "is not green"},
		"CI was skipped":              {ci(ciAttempt{"", "checks", past, "skipped"}), "is not green"},
		"CI was canceled":             {ci(ciAttempt{"", "checks", past, "cancelled"}), "is not green"},
		"green before it was red":     {ci(ciAttempt{"", "checks", past, "success"}, ciAttempt{"", "checks", past, "failure"}), "is red"},
		"green, and it runs again":    {ci(ciAttempt{"", "checks", past, "success"}, ciAttempt{"", "checks", open, ""}), "is not green"},
		"green on another commit":     {ci(ciAttempt{strings.Repeat("a", 40), "checks", past, "success"}), "is not green"},
		"the CI list is cut short":    {func(g *finishRig) { g.ciMore = 1 }, "could not be read"},
		"the CI answer is an old one": {func(g *finishRig) { g.ciAge = time.Minute }, "is not a new one"},
		"CI cannot be read":           {func(g *finishRig) { g.ciStatus = http.StatusForbidden }, "could not be read"},

		"it stopped on health":           {stop("failed deployment check: health:app"), "did not stop on a CI job"},
		"it stopped on a rollback":       {stop("deployment changed or rollback detected, review required"), "did not stop on a CI job"},
		"it stopped as the branch moved": {stop("The release was delivered at aaaaaaaaaaaa, and a later commit, bbbbbbbbbbbb, reached the branch before its watch ended"), "did not stop on a CI job"},
		"it stopped incomplete":          {stop("incomplete release or changed deployment checks"), "did not stop on a CI job"},
		"its owner settled the push":     {stop("resolved by owner: commit aaaaaaaaaaaa is on stable. Nobody watched the deployment: check it yourself"), "did not stop on a CI job"},
		"two reasons":                    {func(g *finishRig) { g.exec("UPDATE repo_deploy_verifications SET detail='another reason'") }, "did not stop on a CI job"},
		"another check failed too":       {sample("post:smoke", "fail"), "failed post:smoke too"},
		"health failed too":              {sample("health:app", "fail"), "failed health:app too"},
		"CI did not fail in its look":    {sample("ci:checks", "waiting"), "no failed result"},
		"a check has no result":          {func(g *finishRig) { g.exec("UPDATE repo_merge_trains SET release_samples=release_samples-'bot:job'") }, "no result of bot:job"},
		"its rules ask for another job": {func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(release_build,'{Rules,CI}','["checks","lint"]')`)
		}, "did not watch ci:lint"},
		"it watched no CI job": {func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(jsonb_set(release_build,'{Rules,CI}','[]'),'{Post}','[]')`)
		}, "watched no CI job"},
		"it watched all but CI": {func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(jsonb_set(release_build,'{Rules,CI}','[]'),'{Post}',(release_build->'Post')-'ci:checks')`)
		}, "watched no CI job"},
		"it watched another job, which is green": {func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(jsonb_set(release_build,'{Rules,CI}','["lint"]'),'{Post}',(release_build->'Post')-'ci:checks'||'["ci:lint"]'::jsonb),
				release_samples=release_samples||jsonb_build_object('ci:lint',jsonb_set(release_samples->'ci:checks','{Result}','"pass"'))`)
			g.attempts = append(g.attempts, ciAttempt{"", "lint", past, "success"})
		}, "did not watch ci:checks, which it stopped on"},
		"the run is not in the release": {func(g *finishRig) {
			g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(release_build,'{Train,items,0,runId}','"other"')`)
		}, "do not fit together"},

		"the delivery changed meanwhile": {func(g *finishRig) {
			g.during = func() { g.exec("UPDATE repo_land_requests SET detail=detail||'.'") }
		}, "changed while it was read"},
		"its samples changed meanwhile": {func(g *finishRig) { g.during = func() { sample("post:smoke", "fail")(g) } }, "changed while it was read"},
		"reading took too long": {func(g *finishRig) {
			g.during = func() { g.now = g.now.Add(2 * time.Minute) }
		}, "too old"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := stoppedOnCI(t)
			e := g.reader()
			if tc.set == nil {
				e.Delivery = DeliveryReads{}
			} else {
				tc.set(g)
			}
			before, run := g.one(releaseRecords), g.standing()
			events := g.one("SELECT count(*)::text FROM workflow_run_events")
			_, err := g.move(e, Move{Move: "next", Finish: g.commits()})
			var no *Refusal
			if !errors.As(err, &no) || !no.Conflict || !strings.Contains(no.Msg, "Train deployment failed verification: ") || !strings.Contains(no.Msg, tc.want) {
				t.Errorf("refused with %v, want %q", err, tc.want)
			}
			// What may be over later says to wait: a run that tries on and on uses up GitHub's calls.
			for _, later := range []string{"could not be read", "not healthy", "is not green", "does not have", "not a new one", "while it was read", "too old"} {
				if err != nil && strings.Contains(tc.want, later) && !strings.Contains(err.Error(), "Wait a while before you try again") {
					t.Errorf("%v does not say to wait", err)
				}
			}
			if got := g.standing(); got != run || run != "running 1" || g.one("SELECT count(*)::text FROM workflow_run_events") != events {
				t.Errorf("the run was %s and is %s", run, got)
			}
			if after := g.one(releaseRecords); g.during == nil && after != before {
				t.Errorf("a refusal changed\n%s\nto\n%s", before, after)
			}
		})
	}
}

// A land step that is not the last one is left for the next step. A run that went on while the server read,
// as when two agents finish it at once, is not moved once more.
func TestFinishAfterAFailedReleaseMovesOneStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		meanwhile          string
		standing, finishes string
	}{
		"alone":                          {"", "running 2", "1"},
		"it went on meanwhile":           {"UPDATE workflow_runs SET step=2", "running 2", "0"},
		"it went back meanwhile":         {"UPDATE workflow_runs SET step=0", "running 0", "0"},
		"another change is approved now": {"INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at) SELECT 1,run_id,0,repeat('a',40),base,now(),now() FROM signoff_changes", "running 1", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := stoppedOnCI(t)
			g.exec(`UPDATE workflow_versions SET definition='{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"},{"id":"after","kind":"step"}]}'`)
			if tc.meanwhile != "" {
				g.during = func() { g.exec(tc.meanwhile) }
			}
			err := g.next()
			if (err == nil) != (tc.meanwhile == "") || err != nil && !strings.Contains(err.Error(), "changed while it was read") {
				t.Errorf("answered %v", err)
			}
			if g.standing() != tc.standing || g.one(finishEvents) != tc.finishes {
				t.Errorf("the run is %s", g.standing())
			}
		})
	}
}

// Only a finish is allowed on what the server reads. Everything else is as before.
func TestOtherMovesAfterAFailedRelease(t *testing.T) {
	t.Parallel()
	g := stoppedOnCI(t)
	before := g.one(releaseRecords)
	for _, move := range []string{"skip", "done"} {
		if _, err := g.move(g.reader(), Move{Move: move, Why: "it is live", Finish: g.commits()}); err == nil || !strings.Contains(err.Error(), "failed verification") {
			t.Errorf("%s: %v", move, err)
		}
	}
	if g.reads != 0 || g.one(releaseRecords) != before {
		t.Errorf("skip/done read %d times or changed records", g.reads)
	}
	if msg, err := g.move(g.reader(), Move{Move: "land"}); err != nil || !strings.Contains(msg, "failed verification") {
		t.Errorf("land: %q %v", msg, err)
	}
	g.waitWorker() // it has the server look at the queue (which auto-clears the CI-only release once green)
	if err := g.ask(g.id); err == nil {
		t.Error("handed over again")
	}
	if g.one(finishEvents) != "0" || g.standing() != "running 1" {
		t.Errorf("they finished the run: %s", g.standing())
	}
	if got := g.one("SELECT release_phase FROM repo_merge_trains"); got != "closed" {
		t.Errorf("expected background lookAtStopped to auto-clear green CI-only release, got %s", got)
	}
	readsAfterLand := g.reads
	if _, err := g.move(g.reader(), Move{Move: "back", Step: "sign", Why: "look at it again"}); err != nil {
		t.Errorf("back: %v", err)
	}
	if g.standing() != "running 0" || g.reads != readsAfterLand {
		t.Errorf("after back it is %s (reads %d -> %d)", g.standing(), readsAfterLand, g.reads)
	}
}

// A release that is in progress, or passed, is asked nothing about.
func TestFinishReadsOnlyAfterAFailedRelease(t *testing.T) {
	t.Parallel()
	g := deliveredRig(t, "first")
	if err := g.next(); err == nil || !strings.Contains(err.Error(), "verifying the train deployment") {
		t.Errorf("in progress: %v", err)
	}
	g.until("watching")
	g.watchTicks()
	if got := g.one("SELECT status FROM repo_deploy_verifications"); got != "verified" {
		t.Fatalf("the release is %s", got)
	}
	g.now = g.now.Add(time.Minute)
	g.liveCheck()
	if err := g.next(); err != nil {
		t.Errorf("after it passed: %v", err)
	}
	if g.reads != 0 || g.one(finishEvents) != "0" || g.standing() != "succeeded 1" {
		t.Errorf("it read %d times, and the run is %s", g.reads, g.standing())
	}
}

// A V2 run is held to the same, and its live check has to be from after the release stopped. The server
// takes the delivery it finishes on for the work of its checkout, which may not have fetched since.
func TestFinishAfterAFailedReleaseV2(t *testing.T) {
	t.Parallel()
	g := deliveredRig(t, "container")
	g.stopOnCI()
	next := func(head string) error {
		ctx := WithRunnerReport(WithCallerAgentID(t.Context(), "operator"), RunnerReport{Head: head, Ahead: 1, HasDelivery: true, HasAgents: true})
		_, err := g.reader().MoveRun(ctx, "builder", g.id, Move{Move: "next"})
		return err
	}
	if err := next(g.heads[g.id]); err == nil || !strings.Contains(err.Error(), "live check") {
		t.Errorf("without a live check: %v", err)
	}
	if g.one(finishEvents) != "0" || g.standing() != "running 1" {
		t.Error("a refusal was recorded as a finish")
	}
	g.liveCheck()
	if err := next(strings.Repeat("f", 40)); err == nil || !strings.Contains(err.Error(), "not delivered") {
		t.Errorf("with a later commit in its checkout: %v", err)
	}
	if err := next(g.heads[g.id]); err != nil {
		t.Fatal(err)
	}
	if g.one(finishEvents) != "1" || g.standing() != "succeeded 1" {
		t.Errorf("the run is %s", g.standing())
	}
}
