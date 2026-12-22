package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// While a goal works in its own thread, that thread shows its turn, activity and goal, and Stop there
// is that turn's; the main chat stays idle and says the other thread is working; and the roster
// still shows the bot at work. A routine that posts to the main chat shows there, until a chat turn
// runs beside it.
func TestEachBotThreadShowsItsOwnActivity(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()
	row := func(sql string, args ...any) (id string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	acct := h.acct.ID
	row(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE bot_id = $1 RETURNING id::text`, chief.ID)
	thread := row(`INSERT INTO bot_threads (account_id, bot_id, title) VALUES ($1, $2, 'Plan the launch') RETURNING id::text`, acct, chief.ID)
	goal := row(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_by) VALUES ($1, $2, $3, 'Plan the launch', 'Plan it', 'active', 'owner')
		RETURNING id::text`, acct, chief.ID, thread)
	goalTurn := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_round, status, host, agent_id, own_folder, started_at)
		VALUES ($1, $2, $3, 'goal', $4, 1, 'running', 'host-1', 'agent-goal', true, now()) RETURNING id::text`, acct, chief.ID, thread, goal)

	state := func(q string) botStreamState {
		t.Helper()
		_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream"+q, "")
		var log runStreamLog
		return decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" }))
	}
	in := state("?thread=" + thread)
	if in.ActiveTurnID != goalTurn || in.AgentID != "agent-goal" || in.Label != "Running" || in.ActiveGoal == nil || in.ActiveGoal.ID != goal || in.ActiveGoal.ThreadID != thread {
		t.Errorf("the goal's thread = %+v", in)
	}
	main := state("")
	if main.ActiveTurnID != "" || main.AgentID != "" || main.Label != "Idle" || !slices.Equal(main.WorkingThreads, []string{thread}) {
		t.Errorf("the main chat = %+v, want idle with the goal's thread at work", main)
	}
	if main.ActiveGoal == nil || main.ActiveGoal.ThreadID != thread {
		t.Errorf("the main chat's goal strip = %+v, want the bot's goal and its thread", main.ActiveGoal)
	}

	page := func(path string) string {
		t.Helper()
		rec := call(t, h, http.MethodGet, path, "", nil, h.cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	if body := page("/bots/chief"); !strings.Contains(body, `data-turn=""`) || !strings.Contains(body, `?thread=`+thread+`" data-thread-link data-working`) ||
		!strings.Contains(body, `href="/bots/chief?thread=`+thread+`" data-goal-thread`) {
		t.Error("the main chat's page: want it idle, the goal's thread marked working in the switcher, and the goal's card linking to it")
	}
	if body := page("/bots/chief?thread=" + thread); !strings.Contains(body, `data-turn="running"`) {
		t.Error("the goal thread's page is not running")
	}
	if body := page("/bots"); !strings.Contains(body, `title="Working"`) {
		t.Error("the roster does not show the bot working")
	}

	routine := row(`SELECT id::text FROM bot_routines WHERE bot_id = $1`, chief.ID)
	routineTurn := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, agent_id, own_folder, started_at)
		VALUES ($1, $2, $3, 'routine', $4, 'running', 'host-1', 'agent-routine', true, now()) RETURNING id::text`, acct, chief.ID, chief.DefaultThreadID, routine)
	if st := state(""); st.ActiveTurnID != routineTurn || st.AgentID != "agent-routine" {
		t.Errorf("with a routine running, the main chat = %+v", st)
	}
	if st := state("?thread=" + thread); st.ActiveTurnID != goalTurn {
		t.Errorf("with a routine running, the goal's thread = %+v", st)
	}
	chat := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, agent_id, started_at)
		VALUES ($1, $2, $3, 'message', 'running', 'host-1', 'agent-chat', now()) RETURNING id::text`, acct, chief.ID, chief.DefaultThreadID)
	st := state("")
	if st.ActiveTurnID != chat || len(st.WorkingThreads) != 2 {
		t.Errorf("with a chat turn too, the main chat = %+v", st)
	}
	// Stop in one thread cancels its turn alone.
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/turns/"+st.ActiveTurnID+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	if got := row(`SELECT string_agg(status, ',' ORDER BY kind) FROM bot_turns WHERE id IN ($1, $2, $3)`, chat, goalTurn, routineTurn); got != "running,canceled,running" {
		t.Errorf("after Stop in the main chat, goal, chat and routine turns are %s", got)
	}
}

// A goal's thread stays reachable by its link however many newer threads the bot has.
func TestAnOldBotThreadStaysReachable(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_threads (account_id, bot_id, title, created_at)
		SELECT $1, $2, 'Goal ' || n, now() - n * interval '1 hour' FROM generate_series(1, 130) n`, h.acct.ID, chief.ID); err != nil {
		t.Fatal(err)
	}
	var old string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM bot_threads WHERE title = 'Goal 130'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodGet, "/bots/chief?thread="+old, "", nil, h.cookie); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Goal 130") {
		t.Errorf("GET an old thread = %d", rec.Code)
	}
}
