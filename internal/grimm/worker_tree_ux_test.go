package grimm

import (
	"strings"
	"testing"
	"time"
)

// Tree-aware roster, wakeups and observability for workers that lead sub-worker trees (--budget N).

// lineWith is out's first line that contains want, or "".
func lineWith(out, want string) string {
	for l := range strings.SplitSeq(out, "\n") {
		if strings.Contains(l, want) {
			return l
		}
	}
	return ""
}

func TestRosterShowsTheTreeWithBudgetsCountsAndARollup(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 4)
	r.started(id, "peer", "w2")
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	r.setAgent("w2", "idle")
	r.reconcile(id)
	if _, err := r.as("w1", Call{Verb: "archive", Args: []string{"k2"}}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT hire_budget_granted || ' ' || hire_budget FROM grimm_worker_status WHERE name = 'lead'`); got != "4 2" {
		t.Errorf("lead's granted and remaining budget = %v, want 4 2", got)
	}

	for _, agent := range []string{"mgr", "w1"} {
		out, err := r.as(agent, Call{Verb: "roster"})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s roster:\n%s", agent, out)
		first, _, _ := strings.Cut(out, "\n")
		if first != "Team: 3 live (2 working, 1 idle), 1 archived" {
			t.Errorf("%s roster headline = %q\n%s", agent, first, out)
		}
		lead := lineWith(out, "lead (worker)")
		if !strings.HasPrefix(lead, "- lead (worker)") {
			t.Errorf("lead is not a root of the tree: %q\n%s", lead, out)
		}
		for _, want := range []string{"budget 2/4 used, 2 left", "sub-workers: 1 live (1 working), 1 archived"} {
			if !strings.Contains(lead, want) {
				t.Errorf("lead's line lacks %q: %q", want, lead)
			}
		}
		if k1 := lineWith(out, "k1 (worker)"); !strings.HasPrefix(k1, "  - k1 (worker)") {
			t.Errorf("k1 is not indented under lead: %q\n%s", k1, out)
		}
		if peer := lineWith(out, "peer (worker)"); !strings.HasPrefix(peer, "- peer (worker)") || strings.Contains(peer, "sub-workers") || strings.Contains(peer, "budget") {
			t.Errorf("peer's line = %q", peer)
		}
		// k1 comes right under lead (with its task line), before peer
		if strings.Index(out, "k1 (worker)") > strings.Index(out, "peer (worker)") {
			t.Errorf("k1 is not listed under lead:\n%s", out)
		}
		arch := out[strings.Index(out, "Archived:"):]
		if !strings.Contains(arch, "- k2 (worker)") || !strings.Contains(lineWith(arch, "k2 (worker)"), "under lead") {
			t.Errorf("archived section = %q", arch)
		}
	}
}

func TestRosterWithoutWorkers(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.ready()
	if out, err := r.as("mgr", Call{Verb: "roster"}); err != nil || out != "No workers yet." {
		t.Errorf("empty roster = %q, %v", out, err)
	}
}

// A parent blocked in `ctl wait` writes nothing while its sub-workers work: it is not quiet while
// any of its working subtree moves, and is once the whole subtree has gone quiet.
func TestAParentIsNotQuietWhileItsSubWorkersMove(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.freeze()
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'c1', 'e1', now())`)

	r.later(QuietWorkerAfter + time.Minute)
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, received_at, item)
		VALUES ('host-1', 'c1', 1, 1, $1, $1, '{"type":"assistant_message","text":"Still reading the logs"}')`, r.clock().Add(-30*time.Second))
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE summary LIKE 'lead: no new activity%'`); got != int64(0) {
		t.Errorf("lead was reported quiet while its sub-worker k1 was working (%v wakeups)", got)
	}
	for _, s := range r.sendsTo("mgr") {
		if strings.Contains(s, "no new activity") {
			t.Errorf("the manager was woken about a quiet worker: %q", s)
		}
	}

	// now the whole subtree goes quiet: k1's news goes to lead, lead's to the manager
	r.later(QuietWorkerAfter + time.Minute)
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE summary LIKE 'lead: no new activity%' AND recipient = ''`); got != int64(1) {
		t.Errorf("wakeups for the manager about a quiet lead = %v, want 1", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE summary LIKE 'k1: no new activity%' AND recipient = 'lead'`); got != int64(1) {
		t.Errorf("wakeups for lead about a quiet k1 = %v, want 1", got)
	}
}

// A parent that ends its turn again and again while its sub-workers work never wakes the manager;
// the folded "waiting" line goes once it has real news, so the manager never reads it beside a
// result.
func TestAParentWaitingTurnAfterTurnNeverWakesTheManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	mgrBefore := len(r.sendsTo("mgr"))

	r.setAgent("w1", "idle") // waits
	r.reconcile(id)
	if _, err := r.as("c1", Call{Verb: "bus-post", To: "lead", Kind: "result", Summary: "k1 done", Text: "k1's findings"}); err != nil {
		t.Fatal(err)
	}
	r.setAgent("c1", "idle")
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id) // lead gets k1's result
	r.setAgent("w1", "running")
	r.reconcile(id)
	r.setAgent("w1", "idle") // reads it and waits again: k2 still works
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	if got := r.sendsTo("mgr")[mgrBefore:]; len(got) != 0 {
		t.Fatalf("the manager was woken while lead waited on k2: %q", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE fold_key = 'tree:lead' AND delivered_at IS NULL`); got != int64(1) {
		t.Errorf("pending folded 'waiting' lines for lead = %v, want 1", got)
	}

	// k2 finishes, lead posts its combined result: the manager wakes once, with the result and
	// without the stale "waiting" line
	if _, err := r.as("c2", Call{Verb: "bus-post", To: "lead", Kind: "result", Summary: "k2 done", Text: "k2's findings"}); err != nil {
		t.Fatal(err)
	}
	r.setAgent("c2", "idle")
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	r.setAgent("w1", "running")
	r.reconcile(id)
	if _, err := r.as("w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Summary: "the team is done", Text: "Combined findings."}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE fold_key = 'tree:lead' AND delivered_at IS NULL`); got != int64(0) {
		t.Errorf("a stale 'waiting' line for lead outlived its result (%v)", got)
	}
	r.setAgent("w1", "idle")
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	got := r.sendsTo("mgr")[mgrBefore:]
	if len(got) != 1 || !strings.Contains(got[0], "the team is done") || strings.Contains(got[0], "waiting on its sub-workers") {
		t.Fatalf("the manager's wakeups = %q, want one with lead's result", got)
	}
}

// A parent that ends its turn for good (no live sub-worker working, nothing pending, no result
// posted) is real news: it wakes the manager, and its stale "waiting" line goes.
func TestAParentWhoseSubWorkersAreDoneWakesTheManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.setAgent("w1", "idle")
	r.reconcile(id)
	r.setAgent("c1", "idle")
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id) // lead gets k1's turn end
	r.setAgent("w1", "running")
	r.reconcile(id)
	r.setAgent("w1", "idle")
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE fold_key = 'tree:lead' AND delivered_at IS NULL`); got != int64(0) {
		t.Errorf("a stale 'waiting' line for lead outlived its turn end (%v)", got)
	}
	var woke bool
	for _, s := range r.sendsTo("mgr") {
		if strings.Contains(s, "Worker **lead**") && strings.Contains(s, "finished its turn") {
			woke = true
		}
	}
	if !woke {
		t.Errorf("lead's final turn end did not wake the manager: %q", r.sendsTo("mgr"))
	}
}

func TestPeekIsTreeAwareAndSessionScoped(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.started(id, "peer", "w2")
	if _, err := r.s.HireWorker(ctx, r.acct, id, Hire{Name: "rev", Role: "reviewer", Task: "review lead's team"}); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("create_agent"), `{"agentId":"rv"}`)
	r.reconcile(id)
	r.setAgent("rv", "running")
	r.reconcile(id)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	for _, a := range []string{"w1", "w2", "c1", "c2"} {
		r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', $1, 'e1', now())`, a)
		r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, received_at, item)
			VALUES ('host-1', $1, 1, 1, now(), now(), jsonb_build_object('type', 'assistant_message', 'text', 'note from ' || $1::text))`, a)
	}

	// a parent peeks its sub-workers one by one, or all at once
	if out, err := r.as("w1", Call{Verb: "peek", Args: []string{"k1"}}); err != nil || !strings.Contains(out, "note from c1") {
		t.Errorf("lead peek k1 = %q, %v", out, err)
	}
	out, err := r.as("w1", Call{Verb: "peek"})
	if err != nil {
		t.Fatalf("lead peek (its team) = %v", err)
	}
	for _, want := range []string{"== k1 ", "note from c1", "== k2 ", "note from c2"} {
		if !strings.Contains(out, want) {
			t.Errorf("lead's team peek lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "peer") || strings.Contains(out, "note from w2") || strings.Contains(out, "note from w1") {
		t.Errorf("lead's team peek shows more than its subtree:\n%s", out)
	}
	// and itself
	if out, err := r.as("w1", Call{Verb: "peek", Args: []string{"lead"}}); err != nil || !strings.Contains(out, "note from w1") {
		t.Errorf("lead peek lead = %q, %v", out, err)
	}
	// the manager peeks a subtree, or everyone
	out, err = r.as("mgr", Call{Verb: "peek", Args: []string{"lead"}, Tree: true})
	if err != nil || !strings.Contains(out, "== lead ") || !strings.Contains(out, "  == k1 ") || strings.Contains(out, "peer") {
		t.Errorf("manager peek lead --tree = %q, %v", out, err)
	}
	out, err = r.as("mgr", Call{Verb: "peek"})
	if err != nil || !strings.Contains(out, "== peer ") || !strings.Contains(out, "  == k2 ") {
		t.Errorf("manager peek (everyone) = %q, %v", out, err)
	}

	// a reviewer reads its session peers' logs and results, and changes nothing
	for _, c := range []Call{
		{Verb: "peek", Args: []string{"peer"}},
		{Verb: "peek", Args: []string{"k2"}},
		{Verb: "result", Args: []string{"lead"}},
	} {
		if out, err := r.as("rv", c); err != nil {
			t.Errorf("reviewer %s %v = %q, %v", c.Verb, c.Args, out, err)
		}
	}
	for _, c := range []Call{
		{Verb: "say", Args: []string{"peer"}, Text: "hi"},
		{Verb: "stop", Args: []string{"peer"}},
		{Verb: "archive", Args: []string{"k1"}},
	} {
		if _, err := r.as("rv", c); status(err) != 403 {
			t.Errorf("reviewer %s %v: err = %v, want a 403", c.Verb, c.Args, err)
		}
	}
	// a plain worker still peeks only its own subtree (and itself)
	if _, err := r.as("w2", Call{Verb: "peek", Args: []string{"lead"}}); status(err) != 403 {
		t.Errorf("peer peek lead: err = %v, want a 403", err)
	}
	if out, err := r.as("w2", Call{Verb: "peek"}); err != nil || !strings.Contains(out, "no sub-workers") {
		t.Errorf("peer peek (no team) = %q, %v", out, err)
	}

	// another session's workers stay out of reach, for a reviewer as for the manager
	sessB, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", MaxWorkers: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Post(ctx, r.acct, sessB, "other work"); err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-b"}`)
	r.reconcile(sessB)
	r.succeed(r.take("create_agent"), `{"agentId":"mgr-b"}`)
	r.reconcile(sessB)
	if _, err := r.s.HireWorker(ctx, r.acct, sessB, Hire{Name: "secret", Task: "other session's work"}); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"rv", "mgr", "w1"} {
		if out, err := r.as(agent, Call{Verb: "peek", Args: []string{"secret"}}); err == nil || (status(err) != 404 && status(err) != 403) {
			t.Errorf("%s peeked another session's worker: %q, %v", agent, out, err)
		}
	}
	if out, _ := r.as("rv", Call{Verb: "peek"}); strings.Contains(out, "secret") {
		t.Errorf("a reviewer's team peek shows another session's worker:\n%s", out)
	}
}

func TestTheCLIPeeksATeam(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"ctl", "peek"}, {"ctl", "peek", "--tree"}, {"ctl", "peek", "lead", "--tree", "--lines", "5"}} {
		c, err := ParseCLI(args, strings.NewReader(""))
		if err != nil || c.Verb != "peek" {
			t.Errorf("ParseCLI(%q) = %+v, %v", args, c, err)
		}
	}
	if _, err := ParseCLI([]string{"ctl", "peek", "a", "b"}, strings.NewReader("")); err == nil {
		t.Error("peek took two names")
	}
	if !strings.Contains(CLIUsage, "ctl peek [<name>] [--tree]") {
		t.Error("the usage does not document peek's team form")
	}
}

func TestThePromptsDescribeTreeAwarePeekAndQuietWaits(t *testing.T) {
	t.Parallel()
	s := Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/app", Branch: "grimm/x", MaxWorkers: 20, MaxDepth: 2}
	lead := workerTreePrompt(s, Spot{Name: "athena", Role: "lead", Task: "do it", Budget: 4}, nil, nil)
	for _, want := range []string{"peek [<name>] [--tree]", "does not wake the Grimm manager"} {
		if !strings.Contains(lead, want) {
			t.Errorf("a lead's prompt lacks %q", want)
		}
	}
	rev := workerTreePrompt(s, Spot{Name: "rev", Role: "reviewer", Task: "review it"}, nil, nil)
	if !strings.Contains(rev, "you may read any worker of this session") {
		t.Errorf("a reviewer's prompt does not say it may read its session peers:\n%s", rev)
	}
	if flat := workerTreePrompt(s, Spot{Name: "athena", Role: "worker", Task: "do it"}, nil, nil); strings.Contains(flat, "you may read any worker") {
		t.Error("a plain worker is told it may read every worker")
	}
	if mp := managerPrompt(s, []string{SeedDirective}, nil); !strings.Contains(mp, "peek [<name>] [--tree] [--lines N]") {
		t.Error("the manager's prompt does not document peek's team form")
	}
	if v := CurrentPromptVersion(); v < 13 {
		t.Errorf("CurrentPromptVersion() = %d, want >= 13 for tree-aware teams (12 is SQL)", v)
	}
}

// A waiting parent whose turn ends in an error is a failure, not a wait: it wakes the manager even
// while its sub-workers still work.
func TestAWaitingParentsFailedTurnWakesTheManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	mgrBefore := len(r.sendsTo("mgr"))
	r.setAgent("w1", "error") // k1 still works
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE fold_key = 'tree:lead' AND delivered_at IS NULL`); got != int64(0) {
		t.Errorf("lead's failed turn was folded as a wait (%v lines)", got)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	got := r.sendsTo("mgr")[mgrBefore:]
	if len(got) != 1 || !strings.Contains(got[0], "Worker **lead**") || !strings.Contains(got[0], "status: error") {
		t.Fatalf("the manager's wakeups after lead's failed turn = %q, want one about lead", got)
	}
}

// A failed worker that is not archived counts as live, so the headline and a parent's line agree
// with their breakdown (and with the page).
func TestRosterCountsAFailedWorkerAsLive(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	r.exec(`UPDATE grimm_workers SET status = 'failed' WHERE name = 'k2'`)
	out, err := r.as("mgr", Call{Verb: "roster"})
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(out, "\n"); first != "Team: 3 live (2 working, 1 failed), 0 archived" {
		t.Errorf("headline = %q\n%s", first, out)
	}
	if lead := lineWith(out, "lead (worker)"); !strings.Contains(lead, "sub-workers: 2 live (1 working, 1 failed)") {
		t.Errorf("lead's line = %q", lead)
	}
	if k2 := lineWith(out, "k2 (worker)"); !strings.HasPrefix(k2, "  - k2 (worker)") {
		t.Errorf("failed k2 is not in the tree under lead: %q\n%s", k2, out)
	}
}
