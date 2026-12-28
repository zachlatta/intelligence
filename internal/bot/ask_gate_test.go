package bot

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// What a check is held to (ask_gate.go). Every name, text and time here is invented.

// newGateFixture is one whose questions need a check.
func newGateFixture(t *testing.T) *askFixture {
	t.Helper()
	f := newAskFixture(t)
	f.s.CheckAsks = true
	return f
}

// verdicts is what became of the questions, in order, from the read to the owner: "path verdict".
func (f *askFixture) verdicts(want ...string) {
	f.t.Helper()
	got := f.count1(`SELECT coalesce(string_agg(path || ' ' || verdict, ', ' ORDER BY id), '') FROM bot_ask_log`)
	f.t.Logf("trace: %s", f.count1(`SELECT coalesce(string_agg(l.path || ': ' || coalesce((SELECT string_agg(c.source || ' -> ' || c.outcome, ' + ' ORDER BY c.item) FROM bot_ask_checks c
		WHERE c.id = l.check_id AND c.kind <> 'words'), 'no check') || ' => ' || l.verdict, ' ; ' ORDER BY l.id), '') FROM bot_ask_log l`))
	if got != strings.Join(want, ", ") {
		f.t.Errorf("the log has %q, want %q", got, strings.Join(want, ", "))
	}
}

var checkIDRe = regexp.MustCompile("--check ([0-9a-f-]{36})")

// sentBack is the id that refusal err gives to ask again with.
func (f *askFixture) sentBack(err error, says ...string) string {
	f.t.Helper()
	wantStatus(f.t, err, 422)
	has(f.t, "the refusal", err.Error(), says...)
	m := checkIDRe.FindStringSubmatch(err.Error())
	if m == nil {
		f.t.Fatalf("no check id in %v", err)
	}
	return m[1]
}

// approves has the owner grant the fixture's permission now.
func (f *askFixture) approves(id string) {
	f.t.Helper()
	f.exec(`UPDATE agent_approval_tokens SET status = 'approved', scope = requested_scope, scope_value = '', actions = requested_actions, ttl_seconds = 3600, decided_at = $1, decided_by = 'account:ann',
		expires_at = $1::timestamptz + interval '1 hour', claimed_at = $1, token_hash = id::text WHERE id = $2`, f.clock.Now(), id)
}

func decision(title, body string) Notice {
	return Notice{Title: title, Body: body, Reason: ReasonDecision, Kind: "money"}
}

// Two permissions that were granted minutes before are not asked for again.
func TestGrantedPermissionsAreNotAskedForAgain(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	other := f.count1(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		SELECT account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, 'claim-two', request_expires_at, created_at FROM agent_approval_tokens WHERE id = '` + f.permission + `' RETURNING id::text`)
	turn := f.background("alpha-bot")
	ask := decision("Two permissions", "Approve "+link("agent-tokens", f.permission)+" and "+link("agent-tokens", other)+" when you have a moment.")
	id := f.sentBack(errOf(f.tryNotify(turn, ask)), "came with no check", "permission:"+f.permission, "ask")
	// both are approved between the check and the question
	f.exec(`UPDATE agent_approval_tokens SET status = 'approved', scope = requested_scope, scope_value = '', actions = requested_actions, ttl_seconds = 3600, decided_at = $1, decided_by = 'account:ann',
		expires_at = $1::timestamptz + interval '1 hour', claimed_at = $1, token_hash = id::text WHERE id IN ($2, $3)`, f.clock.Now(), f.permission, other)
	ask.Check = id
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "the owner approved it", "not needed")
	f.wantPosts("suppressed", "")
	if n := f.count(`SELECT count(*) FROM notification_events`); n != 0 {
		t.Errorf("%d notices", n)
	}
	f.verdicts("notice sent_back", "notice suppressed")
}

func errOf[T any](_ T, err error) error { return err }

// A proposal that a launch grant covers is the bot's to launch, not the owner's to approve: neither filed nor asked about.
func TestAProposalThatAGrantCoversIsNotAskedAbout(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	req := workflow.ProposalRequest{Operation: "run", WorkflowID: f.workflow, Input: "Fix the docs", Repo: "/w/app", Summary: "Docs"}
	gate := func(turn string, r workflow.ProposalRequest) error {
		_, err := f.s.GateAsk(f.ctx, f.ann, "host-1", turn, AskGate{Check: r.Check, Filing: &r})
		return err
	}
	req.Check = f.sentBack(gate(turn, req), "nothing covers it")
	if err := gate(turn, req); err != nil {
		t.Fatalf("with its check: %v", err)
	}
	for name, c := range map[string]struct {
		until   time.Time
		actions []string
		repos   []string
		change  string
		covered bool
	}{
		"covered":                 {f.clock.Now().Add(time.Hour), []string{"launch"}, []string{"/w/app"}, "", true},
		"no launch":               {f.clock.Now().Add(time.Hour), []string{"approve"}, nil, "", false},
		"another repository":      {f.clock.Now().Add(time.Hour), []string{"launch"}, []string{"/w/other"}, "", false},
		"expired":                 {f.clock.Now().Add(-time.Second), []string{"launch"}, nil, "", false},
		"revoked":                 {f.clock.Now().Add(time.Hour), []string{"launch"}, nil, `UPDATE agent_approval_tokens SET revoked_at = now() WHERE bot_id IS NOT NULL`, false},
		"only the owner's to say": {f.clock.Now().Add(time.Hour), []string{"launch"}, nil, `INSERT INTO workflow_proposal_routes (account_id, proposal_id, revision, first_filed_at, owner_need) SELECT account_id, id, revision, now(), 'money' FROM workflow_proposals`, false},
	} {
		f.exec(`DELETE FROM agent_approval_tokens WHERE bot_id IS NOT NULL`)
		f.exec(`DELETE FROM workflow_proposal_routes`)
		f.exec(`UPDATE workflow_proposals SET repo = '/w/app' WHERE id = $1`, f.proposal)
		f.grant("alpha-bot", c.until, c.actions, c.repos...)
		if c.change != "" {
			f.exec(c.change)
		}
		got := f.outcomes(f.checks(turn, CheckRequest{Ask: "The proposal", Requests: []string{f.proposal}}))
		if want := map[bool]string{true: "done", false: "ask"}[c.covered]; got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
		if name == "only the owner's to say" {
			req.OwnerNeed = "money"
		}
		err := gate(turn, req)
		if req.OwnerNeed = ""; c.covered != (err != nil && Status(err) == 409) {
			t.Errorf("%s: filing it = %v", name, err)
		}
	}
	f.exec(`DELETE FROM workflow_proposal_routes`)
	f.exec(`DELETE FROM agent_approval_tokens WHERE bot_id IS NOT NULL`)
	f.grant("alpha-bot", f.clock.Now().Add(time.Hour), []string{"launch"}, "/w/app")
	_, err := f.tryNotify(turn, Notice{Title: "Start it?", Body: "The docs run.", Reason: ReasonDecision, Request: f.proposal})
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "launch it yourself")
	f.wantPosts("suppressed", "")
}

// The owner chose the queue's mode already. That the queue is stopped is another matter.
func TestAChosenQueueModeIsNotAskedForAgain(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	ask := decision("Turn the queue on?", "Open /queue and choose land.")
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), "intelligence bot check", "--queue")
	check := func() AskCheck {
		return f.checks(turn, CheckRequest{Ask: ask.Title, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}})
	}
	c := check()
	if f.outcomes(c) != "ask" || !c.NeedsOwner {
		t.Fatalf("while it is in shadow: %+v", c)
	}
	f.exec(`UPDATE repo_queue_settings SET mode = 'land', stopped = true, stopped_at = now(), stopped_reason = 'a release check failed'`)
	ask.Check = c.ID
	_, err = f.tryNotify(turn, ask)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "is set to land", "by account:ann", "Apart from that it is stopped now: a release check failed")
	if c = check(); f.outcomes(c) != "done" || c.NeedsOwner {
		t.Errorf("once it is on: %+v", c)
	}
	f.wantPosts("suppressed", "")
	f.verdicts("notice sent_back", "notice suppressed")
}

// A step that only the owner decides is one question, with its own card, whatever a chat said; another ask of the run is another.
func TestAnOwnersStepIsAskedOnceWithItsCard(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.asksAgain(f.run, f.clock.Now())
	turn := f.background("alpha-bot")
	f.ownerSays("alpha-bot", "yes, ship it")
	ask := Notice{Title: "Ship it?", Body: "The checks passed.", Reason: ReasonDecision, Request: f.run}
	ask.Check = f.sentBack(errOf(f.tryNotify(turn, ask)), "a yes in a chat is none", "yes, ship it")
	n, err := f.tryNotify(turn, ask)
	if err != nil || n.Post != PostPosted {
		t.Fatalf("asked = %+v, %v", n, err)
	}
	if got := f.count1(`SELECT card_kind || ' ' || card_id FROM notification_events`); got != "run "+f.run {
		t.Errorf("its card is %q", got)
	}
	f.says(turn, "Asked.")
	// another bot, or the same later, finds it asked
	for _, slug := range []string{"beta-bot", "alpha-bot"} {
		turn = f.background(slug)
		_, err = f.tryNotify(turn, ask)
		wantStatus(t, err, 409)
		has(t, "the refusal", err.Error(), "asks the owner this already", n.PostID, "--join")
		f.says(turn, "I wait.")
	}
	if n := f.count(`SELECT count(*) FROM needs_you`); n != f.count(`SELECT count(DISTINCT kind || id) FROM needs_you`) || f.count(`SELECT count(*) FROM notification_events`) != 1 {
		t.Error("it is before the owner more than once")
	}
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, kind, at) VALUES ($1, $2, 'signoff_approved', now())`, f.run, f.ann)
	turn = f.background("beta-bot")
	_, err = f.tryNotify(turn, ask)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "its sign-off was approved")
}

// An ordinary question of a run has no card: the owner is sent to its page.
func TestARunsQuestionGoesToItsPage(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.exec(`UPDATE workflow_versions SET definition = '{"steps":[{"title":"Build"}]}'`)
	f.asksAgain(f.run, f.clock.Now())
	turn := f.background("alpha-bot")
	ask := decision("A run needs you", "Answer it on its page: "+link("workflow-runs", f.run))
	ask.Check = f.sentBack(errOf(f.tryNotify(turn, ask)), "on its own page, /workflow-runs/"+f.run)
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("asked = %+v, %v", n, err)
	}
	f.verdicts("notice sent_back", "notice asked")
}

// A check counts for the question it was made for, in its turn, for ten minutes, while nothing of it changed.
func TestOnlyAFreshCheckOfTheTurnCounts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		before func(f *askFixture, turn string, n *Notice) string // answers the turn that asks
		says   string
	}{
		"another turn's": {func(f *askFixture, turn string, _ *Notice) string {
			f.says(turn, "Later.")
			return f.background("alpha-bot")
		}, "not one that this turn made"},
		"another bot's": {func(f *askFixture, _ string, _ *Notice) string { return f.background("beta-bot") }, "not one that this turn made"},
		"an old one":    {func(f *askFixture, turn string, _ *Notice) string { f.clock.Add(11 * time.Minute); return turn }, "more than 10 minutes ago"},
		"another question's": {func(_ *askFixture, turn string, n *Notice) string {
			n.Title = "Buy a boat?"
			return turn
		}, "of another question"},
		"a changed proposal": {func(f *askFixture, turn string, _ *Notice) string {
			f.exec(`UPDATE workflow_proposals SET revision = 2, input = 'More' WHERE id = $1`, f.proposal)
			return turn
		}, "changed since the check"},
		"a new target": {func(f *askFixture, turn string, n *Notice) string {
			n.Body += " And " + link("agent-tokens", f.permission)
			return turn
		}, "no such reading of permission:"},
		"new words of the owner's": {func(f *askFixture, turn string, _ *Notice) string {
			f.ownerSays("alpha-bot", "Leave it for spring.")
			return turn
		}, "Leave it for spring."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			turn := f.background("alpha-bot")
			ask := decision("Start it?", "It is "+link("workflow-proposals", f.proposal)+".")
			ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Requests: []string{f.proposal}}).ID
			turn = c.before(f, turn, &ask)
			ask.Check = f.sentBack(errOf(f.tryNotify(turn, ask)), c.says)
			f.wantPosts("sent back", "")
			if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
				t.Errorf("with the check it was given = %+v, %v", n, err)
			}
			f.verdicts("notice sent_back", "notice asked")
		})
	}
}

// A sign-off that was replaced by a newer ask of the run is another decision.
func TestAReplacedSignoffIsCheckedAgain(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.asksAgain(f.run, f.clock.Now())
	turn := f.background("alpha-bot")
	ask := Notice{Title: "Ship it?", Body: "The checks passed.", Reason: ReasonDecision, Request: f.run}
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Requests: []string{f.run}}).ID
	f.asksAgain(f.run, f.clock.Now())
	ask.Check = f.sentBack(errOf(f.tryNotify(turn, ask)), "changed since the check")
	if _, err := f.tryNotify(turn, ask); err != nil {
		t.Fatal(err)
	}
}

// Of a question about several things only what still needs an answer goes on.
func TestOnlyTheUncoveredPartIsAsked(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now(), decided_by = 'account:ann' WHERE id = $1`, f.proposal)
	turn := f.background("alpha-bot")
	ask := decision("Two things", "Approve "+link("workflow-proposals", f.proposal)+" and "+link("agent-tokens", f.permission)+".")
	f.sentBack(errOf(f.tryNotify(turn, ask)), "part of it needs no answer", "Leave these out", "the proposal is rejected")
	ask.Body = "Approve " + link("agent-tokens", f.permission) + ": only you can give it."
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Requests: []string{f.permission}}).ID
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("the rest = %+v, %v", n, err)
	}
	f.verdicts("notice sent_back", "notice asked")
}

// A run that a question links to as background, and that waits for nobody, stops no question.
func TestALinkedRunThatEndedIsOnlyBackground(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.exec(`UPDATE workflow_runs SET status = 'failed' WHERE id = $1`, f.run)
	turn := f.background("alpha-bot")
	ask := decision("Pay for a bigger machine?", "The small one ran out in "+link("workflow-runs", f.run)+".")
	ask.Check = f.sentBack(errOf(f.tryNotify(turn, ask)), "the run is failed")
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("asked = %+v, %v", n, err)
	}
	// named as what is decided, it is no background
	ask.Request, ask.Check = f.run, ""
	_, err := f.tryNotify(f.background("beta-bot"), ask)
	wantStatus(t, err, 409)
}

// What cannot be read is not guessed: nothing is asked, that is on record, and the next try reads it anew.
func TestAnUnreadableStateAsksNothing(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	ask := decision("Turn the queue on?", "Choose land on /queue.")
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}).ID
	f.exec(`ALTER TABLE repo_queue_settings RENAME TO away`)
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 503)
	has(t, "the refusal", err.Error(), "cannot be read now", "Do not ask the owner to look for you")
	f.wantPosts("unreadable", "")
	f.exec(`ALTER TABLE away RENAME TO repo_queue_settings`)
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("once it can be read = %+v, %v", n, err)
	}
	f.verdicts("notice blocked", "notice asked")
}

// Two bots ask one thing at the same moment: one question goes out.
func TestTwoBotsAtOnceAskOnce(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	var turns, ids []string
	want := CheckRequest{Ask: "Turn the queue on?", Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}
	for _, slug := range []string{"alpha-bot", "beta-bot"} {
		turn := f.background(slug)
		turns, ids = append(turns, turn), append(ids, f.checks(turn, want).ID)
	}
	errs := make(chan error, 2)
	for i, turn := range turns {
		go func() {
			n := decision(want.Ask, "Choose land on /queue.")
			n.Check, n.New = ids[i], true
			errs <- errOf(f.tryNotify(turn, n))
		}()
	}
	got := []int{0, 0}
	for i := range got {
		if err := <-errs; err != nil {
			got[i] = Status(err)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{0, 409}) {
		t.Errorf("the two = %v, want one asked and one told to join", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != 1 {
		t.Errorf("%d questions", n)
	}
}

// A question that waited behind another is read again before it is shown, and one that is shown closes, with its
// notice, once what it asked for came about elsewhere. What asked hears it.
func TestQuestionsSettledElsewhereCloseBeforeAndAfterTheyAreShown(t *testing.T) {
	t.Parallel()
	for _, shown := range []bool{true, false} {
		f := newGateFixture(t)
		turn := f.background("alpha-bot")
		var first string
		if !shown {
			n := decision("Which park?", "Maple or Oak.")
			n.Check = f.checks(turn, CheckRequest{Ask: n.Title}).ID
			first = valOf(f.tryNotify(turn, n)).PostID
			f.says(turn, "Asked.")
			turn = f.background("alpha-bot")
		}
		ask := decision("Turn the queue on?", "Choose land on /queue.")
		ask.New = true
		ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}).ID
		n, err := f.tryNotify(turn, ask)
		if err != nil || (n.Post == PostPosted) != shown {
			t.Fatalf("asked = %+v, %v", n, err)
		}
		f.says(turn, "Asked.")
		f.exec(`UPDATE repo_queue_settings SET mode = 'land'`)
		if first != "" {
			f.post1("alpha-bot", owner, NewMessage{Text: "Oak.", PostID: first})
		}
		f.pass()
		f.pass()
		if got := f.count1(`SELECT status || ' ' || withdraw_reason FROM bot_owner_posts WHERE id = '` + n.PostID + `'`); !strings.HasPrefix(got, "withdrawn settled already") {
			t.Errorf("shown %v: the question is %q", shown, got)
		}
		if open := f.count(`SELECT count(*) FROM notification_events WHERE card_post_id = $1 AND card_closed_at IS NULL`, n.PostID); open != 0 {
			t.Errorf("shown %v: %d notices of it are still open", shown, open)
		}
		if told := f.count(`SELECT count(*) FROM bot_messages WHERE origin_class = 'system' AND body LIKE 'Your question to the owner, "Turn the queue on?", is closed%'`); told != 1 {
			t.Errorf("shown %v: what asked heard it %d times", shown, told)
		}
		if n := f.count(`SELECT count(*) FROM bot_ask_log WHERE verdict = 'closed'`); n != 1 {
			t.Errorf("shown %v: %d closed", shown, n)
		}
		f.t.Logf("trace: %s", f.count1(`SELECT string_agg(path || ' ' || verdict, ' ; ' ORDER BY id) FROM bot_ask_log`))
	}
}

func valOf[T any](v T, _ error) T { return v }

// A queued question whose state cannot be read waits, on record once, and is shown when it can be.
func TestAQueuedQuestionWaitsWhileItsStateCannotBeRead(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	park := decision("Which park?", "Maple or Oak.")
	park.Check = f.checks(turn, CheckRequest{Ask: park.Title}).ID
	first := valOf(f.tryNotify(turn, park))
	f.says(turn, "Asked.")
	turn = f.background("alpha-bot")
	ask := decision("Turn the queue on?", "Choose land on /queue.")
	ask.New = true
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}).ID
	n := valOf(f.tryNotify(turn, ask))
	f.says(turn, "Asked.")
	f.exec(`DELETE FROM repo_queue_settings`)
	f.post1("alpha-bot", owner, NewMessage{Text: "Oak.", PostID: first.PostID})
	f.pass()
	f.pass()
	status := func() string {
		return f.count1(`SELECT status FROM bot_owner_posts WHERE id = '` + n.PostID + `'`)
	}
	if got := status(); got != PostWaiting {
		t.Errorf("it is %s while it cannot be read", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_ask_log WHERE path = 'queued' AND verdict = 'blocked'`); n != 1 {
		t.Errorf("%d on record as blocked", n)
	}
	f.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')`, f.ann, queueRepo)
	f.pass()
	if got := status(); got != PostPosted {
		t.Errorf("it is %s once it can be", got)
	}
}

// Urgent notices, what is no question, and a bot that was told of none of this go through.
func TestWhatIsNeverHeld(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	f.exec(`UPDATE bots SET allow_emergency_notices = true WHERE slug = 'alpha-bot'`)
	turn := f.background("alpha-bot")
	for _, urgency := range []string{UrgencyUrgent, UrgencyEmergency} {
		if n, err := f.tryNotify(turn, Notice{Title: "Water!", Body: "The pipe burst. Shut it off? " + link("agent-tokens", f.permission), Reason: ReasonDecision, Urgency: urgency}); err != nil || !n.Notified {
			t.Errorf("%s = %+v, %v", urgency, n, err)
		}
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Both runs are done. Nothing needs you."); err != nil {
		t.Errorf("a status report: %v", err)
	}
	f.says(turn, "Told.")
	f.exec(`UPDATE bots SET legacy_prompt = true WHERE slug = 'beta-bot'`)
	turn = f.background("beta-bot")
	if n, err := f.tryNotify(turn, decision("Which boat?", "Red or blue.")); err != nil || n.Post != PostPosted {
		t.Errorf("a bot with its old prompt = %+v, %v", n, err)
	}
	f.says(turn, "Asked.")
	turn = f.background("beta-bot")
	ask := decision("Which oar?", "Long or short.")
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title}).ID
	if n := valOf(f.tryNotify(turn, ask)); f.count(`SELECT count(*) FROM bot_owner_posts WHERE id = $1 AND check_id = $2`, n.PostID, ask.Check) != 1 {
		t.Error("one that made a check all the same does not keep it")
	}
	f.verdicts("notice urgent", "notice urgent", "notice unchecked", "notice asked")
}

// Channels: @owner in a topic needs a check too, and nothing is posted without one.
func TestATopicsQuestionNeedsACheck(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.working("alpha-bot")
	post := func(check, text string) error {
		return errOf(f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "Boats", Text: text, Kind: "money", Check: check}))
	}
	id := f.sentBack(post("", "@owner red or blue?"), "came with no check")
	if n := f.count(`SELECT count(*) FROM comms_messages`); n != 0 {
		t.Errorf("%d messages of a question that was sent back", n)
	}
	if err := post("", "The boats are in the shed."); err != nil {
		t.Errorf("what asks nothing: %v", err)
	}
	if err := post(id, "@owner red or blue?"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE check_id = $1`, id); n != 1 {
		t.Error("the question does not keep its check")
	}
	f.verdicts("topic sent_back", "topic asked")
}

// A goal's question needs a check, and is read again as its turn settles: with nothing left to ask it goes on.
func TestAGoalsQuestionIsCheckedAndReadAgain(t *testing.T) {
	t.Parallel()
	for _, settled := range []bool{false, true} {
		f := newGateFixture(t)
		b, err := f.s.Get(f.ctx, f.ann, "alpha-bot")
		if err != nil {
			t.Fatal(err)
		}
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Paint the shed", Objective: "Paint the shed"})
		if err != nil {
			t.Fatal(err)
		}
		f.runGoalTurnToEnd(b.ID, func(turn string) {
			in := CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Looked", Reason: "May I start? " + link("workflow-proposals", f.proposal)}
			in.Check = f.sentBack(errOf(f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, in)), "came with no check")
			if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, in); err != nil {
				t.Fatal(err)
			}
			if settled {
				f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now(), decided_by = 'account:ann' WHERE id = $1`, f.proposal)
			}
		}, "")
		posts := f.count(`SELECT count(*) FROM bot_owner_posts WHERE goal_id = $1 AND check_id IS NOT NULL`, g.ID)
		status := f.count1(`SELECT status FROM bot_goals WHERE id = '` + g.ID + `'`)
		if settled && (posts != 0 || status == GoalNeedsInput) || !settled && (posts != 1 || status != GoalNeedsInput) {
			t.Errorf("settled %v: %d questions, and the goal is %s", settled, posts, status)
		}
		want := []string{"goal sent_back", "goal asked"}
		if settled {
			want = append(want, "goal closed")
		}
		f.verdicts(want...)
	}
}

// Off, nothing is refused, read or closed for a check, and what was held before is not asked by itself.
func TestTheChecksCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	ask := decision("Turn the queue on?", "Choose land on /queue.")
	ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}).ID
	f.exec(`UPDATE repo_queue_settings SET mode = 'land'`)
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 409)
	before := f.count1(`SELECT string_agg(status || revision, ',') FROM workflow_proposals`) + f.count1(`SELECT string_agg(status, ',') FROM agent_approval_tokens`)
	f.s.CheckAsks = false
	f.pass()
	f.wantPosts("turned off", "")
	if after := f.count1(`SELECT string_agg(status || revision, ',') FROM workflow_proposals`) + f.count1(`SELECT string_agg(status, ',') FROM agent_approval_tokens`); after != before {
		t.Errorf("the requests went from %s to %s", before, after)
	}
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("turned off = %+v, %v", n, err)
	}
	f.pass()
	f.wantPosts("with nothing to close it", "posted Turn the queue on?")
	f.verdicts("notice suppressed")
}

// A topic's question that was settled elsewhere stops waiting there too, and its bot hears it beside its main chat.
func TestATopicsQuestionClosesOnceItIsSettled(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.working("alpha-bot")
	c := f.checks(turn, CheckRequest{Ask: "The queue", Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}})
	p, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "The queue", Text: "@owner choose land on /queue?", Kind: "money", Check: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	f.says(turn, "Asked.")
	f.wantTopic("asked", p.Topic.ID, TopicWaitingOwner, 1)
	f.exec(`UPDATE repo_queue_settings SET mode = 'land'`)
	f.pass()
	f.pass()
	f.wantTopic("settled", p.Topic.ID, TopicOpen, 0)
	if got := f.owes(); strings.Contains(got, "The queue") {
		t.Errorf("it is still owed: %s", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages m JOIN bot_threads h ON h.id = m.thread_id WHERE m.body LIKE 'Your question to the owner, "The queue", is closed%' AND h.topic_id IS NULL`); n != 1 {
		t.Errorf("the bot heard of it %d times beside the topic", n)
	}
}

// A container bot is told that the owner is asked already, and nothing of who asks or where.
func TestAContainerBotLearnsNothingOfAnotherBotsQuestion(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("alpha-bot")
	want := CheckRequest{Ask: "Turn the queue on?", Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}
	ask := decision(want.Ask, "Choose land on /queue.")
	ask.Check = f.checks(turn, want).ID
	n, err := f.tryNotify(turn, ask)
	if err != nil {
		t.Fatal(err)
	}
	other := f.background("beta-bot")
	f.exec(`UPDATE bots SET runtime = 'container' WHERE slug = 'beta-bot'`)
	x := f.checks(other, want).Items[1]
	if x.Outcome != "pending" {
		t.Errorf("it is %s", x.Outcome)
	}
	hasNot(t, "what it is told", x.State, "alpha-bot", n.PostID)
}

// A goal cannot join another bot's question. Its own waits behind that, unseen, and closes with what both asked for.
func TestAGoalsQuestionWaitsBehindTheSameOne(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	turn := f.background("beta-bot")
	want := CheckRequest{Ask: "Turn the queue on?", Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}
	ask := decision(want.Ask, "Choose land on /queue.")
	ask.Check = f.checks(turn, want).ID
	if _, err := f.tryNotify(turn, ask); err != nil {
		t.Fatal(err)
	}
	f.says(turn, "Asked.")
	b, err := f.s.Get(f.ctx, f.ann, "alpha-bot")
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Faster landings", Objective: "Faster landings"})
	if err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turn string) {
		in := CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Looked", Reason: "Choose land on /queue."}
		in.Check = f.checks(turn, CheckRequest{Ask: g.ID, Queue: want.Queue}).ID
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, in); err != nil {
			t.Fatal(err)
		}
	}, "")
	f.pass()
	f.wantPosts("both asked", "posted Turn the queue on?; waiting Faster landings")
	if n := f.count(`SELECT count(*) FROM notification_events WHERE card_post_id IS NOT NULL`); n != 1 {
		t.Errorf("%d notices", n)
	}
	f.exec(`UPDATE repo_queue_settings SET mode = 'land'`)
	f.pass()
	f.wantPosts("settled", "withdrawn Turn the queue on?; withdrawn Faster landings")
	if got := f.count1(`SELECT status FROM bot_goals WHERE id = '` + g.ID + `'`); got == GoalNeedsInput {
		t.Error("the goal still waits")
	}
}

func TestQueuePageInAText(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Choose land on /queue.": true, "The `/queue` switch": true, "[here](https://app.example.com/queue)": true, "https://app.example.com/queue?repo=x": true,
		"The queue is long.": false, "See docs/queue.md": false, "/queued work": false, "https://app.example.com/a/queue-3": false,
	} {
		if got := queuePageRe.MatchString(text); got != want {
			t.Errorf("%q = %v", text, got)
		}
	}
}

// A question whose state never can be read again counts as blocked after a while, on record and told once, and holds up no other.
func TestAQueuedQuestionThatIsNeverReadableHoldsUpNothing(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	ask := func(n Notice, r CheckRequest) Notified {
		t.Helper()
		turn := f.background("alpha-bot")
		n.New, r.Ask = true, n.Title
		n.Check = f.checks(turn, r).ID
		out, err := f.tryNotify(turn, n)
		if err != nil {
			t.Fatal(err)
		}
		f.says(turn, "Asked.")
		return out
	}
	first := ask(decision("Which park?", "Maple or Oak."), CheckRequest{})
	stuck := ask(decision("Turn the queue on?", "Choose land on /queue."), CheckRequest{Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}})
	last := ask(decision("Which boat?", "Red or blue."), CheckRequest{})
	f.exec(`DELETE FROM repo_queue_settings`)
	f.post1("alpha-bot", owner, NewMessage{Text: "Oak.", PostID: first.PostID})
	status := func(id string) string {
		return f.one(`SELECT status || CASE WHEN blocked_at IS NULL THEN '' ELSE ' blocked' END FROM bot_owner_posts WHERE id = $1`, id)
	}
	f.pass()
	if a, b := status(stuck.PostID), status(last.PostID); a != "waiting" || b != "posted" {
		t.Errorf("at first it is %s, and the one after it %s", a, b)
	}
	f.exec(`UPDATE bot_owner_posts SET status = 'answered', closed_at = now() WHERE id = $1`, last.PostID)
	for range 4 {
		f.clock.Add(6 * time.Minute)
		f.pass()
	}
	if got := status(stuck.PostID); got != "waiting blocked" {
		t.Errorf("after a while it is %s", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE origin_class = 'system' AND body LIKE 'The question to the owner "Turn the queue on?" is blocked%'`); n != 1 {
		t.Errorf("what asked was told %d times", n)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE card_post_id = $1`, stuck.PostID); n != 0 {
		t.Error("the owner was asked it")
	}
	if n := f.count(`SELECT count(*) FROM bot_ask_log WHERE verdict = 'blocked'`); n != 2 {
		t.Errorf("%d on record, want one at first and one as it counts as blocked", n)
	}
	for { // it hears the answer about the park, and that this one is blocked
		told := f.one(`SELECT coalesce((SELECT t.id::text FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'alpha-bot' AND t.status IN ('starting', 'queued') ORDER BY t.status DESC, t.created_at LIMIT 1), '')`)
		if told == "" {
			break
		}
		f.atWork(told, "agent-"+told[:8])
		f.says(told, "I leave it.")
	}
	next := ask(decision("Which oar?", "Long or short."), CheckRequest{})
	f.pass()
	if got := status(next.PostID); got != "posted" {
		t.Errorf("a later question is %s", got)
	}
	f.exec(`UPDATE bot_owner_posts SET status = 'answered', closed_at = now() WHERE id = $1`, next.PostID)
	f.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')`, f.ann, queueRepo)
	f.pass()
	if got := status(stuck.PostID); got != "posted" {
		t.Errorf("once it can be read it is %s", got)
	}
}

// A goal's turn settles though what its question is about can never be read, and the question stays on record as blocked,
// in the main chat's queue or, of a bot with one chat for all, with its goal.
func TestAGoalsTurnSettlesWhenItsQuestionIsNeverReadable(t *testing.T) {
	t.Parallel()
	for _, main := range []bool{true, false} {
		f := newGateFixture(t)
		f.ownerMain("alpha-bot", main)
		b, err := f.s.Get(f.ctx, f.ann, "alpha-bot")
		if err != nil {
			t.Fatal(err)
		}
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Faster landings", Objective: "Faster landings"})
		if err != nil {
			t.Fatal(err)
		}
		turn := f.runGoalTurnToEnd(b.ID, func(turn string) {
			in := CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Looked", Reason: "Choose land on /queue."}
			in.Check = f.checks(turn, CheckRequest{Ask: g.ID, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}).ID
			if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, in); err != nil {
				t.Fatal(err)
			}
			f.exec(`DELETE FROM repo_queue_settings`)
		}, "")
		if f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND settled_at IS NOT NULL`, turn.ID) != 1 {
			t.Fatalf("main %v: its turn did not settle", main)
		}
		for range 3 {
			f.clock.Add(6 * time.Minute)
			f.pass()
		}
		has(t, "the goal", f.one(`SELECT status || ': ' || blocked_reason FROM bot_goals WHERE id = $1`, g.ID), map[bool]string{true: "needs_input", false: "paused"}[main], "locked", "read")
		has(t, "its thread", f.one(`SELECT string_agg(body, ' ' ORDER BY id) FROM bot_messages WHERE thread_id = $1`, g.ThreadID), "locked: what its question is about cannot be read", "Choose land on /queue.")
		if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE goal_id = $1 AND status = 'waiting' AND blocked_at IS NOT NULL`, g.ID); (n == 1) != main {
			t.Errorf("main %v: %d questions are kept as blocked", main, n)
		}
		if n := f.count(`SELECT count(*) FROM needs_you WHERE title LIKE '%Faster landings%'`) + f.count(`SELECT count(*) FROM notification_events WHERE title LIKE '%needs your input%'`); n != 0 {
			t.Errorf("main %v: the owner is asked it", main)
		}
		if f.count(`SELECT count(*) FROM bot_ask_log WHERE verdict = 'blocked'`) == 0 {
			t.Errorf("main %v: nothing is on record", main)
		}
	}
}

// Access is one bot's: another's question about its own is no answer to this one's, nor does a bot's question about
// its access stop the request for it. The same question twice is still one.
func TestAccessIsAskedForEachBotByItself(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	alpha := f.background("alpha-bot")
	ask := decision("May I look after its runs?", "Approve them for you.")
	ask.Check = f.checks(alpha, CheckRequest{Ask: ask.Title, Access: f.access("approve")}).ID
	if n, err := f.tryNotify(alpha, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("alpha's question = %+v, %v", n, err)
	}
	session := func(turn string) error {
		_, err := f.s.GateAsk(f.ctx, f.ann, "host-1", turn, AskGate{Session: f.access("approve")})
		id := f.sentBack(err, "ask: ")
		return errOf(f.s.GateAsk(f.ctx, f.ann, "host-1", turn, AskGate{Session: f.access("approve"), Check: id}))
	}
	if err := session(alpha); err != nil {
		t.Errorf("alpha's own session, while its question is open: %v", err)
	}
	f.says(alpha, "Asked.")
	beta := f.background("beta-bot")
	if x := f.checks(beta, CheckRequest{Ask: ask.Title, Access: f.access("approve")}).Items[1]; x.Outcome != "ask" {
		t.Errorf("beta's own access is %s: %s", x.Outcome, x.State)
	}
	if err := session(beta); err != nil {
		t.Errorf("beta's session: %v", err)
	}
	also := decision("May I too?", "Approve them for you.")
	also.New = true
	also.Check = f.checks(beta, CheckRequest{Ask: also.Title, Access: f.access("approve")}).ID
	if _, err := f.tryNotify(beta, also); err != nil {
		t.Errorf("beta's question: %v", err)
	}
	f.says(beta, "Asked.")
	alpha = f.background("alpha-bot")
	again := decision("Those runs, may I?", "Approve them for you.")
	again.New = true
	c := f.checks(alpha, CheckRequest{Ask: again.Title, Access: f.access("approve")})
	if f.outcomes(c) != "pending" || c.NeedsOwner {
		t.Errorf("alpha's question again: %+v", c)
	}
	again.Check = c.ID
	_, err := f.tryNotify(alpha, again)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "you ask the owner this already", "session request")
	if n := f.count(`SELECT count(*) FROM bot_owner_posts p JOIN bots b ON b.id = p.bot_id WHERE b.slug = 'alpha-bot'`); n != 1 {
		t.Errorf("alpha has %d questions", n)
	}
	// what is no bot's own is still one question for all
	turn := f.background("beta-bot")
	queue := CheckRequest{Ask: "Turn the queue on?", Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}}
	one := decision(queue.Ask, "Choose land on /queue.")
	one.New, one.Check = true, f.checks(turn, queue).ID
	if _, err := f.tryNotify(turn, one); err != nil {
		t.Fatal(err)
	}
	if got := f.outcomes(f.checks(alpha, queue)); got != "pending" {
		t.Errorf("the queue beta asked about is %s for alpha", got)
	}
}

// A question about two things that waited is not shown as it is written once one of them is settled: what asked hears
// what is left. With neither settled it is shown, with both it is closed.
func TestAQueuedQuestionIsNotShownOnceAPartIsSettled(t *testing.T) {
	t.Parallel()
	for settled, want := range map[int]string{0: "posted", 1: "withdrawn", 2: "withdrawn"} {
		f := newGateFixture(t)
		turn := f.background("alpha-bot")
		park := decision("Which park?", "Maple or Oak.")
		park.Check = f.checks(turn, CheckRequest{Ask: park.Title}).ID
		first := valOf(f.tryNotify(turn, park))
		f.says(turn, "Asked.")
		turn = f.background("alpha-bot")
		ask := decision("Two things", "Approve "+link("workflow-proposals", f.proposal)+" and "+link("agent-tokens", f.permission)+".")
		ask.New = true
		ask.Check = f.checks(turn, CheckRequest{Ask: ask.Title, Requests: []string{f.proposal, f.permission}}).ID
		n, err := f.tryNotify(turn, ask)
		if err != nil || n.Post != PostWaiting {
			t.Fatalf("asked = %+v, %v", n, err)
		}
		f.says(turn, "Asked.")
		if settled > 0 {
			f.approves(f.permission)
		}
		if settled > 1 {
			f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, f.proposal)
		}
		f.post1("alpha-bot", owner, NewMessage{Text: "Oak.", PostID: first.PostID})
		f.pass()
		f.pass()
		if got := f.one(`SELECT status FROM bot_owner_posts WHERE id = $1`, n.PostID); got != want {
			t.Errorf("%d settled: it is %s, want %s", settled, got, want)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE card_post_id = $1`, n.PostID); (n == 1) != (settled == 0) {
			t.Errorf("%d settled: %d notices of it", settled, n)
		}
		told := f.one(`SELECT coalesce(string_agg(body, ' '), '') FROM bot_messages WHERE origin_class = 'system' AND body LIKE 'Your question to the owner, "Two things", is closed%'`)
		switch settled {
		case 0:
			if told != "" {
				t.Errorf("told %q", told)
			}
		case 1:
			has(t, "what asked was told", told, "part of it is settled", "This needs no answer any more:\n- permission:"+f.permission, "This is left:\n- proposal:"+f.proposal, "ask only for that")
		case 2:
			has(t, "what asked was told", told, "needs no answer any more", f.permission, f.proposal)
			hasNot(t, "what asked was told", told, "This is left")
		}
	}
}

// So with a goal's question, read again as its turn settles: the goal goes on by itself, and knows what is left.
func TestAGoalsQuestionIsNotAskedOnceAPartIsSettled(t *testing.T) {
	t.Parallel()
	for settled := range 3 {
		for _, main := range []bool{true, false} {
			f := newGateFixture(t)
			f.ownerMain("alpha-bot", main)
			b, err := f.s.Get(f.ctx, f.ann, "alpha-bot")
			if err != nil {
				t.Fatal(err)
			}
			g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Paint the shed", Objective: "Paint the shed"})
			if err != nil {
				t.Fatal(err)
			}
			f.runGoalTurnToEnd(b.ID, func(turn string) {
				in := CheckpointInput{GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Looked", Reason: "Approve " + link("workflow-proposals", f.proposal) + " and " + link("agent-tokens", f.permission) + "."}
				in.Check = f.checks(turn, CheckRequest{Ask: g.ID, Requests: []string{f.proposal, f.permission}}).ID
				if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, in); err != nil {
					t.Fatal(err)
				}
				if settled > 0 {
					f.approves(f.permission)
				}
				if settled > 1 {
					f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, f.proposal)
				}
			}, "")
			status := f.one(`SELECT status FROM bot_goals WHERE id = $1`, g.ID)
			if (status == GoalNeedsInput) != (settled == 0) {
				t.Errorf("%d settled, main %v: the goal is %s", settled, main, status)
			}
			if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE goal_id = $1`, g.ID); (n == 1) != (settled == 0 && main) {
				t.Errorf("%d settled, main %v: %d questions", settled, main, n)
			}
			progress := f.one(`SELECT last_progress FROM bot_goals WHERE id = $1`, g.ID)
			switch settled {
			case 1:
				has(t, "the goal", progress, "part of it is settled", "This is left:\n- proposal:"+f.proposal, "ask only for that")
			case 2:
				has(t, "the goal", progress, "The owner is not needed for it", f.proposal, f.permission)
			}
		}
	}
}
