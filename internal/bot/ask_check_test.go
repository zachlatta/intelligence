package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Check before asking (ask_check.go). Every name, text and time here is invented.

type askFixture struct {
	*engineFixture
	proposal, run, permission, workflow string
}

func newAskFixture(t *testing.T) *askFixture {
	t.Helper()
	e, _, _ := ownerFixture(t)
	f := &askFixture{engineFixture: e}
	f.proposal, f.run, _, f.permission = e.seedPendingTargets(e.ann)
	f.workflow = e.count1(`SELECT workflow_id::text FROM workflow_proposals WHERE id = '` + f.proposal + `'`)
	f.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode, updated_by, updated_at) VALUES ($1, 'example.com/acme/widget', 'shadow', 'land', 'account:ann', $2)`, f.ann, f.clock.Now())
	return f
}

const queueRepo = "example.com/acme/widget"

func link(kind, id string) string { return "https://app.example.com/" + kind + "/" + id }

// grant gives slug a live session until until, as the owner approved it.
func (f *askFixture) grant(slug string, until time.Time, actions []string, repos ...string) string {
	f.t.Helper()
	if repos == nil {
		repos = []string{}
	}
	return f.one(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds,
			claim_hash, request_expires_at, created_at, status, scope, scope_value, actions, ttl_seconds, decided_at, decided_by, expires_at, claimed_at, token_hash, bot_id, launch_repos, requested_launch_repos)
		SELECT account_id, 'host-1', 'bot:' || slug, 'Its runs', 'workflow', $2, $3, 86400, gen_random_uuid()::text, $5::timestamptz + interval '1 day', $5, 'approved', 'workflow', $2, $3, 86400,
			$5, 'account:ann', $4, $5, gen_random_uuid()::text, id, $6, $6 FROM bots WHERE slug = $1 RETURNING id::text`,
		slug, f.workflow, actions, until, f.clock.Now(), repos)
}

func (f *askFixture) one(sql string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, sql, args...).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *askFixture) access(actions ...string) *workflow.AgentTokenRequest {
	return &workflow.AgentTokenRequest{Scope: "workflow", ScopeValue: f.workflow, Actions: actions, TTL: "24h"}
}

func (f *askFixture) checks(turn string, r CheckRequest) AskCheck {
	f.t.Helper()
	c, err := f.s.CheckAsk(f.ctx, f.ann, "host-1", turn, r)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *askFixture) outcomes(c AskCheck) string {
	var out []string
	for _, x := range c.Items[1:] {
		out = append(out, x.Outcome)
	}
	return strings.Join(out, " ")
}

func (f *askFixture) ownerSays(slug, text string) {
	f.t.Helper()
	f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		SELECT h.account_id, h.bot_id, h.id, 'user', 'owner', 'account:ann', $2, $3 FROM bot_threads h JOIN bots b ON b.id = h.bot_id WHERE b.slug = $1 AND h.is_default`, slug, text, f.clock.Now())
}

// What a session has already is not asked for, and what it lacks is named. A no is kept to until the owner says more.
func TestAccessIsComparedWithTheLiveSession(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t)
	turn := f.background("alpha-bot")
	see := func(r *workflow.AgentTokenRequest) CheckItem {
		t.Helper()
		return f.checks(turn, CheckRequest{Ask: "an agent session", Access: r}).Items[1]
	}
	want := func(when string, x CheckItem, outcome string, says ...string) {
		t.Helper()
		if x.Outcome != outcome {
			t.Errorf("%s: %s (%s), want %s", when, x.Outcome, x.State, outcome)
		}
		has(t, when, x.State, says...)
	}
	want("none yet", see(f.access("approve")), "ask", "never had a session")
	f.grant("alpha-bot", f.clock.Now().Add(24*time.Hour), []string{"approve", "launch"}, "example.com/acme/widget")
	want("what it has", see(f.access("approve")), "done", "allows all of it")
	want("one action more", see(f.access("approve", "deny")), "ask", "lacks only: actions deny.")
	wide := f.access("approve")
	wide.Scope, wide.ScopeValue = "all", ""
	want("a wider scope", see(wide), "ask", "scope all")
	launch := f.access("launch")
	want("launches anywhere", see(launch), "ask", "other than example.com/acme/widget")
	launch.LaunchRepos = []string{"example.com/acme/widget"}
	want("launches there", see(launch), "done")
	launch.LaunchRepos = append(launch.LaunchRepos, "example.com/acme/gadget")
	want("launches elsewhere too", see(launch), "ask", "launches in example.com/acme/gadget")
	f.exec(`UPDATE agent_approval_tokens SET expires_at = $1 WHERE bot_id IS NOT NULL`, f.clock.Now().Add(11*time.Hour))
	want("less than half of the time", see(f.access("approve")), "ask", "time (it ends at")
	f.exec(`UPDATE agent_approval_tokens SET revoked_at = $1 WHERE bot_id IS NOT NULL`, f.clock.Now())
	want("revoked", see(f.access("approve")), "ask", "is revoked")
	f.exec(`UPDATE agent_approval_tokens SET revoked_at = NULL, expires_at = $1 WHERE bot_id IS NOT NULL`, f.clock.Now())
	want("expired", see(f.access("approve")), "ask", "is expired")

	f.exec(`UPDATE agent_approval_tokens SET status = 'denied', decided_at = $1, expires_at = NULL, claimed_at = NULL, token_hash = NULL WHERE bot_id IS NOT NULL`, f.clock.Now())
	want("denied", see(f.access("approve")), "refused", "respect it")
	want("denied, but more", see(f.access("approve", "deny")), "ask")
	f.clock.Add(time.Minute)
	f.ownerSays("alpha-bot", "You may ask again.")
	no := f.one(`SELECT 'request ' || id || ' at ' || to_char(decided_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM agent_approval_tokens WHERE bot_id IS NOT NULL`)
	want("once the owner spoke", see(f.access("approve")), "ask", "turned this down before, in "+no, "only if their new words bear on it")
	hasNot(t, "of something else", see(f.access("approve", "deny")).State, "turned this down")
	f.exec(`UPDATE agent_approval_tokens SET status = 'pending', decided_at = NULL, decided_by = '', request_expires_at = $1 WHERE bot_id IS NOT NULL`, f.clock.Now().Add(time.Hour))
	want("waiting", see(f.access("deny")), "pending", "waits for the owner")
}

// A check keeps what each read found with its turn, says what of it needs the owner, and changes nothing.
func TestACheckKeepsWhatItRead(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t)
	turn := f.background("alpha-bot")
	f.ownerSays("alpha-bot", "Spend nothing this week.")
	f.exec(`UPDATE repo_queue_settings SET mode = 'land'`)
	state := `SELECT (SELECT string_agg(status, ',') FROM workflow_proposals) || (SELECT string_agg(status, ',') FROM agent_approval_tokens) || (SELECT string_agg(status, ',') FROM workflow_runs)`
	before := f.count1(state)
	c := f.checks(turn, CheckRequest{Ask: "Three things", Requests: []string{f.proposal, f.permission, f.run}, Queue: &QueueWanted{Repo: queueRepo, Mode: "land"}})
	if got := f.outcomes(c); got != "ask ask ask done" || !c.NeedsOwner {
		t.Errorf("the outcomes are %q, needs the owner %v", got, c.NeedsOwner)
	}
	if len(c.Said) == 0 || c.Said[0].Say != "Spend nothing this week." {
		t.Errorf("the owner's words are %+v", c.Said)
	}
	if n := f.count(`SELECT count(*) FROM bot_ask_checks WHERE id = $1 AND account_id = $2 AND turn_id = $3 AND checked_at = $4 AND source <> ''`, c.ID, f.ann, turn, f.clock.Now()); n != 5 {
		t.Errorf("%d rows of it are kept", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_ask_checks WHERE state LIKE '%Spend nothing%' OR wanted::text LIKE '%Spend nothing%'`); n != 0 {
		t.Error("the owner's words are kept with it")
	}
	if after := f.count1(state); after != before {
		t.Errorf("the check changed %s to %s", before, after)
	}
	for name, r := range map[string]CheckRequest{
		"no title": {Requests: []string{f.proposal}}, "a prefix": {Ask: "x", Requests: []string{f.proposal[:8]}}, "a mode": {Ask: "x", Queue: &QueueWanted{Repo: queueRepo, Mode: "fast"}},
		"no such request": {Ask: "x", Requests: []string{turn}}, "no such action": {Ask: "x", Access: f.access("fly")},
	} {
		if _, err := f.s.CheckAsk(f.ctx, f.ann, "host-1", turn, r); err == nil || Status(err) >= 500 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.s.CheckAsk(f.ctx, f.bob, "host-1", turn, CheckRequest{Ask: "x"}); Status(err) != 404 {
		t.Errorf("another account's: %v", err)
	}
	x := f.checks(turn, CheckRequest{Ask: "x", Queue: &QueueWanted{Repo: "example.com/acme/none", Mode: "land"}}).Items[1]
	if x.Outcome != "unreadable" {
		t.Errorf("a queue that is not on record is %s", x.Outcome)
	}
}

// A refused proposal is refused again, also once another request came after it, until the owner writes. Then the check
// names the refusal and its time. One that an agent or a bot turned down is no refusal of the owner's.
func TestARefusalIsNamedOnceTheOwnerWritesAgain(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t)
	turn := f.background("alpha-bot")
	req := workflow.ProposalRequest{Operation: "run", WorkflowID: f.workflow, Input: "Update README", Summary: "Again"}
	read := func() workflow.LiveState {
		t.Helper()
		tx, err := f.d.Owner.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		l, err := workflow.ReadFiling(f.ctx, tx, f.ann, f.one(`SELECT bot_id::text FROM bot_turns WHERE id = $1`, turn), req, f.s, f.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = $1, decided_by = '' WHERE id = $2`, f.clock.Now(), f.proposal)
	if l := read(); l.Outcome != "refused" {
		t.Errorf("turned down: %+v", l)
	}
	f.exec(`UPDATE workflow_proposals SET decided_by = 'bot:beta-bot'`)
	if l := read(); l.Outcome != "ask" || strings.Contains(l.State, "turned this down") {
		t.Errorf("turned down by a bot: %+v", l)
	}
	f.exec(`UPDATE workflow_proposals SET decided_by = 'account:ann'`)
	at := f.clock.Now().Format(time.RFC3339)
	f.clock.Add(time.Minute)
	f.ownerSays("alpha-bot", "The README is out of date after all.")
	l := read()
	if l.Outcome != "ask" {
		t.Errorf("once they wrote: %+v", l)
	}
	has(t, "what it says", l.State, "turned this down before, in proposal "+f.proposal+" at "+at, "only if their new words bear on it")
}

// A denied session stays denied when the bot asked for something else since.
func TestADenialOutlivesOtherRequests(t *testing.T) {
	t.Parallel()
	f := newAskFixture(t)
	turn := f.background("alpha-bot")
	denied := f.grant("alpha-bot", f.clock.Now().Add(time.Hour), []string{"approve"})
	f.exec(`UPDATE agent_approval_tokens SET status = 'denied', expires_at = NULL, claimed_at = NULL, token_hash = NULL WHERE id = $1`, denied)
	f.clock.Add(time.Second)
	f.grant("alpha-bot", f.clock.Now(), []string{"input"}) // over at once
	see := func() string {
		return f.outcomes(f.checks(turn, CheckRequest{Ask: "a session", Access: f.access("approve")}))
	}
	if got := see(); got != "refused" {
		t.Errorf("after another request: %s", got)
	}
	f.clock.Add(time.Second)
	f.grant("alpha-bot", f.clock.Now(), []string{"approve"}) // they changed their mind, and it is over
	if got := see(); got != "ask" {
		t.Errorf("once it was granted: %s", got)
	}
}
