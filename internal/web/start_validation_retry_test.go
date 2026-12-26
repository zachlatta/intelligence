package web

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// depRunError reads the error a run shows: the start-check wait, or why it failed.
func depRunError(t *testing.T, d dbtest.DB, runID string) string {
	t.Helper()
	var s string
	if err := d.Owner.QueryRow(t.Context(), "SELECT error FROM workflow_runs WHERE id = $1", runID).Scan(&s); err != nil {
		t.Fatalf("query error %s: %v", runID, err)
	}
	return s
}

// depHostOnline marks host-1 online (streaming, just seen) with a connected Paseo daemon, as a
// host reporting live is.
func depHostOnline(t *testing.T, d dbtest.DB) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = now(), connected = true WHERE name = 'host-1'"); err != nil {
		t.Fatal(err)
	}
}

// tickQueue runs the queue worker (which releases dependent runs) every 30 seconds of clock until
// it reaches until.
func tickQueue(t *testing.T, eng *workflow.Engine, clock *fakeClock, until time.Time) {
	t.Helper()
	for clock.Now().Before(until) {
		clock.Add(min(30*time.Second, until.Sub(clock.Now())))
		if err := eng.StartQueued(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// startValidationChain starts, on the dependency fixture's host-1 (a fixed-project workflow in
// /w/app), an upstream run, a run that depends on it and a run that depends on that one. host-1
// then reports no repositories at all, and the upstream run finishes. It returns the engine, the
// database, the clock and the three runs.
func startValidationChain(t *testing.T) (*workflow.Engine, dbtest.DB, *fakeClock, string, string, string) {
	t.Helper()
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	ctx := t.Context()
	clock := &fakeClock{t: eng.Now()}
	eng.Now = clock.Now
	up, err := eng.StartRun(ctx, acct.ID, wfID, "Upstream", "")
	if err != nil {
		t.Fatal(err)
	}
	down, err := eng.StartRunWithDependencies(ctx, acct.ID, wfID, "Dependent", "", []string{up}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	third, err := eng.StartRunWithDependencies(ctx, acct.ID, wfID, "Depends on the dependent", "", []string{down}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	// A host that normally reports its repositories reports none for a moment (a Paseo daemon
	// that has just restarted, say).
	if _, err := d.Owner.Exec(ctx, "UPDATE hosts SET projects = '[]' WHERE name = 'host-1'"); err != nil {
		t.Fatal(err)
	}
	depHostOnline(t, d)
	depCompleteRun(t, eng, d, "host-1", up, "Upstream done.")
	return eng, d, clock, up, down, third
}

// A dependent run failed when its upstream finished while the host's Paseo link was down:
// start-time validation said "requested
// repository ... is not reported on host <host>; the host has reported none yet". A host that
// reports no repositories at all is not ready, not missing the repository: the dependent waits,
// retrying, and starts once the host reports its repositories again. The run that depends on it
// waits too, rather than being blocked by a failure.
func TestADependentRunWaitsForItsHostToReportRepositories(t *testing.T) {
	t.Parallel()
	eng, d, clock, _, down, third := startValidationChain(t)
	ctx := t.Context()
	check := func() {
		t.Helper()
		if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
			t.Fatalf("dependent = %q (%q), want still %q", got, depRunError(t, d, down), workflow.WaitingDependency)
		}
		if msg := depRunError(t, d, down); !strings.Contains(msg, "the host has reported none yet") || !strings.Contains(msg, "retry") {
			t.Fatalf("dependent error = %q, want it to say it retries because host-1 has reported none", msg)
		}
		if got := depRunStatus(t, d, third); got != workflow.WaitingDependency {
			t.Fatalf("run depending on the dependent = %q, want %q while its dependency retries", got, workflow.WaitingDependency)
		}
	}
	check()
	var since time.Time
	if err := d.Owner.QueryRow(ctx, "SELECT start_check_wait_since FROM workflow_runs WHERE id = $1", down).Scan(&since); err != nil {
		t.Fatalf("start_check_wait_since: %v", err)
	}
	if !since.Equal(clock.Now()) {
		t.Fatalf("start_check_wait_since = %v, want %v", since, clock.Now())
	}
	tickQueue(t, eng, clock, clock.Now().Add(workflow.RetryWaitLimit-time.Minute))
	check()

	// host-1 reports its repositories again: the next retry releases the run.
	if err := fleet.New(d.Owner).Record(ctx, hostclient.Report{Name: "host-1", CollectedAt: clock.Now(), Paseo: hostclient.PaseoStatus{
		Connected: true, Providers: workflowCatalog(),
		Projects: []hostclient.Project{{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"}},
	}}, clock.Now()); err != nil {
		t.Fatal(err)
	}
	tickQueue(t, eng, clock, clock.Now().Add(30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.StartingOrchestrator {
		t.Fatalf("dependent = %q (%q), want %q once host-1 reports its repositories", got, depRunError(t, d, down), workflow.StartingOrchestrator)
	}
	if msg := depRunError(t, d, down); msg != "" {
		t.Fatalf("dependent error = %q, want cleared once it starts", msg)
	}
	var cleared bool
	if err := d.Owner.QueryRow(ctx, "SELECT start_check_wait_since IS NULL AND start_check_retry_at IS NULL FROM workflow_runs WHERE id = $1", down).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("start check wait not cleared once the run started (%v)", err)
	}
	if got := depRunStatus(t, d, third); got != workflow.WaitingDependency {
		t.Fatalf("run depending on the dependent = %q, want still %q", got, workflow.WaitingDependency)
	}
}

// A host that still reports no repositories once RetryWaitLimit has passed fails the dependent,
// saying why and for how long it waited, and the run that depends on it is then blocked.
func TestADependentRunFailsWhenItsHostReportsNoRepositoriesPastTheWaitLimit(t *testing.T) {
	t.Parallel()
	eng, d, clock, _, down, third := startValidationChain(t)
	first := clock.Now()
	tickQueue(t, eng, clock, first.Add(workflow.RetryWaitLimit-30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("dependent = %q before RetryWaitLimit, want %q", got, workflow.WaitingDependency)
	}
	tickQueue(t, eng, clock, first.Add(workflow.RetryWaitLimit+30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("dependent = %q past RetryWaitLimit, want %q", got, workflow.Failed)
	}
	msg := depRunError(t, d, down)
	for _, w := range []string{"start-time validation failed", "the host has reported none yet", "5 minutes"} {
		if !strings.Contains(msg, w) {
			t.Fatalf("dependent error = %q lacks %q", msg, w)
		}
	}
	if got := depRunStatus(t, d, third); got != workflow.DependencyBlocked {
		t.Fatalf("run depending on the failed dependent = %q, want %q", got, workflow.DependencyBlocked)
	}
}

// A host whose Paseo daemon is not connected has ReconnectWaitLimit, as a start retry does
// (TestAStartRetryWaitsInTheQueueForItsHostToReconnect), not RetryWaitLimit.
func TestADependentRunWaitsLongerForADisconnectedHost(t *testing.T) {
	t.Parallel()
	eng, d, clock, _, down, _ := startValidationChain(t)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'host-1'", clock.Now()); err != nil {
		t.Fatal(err)
	}
	first := clock.Now()
	tickQueue(t, eng, clock, first.Add(workflow.ReconnectWaitLimit-time.Minute))
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("dependent = %q (%q) before ReconnectWaitLimit, want %q", got, depRunError(t, d, down), workflow.WaitingDependency)
	}
	tickQueue(t, eng, clock, first.Add(workflow.ReconnectWaitLimit+time.Minute))
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("dependent = %q past ReconnectWaitLimit, want %q", got, workflow.Failed)
	}
	if msg := depRunError(t, d, down); !strings.Contains(msg, "60 minutes") {
		t.Fatalf("dependent error = %q, want it to say it waited 60 minutes", msg)
	}
}

// A host that comes back after more than RetryWaitLimit away has the whole RetryWaitLimit from its
// return, as a start retry has once its host reconnects: its first reports may still list no
// repositories (its Paseo daemon has just restarted). It fails only RetryWaitLimit after it came
// back.
func TestADependentRunHasTheWholeRetryWaitLimitOnceItsHostReconnects(t *testing.T) {
	t.Parallel()
	eng, d, clock, _, down, _ := startValidationChain(t)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET connected = false, disconnected_since = $1 WHERE name = 'host-1'", clock.Now()); err != nil {
		t.Fatal(err)
	}
	tickQueue(t, eng, clock, clock.Now().Add(8*time.Minute))
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("dependent = %q (%q) while host-1 is away, want %q", got, depRunError(t, d, down), workflow.WaitingDependency)
	}
	// host-1 is back, but reports no repositories yet.
	depHostOnline(t, d)
	back := clock.Now()
	tickQueue(t, eng, clock, back.Add(workflow.RetryWaitLimit-30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("dependent = %q (%q) %v after host-1 came back, want %q: it has RetryWaitLimit from its return",
			got, depRunError(t, d, down), clock.Now().Sub(back), workflow.WaitingDependency)
	}
	tickQueue(t, eng, clock, back.Add(workflow.RetryWaitLimit+30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("dependent = %q RetryWaitLimit after host-1 came back, want %q", got, workflow.Failed)
	}
	if msg := depRunError(t, d, down); !strings.Contains(msg, "5 minutes") || !strings.Contains(msg, "the host has reported none yet") {
		t.Fatalf("dependent error = %q, want it to say it waited 5 minutes for repositories", msg)
	}
}

// A host that keeps dropping out does not stretch the wait without end: while it is away, the run
// still fails ReconnectWaitLimit after the check first failed.
func TestADependentRunOnAFlappingHostStillFailsAfterReconnectWaitLimit(t *testing.T) {
	t.Parallel()
	eng, d, clock, _, down, _ := startValidationChain(t)
	first := clock.Now()
	for clock.Now().Before(first.Add(workflow.ReconnectWaitLimit + 2*time.Minute)) {
		if _, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET connected = false WHERE name = 'host-1'"); err != nil {
			t.Fatal(err)
		}
		tickQueue(t, eng, clock, clock.Now().Add(2*time.Minute))
		depHostOnline(t, d)
		tickQueue(t, eng, clock, clock.Now().Add(time.Minute))
	}
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("dependent = %q on a host flapping past ReconnectWaitLimit, want %q", got, workflow.Failed)
	}
	if msg := depRunError(t, d, down); !strings.Contains(msg, "60 minutes") {
		t.Fatalf("dependent error = %q, want it to say it waited 60 minutes", msg)
	}
}

// A host that has repositories, but not the one asked for, still fails the dependent at once: it
// is not a host state that fixes itself.
func TestADependentRunFailsAtOnceWhenItsHostLacksTheRepository(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wfApp, _, _ := depEngineFixture(t)
	ctx := t.Context()
	wf, err := eng.CreateWorkflow(ctx, acct.ID, "Other repo", "", workflow.Definition{
		Host: "host-1", Trigger: workflow.TriggerTask,
		Project:      workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/never-created"},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-4-6", Instructions: "Work."},
		Steps:        []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Do work."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	up, err := eng.StartRun(ctx, acct.ID, wfApp, "Upstream", "")
	if err != nil {
		t.Fatal(err)
	}
	down, err := eng.StartRunWithDependencies(ctx, acct.ID, wf, "Needs a repository host-1 lacks", "", []string{up}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	depCompleteRun(t, eng, d, "host-1", up, "Upstream done.")
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("dependent = %q, want %q at once", got, workflow.Failed)
	}
	if msg := depRunError(t, d, down); !strings.Contains(msg, "/w/never-created") {
		t.Fatalf("dependent error = %q, want the missing repository", msg)
	}
}

// outlineHost answers host-1's Git outline reads with outline while answer is set, and leaves them
// unanswered (as a busy host does) while it is not. It stops with the test.
func outlineHost(t *testing.T, d dbtest.DB, commit, outline string, answer *atomic.Bool) {
	t.Helper()
	reg := fleet.New(d.Owner)
	stop := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() { close(stop); <-done })
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			if !answer.Load() {
				continue
			}
			rows, err := d.Owner.Query(t.Context(), `SELECT id::text, args FROM commands WHERE host = 'host-1' AND kind = $1 AND status = 'queued'`, hostclient.ReadGitFileKind)
			if err != nil {
				continue
			}
			type item struct {
				id   string
				args []byte
			}
			var items []item
			for rows.Next() {
				var it item
				if rows.Scan(&it.id, &it.args) == nil {
					items = append(items, it)
				}
			}
			rows.Close()
			for _, it := range items {
				var a hostclient.ReadGitFileArgs
				_ = json.Unmarshal(it.args, &a)
				up := hostclient.CommandUpdate{ID: it.id, Status: hostclient.CommandFailed, Error: "unknown commit"}
				if a.Commit == commit {
					res, _ := json.Marshal(hostclient.CommandResult{Content: outline})
					up = hostclient.CommandUpdate{ID: it.id, Status: hostclient.CommandSucceeded, Result: res}
				}
				_ = reg.UpdateCommand(t.Context(), "host-1", up, time.Now())
			}
		}
	}()
}

// mappedChain starts, on host-1, an upstream run, a map-mode run whose routes come from Git that
// depends on it, and a run that depends on that one, with host-1's outline reads answered only
// while answer is set. It returns the engine, the database, the clock and the three runs.
func mappedChain(t *testing.T, answer *atomic.Bool) (*workflow.Engine, dbtest.DB, *fakeClock, string, string, string) {
	t.Helper()
	const (
		commit  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		cRoot   = "10000000-0000-4000-8000-000000000001"
		cAlpha  = "10000000-0000-4000-8000-000000000010"
		cLeaf   = "10000000-0000-4000-8000-000000000011"
		outline = "- Contracts <!-- id:10000000-0000-4000-8000-000000000001 -->\n  - Alpha <!-- id:10000000-0000-4000-8000-000000000010 -->\n    - Alpha leaf <!-- id:10000000-0000-4000-8000-000000000011 -->\n"
	)
	eng, d, _, acct, wfID, _, _ := depEngineFixture(t)
	ctx := t.Context()
	clock := &fakeClock{t: eng.Now()}
	eng.Now = clock.Now
	eng.OutlineReadWait = 300 * time.Millisecond
	if err := fleet.New(d.Owner).Record(ctx, hostclient.Report{Name: "host-1", CollectedAt: clock.Now(), Paseo: hostclient.PaseoStatus{
		Connected: true, Providers: workflowCatalog(),
		Projects: []hostclient.Project{
			{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"},
			{ID: "p2", Name: "alpha", Kind: "git", Directory: "/w/alpha"},
			{ID: "p3", Name: "contracts", Kind: "git", Directory: "/w/demo-contracts"},
		},
	}}, clock.Now()); err != nil {
		t.Fatal(err)
	}
	depHostOnline(t, d)
	outlineHost(t, d, commit, outline, answer)
	mapWF, err := eng.CreateWorkflow(ctx, acct.ID, "Mapped", "", workflow.Definition{
		Host: "host-1", Trigger: workflow.TriggerTask,
		Project: workflow.Project{Mode: workflow.ProjectMap,
			Routes:     []workflow.ProjectRoute{{Slug: "org/alpha", Directory: "/w/alpha", Keys: []string{cAlpha}}},
			TreeSource: &workflow.ProjectTreeSource{Directory: "/w/demo-contracts", Path: "outliner/outline.md"}},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-4-6", Instructions: "Orchestrate mapped work."},
		Steps:        []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Work in {{repo}}."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := "---\ncontract_ids:\n  - " + cLeaf + "\noutline_commit_sha: " + commit + "\ncontract_tree:\n  - id: " + cRoot +
		"\n    children:\n      - id: " + cAlpha + "\n        children:\n          - id: " + cLeaf + "\n---\nFix alpha leaf.\n"
	up, err := eng.StartRun(ctx, acct.ID, wfID, "Upstream", "")
	if err != nil {
		t.Fatal(err)
	}
	down, err := eng.StartRunWithDependencies(ctx, acct.ID, mapWF, input, "", []string{up}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	third, err := eng.StartRunWithDependencies(ctx, acct.ID, wfID, "Depends on the mapped run", "", []string{down}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	depCompleteRun(t, eng, d, "host-1", up, "Upstream done.")
	return eng, d, clock, up, down, third
}

// Map-mode runs starting together failed start-time
// validation with "timed out waiting for host <host> to read Git outline" while a batch of 16
// map-mode runs moved at once: the host read the outline, but after the server had stopped
// waiting. A read that times out is retried, and the run starts once a read comes back; the run
// that depends on it waits meanwhile.
func TestADependentRunRetriesAGitOutlineReadThatTimedOut(t *testing.T) {
	t.Parallel()
	var answer atomic.Bool
	eng, d, clock, _, down, third := mappedChain(t, &answer)
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("mapped dependent = %q (%q), want %q after its outline read timed out", got, depRunError(t, d, down), workflow.WaitingDependency)
	}
	if msg := depRunError(t, d, down); !strings.Contains(msg, "timed out waiting for host host-1 to read Git outline") || !strings.Contains(msg, "retry") {
		t.Fatalf("mapped dependent error = %q, want it to say the outline read timed out and is retried", msg)
	}
	if got := depRunStatus(t, d, third); got != workflow.WaitingDependency {
		t.Fatalf("run depending on the mapped dependent = %q, want %q", got, workflow.WaitingDependency)
	}
	// This read has the product's own wait: it ends with the host's answer, which has 30 seconds.
	eng.OutlineReadWait = 0
	answer.Store(true)
	tickQueue(t, eng, clock, clock.Now().Add(30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.StartingOrchestrator {
		t.Fatalf("mapped dependent = %q (%q), want %q once the host reads the outline", got, depRunError(t, d, down), workflow.StartingOrchestrator)
	}
	var repo string
	if err := d.Owner.QueryRow(t.Context(), "SELECT repo FROM workflow_runs WHERE id = $1", down).Scan(&repo); err != nil || repo != "/w/alpha" {
		t.Fatalf("mapped dependent repo = %q (%v), want /w/alpha", repo, err)
	}
}

// Outline reads that keep timing out fail the run once RetryWaitLimit has passed, saying why.
func TestADependentRunFailsWhenGitOutlineReadsKeepTimingOut(t *testing.T) {
	t.Parallel()
	var answer atomic.Bool
	eng, d, clock, _, down, third := mappedChain(t, &answer)
	first := clock.Now()
	tickQueue(t, eng, clock, first.Add(workflow.RetryWaitLimit-30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.WaitingDependency {
		t.Fatalf("mapped dependent = %q before RetryWaitLimit, want %q", got, workflow.WaitingDependency)
	}
	tickQueue(t, eng, clock, first.Add(workflow.RetryWaitLimit+30*time.Second))
	if got := depRunStatus(t, d, down); got != workflow.Failed {
		t.Fatalf("mapped dependent = %q past RetryWaitLimit, want %q", got, workflow.Failed)
	}
	msg := depRunError(t, d, down)
	for _, w := range []string{"start-time validation failed", "timed out waiting for host host-1 to read Git outline", "5 minutes"} {
		if !strings.Contains(msg, w) {
			t.Fatalf("mapped dependent error = %q lacks %q", msg, w)
		}
	}
	if got := depRunStatus(t, d, third); got != workflow.DependencyBlocked {
		t.Fatalf("run depending on the failed dependent = %q, want %q", got, workflow.DependencyBlocked)
	}
}

// outlineReadHost answers host-1's Git outline reads hold after it first sees each, with the
// outline for any commit, and records the most reads it held unanswered at once and how many it
// was sent. It stops with the test.
type outlineReadHost struct {
	maxOpen, total atomic.Int64
}

func newOutlineReadHost(t *testing.T, d dbtest.DB, outline string, hold time.Duration) *outlineReadHost {
	t.Helper()
	h := &outlineReadHost{}
	reg := fleet.New(d.Owner)
	stop := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() { close(stop); <-done })
	go func() {
		defer close(done)
		seen := map[string]time.Time{}
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			rows, err := d.Owner.Query(t.Context(), `SELECT id::text FROM commands WHERE host = 'host-1' AND kind = $1 AND status = 'queued'`, hostclient.ReadGitFileKind)
			if err != nil {
				continue
			}
			var open []string
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					open = append(open, id)
				}
			}
			rows.Close()
			if n := int64(len(open)); n > h.maxOpen.Load() {
				h.maxOpen.Store(n)
			}
			for _, id := range open {
				first, ok := seen[id]
				if !ok {
					seen[id] = time.Now()
					h.total.Add(1)
					continue
				}
				if time.Since(first) >= hold {
					res, _ := json.Marshal(hostclient.CommandResult{Content: outline})
					_ = reg.UpdateCommand(t.Context(), "host-1", hostclient.CommandUpdate{ID: id, Status: hostclient.CommandSucceeded, Result: res}, time.Now())
				}
			}
		}
	}()
	return h
}

// mappedWorkflow makes, on the dependency fixture's host-1, a map-mode workflow whose routes come
// from Git, and returns it with an input for commit.
func mappedWorkflow(t *testing.T, eng *workflow.Engine, d dbtest.DB, account int64) (string, func(commit string) string) {
	t.Helper()
	ctx := t.Context()
	if err := fleet.New(d.Owner).Record(ctx, hostclient.Report{Name: "host-1", CollectedAt: eng.Now(), Paseo: hostclient.PaseoStatus{
		Connected: true, Providers: workflowCatalog(),
		Projects: []hostclient.Project{
			{ID: "p2", Name: "alpha", Kind: "git", Directory: "/w/alpha"},
			{ID: "p3", Name: "contracts", Kind: "git", Directory: "/w/demo-contracts"},
		},
	}}, eng.Now()); err != nil {
		t.Fatal(err)
	}
	const cAlpha = "10000000-0000-4000-8000-000000000010"
	wf, err := eng.CreateWorkflow(ctx, account, "Mapped", "", workflow.Definition{
		Host: "host-1", Trigger: workflow.TriggerTask,
		Project: workflow.Project{Mode: workflow.ProjectMap,
			Routes:     []workflow.ProjectRoute{{Slug: "org/alpha", Directory: "/w/alpha", Keys: []string{cAlpha}}},
			TreeSource: &workflow.ProjectTreeSource{Directory: "/w/demo-contracts", Path: "outliner/outline.md"}},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "claude-opus-4-6", Instructions: "Orchestrate mapped work."},
		Steps:        []workflow.Step{{ID: "work", Kind: workflow.KindStep, Title: "Work", Instructions: "Work in {{repo}}."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return wf, func(commit string) string {
		return "---\ncontract_ids:\n  - " + cAlpha + "\noutline_commit_sha: " + commit + "\ncontract_tree:\n  - id: 10000000-0000-4000-8000-000000000001\n    children:\n      - id: " + cAlpha + "\n---\nFix alpha.\n"
	}
}

const mappedOutline = "- Contracts <!-- id:10000000-0000-4000-8000-000000000001 -->\n  - Alpha <!-- id:10000000-0000-4000-8000-000000000010 -->\n"

// Runs that start together and need the same outline (the same repository, commit and path on the
// same host) share one read of it: each of the host's reads used to come four at a time,
// identical, each fetching from origin, and all finished after the server stopped waiting.
func TestRunsThatStartTogetherShareOneGitOutlineRead(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, _, _, _ := depEngineFixture(t)
	wf, input := mappedWorkflow(t, eng, d, acct.ID)
	// The read is held for 2 s, so every run joins it however slowly a loaded machine starts them
	// (held 200 ms, a run that reached it later started a second read).
	host := newOutlineReadHost(t, d, mappedOutline, 2*time.Second)
	const runs = 8
	errs := make(chan error, runs)
	for range runs {
		go func() {
			_, err := eng.StartRun(t.Context(), acct.ID, wf, input("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), "")
			errs <- err
		}()
	}
	for range runs {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := host.total.Load(); got != 1 {
		t.Fatalf("host-1 was sent %d outline reads for %d runs needing the same outline, want 1", got, runs)
	}
}

// A host reads at most workflow.OutlineReadsPerHost outlines at once: more runs that need
// different outlines wait their turn instead of all fetching at once.
func TestAHostReadsALimitedNumberOfGitOutlinesAtOnce(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, _, _, _ := depEngineFixture(t)
	wf, input := mappedWorkflow(t, eng, d, acct.ID)
	host := newOutlineReadHost(t, d, mappedOutline, 100*time.Millisecond)
	commits := []string{"1", "2", "3", "4", "5", "6"}
	errs := make(chan error, len(commits))
	for _, c := range commits {
		go func() {
			_, err := eng.StartRun(t.Context(), acct.ID, wf, input(strings.Repeat(c, 40)), "")
			errs <- err
		}()
	}
	for range commits {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := host.total.Load(); got != int64(len(commits)) {
		t.Fatalf("host-1 was sent %d outline reads, want %d", got, len(commits))
	}
	if got := host.maxOpen.Load(); got > workflow.OutlineReadsPerHost {
		t.Fatalf("host-1 held %d outline reads at once, want at most %d", got, workflow.OutlineReadsPerHost)
	}
}
