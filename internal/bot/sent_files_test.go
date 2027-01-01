package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// commandRowOf is all command id keeps but its args, and its args apart.
func (f *engineFixture) commandRowOf(id string) (row, args map[string]any) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT to_jsonb(c) - 'args', c.args FROM commands c WHERE id = $1`, id).Scan(&row, &args); err != nil {
		f.t.Fatal(err)
	}
	return row, args
}

// keys names what args hold: in full they are a whole prompt and all the bot's files.
func keys(args map[string]any) []string { return slices.Sorted(maps.Keys(args)) }

// logs keeps what the engine logs from now on.
func (f *engineFixture) logs() func() []string {
	var mu sync.Mutex
	var lines []string
	f.e.Logf = func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, a...))
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

// Every start carries the bot's files, and the queue keeps its commands: a finished one keeps all it
// was sent but them.
func TestAFinishedStartKeepsAllButTheBotsFiles(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Hello?")
	f.pass()
	id := f.liveStart()
	_, sent := f.commandRowOf(id)
	if files, _ := sent["files"].([]any); len(files) == 0 {
		t.Fatalf("the start carries %q, and no files", keys(sent))
	}
	f.finish(id, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	row, kept := f.commandRowOf(id)
	delete(sent, "files")
	if !reflect.DeepEqual(kept, sent) {
		t.Errorf("the finished start keeps %q, want %q, each as it was sent", keys(kept), keys(sent))
	}
	if result, _ := row["result"].(map[string]any); row["status"] != "succeeded" || result["agentId"] != "agent-1" || row["finished_at"] == nil {
		t.Errorf("the finished start = %v", row)
	}
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning || turn.AgentID != "agent-1" {
		t.Errorf("turn = %+v", turn)
	}
}

// The engine gives a command up at its expiry, before the queue does: until the row itself says so, a
// server whose clock is behind may still send it again. Without its files the host would take the
// bot to have none, and remove those in its folder.
func TestACommandThatMayStillBeSentKeepsTheBotsFiles(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{hostclient.BotTurnStartKind, hostclient.BotGateRunKind} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.laneHosts()
			f.busyBot(f.ann, "chief")
			if kind == hostclient.BotTurnStartKind {
				f.post("chief", "Hello?")
			} else {
				if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("PRs"), Instructions: str("Check."), Every: str("1h"), GateCommand: str("./check")}); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(time.Hour + time.Minute)
			}
			f.pass()
			id := f.commands(kind)[0].ID
			const stream = "0f4b5c6d-0000-4000-8000-000000000001"
			f.exec(`UPDATE hosts SET stream_id = $1, features = array_append(features, 'start_retry_keys') WHERE name = 'host-1'`, stream)
			claim := func(at time.Time) map[string]any {
				t.Helper()
				got, err := fleet.New(f.d.Owner).Claim(f.ctx, "host-1", fleet.ClaimOptions{StreamID: stream, Replay: true, RetryReady: true, ReplayRetries: true}, at)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range got {
					var args map[string]any
					if c.ID == id && json.Unmarshal(c.Args, &args) == nil {
						return args
					}
				}
				t.Fatalf("the host was sent %d commands, and not the %s", len(got), kind)
				return nil
			}
			at := f.clock.Now()
			sent := claim(at)
			if files, _ := sent["files"].([]any); len(files) == 0 {
				t.Fatalf("sent with %q, and no files", keys(sent))
			}
			for _, status := range []string{hostclient.CommandSent, hostclient.CommandRunning} {
				f.exec(`UPDATE commands SET status = $2 WHERE id = $1`, id, status)
				f.clock.Add(startTTL + time.Second)
				f.pass()
				if err := f.e.CommandUpdated(f.ctx, id); err != nil {
					t.Fatal(err)
				}
				if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
					t.Fatal(err)
				}
				if row, _ := f.commandRowOf(id); row["status"] != status {
					t.Fatalf("the row says %v, want it still %s", row["status"], status)
				}
				if again := claim(at); !reflect.DeepEqual(again, sent) {
					t.Fatalf("%s, it is sent again with %q, want %q, each as before", status, keys(again), keys(sent))
				}
			}
			// once the queue itself has expired it, no host gets it again, and the next walk cleans it
			if err := fleet.New(f.d.Owner).ExpireCommands(f.ctx, []string{id}, f.clock.Now()); err != nil {
				t.Fatal(err)
			}
			if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
				t.Fatal(err)
			}
			delete(sent, "files")
			if row, kept := f.commandRowOf(id); row["status"] != "expired" || !reflect.DeepEqual(kept, sent) {
				t.Fatalf("%v, it keeps %q, want %q", row["status"], keys(kept), keys(sent))
			}
		})
	}
}

// A start tried again is made anew, with the files as they are then.
func TestAFailedStartIsTriedAgainWithTheBotsFiles(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Pay the invoice.")
	f.pass()
	first := f.liveStart()
	_, sent := f.commandRowOf(first)
	f.refuse(noEnv)
	if _, kept := f.commandRowOf(first); kept["files"] != nil || kept["turnId"] != m.TurnID {
		t.Errorf("the refused start keeps %q", keys(kept))
	}
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued || turn.StartFailures != 1 || turn.StartRetryAt == nil {
		t.Fatalf("turn = %+v", turn)
	}
	f.clock.Add(time.Minute)
	f.pass()
	second := f.liveStart()
	if _, again := f.commandRowOf(second); second == first || sent["files"] == nil || !reflect.DeepEqual(again["files"], sent["files"]) {
		t.Fatalf("the retry (another command: %v) carries %q, want the files of the first", second != first, keys(again))
	}
}

// A start whose files cannot be dropped has started all the same.
func TestAStartRunsWhenItsFilesCannotBeDropped(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Hello?")
	f.pass()
	id := f.liveStart()
	f.exec(`CREATE FUNCTION keep_args() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'args are kept'; END $$`)
	f.exec(`CREATE TRIGGER keep_args BEFORE UPDATE OF args ON commands FOR EACH ROW EXECUTE FUNCTION keep_args()`)
	f.exec(`UPDATE commands SET status = 'succeeded', result = '{"workspaceId": "wks-bot", "agentId": "agent-1"}', finished_at = $2 WHERE id = $1`, id, f.clock.Now())
	if err := f.e.CommandUpdated(f.ctx, id); err == nil {
		t.Error("nobody hears that the files could not be dropped")
	}
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnRunning || turn.AgentID != "agent-1" {
		t.Fatalf("turn = %+v", turn)
	}
	f.exec(`DROP TRIGGER keep_args ON commands`)
	if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, kept := f.commandRowOf(id); kept["files"] != nil {
		t.Error("the walk left the files it missed")
	}
}

// oldCommands puts n commands of kind with status in the queue, each with a file, past their expiry: gates of
// today, and the others of three days ago.
func (f *engineFixture) oldCommands(n int, kind, status string) {
	f.t.Helper()
	at := f.clock.Now().Add(-3 * 24 * time.Hour)
	if kind == hostclient.BotGateRunKind {
		at = f.clock.Now().Add(-time.Hour)
	}
	f.exec(`INSERT INTO commands (host, kind, args, status, result, created_at, expires_at, sent_at, finished_at)
		SELECT 'host-1', $2, jsonb_build_object('botId', 'b', 'turnId', i, 'files', jsonb_build_array(jsonb_build_object('path', 'MEMORY.md', 'content', 'x'))),
			$3, '{"agentId": "a"}', $4, $4, $4, CASE WHEN $3 IN ('succeeded', 'failed', 'expired') THEN $4::timestamptz END
		FROM generate_series(1, $1) i`, n, kind, status, at)
}

// withFiles counts the commands that hold a bot's files, and is a digest of all else in the queue.
func (f *engineFixture) withFiles() (n int, rest string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FILTER (WHERE args ? 'files'),
		md5(string_agg(jsonb_set(to_jsonb(c), '{args}', c.args - 'files')::text, '' ORDER BY id)) FROM commands c`).Scan(&n, &rest); err != nil {
		f.t.Fatal(err)
	}
	return n, rest
}

// What was stored before finished commands lost their files, or was missed, is cleaned after the
// server starts: all of it, a few rows at a time, and nothing else.
func TestOldCommandsLoseTheBotsFiles(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.oldCommands(40, hostclient.BotTurnStartKind, hostclient.CommandSucceeded)
	f.oldCommands(5, hostclient.BotTurnStartKind, hostclient.CommandFailed)
	f.oldCommands(5, hostclient.BotTurnStartKind, hostclient.CommandExpired)
	f.oldCommands(10, hostclient.BotGateRunKind, hostclient.CommandSucceeded)
	// not the walk's: a gate of days ago, what may still be sent, and other kinds
	f.oldCommands(1, hostclient.BotGateRunKind, hostclient.CommandExpired)
	f.exec(`UPDATE commands SET created_at = $1 WHERE kind = $2 AND status = 'expired'`, f.clock.Now().Add(-gatesWithin-time.Minute), hostclient.BotGateRunKind)
	for _, status := range []string{hostclient.CommandQueued, hostclient.CommandSent, hostclient.CommandRunning} {
		f.oldCommands(1, hostclient.BotTurnStartKind, status)
		f.oldCommands(1, hostclient.BotGateRunKind, status)
	}
	f.oldCommands(2, hostclient.BotWorkspaceCollectKind, hostclient.CommandSucceeded)
	_, before := f.withFiles()
	logs := f.logs()

	// one that somebody else is at work on is passed over, not waited for
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM commands WHERE kind = $1 AND status = 'failed' ORDER BY id LIMIT 1 FOR UPDATE`, hostclient.BotTurnStartKind); err != nil {
		t.Fatal(err)
	}
	if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n, rest := f.withFiles(); n != 10 || rest != before {
		t.Fatalf("%d commands hold files, want the locked one and 9 others; the rest unchanged: %v", n, rest == before)
	}
	if got := logs(); len(got) != 1 || got[0] != "bots: dropped the sent files of 59 finished commands" {
		t.Fatalf("logs = %q", got)
	}
	if err := tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n, rest := f.withFiles(); n != 9 || rest != before {
		t.Fatalf("%d commands hold files, want 9; the rest unchanged: %v", n, rest == before)
	}

	// and another walk, or a second server's, writes and says nothing
	versions := func() (v string) {
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT string_agg(ctid::text || xmin::text, ' ' ORDER BY id) FROM commands`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	was := versions()
	if err := f.e.dropOldFiles(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if versions() != was {
		t.Error("a walk with nothing to clean wrote rows")
	}
	if got := logs(); len(got) != 2 {
		t.Errorf("logs = %q", got)
	}
}

// Two servers run while one takes over from the other.
func TestTwoWalksAtOnceCleanEachCommandOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.oldCommands(120, hostclient.BotTurnStartKind, hostclient.CommandSucceeded)
	_, before := f.withFiles()
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- f.e.dropOldFiles(f.ctx, 0) }()
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	// a row the one was at work on is the other's to pass over, and no row is both's to miss
	if n, rest := f.withFiles(); n != 0 || rest != before {
		t.Fatalf("%d commands hold files; the rest unchanged: %v", n, rest == before)
	}
}

// The walk rests between batches, and ends with the engine.
func TestTheWalkStopsWithTheEngine(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.oldCommands(40, hostclient.BotTurnStartKind, hostclient.CommandSucceeded)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.e.dropOldFiles(ctx, time.Hour) }()
	waitFor(t, "the first batch", func() bool { n, _ := f.withFiles(); return n < 40 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the walk rests on after the engine has stopped")
	}
	if n, _ := f.withFiles(); n != 40-dropBatch {
		t.Fatalf("%d commands hold files after one batch of %d of 40", n, dropBatch)
	}
}

func TestRunCleansOldCommands(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.oldCommands(3, hostclient.BotTurnStartKind, hostclient.CommandSucceeded)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.e.Run(ctx, time.Hour) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the old commands' files to go", func() bool { n, _ := f.withFiles(); return n == 0 })
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 10 seconds for %s", what)
		}
	}
}
