package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// jobFixture is a bot with an agent session that launches, and its turn at work on host-1.
type jobFixture struct {
	t         *testing.T
	h         http.Handler
	d         dbtest.DB
	key, wf   string
	bot, turn string
}

func newJobFixture(t *testing.T) *jobFixture {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	f := &jobFixture{t: t, h: h, d: d, key: keyOf(t, h, "host-1"), wf: agentTokenSignoffWorkflow(t, h, "/w/app")}
	b, turn := startedBotTurn(t, h, "beta-bot")
	f.bot, f.turn = b.ID, turn
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/agent-session",
		`{"op":"request","scope":"workflow","scopeValue":"`+f.wf+`","actions":["input","launch"],"ttl":"7d","reason":"Launch the docs runs"}`, hostJSON(f.key))
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	return f
}

func (f *jobFixture) id(sql string, args ...any) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.t.Context(), sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// asked is a turn of the bot at work beside the first, woken by a message that turn sender of alpha-bot sent.
func (f *jobFixture) asked(sender, status string) string {
	f.t.Helper()
	th := f.id(`INSERT INTO bot_threads (account_id, bot_id, title, created_by) SELECT account_id, id, 'Beside', 'test' FROM bots WHERE id = $1 RETURNING id::text`, f.bot)
	turn := f.id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, agent_id, created_by, started_at, own_folder, finished_at)
		SELECT b.account_id, b.id, $2, 'message', $3, 'host-1', 'paseo', 'agent-9', 'test', now(), true, CASE WHEN $3 = 'succeeded' THEN now() END FROM bots b WHERE b.id = $1 RETURNING id::text`, f.bot, th, status)
	f.id(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, from_turn_id)
		SELECT account_id, id, $2, 'user', 'bot', 'bot:alpha-bot', 'Fix the docs', $3, $4 FROM bots WHERE id = $1 RETURNING id::text`, f.bot, th, turn, sender)
	return turn
}

// sender is a turn of another bot, at work.
func (f *jobFixture) sender(slug string) string {
	f.t.Helper()
	_, turn := startedBotTurn(f.t, f.h, slug)
	return turn
}

func (f *jobFixture) launches(turn, body, key string, want int) string {
	f.t.Helper()
	rec := call(f.t, anon(f.h), http.MethodPost, "/api/bot-turns/"+turn+"/workflows/"+f.wf+"/runs", body, keyed(hostJSON(f.key), key))
	if rec.Code != want {
		f.t.Fatalf("launch = %d %s, want %d", rec.Code, rec.Body, want)
	}
	return rec.Body.String()
}

func (f *jobFixture) wantRuns(want string) {
	f.t.Helper()
	if n := f.id(`SELECT count(*)::text FROM workflow_runs`); n != want {
		f.t.Errorf("%s runs, want %s", n, want)
	}
}

// Two turns of a bot have the same request, as one turn of another bot sent both: the second to launch is told
// of the first one's run and starts none, unless it says that it is a separate job. A retry with the first's
// Idempotency-Key is answered with the first run, as ever.
func TestABotLaunchesOnceForOneRequest(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	sender := f.sender("alpha-bot")
	first, second := f.asked(sender, "succeeded"), f.asked(sender, "running")
	f.id(`UPDATE bot_turns SET status = 'running', finished_at = NULL WHERE id = $1 RETURNING id::text`, first)
	f.launches(first, `{"input":"Fix the docs","separateJob":true}`, "k1", http.StatusCreated)
	f.id(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1 RETURNING id::text`, first)
	run := f.id(`SELECT id::text FROM workflow_runs`)

	said := f.launches(second, `{"input":"Fix the docs, please"}`, "k2", http.StatusConflict)
	for _, want := range []string{run, "same request", "--separate-job"} {
		if !strings.Contains(said, want) {
			t.Errorf("the refusal does not say %q: %s", want, said)
		}
	}
	f.wantRuns("1")
	if again := f.launches(second, `{"input":"Fix the docs","separateJob":true}`, "k1", http.StatusOK); !strings.Contains(again, run) {
		t.Errorf("the first key again = %s", again)
	}
	if again := f.launches(second, `{"input":"Fix the docs"}`, "k1", http.StatusOK); !strings.Contains(again, run) {
		t.Errorf("the first key again, without saying it is separate = %s", again)
	}
	f.wantRuns("1")
	if said := f.launches(second, `{"input":"Fix the docs, please","separateJob":true}`, "k2", http.StatusCreated); !strings.Contains(said, run) {
		t.Errorf("a separate job is not told of the other run: %s", said)
	}
	f.wantRuns("2")
}

// A turn at work on the same request holds a launch back too, and so does one message that both work for. One
// on something else is only told.
func TestABotsOtherTurnsAreToldAsItLaunches(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	sender := f.sender("alpha-bot")
	mine := f.asked(sender, "running")
	other := f.asked(f.sender("gamma-bot"), "running")
	if said := f.launches(mine, `{"input":"Fix the docs"}`, "k1", http.StatusCreated); !strings.Contains(said, other) || !strings.Contains(said, "at work") {
		t.Errorf("the launch does not tell of the other turn: %s", said)
	}
	twin := f.asked(sender, "running")
	dbtest.EditAudit(t, f.d.Owner, `DELETE FROM audit WHERE action = 'grant.use' AND permission = 'launch'`)
	if said := f.launches(mine, `{"input":"Fix the docs"}`, "k2", http.StatusConflict); !strings.Contains(said, twin) || strings.Contains(said, other) {
		t.Errorf("the refusal names %s, want turn %s alone", said, twin)
	}
	f.id(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1 RETURNING id::text`, twin)
	f.id(`UPDATE bot_turns SET asked_message_id = (SELECT min(id) FROM bot_messages) WHERE id IN ($1, $2) RETURNING id::text`, mine, other)
	if said := f.launches(mine, `{"input":"Fix the docs"}`, "k3", http.StatusConflict); !strings.Contains(said, other) {
		t.Errorf("two turns that work for one message: %s", said)
	}
}

// A turn's own launches are told to it and hold nothing back; one of more than half an hour ago is no longer told.
// Nor does a turn that no one asked for, a routine's for one, wait for anything.
func TestABotsOwnLaunchesHoldNothingBack(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	mine := f.asked(f.sender("alpha-bot"), "running")
	f.launches(mine, `{"input":"Fix the docs"}`, "k1", http.StatusCreated)
	run := f.id(`SELECT id::text FROM workflow_runs`)
	if said := f.launches(mine, `{"input":"Fix the tests"}`, "k2", http.StatusCreated); !strings.Contains(said, run) || !strings.Contains(said, "in this turn") {
		t.Errorf("the second launch of the turn does not tell of the first: %s", said)
	}
	dbtest.EditAudit(t, f.d.Owner, `UPDATE audit SET at = at - interval '31 minutes' WHERE action = 'grant.use' AND permission = 'launch' AND result = 'done'`)
	if said := f.launches(mine, `{"input":"Fix the rest"}`, "k3", http.StatusCreated); strings.Contains(said, run) {
		t.Errorf("an old launch is still told: %s", said)
	}

	routine := f.id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, agent_id, created_by, started_at, own_folder)
		SELECT account_id, bot_id, thread_id, 'heartbeat', 'running', 'host-1', 'paseo', 'agent-7', 'scheduler', now(), true FROM bot_turns WHERE id = $1 RETURNING id::text`, f.asked(f.turn, "succeeded"))
	f.launches(routine, `{"input":"Check one"}`, "k4", http.StatusCreated)
	f.launches(routine, `{"input":"Check two"}`, "k5", http.StatusCreated)
}

// Many newer launches do not hide the one for the same request: it still holds the next back.
func TestManyNewerLaunchesDoNotHideTheSameRequest(t *testing.T) {
	t.Parallel()
	f := newJobFixture(t)
	sender := f.sender("alpha-bot")
	mine, twin := f.asked(sender, "running"), f.asked(sender, "running")
	f.launches(mine, `{"input":"Fix the docs","separateJob":true}`, "k1", http.StatusCreated)
	f.id(`WITH more AS (INSERT INTO audit (grant_id, account_id, run_id, action, permission, agent_id, at, actor_kind, turn_id)
		SELECT u.grant_id, u.account_id, u.run_id, 'grant.use', 'input', u.agent_id, now() + interval '1 second', 'bot_turn', u.turn_id
		FROM audit u, generate_series(1, 25) WHERE u.action = 'grant.use' AND u.permission = 'launch' RETURNING 1) SELECT count(*)::text FROM more`)
	if said := f.launches(mine, `{"input":"Fix the docs"}`, "k2", http.StatusConflict); !strings.Contains(said, twin) {
		t.Errorf("the refusal does not name turn %s: %s", twin, said)
	}
}
