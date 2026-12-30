package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// startMarks is a store that has been kept for an hour, so every command of a test came after it.
func startMarks(t *testing.T) *BotStartMarks {
	t.Helper()
	m := &BotStartMarks{Dir: filepath.Join(t.TempDir(), "state", "bot-starts")}
	if err := m.Open(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(m.Dir, botStartsSince), old, old); err != nil {
		t.Fatal(err)
	}
	return m
}

// marks counts the commands that m has a mark of.
func marks(t *testing.T, m *BotStartMarks) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(m.Dir, "*"+botStartMarkSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

func mark(t *testing.T, m *BotStartMarks, id string) {
	t.Helper()
	if err := m.command(id).set(); err != nil {
		t.Fatal(err)
	}
}

// deliver runs delivery attempt of bot_turn_start id on a host client that has just started: it knows of
// the deliveries before only what is on disk.
func deliver(t *testing.T, w *Watcher, id string, attempt int, limit time.Duration, args string) (CommandResult, error) {
	t.Helper()
	if w.BotStartMarks != nil {
		w.BotStartMarks = &BotStartMarks{Dir: w.BotStartMarks.Dir}
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	now := time.Now()
	return w.Execute(ctx, Command{ID: id, Kind: BotTurnStartKind, Attempt: attempt, CreatedAt: now, ServerTime: now, Args: json.RawMessage(args)})
}

func containerArgs(t *testing.T) string {
	return botStartArgs(t, nil, map[string]any{"container": map[string]any{"image": "ghcr.io/acme/runtime@sha256:x"}})
}

// fails is a start that fails before any agent, in each runtime.
type failingStart struct {
	w    *Watcher
	args string
}

func failingStarts(t *testing.T) map[string]failingStart {
	d := daemon(t)
	refused := botWatcher(t, d)
	refused.AgentEnv = map[string]string{"ANTHROPIC_AUTH_TOKEN": "x"}
	return map[string]failingStart{
		"on the host":        {refused, botStartArgs(t, nil, nil)},
		"in a container":     {&Watcher{RunContainers: &fakeBotContainers{dir: t.TempDir(), paseoErr: errors.New("daemon never came up")}}, containerArgs(t)},
		"with unknown args":  {&Watcher{}, `{"fromTheFuture":1}`},
		"with no containers": {&Watcher{}, containerArgs(t)},
	}
}

// A redelivered start that fails before any agent says whether an earlier delivery may have given the turn to one.
func TestARedeliveredBotStartSaysWhetherTheTurnWasEverGiven(t *testing.T) {
	t.Parallel()
	for name, f := range failingStarts(t) {
		t.Run(name, func(t *testing.T) {
			f.w.BotStartMarks = startMarks(t)
			for attempt := 1; attempt <= 3; attempt++ {
				res, err := deliver(t, f.w, "start", attempt, 5*time.Second, f.args)
				if err == nil || !res.NotStarted || !res.NeverGiven {
					t.Fatalf("delivery %d = %+v, %v, want neverGiven", attempt, res, err)
				}
			}
			mark(t, f.w.BotStartMarks, "start")
			res, err := deliver(t, f.w, "start", 4, 5*time.Second, f.args)
			if err == nil || !res.NotStarted || res.NeverGiven {
				t.Fatalf("after one that may have given it = %+v, %v", res, err)
			}
			if marks(t, f.w.BotStartMarks) != 1 {
				t.Fatal("the earlier delivery's mark is gone")
			}
			if res, _ = deliver(t, f.w, "another", 2, 5*time.Second, f.args); !res.NeverGiven {
				t.Fatalf("another command = %+v, want neverGiven", res)
			}
		})
	}
}

// Each request that can give an agent the turn has its mark on disk first, and keeps it when no answer comes.
func TestABotStartIsMarkedBeforeAnAgentCanHaveTheTurn(t *testing.T) {
	t.Parallel()
	hostStart := func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
		d := daemon(t)
		return botWatcher(t, d), d, botStartArgs(t, nil, nil)
	}
	for name, tc := range map[string]struct {
		request string
		setup   func(t *testing.T) (*Watcher, *paseotest.Daemon, string)
	}{
		"a new agent on the host": {"agent.create.request", hostStart},
		"the warm agent": {"send_agent_message_request", func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			w, d, args := hostStart(t)
			first, err := execute(t, w, BotTurnStartKind, args)
			if err != nil {
				t.Fatal(err)
			}
			return w, d, botStartArgs(t, nil, map[string]any{"reuseAgentId": first.AgentID})
		}},
		"a new agent in a container": {"agent.create.request", func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			f, w := newSessionContainers(t)
			return w, f.d, resumeArgs(t, func(c map[string]any) { delete(c, "session") })
		}},
		"a session in a container": {"send_agent_message_request", func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			f, w := newSessionContainers(t)
			return w, f.d, resumeArgs(t, nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, d, args := tc.setup(t)
			w.BotStartMarks = startMarks(t)
			before := len(d.Requests(tc.request))
			d.Delay(tc.request, time.Minute)
			res, err := deliver(t, w, "start", 1, 1500*time.Millisecond, args)
			if err == nil || res.NotStarted || res.NeverGiven {
				t.Fatalf("no answer = %+v, %v", res, err)
			}
			if len(d.Requests(tc.request)) != before+1 || marks(t, w.BotStartMarks) != 1 {
				t.Fatalf("%d requests, %d marks, want one of each", len(d.Requests(tc.request))-before, marks(t, w.BotStartMarks))
			}

			// The host client restarts, and the start fails before any agent this time.
			w.AgentEnv = map[string]string{"ANTHROPIC_AUTH_TOKEN": "x"}
			w.RunContainers = nil
			d.FailRequest("agent.create.request", "never asked for")
			res, err = deliver(t, w, "start", 2, 1500*time.Millisecond, `{"fromTheFuture":1}`)
			if err == nil || !res.NotStarted || res.NeverGiven {
				t.Fatalf("delivered again = %+v, %v", res, err)
			}
			if marks(t, w.BotStartMarks) != 1 {
				t.Fatal("the mark is gone")
			}
		})
	}
}

// A start proved to have reached no agent takes back its own mark, and only its own.
func TestABotStartTakesBackOnlyItsOwnMark(t *testing.T) {
	t.Parallel()
	refuse := func(d *paseotest.Daemon) { refuseCreates(d); d.FailRequest("send_agent_message_request", "it is gone") }
	for name, setup := range map[string]func(t *testing.T) (*Watcher, *paseotest.Daemon, string){
		"on the host": func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			d := daemon(t)
			return botWatcher(t, d), d, botStartArgs(t, nil, nil)
		},
		"on the host, after its warm agent refused": func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			d := daemon(t)
			w := botWatcher(t, d)
			first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			return w, d, botStartArgs(t, nil, map[string]any{"reuseAgentId": first.AgentID})
		},
		"in a container, after its session refused": func(t *testing.T) (*Watcher, *paseotest.Daemon, string) {
			f, w := newSessionContainers(t)
			return w, f.d, resumeArgs(t, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, d, args := setup(t)
			refuse(d)
			w.BotStartMarks = startMarks(t)
			for attempt := 1; attempt <= 2; attempt++ {
				res, err := deliver(t, w, "start", attempt, 5*time.Second, args)
				if err == nil || !res.NotStarted || !res.NeverGiven || marks(t, w.BotStartMarks) != 0 {
					t.Fatalf("delivery %d = %+v, %v, %d marks", attempt, res, err, marks(t, w.BotStartMarks))
				}
			}
			mark(t, w.BotStartMarks, "start")
			res, err := deliver(t, w, "start", 3, 5*time.Second, args)
			if err == nil || !res.NotStarted || res.NeverGiven || marks(t, w.BotStartMarks) != 1 {
				t.Fatalf("after one that may have given it = %+v, %v, %d marks", res, err, marks(t, w.BotStartMarks))
			}
		})
	}
}

// A refusal that no list proves left no agent keeps the mark.
func TestABotStartInDoubtKeepsItsMark(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	w.BotStartMarks = startMarks(t)
	refuseCreates(d)
	d.FailRequest("fetch_agents_request", "daemon busy")
	res, err := deliver(t, w, "start", 1, 5*time.Second, botStartArgs(t, nil, nil))
	if err == nil || res.NotStarted || res.NeverGiven || marks(t, w.BotStartMarks) != 1 {
		t.Fatalf("start = %+v, %v, %d marks", res, err, marks(t, w.BotStartMarks))
	}
}

// The new agent of a session that did not go on is refused after an agent had the turn: the mark stays.
func TestAnAgentThatTakesOverInAContainerKeepsTheMark(t *testing.T) {
	t.Parallel()
	f, w := newSessionContainers(t)
	w.BotStartMarks = startMarks(t)
	res, err := deliver(t, w, "start", 1, 5*time.Second, resumeArgs(t, nil))
	if err != nil || res.NeverGiven || marks(t, w.BotStartMarks) != 1 {
		t.Fatalf("start = %+v, %v, %d marks", res, err, marks(t, w.BotStartMarks))
	}
	refuseCreates(f.d)
	f.d.MoveAgent(res.AgentID, "error")
	if got := f.finish(t); got.Error == "" {
		t.Fatalf("finish = %+v", got)
	}
	if marks(t, w.BotStartMarks) != 1 {
		t.Fatal("the mark is gone, though the first agent had the turn")
	}
}

// Without a mark on disk no agent is asked for, and nothing is claimed.
func TestABotStartThatCannotBeMarkedAsksForNoAgent(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	broken := &BotStartMarks{Dir: filepath.Join(file, "bot-starts")}
	d := daemon(t)
	host := botWatcher(t, d)
	f, container := newSessionContainers(t)
	for name, tc := range map[string]struct {
		w    *Watcher
		d    *paseotest.Daemon
		args string
	}{
		"on the host":              {host, d, botStartArgs(t, nil, nil)},
		"in a container":           {container, f.d, resumeArgs(t, func(c map[string]any) { delete(c, "session") })},
		"a session in a container": {container, f.d, resumeArgs(t, nil)},
	} {
		tc.w.BotStartMarks = broken
		res, err := deliver(t, tc.w, "start", 2, 5*time.Second, tc.args)
		if err == nil || !res.NotStarted || res.NeverGiven {
			t.Errorf("%s = %+v, %v", name, res, err)
		}
		if n := len(tc.d.Requests("agent.create.request")) + len(tc.d.Requests("send_agent_message_request")); n != 0 {
			t.Errorf("%s: %d requests that may give an agent the turn", name, n)
		}
	}
}

func TestBotStartMarksThatCannotBeReadClaimNothing(t *testing.T) {
	t.Parallel()
	now := time.Now()
	cmd := Command{ID: "start", Kind: BotTurnStartKind, Attempt: 2, CreatedAt: now, ServerTime: now, received: now}
	if m := startMarks(t); !m.NeverGiven(cmd) {
		t.Fatal("a store that works claims nothing")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]*BotStartMarks{
		"none":             nil,
		"no directory set": {},
		"missing":          {Dir: filepath.Join(t.TempDir(), "gone")},
		"empty":            {Dir: t.TempDir()}, // its marks were lost with the time it was begun
		"not a directory":  {Dir: file},
	} {
		for _, cmd.Attempt = range []int{0, 1, 2} {
			if m.NeverGiven(cmd) {
				t.Errorf("%s: neverGiven at attempt %d", name, cmd.Attempt)
			}
		}
	}
	cmd.ID = ""
	if startMarks(t).NeverGiven(cmd) {
		t.Error("neverGiven for a command with no id")
	}
}

// A host client from before the marks may have had a command that is older than the store.
func TestBotStartMarksSayNothingOfDeliveriesBeforeThem(t *testing.T) {
	t.Parallel()
	m := &BotStartMarks{Dir: filepath.Join(t.TempDir(), "bot-starts")}
	if err := m.Open(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for name, tc := range map[string]struct {
		attempt int
		created time.Duration // after the store was begun
		off     time.Duration // the server's clock, ahead of this one
		want    bool
	}{
		"the first delivery of an old one":            {1, -time.Minute, 0, true},
		"an old one again":                            {2, -time.Minute, 0, false},
		"an old one from a server that does not say":  {0, -time.Minute, 0, false},
		"a new one again":                             {2, 10 * time.Minute, 0, true},
		"an old one again, the server's clock ahead":  {2, -time.Minute, time.Hour, false},
		"a new one again, the server's clock behind":  {2, 10 * time.Minute, -time.Hour, true},
		"one from too near to tell":                   {2, time.Second, 0, false},
		"a new one from a server that does not say":   {0, 10 * time.Minute, 0, true},
		"a much later one, the server's clock behind": {5, 24 * time.Hour, -time.Hour, true},
	} {
		received := now.Add(max(tc.created, 0) + 2*time.Second)
		created := now.Add(tc.created)
		cmd := Command{ID: "start", Attempt: tc.attempt, CreatedAt: created.Add(tc.off), ServerTime: received.Add(tc.off), received: received}
		if got := m.NeverGiven(cmd); got != tc.want {
			t.Errorf("%s: neverGiven = %v, want %v", name, got, tc.want)
		}
	}
	if m.NeverGiven(Command{ID: "start", Attempt: 2, received: now}) {
		t.Error("neverGiven for a command that does not say when it was made")
	}
}

func TestBotStartMarksAreFewAndStayInTheirDirectory(t *testing.T) {
	t.Parallel()
	m := startMarks(t)
	for _, id := range []string{"../../escape", "/abs", "a/b", ".", "..", "nul\x00", "11111111-2222-4333-8444-666666666666"} {
		mark(t, m, id)
	}
	if n := marks(t, m); n != 7 {
		t.Fatalf("%d marks in the directory, want 7", n)
	}
	if err := m.command("").set(); err == nil {
		t.Error("a mark for a command with no id")
	}
	old := time.Now().Add(-botStartMarkKept - time.Minute)
	for _, id := range []string{"a/b", ".."} {
		if err := os.Chtimes(m.mark(id), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(m.Dir, botStartsSince), old, old); err != nil {
		t.Fatal(err)
	}
	if err := (&BotStartMarks{Dir: m.Dir}).Open(); err != nil {
		t.Fatal(err)
	}
	if n := marks(t, m); n != 5 {
		t.Errorf("%d marks after the old ones went, want 5", n)
	}
	since, err := os.Stat(filepath.Join(m.Dir, botStartsSince))
	if err != nil || time.Since(since.ModTime()) < botStartMarkKept {
		t.Errorf("when the store was begun is lost: %v, %v", since, err)
	}
}

// A start that expired before the host got to it says the same.
func TestAnExpiredBotStartSaysWhetherTheTurnWasEverGiven(t *testing.T) {
	t.Parallel()
	m := startMarks(t)
	mark(t, m, "given")
	u := &updates{}
	r := (&Client{Link: &Link{}, Watcher: &Watcher{BotStartMarks: m}}).newRunner()
	r.Report = u.report
	now := time.Now()
	for _, id := range []string{"given", "never"} {
		r.Handle(t.Context(), Command{ID: id, Kind: BotTurnStartKind, Attempt: 2, CreatedAt: now, ServerTime: now, ExpiresAt: now.Add(-time.Second)})
	}
	r.Wait()
	got := map[string]string{}
	for _, up := range u.got {
		got[up.ID] = string(up.Result)
	}
	if got["given"] != `{"notStarted":true}` || got["never"] != `{"notStarted":true,"neverGiven":true}` {
		t.Fatalf("results = %v", got)
	}
}
