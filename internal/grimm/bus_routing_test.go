package grimm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestQuestionAndBlockerWakeManagerImmediatelyWithoutDebounce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.setAgent("mgr", "idle")

	for _, tc := range []struct {
		kind string
		body string
	}{
		{"question", "Should we keep the legacy column?"},
		{"blocker", "Missing staging credentials for migration check."},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
				Verb: "bus-post", To: "grimm", Kind: tc.kind, Text: tc.body,
			}); err != nil {
				t.Fatalf("bus-post %s: %v", tc.kind, err)
			}
			// Reconcile immediately (0ms elapsed — well under the 750ms debounce):
			// question and blocker must wake the manager at once, not wait for debounce.
			r.reconcile(id)
			cmds := r.commands()
			if len(cmds) != 1 || cmds[0].Kind != "send_message" {
				t.Fatalf("%s did not wake manager immediately (0ms elapsed): cmds=%+v", tc.kind, cmds)
			}
			text, _ := cmds[0].Args["text"].(string)
			wantKind := "(" + tc.kind + ")"
			if !strings.Contains(text, wantKind) || !strings.Contains(text, tc.body) {
				t.Errorf("%s wakeup lacks %q or body:\n%s", tc.kind, wantKind, text)
			}
			// Must appear in Zach's thread as an update row with the kind shown in summaries.
			var threadData, threadBody string
			if err := r.s.DB.QueryRow(ctx, `SELECT body, data::text FROM grimm_messages
				WHERE session_id = $1 AND channel = 'thread' AND kind = 'update' ORDER BY id DESC LIMIT 1`, id).
				Scan(&threadBody, &threadData); err != nil {
				t.Fatalf("thread update row for %s: %v", tc.kind, err)
			}
			var td struct {
				Summaries []string `json:"summaries"`
			}
			if err := json.Unmarshal([]byte(threadData), &td); err != nil {
				t.Fatal(err)
			}
			if len(td.Summaries) == 0 || !strings.Contains(strings.Join(td.Summaries, " "), wantKind) {
				t.Errorf("%s thread summaries = %v, want %q", tc.kind, td.Summaries, wantKind)
			}
			if !strings.Contains(threadBody, wantKind) || !strings.Contains(threadBody, tc.body) {
				t.Errorf("%s thread body lacks %q or body:\n%s", tc.kind, wantKind, threadBody)
			}
			// Wakeup row must be wakes_manager=true (not folded) and record the kind.
			if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND kind = $2 AND wakes_manager AND NOT dropped`, id, tc.kind); got != int64(1) {
				t.Errorf("wakes_manager %s rows = %v, want 1", tc.kind, got)
			}
			r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
		})
	}
}

func TestResultStillDebouncesWhileBlockerBypassesDebounce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")
	r.setAgent("mgr", "idle")

	// A normal result waits for the debounce window.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "First pass done.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("result bypassed debounce at 0ms: %+v", cmds)
	}

	// 100ms later (still inside debounce), a blocker arrives and flushes immediately, carrying both.
	r.later(100 * time.Millisecond)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: "Cannot reach staging DB.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	for _, want := range []string{"(result)", "First pass done.", "(blocker)", "Cannot reach staging DB."} {
		if !strings.Contains(text, want) {
			t.Errorf("immediate flush wakeup lacks %q:\n%s", want, text)
		}
	}
}

func TestQuestionAndBlockerAreNeverFoldedWithBackgroundStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")

	// Manager is busy while a folded status line, a question, and a blocker arrive.
	r.setAgent("mgr", "running")
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, fold_key)
		VALUES ($1, $2, '', 'still queued', 'Run demo still queued for memory', $3, false, 'run:demo')`, id, r.acct, r.s.now())

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "question", Text: "Use JSON or TOML?",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: "Tests need Postgres 18.",
	}); err != nil {
		t.Fatal(err)
	}

	// Manager becomes idle -> flushes immediately without waiting for debounce.
	r.setAgent("mgr", "idle")
	r.reconcile(id)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)

	foldedIdx := strings.Index(text, "Background status (folded since last update):")
	if foldedIdx < 0 {
		t.Fatalf("missing folded section:\n%s", text)
	}
	qIdx := strings.Index(text, "Use JSON or TOML?")
	bIdx := strings.Index(text, "Tests need Postgres 18.")
	if qIdx < 0 || bIdx < 0 || qIdx > foldedIdx || bIdx > foldedIdx {
		t.Fatalf("question and blocker must appear in actionable section before folded status:\n%s", text)
	}
	if !strings.Contains(text[:foldedIdx], "(question)") || !strings.Contains(text[:foldedIdx], "(blocker)") {
		t.Errorf("actionable section lacks (question) or (blocker):\n%s", text[:foldedIdx])
	}
}

func TestBusKindRoutingRules(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")
	r.setAgent("mgr", "idle")

	// 1. handoff requires --to <worker>; grimm and all are refused.
	for _, to := range []string{"grimm", "all"} {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-post", To: to, Kind: "handoff", Text: "Take over parser.",
		})
		e, ok := err.(*Error)
		if !ok || e.Status != 400 || !strings.Contains(e.Msg, "handoff") {
			t.Errorf("handoff to %s = %v, want 400 mentioning handoff", to, err)
		}
	}
	// handoff to a peer worker still delivers straight into its session.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "hermes", Kind: "handoff", Text: "Take over parser.",
	}); err != nil {
		t.Fatalf("handoff to peer: %v", err)
	}
	c := r.take("send_message")
	if c.Args["agentId"] != "w2" {
		t.Errorf("handoff delivered to %v, want w2", c.Args["agentId"])
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 2. chat --to all wakes nobody (even after debounce).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "all", Kind: "chat", Text: "FYI: starting on lexer.",
	}); err != nil {
		t.Fatalf("chat to all: %v", err)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("chat --to all woke someone: %+v", cmds)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND delivered_at IS NULL`, id); got != int64(0) {
		t.Fatalf("chat --to all queued wakeup rows = %v, want 0", got)
	}

	// 3. question and blocker posted --to all still wake the manager immediately.
	for _, kind := range []string{"question", "blocker"} {
		body := "Broadcast " + kind + " for visibility"
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-post", To: "all", Kind: kind, Text: body,
		}); err != nil {
			t.Fatalf("%s to all: %v", kind, err)
		}
		r.reconcile(id)
		up := r.take("send_message")
		text, _ := up.Args["text"].(string)
		if !strings.Contains(text, "("+kind+")") || !strings.Contains(text, body) {
			t.Errorf("%s to all wakeup = %q", kind, text)
		}
		r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	}

	// 4. Long blocker to grimm without summary is refused with a hint (same as result/question).
	long := strings.Repeat("b", MaxUnsummarizedPost+1)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: long,
	}); err == nil {
		t.Errorf("long unsummarized blocker to grimm was allowed")
	}

	// 5. Unknown kind error lists blocker.
	_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "bogus", Text: "hello",
	})
	if e, ok := err.(*Error); !ok || e.Status != 400 || !strings.Contains(e.Msg, "blocker") {
		t.Errorf("unknown kind error = %v, want 400 mentioning blocker", err)
	}
}

func TestWorkerPromptDropsMandatoryPlanPostAndDocumentsBlocker(t *testing.T) {
	t.Parallel()
	p := workerPrompt(Session{Repo: "/r", Branch: "b"}, "athena", "researcher", "investigate bug", nil, nil)
	if strings.Contains(p, "coordinate on the bus at least once (post your plan or a handoff)") {
		t.Error("worker prompt still mandates posting a plan on the bus")
	}
	for _, want := range []string{"--kind question", "--kind blocker", "optional"} {
		if !strings.Contains(p, want) {
			t.Errorf("worker prompt lacks %q", want)
		}
	}
	// Sub-worker prompt also mentions blocker and drops mandatory plan post.
	sub := workerTreePrompt(Session{Repo: "/r", Branch: "b"}, Spot{Name: "leaf", Role: "researcher", Task: "subtask", Parent: "lead", Depth: 1}, nil, nil)
	if strings.Contains(sub, "coordinate on the bus at least once (post your plan or a handoff)") {
		t.Error("sub-worker prompt still mandates posting a plan on the bus")
	}
	if !strings.Contains(sub, "--kind blocker") {
		t.Error("sub-worker prompt lacks --kind blocker")
	}
	// CLIUsage documents blocker.
	if !strings.Contains(CLIUsage, "chat|handoff|question|blocker|result") {
		t.Errorf("CLIUsage does not list blocker kind")
	}
}

func TestFanoutTaskDoesNotMandateAPlanPost(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	if _, err := r.s.Post(t.Context(), r.acct, id, "/fanout 2 investigate the cache"); err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, c := range r.commands() {
		prompt, _ := c.Args["prompt"].(string)
		if !strings.Contains(prompt, "fan-out") {
			continue
		}
		seen++
		if strings.Contains(strings.ToLower(prompt), "post your plan") {
			t.Errorf("fanout task still mandates a plan post:\n%s", prompt)
		}
	}
	if seen == 0 {
		t.Fatal("no fan-out worker prompt was sent")
	}
}

func TestSubWorkerBlockerWakesParentImmediatelyAndFoldsForManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "lead", "w1")
	r.exec(`UPDATE grimm_workers SET hire_budget = 2 WHERE session_id = $1 AND name = 'lead'`, id)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "hire", Role: "researcher", Name: "leaf", Text: "check schema"}); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE grimm_workers SET agent_id = 'w2', status = 'running', seen_at = $2 WHERE session_id = $1 AND name = 'leaf'`, id, r.s.now())
	r.setAgent("w1", "idle")
	r.setAgent("mgr", "idle")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message' OR kind = 'create_agent'`)

	// Sub-worker posts blocker to its parent -> parent wakes immediately (0ms elapsed),
	// manager gets a folded line (does not wake on its own).
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "lead", Kind: "blocker", Text: "Need read access to mirror DB.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	cmds := r.commands()
	if len(cmds) != 1 || cmds[0].Kind != "send_message" || cmds[0].Args["agentId"] != "w1" {
		t.Fatalf("sub-worker blocker did not wake parent immediately: %+v", cmds)
	}
	text, _ := cmds[0].Args["text"].(string)
	if !strings.Contains(text, "(blocker)") || !strings.Contains(text, "Need read access to mirror DB.") {
		t.Errorf("parent wakeup = %q", text)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND recipient = '' AND NOT wakes_manager AND detail LIKE '%blocker%Need read access%'`, id); got != int64(1) {
		t.Errorf("folded manager lines for sub-worker blocker = %v, want 1", got)
	}
}

func TestManagerQuestionAndBlockerToAllDoNotWakeItself(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.setAgent("mgr", "idle")

	for _, kind := range []string{"question", "blocker"} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
			Verb: "bus-post", To: "all", Kind: kind, Text: "Manager broadcast " + kind,
		}); err != nil {
			t.Fatalf("manager %s to all: %v", kind, err)
		}
		if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND recipient = '' AND delivered_at IS NULL`, id); got != int64(0) {
			t.Fatalf("manager %s to all queued %v wakeup rows for itself, want 0", kind, got)
		}
		r.reconcile(id)
		if cmds := r.commands(); len(cmds) != 0 {
			t.Fatalf("manager %s to all woke itself: %+v", kind, cmds)
		}
	}
}
