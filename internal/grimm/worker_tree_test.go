package grimm

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// lead is a worker the human hired with a hire budget, started as agent.
func (r *rig) lead(id, name, agent string, budget int) {
	r.t.Helper()
	if _, err := r.s.HireWorker(r.t.Context(), r.acct, id, Hire{Name: name, Task: "lead " + name + "'s part", Budget: budget}); err != nil {
		r.t.Fatal(err)
	}
	r.succeed(r.take("create_agent"), `{"agentId":"`+agent+`"}`)
	r.reconcile(id)
	r.setAgent(agent, "running")
	r.reconcile(id)
}

// as calls the agent API from agent on host-1, the way intelligence grimm ctl does on a host.
func (r *rig) as(agent string, c Call) (string, error) {
	r.t.Helper()
	return r.s.AgentCall(r.t.Context(), nil, r.acct, "host-1", agent, c)
}

// subHire has the parent's agent hire name and the host start it as agent.
func (r *rig) subHire(id, parentAgent, name, agent string, budget int) {
	r.t.Helper()
	if out, err := r.as(parentAgent, Call{Verb: "hire", Name: name, Text: "do " + name + "'s part", Budget: budget}); err != nil {
		r.t.Fatalf("%s hiring %s: %q, %v", parentAgent, name, out, err)
	}
	r.succeed(r.take("create_agent"), `{"agentId":"`+agent+`"}`)
	r.reconcile(id)
	r.setAgent(agent, "running")
	r.reconcile(id)
}

func status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestTheWorkerTreeSchema(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.started(id, "athena", "w1")
	if got := r.one(`SELECT coalesce(parent, '<null>') || ' ' || depth || ' ' || hire_budget FROM grimm_worker_status WHERE name = 'athena'`); got != "<null> 0 0" {
		t.Errorf("a manager's hire: parent, depth, budget = %v, want <null> 0 0", got)
	}
	if got := r.one(`SELECT max_depth FROM grimm_session_status WHERE id = $1`, id); got != int32(DefaultMaxDepth) {
		t.Errorf("max_depth = %v, want %d", got, DefaultMaxDepth)
	}
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail) SELECT id, account_id, 'athena', 's', 'd' FROM grimm_sessions`)
	if got := r.one(`SELECT recipient FROM grimm_wakeups WHERE worker = 'athena'`); got != "" {
		t.Errorf("a wakeup's default recipient = %q, want '' (the manager)", got)
	}
	// a parent must be a worker of the same session
	if _, err := r.d.Owner.Exec(t.Context(), `UPDATE grimm_workers SET parent = 'nobody' WHERE name = 'athena'`); err == nil {
		t.Error("a parent that is not a worker was accepted")
	}
}

func TestOnlyAWorkerWithABudgetHiresAndItControlsOnlyItsSubtree(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.s.Workflows = workflow.NewEngine(r.d.Owner, time.Now)
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.started(id, "peer", "w2")
	if _, err := r.as("w2", Call{Verb: "hire", Text: "help me"}); status(err) != 403 {
		t.Fatalf("a worker with no budget hired: %v", err)
	}
	r.subHire(id, "w1", "kid", "c1", 0)
	if got := r.one(`SELECT parent || ' ' || depth FROM grimm_workers WHERE name = 'kid'`); got != "lead 1" {
		t.Errorf("kid: parent depth = %v, want lead 1", got)
	}
	if got := r.one(`SELECT hire_budget FROM grimm_workers WHERE name = 'lead'`); got != int32(2) {
		t.Errorf("lead's budget after one hire = %v, want 2", got)
	}
	if got := r.one(`SELECT sender FROM grimm_messages WHERE channel = 'bus' AND kind = 'system' AND recipient = 'kid'`); got != "lead" {
		t.Errorf("the hire's bus row is from %v, want lead", got)
	}
	// its prompt names its parent and has it post results there
	prompt, _ := r.one(`SELECT args->>'prompt' FROM commands WHERE kind = 'create_agent' AND args->>'title' LIKE 'Grimm/kid %'`).(string)
	if !strings.Contains(prompt, "post --to lead --kind result") {
		t.Errorf("kid's prompt does not send its result to lead:\n%s", prompt)
	}
	// the parent acts on its child
	for _, c := range []Call{
		{Verb: "say", Args: []string{"kid"}, Text: "also check the tests"},
		{Verb: "peek", Args: []string{"kid"}},
		{Verb: "result", Args: []string{"kid"}},
		{Verb: "stop", Args: []string{"kid"}},
	} {
		if out, err := r.as("w1", c); err != nil {
			t.Errorf("lead %s kid: %q, %v", c.Verb, out, err)
		}
	}
	if got := r.one(`SELECT body FROM grimm_messages WHERE channel = 'bus' AND kind = 'chat' AND recipient = 'kid'`); got != "also check the tests" {
		t.Errorf("say body = %v", got)
	}
	var told bool
	for _, c := range r.commands() {
		if c.Kind == "send_message" && c.Args["agentId"] == "c1" && strings.Contains(c.Args["text"].(string), "[Message from your parent lead]") {
			told = true
		}
	}
	if !told {
		t.Errorf("kid was not told by its parent: %+v", r.commands())
	}
	// and on no one else: a peer, its own parent, a sibling's subtree
	for _, bad := range []struct {
		agent string
		call  Call
	}{
		{"w1", Call{Verb: "say", Args: []string{"peer"}, Text: "hi"}},
		{"w1", Call{Verb: "peek", Args: []string{"peer"}}},
		{"w1", Call{Verb: "result", Args: []string{"peer"}}},
		{"w1", Call{Verb: "stop", Args: []string{"peer"}}},
		{"w1", Call{Verb: "archive", Args: []string{"peer"}}},
		{"w1", Call{Verb: "wait", Args: []string{"peer"}, Timeout: 1}},
		{"w2", Call{Verb: "say", Args: []string{"kid"}, Text: "hi"}},
		{"w2", Call{Verb: "archive", Args: []string{"kid"}}},
		{"c1", Call{Verb: "say", Args: []string{"lead"}, Text: "hi"}},
		{"c1", Call{Verb: "stop", Args: []string{"lead"}}},
		{"w1", Call{Verb: "stop", Args: []string{"lead"}}}, // itself
		{"w1", Call{Verb: "directive", Args: []string{"add"}, Text: "Use tabs"}},
		{"w1", Call{Verb: "workflow", Args: []string{"request"}, Workflow: "x", Text: "do it"}},
		{"w1", Call{Verb: "workflow", Args: []string{"cancel", "x"}, Reason: "no"}},
	} {
		if _, err := r.as(bad.agent, bad.call); status(err) != 403 {
			t.Errorf("%s %s %v: err = %v, want a 403", bad.agent, bad.call.Verb, bad.call.Args, err)
		}
	}
	// the kid has no budget, and a budget handed to it would be useless at the depth limit
	if _, err := r.as("c1", Call{Verb: "hire", Text: "more"}); status(err) != 403 {
		t.Errorf("kid hired with no budget: %v", err)
	}
	if _, err := r.as("w1", Call{Verb: "hire", Name: "kid2", Text: "x", Budget: 1}); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Errorf("a budget past the depth limit: %v", err)
	}
	// archive all from a worker is its own subtree
	out, err := r.as("w1", Call{Verb: "archive", Args: []string{"all"}})
	if err != nil || out != "archived: kid" {
		t.Errorf("lead archive all = %q, %v", out, err)
	}
	if got := r.one(`SELECT string_agg(name || '=' || status, ',' ORDER BY name) FROM grimm_workers`); got != "kid=archived,lead=running,peer=running" {
		t.Errorf("workers = %v", got)
	}
}

func TestTreeHiresKeepToBudgetDepthFanOutRateAndTheManagersReserve(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.lead(id, "lead", "w1", 20)
	hire := func(name string) error {
		_, err := r.as("w1", Call{Verb: "hire", Name: name, Text: "part " + name})
		return err
	}
	for _, n := range []string{"k1", "k2", "k3"} {
		if err := hire(n); err != nil {
			t.Fatalf("hire %s: %v", n, err)
		}
	}
	if err := hire("k4"); err == nil || !strings.Contains(err.Error(), "per minute") {
		t.Fatalf("a 4th hire in a minute: %v", err)
	}
	r.later(61 * time.Second)
	for _, n := range []string{"k4", "k5"} {
		if err := hire(n); err != nil {
			t.Fatalf("hire %s: %v", n, err)
		}
	}
	r.later(61 * time.Second)
	if err := hire("k6"); err == nil || !strings.Contains(err.Error(), "5 live sub-workers") {
		t.Fatalf("a 6th live child: %v", err)
	}
	if _, err := r.as("w1", Call{Verb: "archive", Args: []string{"k1"}}); err != nil {
		t.Fatal(err)
	}
	if err := hire("k6"); err != nil {
		t.Fatalf("after archiving a child: %v", err)
	}

	// budget: each hire costs one, plus what it hands down
	r2 := newRig(t)
	id2 := r2.ready()
	three := 3
	if err := r2.s.UpdateSession(ctx, r2.acct, id2, SessionUpdate{MaxDepth: &three}); err != nil {
		t.Fatal(err)
	}
	r2.lead(id2, "lead", "w1", 3)
	if _, err := r2.as("w1", Call{Verb: "hire", Name: "big", Text: "x", Budget: 3}); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("handing down more than the budget: %v", err)
	}
	r2.subHire(id2, "w1", "mid", "c1", 1)
	if got := r2.one(`SELECT hire_budget FROM grimm_workers WHERE name = 'lead'`); got != int32(1) {
		t.Errorf("lead's budget = %v, want 1", got)
	}
	r2.subHire(id2, "c1", "leaf", "g1", 0)
	if got := r2.one(`SELECT parent || ' ' || depth FROM grimm_workers WHERE name = 'leaf'`); got != "mid 2" {
		t.Errorf("leaf = %v, want mid 2", got)
	}
	if _, err := r2.as("w1", Call{Verb: "say", Args: []string{"leaf"}, Text: "grandchild"}); err != nil {
		t.Errorf("a grandparent cannot reach its grandchild: %v", err)
	}
	if _, err := r2.as("c1", Call{Verb: "hire", Name: "x", Text: "x"}); status(err) != 403 {
		t.Errorf("mid hired past its budget: %v", err)
	}
	r2.subHire(id2, "w1", "last", "c2", 0)
	if _, err := r2.as("w1", Call{Verb: "hire", Name: "over", Text: "x"}); status(err) != 403 {
		t.Errorf("lead hired past its budget: %v", err)
	}
	four := 4
	if err := r2.s.UpdateSession(ctx, r2.acct, id2, SessionUpdate{MaxDepth: &four}); err == nil {
		t.Error("a max depth of 4 was accepted")
	}

	// reserve: workers stop hiring 2 short of the cap; the manager can still hire into it
	r3 := newRig(t)
	id3 := r3.ready()
	cap4 := 4
	if err := r3.s.UpdateSession(ctx, r3.acct, id3, SessionUpdate{MaxWorkers: &cap4}); err != nil {
		t.Fatal(err)
	}
	r3.lead(id3, "lead", "w1", 5)
	if _, err := r3.as("w1", Call{Verb: "hire", Name: "k1", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r3.as("w1", Call{Verb: "hire", Name: "k2", Text: "x"}); err == nil || !strings.Contains(err.Error(), "reserved for the manager") {
		t.Fatalf("a worker hire into the manager's reserve: %v", err)
	}
	for _, n := range []string{"m1", "m2"} {
		if _, err := r3.as("mgr", Call{Verb: "hire", Name: n, Text: "x"}); err != nil {
			t.Fatalf("manager hire %s into the reserve: %v", n, err)
		}
	}
	if _, err := r3.as("mgr", Call{Verb: "hire", Name: "m3", Text: "x"}); err == nil || !strings.Contains(err.Error(), "cap reached (4/4)") {
		t.Fatalf("over the whole-tree cap: %v", err)
	}
}

// sendsTo are the queued send_message texts for agent.
func (r *rig) sendsTo(agent string) []string {
	var out []string
	for _, c := range r.commands() {
		if c.Kind == "send_message" && c.Args["agentId"] == agent {
			out = append(out, c.Args["text"].(string))
		}
	}
	return out
}

func TestAChildsResultAndTurnEndWakeItsParentNotTheManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	// k1's result must still be settling when k2's turn ends; on the wall clock a loaded machine
	// spent the 5 s debounce in between and woke lead with k1's result alone.
	r.freeze()
	id := r.ready()
	r.setAgent("mgr", "idle")
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	r.setAgent("w1", "idle") // the lead ends its turn to wait for its children
	r.reconcile(id)
	r.later(5 * time.Second)
	r.reconcile(id)
	mgrBefore := len(r.sendsTo("mgr"))

	if _, err := r.as("c1", Call{Verb: "bus-post", To: "lead", Kind: "result", Summary: "k1 found the bug", Text: "Full findings of k1."}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT result_posted FROM grimm_workers WHERE name = 'k1'`); got != true {
		t.Errorf("k1 result_posted = %v", got)
	}
	r.setAgent("c1", "idle")
	r.reconcile(id)
	r.setAgent("c2", "idle") // k2 ends its turn without a result: its reply is news for lead
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE recipient = 'lead' AND delivered_at IS NULL`); got != int64(2) {
		t.Errorf("pending wakeups for lead = %v, want 2 (k1's result, k2's turn end)", got)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	msgs := r.sendsTo("w1")
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "[Grimm update from your sub-workers]") ||
		!strings.Contains(msgs[0], "k1 found the bug") || !strings.Contains(msgs[0], "k2") {
		t.Fatalf("lead's wakeups = %q", msgs)
	}
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'lead'`); got != "running" {
		t.Errorf("lead after its wakeup = %v, want running", got)
	}
	if got := r.sendsTo("mgr")[mgrBefore:]; len(got) != 0 {
		t.Errorf("the manager was woken by its grandchildren: %q", got)
	}
	r.reconcile(id)
	if n := len(r.sendsTo("w1")); n != 1 {
		t.Errorf("lead was woken %d times, want once", n)
	}

	// a child's question reaches its parent, and folds a line into the manager's next update
	r.setAgent("w1", "running")
	r.reconcile(id)
	if _, err := r.as("c2", Call{Verb: "bus-post", To: "lead", Kind: "question", Text: "Which branch?"}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE recipient = '' AND NOT wakes_manager AND detail LIKE '%k2%Which branch?%'`); got != int64(1) {
		t.Errorf("folded manager lines for k2's question = %v, want 1", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE recipient = 'lead' AND kind = 'question'`); got != int64(1) {
		t.Errorf("k2's question for lead = %v, want 1", got)
	}
	if got := r.one(`SELECT pending_updates FROM grimm_session_status WHERE id = $1`, id); got != int32(0) {
		t.Errorf("pending manager updates = %v, want 0: sub-worker news does not count", got)
	}
}

func TestAWaitingParentIsNotAutoArchivedWhileItsChildrenRun(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "kid", "c1", 0)
	r.setAgent("w1", "idle")
	r.reconcile(id)
	r.later(IdleWorkerArchiveAfter + time.Minute)
	r.setAgent("c1", "running") // keep the host's report fresh
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'lead'`); got != "idle" {
		t.Fatalf("a parent waiting on a running child was %v after %v idle", got, IdleWorkerArchiveAfter)
	}
	// once its child is done and archived, the idle parent is archived as before
	if _, err := r.as("w1", Call{Verb: "archive", Args: []string{"kid"}}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'lead'`); got != "archived" {
		t.Errorf("an idle parent with no live children = %v, want archived", got)
	}
}

func TestWaitFromAParentIsForItsChildren(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.started(id, "peer", "w2") // running, but not lead's
	r.subHire(id, "w1", "kid", "c1", 0)
	r.setAgent("c1", "idle")
	r.reconcile(id)
	out, err := r.as("w1", Call{Verb: "wait", Timeout: 1})
	if err != nil || !strings.Contains(out, "kid: idle") || strings.Contains(out, "peer") || strings.Contains(out, "still working") {
		t.Errorf("lead wait = %q, %v", out, err)
	}
}

func TestArchivingAParentArchivesItsSubtreeDeepestFirstAndKeepsResults(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	three := 3
	if err := r.s.UpdateSession(ctx, r.acct, id, SessionUpdate{MaxDepth: &three}); err != nil {
		t.Fatal(err)
	}
	r.lead(id, "lead", "w1", 4)
	r.subHire(id, "w1", "mid", "c1", 1)
	r.subHire(id, "c1", "leaf", "g1", 0)
	r.started(id, "peer", "w2")
	// the leaf's result to its (running) parent is still pending when the tree is archived
	if _, err := r.as("g1", Call{Verb: "bus-post", To: "mid", Kind: "result", Text: "Leaf findings."}); err != nil {
		t.Fatal(err)
	}
	out, err := r.as("mgr", Call{Verb: "archive", Args: []string{"lead"}})
	if err != nil || out != "archived: leaf, mid, lead" {
		t.Fatalf("archive lead = %q, %v", out, err)
	}
	if got := r.one(`SELECT string_agg(name || '=' || status, ',' ORDER BY name) FROM grimm_workers`); got != "lead=archived,leaf=archived,mid=archived,peer=running" {
		t.Errorf("workers = %v", got)
	}
	if got := r.one(`SELECT recipient FROM grimm_wakeups WHERE worker = 'leaf' AND kind = 'result'`); got != "" {
		t.Errorf("the leaf's kept result is for %q, want '' (the manager)", got)
	}
	// stop is for the target only, unless --tree
	r2 := newRig(t)
	id2 := r2.ready()
	r2.lead(id2, "lead", "w1", 3)
	r2.subHire(id2, "w1", "kid", "c1", 0)
	cancels := func() (agents []string) {
		for _, c := range r2.commands() {
			if c.Kind == hostclient.CancelAgentKind {
				agents = append(agents, c.Args["agentId"].(string))
			}
		}
		sort.Strings(agents)
		return agents
	}
	if _, err := r2.as("mgr", Call{Verb: "stop", Args: []string{"lead"}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cancels(), ","); got != "w1" {
		t.Errorf("stop lead cancelled %q, want w1", got)
	}
	if _, err := r2.as("mgr", Call{Verb: "stop", Args: []string{"lead"}, Tree: true}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cancels(), ","); got != "c1,w1,w1" {
		t.Errorf("stop --tree lead cancelled %q, want c1 and w1 again", got)
	}
}

func TestAGoneParentsChildrenMoveToTheNearestLiveAncestor(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 3)
	r.subHire(id, "w1", "k1", "c1", 0)
	r.subHire(id, "w1", "k2", "c2", 0)
	r.removeAgent("w1")
	r.later(2 * time.Minute)
	r.setAgent("c1", "running")
	r.reconcile(id)
	r.refreshFindsItGone(id, "w1")
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'lead'`); got != "archived" {
		t.Fatalf("lead = %v, want archived (gone)", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_workers WHERE name IN ('k1', 'k2') AND parent IS NULL AND status <> 'archived'`); got != int64(2) {
		t.Errorf("live children moved to the manager = %v, want 2", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE recipient = '' AND detail LIKE '%k1%' AND detail LIKE '%k2%' AND detail LIKE '%lead%'`); got != int64(1) {
		t.Errorf("the manager was not told of its new sub-workers")
	}
	// and their news now wakes the manager
	r.setAgent("c1", "idle")
	r.reconcile(id)
	if got := r.one(`SELECT recipient FROM grimm_wakeups WHERE worker = 'k1' AND summary = 'k1 finished'`); got != "" {
		t.Errorf("k1's turn end is for %q, want the manager", got)
	}
}

func TestTheCLIReadsBudgetAndTree(t *testing.T) {
	t.Parallel()
	c, err := ParseCLI([]string{"ctl", "hire", "--role", "lead", "--budget", "4", "split", "it"}, nil)
	if err != nil || c.Budget != 4 || c.Text != "split it" {
		t.Errorf("hire --budget = %+v, %v", c, err)
	}
	c, err = ParseCLI([]string{"ctl", "stop", "lead", "--tree"}, nil)
	if err != nil || !c.Tree || len(c.Args) != 1 || c.Args[0] != "lead" {
		t.Errorf("stop --tree = %+v, %v", c, err)
	}
}

func TestAWorkerPromptDescribesItsTeamOnlyWhenItHasABudget(t *testing.T) {
	t.Parallel()
	s := Session{Repo: "/w/app", Branch: "grimm/x", MaxWorkers: 20, MaxDepth: 2}
	flat := workerTreePrompt(s, Spot{Name: "athena", Role: "worker", Task: "do it"}, nil, nil)
	if !strings.Contains(flat, "Never start other agents.") || strings.Contains(flat, "## Your team") ||
		!strings.Contains(flat, "post --to grimm --kind result") {
		t.Errorf("a flat worker's prompt changed:\n%s", flat)
	}
	lead := workerTreePrompt(s, Spot{Name: "athena", Role: "lead", Task: "do it", Budget: 4}, nil, nil)
	for _, want := range []string{"## Your team", "hire budget of 4", "ctl hire", "--to athena", "archive <name...|all>"} {
		if !strings.Contains(lead, want) {
			t.Errorf("a lead's prompt lacks %q:\n%s", want, lead)
		}
	}
	if strings.Contains(lead, "Never start other agents.") {
		t.Error("a lead is told never to start agents")
	}
}
