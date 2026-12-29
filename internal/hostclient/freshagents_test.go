package hostclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// The host client starts again at every update of the server. A warm agent that holds the current login is not
// reloaded because of that; one that may hold an older login still is.
func TestARestartKeepsWhichAgentsHoldTheCurrentLogin(t *testing.T) {
	t.Parallel()
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	login := filepath.Join(dir.Path, devboxsecrets.AntigravityFile)
	lease := func(token string) {
		t.Helper()
		if err := os.WriteFile(login, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lease("tok-1")
	file := filepath.Join(t.TempDir(), "state", "fresh-agents.json")
	set := func(w *Watcher) { w.Credentials, w.FreshAgentsFile, w.earlyGrace = &dir, file, time.Hour } // no early reload
	r := newEarlyRigWith(t, set)
	id := r.agent(1, nil)
	r.move(id, "idle")

	// start is a new host client with the first one's files and daemon, and the turn it gives the agent.
	starts := 0
	start := func(what string, want string) {
		t.Helper()
		starts++
		w := &Watcher{Dial: r.w.Dial, RetryEvery: r.w.RetryEvery, TurnPoll: r.w.TurnPoll, BotsDir: r.w.BotsDir, Now: r.w.Now, logf: r.w.logf}
		set(w)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { w.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
		agentIs(t, w, id, "idle")
		res, err := w.Execute(t.Context(), Command{ID: "after-" + what, Kind: BotTurnStartKind, Args: json.RawMessage(r.args(1, map[string]any{"reuseAgentId": id}))})
		if err != nil || !res.Reused || res.BotStart == nil || res.BotStart.ReloadReason != want {
			t.Fatalf("%s: %+v, start %+v, %v; want the agent reused with reload %q", what, res, res.BotStart, err, want)
		}
		r.move(id, "idle")
		agentIs(t, w, id, "idle")
	}
	start("a restart", ReloadNone)
	if b, err := os.ReadFile(file); err != nil || strings.Contains(string(b), "tok-1") {
		t.Fatalf("the file holds %q (%v)", b, err)
	}
	lease("tok-2") // rotated, with the word of it lost with the client that wrote it
	start("a rotation nobody noted", ReloadStale)
	start("the reload after it", ReloadNone)
	r.w.NoteAntigravityRotated()
	start("a rotation the client noted", ReloadStale)
	if err := os.WriteFile(file, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	start("a file that cannot be read", ReloadStale)
}

// An update replaces the host client's process, so it lets the starts of bot turns under way end and be reported.
func TestAnUpdateWaitsForBotStartsUnderWay(t *testing.T) {
	t.Parallel()
	release, reported := make(chan struct{}), make(chan struct{})
	r := &Runner{Exec: func(context.Context, Command) (CommandResult, error) { <-release; return CommandResult{}, nil },
		Report: func(_ context.Context, u CommandUpdate) error {
			if u.Status == CommandSucceeded && u.ID == "start" {
				close(reported)
			}
			return nil
		}}
	defer r.Wait()
	updated := make(chan string, 1)
	c := &Client{Update: func(_ context.Context, v string) error { updated <- v; return nil }}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	versions := make(chan string, 1)
	go c.update(ctx, versions, r)

	r.Handle(ctx, Command{ID: "start", Kind: BotTurnStartKind})
	versions <- "v2"
	select {
	case v := <-updated:
		t.Fatalf("updated to %s during a start", v)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-updated
	select {
	case <-reported:
	default:
		t.Fatal("updated before the start's result was reported")
	}

	// Another command does not hold it, nor a start for longer than the limit.
	hold := make(chan struct{})
	defer close(hold)
	r.Exec = func(context.Context, Command) (CommandResult, error) { <-hold; return CommandResult{}, nil }
	r.Handle(ctx, Command{ID: "collect", Kind: BotWorkspaceCollectKind})
	versions <- "v3"
	<-updated
	r.Handle(ctx, Command{ID: "stuck", Kind: BotTurnStartKind})
	began := time.Now()
	if r.awaitBotStarts(ctx, 100*time.Millisecond); time.Since(began) < 100*time.Millisecond {
		t.Fatal("did not wait for the start")
	}
}
