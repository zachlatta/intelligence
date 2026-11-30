package grimm

import (
	"encoding/json"
	"fmt"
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

	// Control: a normal result post to grimm waits for updateDebounce.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "Normal result.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("result woke manager before debounce: %+v", cmds)
	}
	// Let the result flush so the queue is clean.
	r.later(updateDebounce + time.Second)
	r.reconcile(id)
	_ = r.take("send_message")
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'notice'`, id); got != int64(0) {
		t.Fatalf("result created a thread notice: %v", got)
	}

	// 1. question to grimm wakes the manager immediately (0ms elapsed) and appears un-folded in Zach's thread.
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "question", Text: "Should we include archived rows?",
	})
	if err != nil {
		t.Fatal(err)
	}
	var qSeq int64
	if _, err := fmt.Sscanf(out, "posted #%d", &qSeq); err != nil {
		t.Fatalf("post = %q", out)
	}
	r.reconcile(id) // no r.later(): must wake immediately!
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	if up.Args["agentId"] != "mgr" || !strings.Contains(text, "(question)") || !strings.Contains(text, "Should we include archived rows?") {
		t.Fatalf("immediate question wakeup = %+v", up.Args)
	}
	var qBody, qData string
	if err := r.s.DB.QueryRow(ctx, `SELECT body, data::text FROM grimm_thread WHERE session_id = $1 AND kind = 'notice' ORDER BY message_id DESC LIMIT 1`, id).Scan(&qBody, &qData); err != nil {
		t.Fatalf("missing thread notice for question: %v", err)
	}
	if !strings.Contains(strings.ToLower(qBody), "question") || !strings.Contains(qBody, "athena") || !strings.Contains(qBody, "Should we include archived rows?") {
		t.Errorf("question notice body = %q", qBody)
	}
	var qMeta map[string]any
	if err := json.Unmarshal([]byte(qData), &qMeta); err != nil {
		t.Fatal(err)
	}
	if qMeta["kind"] != "question" || qMeta["worker"] != "athena" || int64(qMeta["busId"].(float64)) != qSeq {
		t.Errorf("question notice data = %s", qData)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 2. blocker to grimm wakes the manager immediately (0ms elapsed) and appears as an error-styled notice in Zach's thread.
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: "Missing read permission on table X.",
	})
	if err != nil {
		t.Fatal(err)
	}
	var bSeq int64
	if _, err := fmt.Sscanf(out, "posted #%d", &bSeq); err != nil {
		t.Fatalf("post = %q", out)
	}
	r.reconcile(id) // no r.later(): must wake immediately!
	up = r.take("send_message")
	text, _ = up.Args["text"].(string)
	if up.Args["agentId"] != "mgr" || !strings.Contains(text, "(blocker)") || !strings.Contains(text, "Missing read permission on table X.") {
		t.Fatalf("immediate blocker wakeup = %+v", up.Args)
	}
	var bBody, bData string
	if err := r.s.DB.QueryRow(ctx, `SELECT body, data::text FROM grimm_thread WHERE session_id = $1 AND kind = 'notice' ORDER BY message_id DESC LIMIT 1`, id).Scan(&bBody, &bData); err != nil {
		t.Fatalf("missing thread notice for blocker: %v", err)
	}
	if !strings.Contains(strings.ToLower(bBody), "blocker") || !strings.Contains(bBody, "athena") || !strings.Contains(bBody, "Missing read permission on table X.") {
		t.Errorf("blocker notice body = %q", bBody)
	}
	var bMeta map[string]any
	if err := json.Unmarshal([]byte(bData), &bMeta); err != nil {
		t.Fatal(err)
	}
	if bMeta["kind"] != "blocker" || bMeta["level"] != "error" || bMeta["worker"] != "athena" || int64(bMeta["busId"].(float64)) != bSeq {
		t.Errorf("blocker notice data = %s", bData)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 3. question/blocker to all also wake the manager immediately and appear in Zach's thread.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "all", Kind: "blocker", Text: "Build cache is corrupted.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	up = r.take("send_message")
	text, _ = up.Args["text"].(string)
	if up.Args["agentId"] != "mgr" || !strings.Contains(text, "(blocker)") || !strings.Contains(text, "Build cache is corrupted.") {
		t.Fatalf("blocker --to all wakeup = %+v", up.Args)
	}
	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'notice'`, id); got != int64(3) {
		t.Errorf("thread notices = %v, want 3", got)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)

	// 4. Long blocker without --summary is refused; with --summary it wakes immediately with summary + pointer.
	long := strings.Repeat("x", MaxUnsummarizedPost+10)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: long,
	}); err == nil {
		t.Fatal("unsummarized long blocker was allowed")
	}
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Summary: "Blocked on schema mismatch.", Artifacts: []string{"logs/err.txt"}, Text: long,
	})
	if err != nil {
		t.Fatal(err)
	}
	var lSeq int64
	fmt.Sscanf(out, "posted #%d", &lSeq)
	r.reconcile(id)
	up = r.take("send_message")
	text, _ = up.Args["text"].(string)
	for _, want := range []string{"(blocker)", "Blocked on schema mismatch.", "logs/err.txt", fmt.Sprintf("bus show #%d", lSeq)} {
		if !strings.Contains(text, want) {
			t.Errorf("summarized blocker wakeup lacks %q:\n%s", want, text)
		}
	}
	var lBody string
	if err := r.s.DB.QueryRow(ctx, `SELECT body FROM grimm_thread WHERE session_id = $1 AND kind = 'notice' ORDER BY message_id DESC LIMIT 1`, id).Scan(&lBody); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Blocked on schema mismatch.", "logs/err.txt", fmt.Sprintf("bus show #%d", lSeq)} {
		if !strings.Contains(lBody, want) {
			t.Errorf("summarized blocker thread notice lacks %q:\n%s", want, lBody)
		}
	}
}

func TestQuestionAndBlockerAreNotFoldedWithBackgroundUpdates(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	r.started(id, "hermes", "w2")
	r.setAgent("mgr", "idle")

	// Queue a folded background update (wakes_manager = false) and a normal debounced result.
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, fold_key)
		VALUES ($1, $2, '', 'bg', 'Run abc123 still queued for memory.', $3, false, 'run:abc123')`, id, r.acct, r.s.now())
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "result", Text: "Parser ready.",
	}); err != nil {
		t.Fatal(err)
	}
	// Still within debounce: neither the folded update nor the result wakes yet.
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("debounced result + folded update woke manager early: %+v", cmds)
	}

	// 100ms later (still well inside 750ms debounce), hermes posts a blocker -> wakes immediately!
	r.later(100 * time.Millisecond)
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w2", Call{
		Verb: "bus-post", To: "grimm", Kind: "blocker", Text: "Need test fixture credentials.",
	}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	up := r.take("send_message")
	text, _ := up.Args["text"].(string)
	foldedIdx := strings.Index(text, "Background status (folded since last update):")
	blockerIdx := strings.Index(text, "Need test fixture credentials.")
	if foldedIdx < 0 || blockerIdx < 0 {
		t.Fatalf("wakeup missing blocker or folded section:\n%s", text)
	}
	if blockerIdx > foldedIdx {
		t.Errorf("blocker appeared inside folded background section:\n%s", text)
	}
	if !strings.Contains(text[:foldedIdx], "(blocker)") {
		t.Errorf("blocker kind not shown in actionable section:\n%s", text)
	}
	if !strings.Contains(text[foldedIdx:], "still queued for memory") {
		t.Errorf("background status not kept in folded section:\n%s", text)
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

	// 1. handoff requires --to <worker>; grimm, all, and empty (defaults to grimm) are refused.
	for _, to := range []string{"grimm", "all", "", "manager"} {
		_, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
			Verb: "bus-post", To: to, Kind: "handoff", Text: "Take over.",
		})
		e, ok := err.(*Error)
		if !ok || e.Status != 400 || !strings.Contains(e.Msg, "handoff") {
			t.Errorf("handoff --to %q = %v, want 400", to, err)
		}
	}
	// handoff to a peer worker succeeds and delivers into its session.
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "hermes", Kind: "handoff", Text: "Parser done; take the CLI.",
	})
	if err != nil || !strings.Contains(out, "delivered") {
		t.Fatalf("handoff to hermes = %q, %v", out, err)
	}
	c := r.take("send_message")
	if c.Args["agentId"] != "w2" {
		t.Fatalf("handoff delivered to %+v, want w2", c.Args)
	}

	// 2. chat --to all wakes nobody and adds no thread notice.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "all", Kind: "chat", Text: "FYI starting on parser.",
	}); err != nil {
		t.Fatal(err)
	}
	r.later(5 * time.Second)
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("chat --to all woke someone: %+v", cmds)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1`, id); got != int64(0) {
		t.Errorf("chat --to all queued wakeups = %v, want 0", got)
	}
	if got := r.one(`SELECT count(*) FROM grimm_thread WHERE session_id = $1 AND kind = 'notice'`, id); got != int64(0) {
		t.Errorf("chat --to all created thread notice = %v, want 0", got)
	}

	// 3. Invalid kind is refused and lists blocker.
	_, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{
		Verb: "bus-post", To: "grimm", Kind: "bogus", Text: "hi",
	})
	if e, ok := err.(*Error); !ok || e.Status != 400 || !strings.Contains(e.Msg, "blocker") {
		t.Errorf("invalid kind = %v, want 400 mentioning blocker", err)
	}

	// 4. Manager bus post to a worker does not suggest replying with --to grimm --kind handoff.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "bus-post", To: "athena", Kind: "chat", Text: "Focus on the lexer.",
	}); err != nil {
		t.Fatal(err)
	}
	c = r.take("send_message")
	if text, _ := c.Args["text"].(string); strings.Contains(text, "--to grimm --kind handoff") {
		t.Errorf("manager bus post suggested invalid handoff to grimm: %s", text)
	}
}

func TestWorkerPromptsDropMandatoryPlanPostAndDocumentBlocker(t *testing.T) {
	t.Parallel()
	p := workerPrompt(Session{Repo: "/r", Branch: "b"}, "athena", "researcher", "task", nil, nil)
	for _, forbidden := range []string{"post your plan", "coordinate on the bus at least once"} {
		if strings.Contains(strings.ToLower(p), forbidden) {
			t.Errorf("worker prompt still mandates %q", forbidden)
		}
	}
	for _, want := range []string{"--kind blocker", "--kind question", "optional"} {
		if !strings.Contains(strings.ToLower(p), want) {
			t.Errorf("worker prompt lacks %q", want)
		}
	}
	if !strings.Contains(CLIUsage, "blocker") {
		t.Error("CLIUsage does not document blocker kind")
	}
	c, err := ParseCLI([]string{"bus", "post", "--to", "grimm", "--kind", "blocker", "-"}, strings.NewReader("Stuck on auth.\n"))
	if err != nil || c.Verb != "bus-post" || c.To != "grimm" || c.Kind != "blocker" || c.Text != "Stuck on auth." {
		t.Errorf("ParseCLI blocker = %+v, %v", c, err)
	}

	// /fanout task prompt also does not mandate "post your plan".
	r := newRig(t)
	id := r.ready()
	if _, err := r.s.Post(t.Context(), r.acct, id, "/fanout 2 investigate the cache"); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.commands() {
		if prompt, _ := c.Args["prompt"].(string); strings.Contains(strings.ToLower(prompt), "post your plan") {
			t.Errorf("fanout prompt still mandates post your plan:\n%s", prompt)
		}
	}

	// Sub-worker prompt also drops "post your plan" and documents --kind blocker/--kind question to parent.
	sub := workerTreePrompt(Session{Repo: "/r", Branch: "b"}, Spot{Name: "kid", Role: "researcher", Task: "subtask", Parent: "lead", Depth: 1}, []string{"lead", "kid"}, nil)
	for _, forbidden := range []string{"post your plan", "coordinate on the bus at least once"} {
		if strings.Contains(strings.ToLower(sub), forbidden) {
			t.Errorf("sub-worker prompt still mandates %q", forbidden)
		}
	}
	for _, want := range []string{"--to lead --kind question", "--to lead --kind blocker", "optional"} {
		if !strings.Contains(strings.ToLower(sub), want) {
			t.Errorf("sub-worker prompt lacks %q", want)
		}
	}
}

func TestSubWorkerQuestionAndBlockerWakeParentImmediatelyWithoutDebounce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.lead(id, "lead", "w1", 2)
	r.subHire(id, "w1", "kid", "c1", 0)
	r.setAgent("w1", "idle")
	r.setAgent("mgr", "idle")

	// Control: a sub-worker's normal result to its parent waits for updateDebounce.
	if _, err := r.as("c1", Call{Verb: "bus-post", To: "lead", Kind: "result", Text: "Part 1 done."}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id)
	if cmds := r.commands(); len(cmds) != 0 {
		t.Fatalf("sub-worker result woke parent before debounce: %+v", cmds)
	}
	r.later(updateDebounce + time.Second)
	r.reconcile(id)
	up := r.take("send_message")
	if up.Args["agentId"] != "w1" {
		t.Fatalf("sub-worker result woke %+v, want w1", up.Args)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	r.setAgent("w1", "idle")

	// 1. Sub-worker question to parent wakes parent immediately (0ms elapsed, no debounce) and folds a line for the manager.
	if _, err := r.as("c1", Call{Verb: "bus-post", To: "lead", Kind: "question", Text: "Should I check legacy endpoints too?"}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id) // no r.later(): must wake parent immediately!
	up = r.take("send_message")
	text, _ := up.Args["text"].(string)
	if up.Args["agentId"] != "w1" || !strings.Contains(text, "(question)") || !strings.Contains(text, "Should I check legacy endpoints too?") {
		t.Fatalf("immediate sub-worker question wakeup = %+v", up.Args)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND recipient = '' AND NOT wakes_manager AND delivered_at IS NULL AND fold_key LIKE 'ask:%'`, id); got != int64(1) {
		t.Errorf("folded manager notice for sub-worker question = %v, want 1", got)
	}
	r.exec(`UPDATE commands SET status = 'succeeded' WHERE kind = 'send_message'`)
	r.setAgent("w1", "idle")

	// 2. Sub-worker blocker to parent wakes parent immediately (0ms elapsed, no debounce) and folds a line for the manager.
	if _, err := r.as("c1", Call{Verb: "bus-post", To: "lead", Kind: "blocker", Text: "Missing staging fixture for endpoint B."}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(id) // no r.later(): must wake parent immediately!
	up = r.take("send_message")
	text, _ = up.Args["text"].(string)
	if up.Args["agentId"] != "w1" || !strings.Contains(text, "(blocker)") || !strings.Contains(text, "Missing staging fixture for endpoint B.") {
		t.Fatalf("immediate sub-worker blocker wakeup = %+v", up.Args)
	}
	if got := r.one(`SELECT count(*) FROM grimm_wakeups WHERE session_id = $1 AND recipient = '' AND NOT wakes_manager AND delivered_at IS NULL AND fold_key LIKE 'ask:%'`, id); got != int64(2) {
		t.Errorf("folded manager notices for sub-worker question+blocker = %v, want 2", got)
	}
}
