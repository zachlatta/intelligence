package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// botTurnOf records a finished turn of a bot of host-1's account that agent ran, and returns the bot.
func botTurnOf(t *testing.T, d dbtest.DB, agent string) string {
	t.Helper()
	dbtest.Reader(t, d, "host-1") // the account
	var bot string
	if err := d.Owner.QueryRow(ctx, `WITH b AS (INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
			SELECT account_id, 'alpha-' || $1, 'Alpha', 'claude', 'm', 'claude', 'm' FROM host_keys WHERE host = 'host-1' RETURNING id, account_id),
		th AS (INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT account_id, id, true FROM b RETURNING id, bot_id, account_id)
		INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, host, agent_id, finished_at)
			SELECT account_id, bot_id, id, id, 'message', 'succeeded', 'host-1', $1, now() FROM th RETURNING bot_id::text`, agent).Scan(&bot); err != nil {
		t.Fatal(err)
	}
	return bot
}

// without is rep with none of agents, and none of the workspaces that leaves empty.
func without(rep hostclient.Report, agents ...string) hostclient.Report {
	used := map[string]bool{}
	rep.Paseo.Agents = slices.DeleteFunc(slices.Clone(rep.Paseo.Agents), func(a hostclient.Agent) bool {
		gone := slices.Contains(agents, a.ID)
		used[a.WorkspaceID] = used[a.WorkspaceID] || !gone
		return gone
	})
	rep.Paseo.Workspaces = slices.DeleteFunc(slices.Clone(rep.Paseo.Workspaces), func(w hostclient.Workspace) bool { return !used[w.ID] })
	return rep
}

// outage is what a host reports while its daemon is away.
func outage() hostclient.Report {
	return hostclient.Report{Name: "host-1", Version: "c1", Paseo: hostclient.PaseoStatus{Error: "connection refused"}}
}

func said(t *testing.T, r *Registry, agents ...string) {
	t.Helper()
	for _, a := range agents {
		storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: a, Epoch: "e1", Replace: true,
			Entries: []hostclient.TranscriptEntry{entry(1, 1, userMsg), entry(2, 2, asstMsg)}})
	}
}

func number(t *testing.T, d dbtest.DB, sql string, args ...any) (n int) {
	t.Helper()
	if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func entriesOf(t *testing.T, d dbtest.DB, agent string) int {
	t.Helper()
	return number(t, d, `SELECT count(*) FROM transcript_entries WHERE host = 'host-1' AND agent_id = $1`, agent)
}

// wantKept: agent a1 of full() reads as an archived workflow agent does, with archived as it says, and its transcript is whole.
func wantKept(t *testing.T, d dbtest.DB, r *Registry, when string, archived bool) {
	t.Helper()
	a, ws, _, err := r.AgentWorkspace(ctx, "host-1", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if a == nil || ws == nil {
		t.Fatalf("%s: the agent has no page", when)
	}
	if a.Status != "closed" || a.Archived != archived || a.RequiresAttention || a.Title != "Fix it" || a.Provider != "claude" || a.Model != "claude-opus-5-5" ||
		!a.TranscriptSynced || a.TranscriptEntries != 2 || ws.ID != "w1" || ws.Branch != "fix-login" {
		t.Errorf("%s: agent = %+v in %s (%s)", when, a, ws.ID, ws.Branch)
	}
	if n := entriesOf(t, d, "a1"); n != 2 {
		t.Errorf("%s: %d entries, want 2", when, n)
	}
}

// What a bot's turn did stays readable once its agent is archived in Paseo, after any number of reports and
// after the daemon was away, while an agent of neither a bot nor a run goes as before.
func TestAnArchivedBotAgentKeepsItsTranscript(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	botTurnOf(t, d, "a1")
	said(t, r, "a1", "a2", "a3")

	record(t, r, without(full(), "a1", "a2"), t1.Add(time.Minute))
	wantKept(t, d, r, "archived", true)
	if n := entriesOf(t, d, "a2"); n != 0 {
		t.Errorf("an agent of no bot kept %d entries", n)
	}
	if n := entriesOf(t, d, "a3"); n != 2 {
		t.Errorf("a live agent has %d entries", n)
	}
	for i := range 3 {
		record(t, r, without(full(), "a1", "a2"), t1.Add(time.Duration(2+i)*time.Minute))
	}
	wantKept(t, d, r, "after more reports", true)
	record(t, r, outage(), t1.Add(10*time.Minute))
	record(t, r, outage(), t1.Add(11*time.Minute))
	wantKept(t, d, r, "in an outage", true)
	record(t, r, without(full(), "a1", "a2"), t1.Add(12*time.Minute))
	wantKept(t, d, r, "after an outage", true)
	// the last of a transcript can come after its agent is gone
	storeT(t, r, hostclient.TranscriptBatch{Host: "host-1", AgentID: "a1", Epoch: "e1", Entries: []hostclient.TranscriptEntry{entry(3, 3, toolCall)}})
	if n := entriesOf(t, d, "a1"); n != 3 {
		t.Errorf("%d entries after a late one, want 3", n)
	}
}

// An agent archived while the daemon was away is missing from the first report after it. The outage itself
// confirms nothing: the agent is not called archived until then.
func TestABotAgentArchivedDuringAnOutageKeepsItsTranscript(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	botTurnOf(t, d, "a1")
	said(t, r, "a1")
	for i := range 2 {
		record(t, r, outage(), t1.Add(time.Duration(1+i)*time.Minute))
		wantKept(t, d, r, "in the outage", false)
	}
	record(t, r, without(full(), "a1"), t1.Add(3*time.Minute))
	wantKept(t, d, r, "after it", true)
}

// It counts as nothing live: no fleet list, workspace, host or room has it.
func TestAnArchivedBotAgentIsNotLive(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	botTurnOf(t, d, "a1")
	said(t, r, "a1")
	live := `SELECT (SELECT count(*) FROM agents) * 1000000 + (SELECT count(*) FROM workspaces) * 10000
		+ (SELECT agents * 100 + running_agents * 10 + workspaces FROM host_status WHERE name = 'host-1')`
	record(t, r, without(full(), "a1", "a2"), t1.Add(time.Minute))
	kept := number(t, d, live)
	for _, h := range list(t, r) {
		for _, w := range h.Workspaces {
			if w.ID == "w1" {
				t.Errorf("the fleet lists the workspace that went with it: %+v", w)
			}
			for _, a := range w.Agents {
				if a.ID == "a1" {
					t.Errorf("the fleet lists it: %+v", a)
				}
			}
		}
	}
	if n := number(t, d, `SELECT count(*) FROM recorded_agents WHERE id = 'a1' AND status <> 'closed'`); n != 0 {
		t.Error("it reads as running or idle")
	}
	if n := number(t, d, `SELECT running_agents FROM recorded_workspace_status WHERE id = 'w1' AND NOT listed`); n != 0 {
		t.Errorf("its workspace counts %d running", n)
	}
	// the same host where no bot ran it
	d2 := dbtest.New(t)
	r2 := New(d2.Owner)
	record(t, r2, full(), t1)
	record(t, r2, without(full(), "a1", "a2"), t1.Add(time.Minute))
	if never := number(t, d2, live); kept != never {
		t.Errorf("live counts are %d with it kept, %d without", kept, never)
	}
}

// Back in Paseo, its live state is the only one, and its transcript goes on where it was.
func TestABotAgentThatComesBackIsLiveOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	botTurnOf(t, d, "a1")
	said(t, r, "a1")
	record(t, r, without(full(), "a1"), t1.Add(time.Minute))
	wantKept(t, d, r, "archived", true)

	back := full()
	back.Paseo.Agents[0].Status, back.Paseo.Agents[0].Title = "idle", "Fix it again"
	record(t, r, back, t1.Add(2*time.Minute))
	a, ws, _, err := r.AgentWorkspace(ctx, "host-1", "a1")
	if err != nil || a == nil || a.Status != "idle" || a.Archived || a.Title != "Fix it again" || !ws.Listed || a.TranscriptEntries != 2 {
		t.Fatalf("back as %+v (%v)", a, err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM recorded_agents WHERE id = 'a1'`, `SELECT count(*) FROM recorded_workspaces WHERE id = 'w1'`,
		`SELECT 1 + count(*) FROM bot_turn_agents`, `SELECT 1 + count(*) FROM archived_workflow_agents`,
	} {
		if n := number(t, d, q); n != 1 {
			t.Errorf("%s = %d, want 1", q, n)
		}
	}
	record(t, r, without(full(), "a1"), t1.Add(3*time.Minute))
	a, _, _, err = r.AgentWorkspace(ctx, "host-1", "a1")
	if err != nil || a == nil || !a.Archived || a.Title != "Fix it again" {
		t.Errorf("archived again as %+v (%v), want its last title", a, err)
	}
}

// An agent that both a run and a bot had is recorded once.
func TestAnAgentOfARunAndABotIsRecordedOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	record(t, r, full(), t1)
	botTurnOf(t, d, "a1")
	said(t, r, "a1")
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{ // a capture without its run
		`SET session_replication_role = replica`,
		`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
			SELECT gen_random_uuid(), a.host, a.id, to_jsonb(a), to_jsonb(w), now() FROM agents a JOIN workspaces w ON w.host = a.host AND w.id = a.workspace_id WHERE a.id = 'a1'`,
		`RESET session_replication_role`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	record(t, r, without(full(), "a1", "a2"), t1.Add(time.Minute))
	wantKept(t, d, r, "archived", true)
	for _, q := range []string{`SELECT count(*) FROM bot_turn_agents`, `SELECT count(*) FROM recorded_agents WHERE id = 'a1'`,
		`SELECT count(*) FROM recorded_workspaces WHERE id = 'w1'`, `SELECT count(*) FROM archived_workflow_agents`} {
		if n := number(t, d, q); n != 1 {
			t.Errorf("%s = %d, want 1", q, n)
		}
	}
}

// Another account reads none of it, and it goes with its host, and with the account whose bot it was.
func TestAnArchivedBotAgentIsItsAccountsAndGoesWithIt(t *testing.T) {
	t.Parallel()
	for _, gone := range []string{"host", "bot"} {
		t.Run(gone, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			r := New(d.Owner)
			record(t, r, full(), t1)
			bot := botTurnOf(t, d, "a1")
			said(t, r, "a1")
			record(t, r, without(full(), "a1"), t1.Add(time.Minute))
			ann, bob := dbtest.Reader(t, d, "host-1"), dbtest.Reader(t, d, "host-2")
			for _, table := range []string{"bot_turn_agents", "archived_workflow_agents", "transcripts"} {
				var hers, his int
				if err := ann.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&hers); err != nil {
					t.Fatal(err)
				}
				if err := bob.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&his); err != nil {
					t.Fatal(err)
				}
				if hers != 1 || his != 0 {
					t.Errorf("%s: its account reads %d, another %d", table, hers, his)
				}
			}
			if gone == "host" {
				tx, err := d.Owner.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := Forget(ctx, tx, "host-1"); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := d.Owner.Exec(ctx, `DELETE FROM accounts WHERE id = (SELECT account_id FROM bots WHERE id = $1)`, bot); err != nil {
					t.Fatal(err)
				}
				record(t, r, without(full(), "a1"), t1.Add(2*time.Minute)) // the host still reports
			}
			if n := number(t, d, `SELECT (SELECT count(*) FROM bot_turn_agents) + (SELECT count(*) FROM transcripts) + (SELECT count(*) FROM transcript_entries)`); n != 0 {
				t.Errorf("%d rows stay", n)
			}
		})
	}
}
