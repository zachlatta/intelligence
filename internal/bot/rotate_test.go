package bot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// When a lane's next turn leaves a warm session that has grown large, and what becomes of both.

func TestWhenALargeSessionIsLeft(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// turn is one that ended ago with tokens in a context of up to window
	turn := func(ago time.Duration, tokens, window int64) contextUse {
		return contextUse{Tokens: tokens, Window: window, EndedAt: now.Add(-ago)}
	}
	const million = 1_000_000
	// dipped is turn whose context was smaller for a time in it
	dipped := func(ago time.Duration, tokens int64) contextUse {
		return contextUse{Tokens: tokens, Window: million, EndedAt: now.Add(-ago), Dipped: true}
	}
	for name, c := range map[string]struct {
		turns []contextUse // newest first
		want  string
	}{
		"no turns":                         {nil, ""},
		"small, long idle":                 {[]contextUse{turn(20*time.Hour, 60_000, million)}, ""},
		"just crossed, mid-burst":          {[]contextUse{turn(time.Minute, 350_000, million), turn(5*time.Minute, 150_000, million)}, ""},
		"large, short break":               {[]contextUse{turn(29*time.Minute, 350_000, million)}, ""},
		"large, left alone":                {[]contextUse{turn(30*time.Minute, 200_000, million)}, breakHighContextIdle},
		"just under, left alone":           {[]contextUse{turn(5*time.Hour, 199_999, million)}, ""},
		"large for hours of steady work":   {[]contextUse{turn(time.Minute, 300_000, million), turn(90*time.Minute, 250_000, million), turn(3*time.Hour, 210_000, million)}, breakHighContextSustained},
		"large for less than that":         {[]contextUse{turn(time.Minute, 300_000, million), turn(2*time.Hour, 250_000, million), turn(4*time.Hour, 190_000, million)}, ""},
		"compacted since":                  {[]contextUse{turn(time.Hour, 40_000, million), turn(2*time.Hour, 360_000, million), turn(9*time.Hour, 300_000, million)}, ""},
		"compacted in between":             {[]contextUse{turn(time.Minute, 210_000, million), turn(2*time.Hour, 40_000, million), turn(9*time.Hour, 360_000, million)}, ""},
		"compacted within a turn":          {[]contextUse{turn(time.Minute, 300_000, million), dipped(time.Hour, 210_000), turn(9*time.Hour, 360_000, million)}, ""},
		"compacted so long ago":            {[]contextUse{turn(time.Minute, 300_000, million), dipped(3*time.Hour, 210_000), turn(9*time.Hour, 360_000, million)}, breakHighContextSustained},
		"compacted in the last, left":      {[]contextUse{dipped(time.Hour, 210_000), turn(9*time.Hour, 360_000, million)}, breakHighContextIdle},
		"never said":                       {[]contextUse{turn(9*time.Hour, 0, 0)}, ""},
		"not said last, large before":      {[]contextUse{turn(time.Hour, 0, 0), turn(2*time.Hour, 300_000, million)}, breakHighContextIdle},
		"a gap in what was said":           {[]contextUse{turn(time.Minute, 300_000, million), turn(time.Hour, 0, 0), turn(4*time.Hour, 300_000, million)}, breakHighContextSustained},
		"a small window nearly full":       {[]contextUse{turn(time.Hour, 150_000, 200_000)}, breakHighContextIdle},
		"a small window with room":         {[]contextUse{turn(time.Hour, 149_999, 200_000)}, ""},
		"window not said":                  {[]contextUse{turn(time.Hour, 200_000, 0)}, breakHighContextIdle},
		"idle since a turn with no answer": {[]contextUse{turn(time.Minute, 0, 0), turn(time.Hour, 300_000, million)}, ""},
	} {
		if got := contextBreak(c.turns, now); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// fills has host-1 report that agent's context has tokens of a million, and what it last said.
func (f *engineFixture) fills(agent string, tokens int64) {
	f.t.Helper()
	f.lastWords(agent, "The parser in feed.go drops empty rows.")
	f.fillsUnheard(agent, tokens)
}

// lastWords has agent's transcript end with text.
func (f *engineFixture) lastWords(agent, text string) {
	f.t.Helper()
	seq := f.count(`SELECT coalesce(max(seq_end), 0) + 1 FROM transcript_entries WHERE agent_id = $1`, agent)
	f.entry(agent, seq, f.clock.Now(), map[string]any{"type": "assistant_message", "text": text})
}

// fillsUnheard is fills with nothing of the agent's transcript having come.
func (f *engineFixture) fillsUnheard(agent string, tokens int64) {
	f.t.Helper()
	f.report(agent, "idle", nil)
	f.exec(`UPDATE agents SET context_tokens = $2, context_window = 1000000 WHERE host = 'host-1' AND id = $1`, agent, tokens)
	f.pass()
}

type rotation struct {
	Reused   bool
	Reason   string
	Handoff  bool
	Replaced string
}

func (f *engineFixture) rotated(turn string) rotation {
	f.t.Helper()
	var r rotation
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT reused_agent, session_break_reason, handoff_included, replaced_agent_id FROM bot_turns WHERE id = $1`, turn).
		Scan(&r.Reused, &r.Reason, &r.Handoff, &r.Replaced); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// replacedArchives are the agents hosts were told to archive, each only if it is idle.
func (f *engineFixture) replacedArchives() []string {
	f.t.Helper()
	var out []string
	for _, c := range f.commands(hostclient.ArchiveAgentKind) {
		var a hostclient.AgentArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			f.t.Fatal(err)
		}
		if c.Host != "host-1" || !a.OnlyIfIdle {
			f.t.Errorf("archive_agent on %s: %s", c.Host, c.Args)
		}
		out = append(out, a.AgentID)
	}
	return out
}

func TestALargeSessionLeftAloneIsReplacedByAFreshOneOnTheBestModel(t *testing.T) {
	t.Parallel()
	f := newModelsFixture(t)
	f.create(Spec{Slug: "chief", Name: "Chief", ModelGroup: f.group})
	f.want("the first turn", f.chat("chief", ""), began{route: opus})
	f.startAgent("agent-1")
	f.fills("agent-1", 320_000)
	f.ranks(gpt)

	f.clock.Add(10 * time.Minute)
	f.want("a short break", f.chat("chief", ""), began{route: opus, reuse: "agent-1"})
	f.startAgent("agent-1")
	f.fills("agent-1", 340_000)
	f.report("agent-1", "closed", nil) // Paseo closed it, and forgot its usage: the turn kept it
	f.exec(`UPDATE agents SET context_tokens = NULL, context_window = NULL`)
	f.pass()
	warm := f.lastTurn()
	if n := f.count(`SELECT context_tokens FROM bot_turns WHERE id = $1`, warm); n != 340_000 {
		t.Fatalf("its turn kept %d tokens", n)
	}

	f.clock.Add(45 * time.Minute)
	f.want("a long one", f.chat("chief", ""), began{route: gpt})
	turn := f.lastTurn()
	if got := f.rotated(turn); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-1"}) {
		t.Fatalf("its turn = %+v", got)
	}
	_, a := f.startedOn(turn)
	if !strings.Contains(a.Prompt, "## Handoff from previous session") || !strings.Contains(a.Prompt, "The parser in feed.go drops empty rows.") ||
		!strings.Contains(a.Prompt, "## Recent conversation history") {
		t.Errorf("the new session is not told of the last:\n%s", a.Prompt)
	}
	if got := f.replacedArchives(); len(got) != 0 {
		t.Fatalf("archived %v before the new session was there", got)
	}
	f.startAgent("agent-2")
	f.pass()
	if got := f.replacedArchives(); !slices.Equal(got, []string{"agent-1"}) {
		t.Fatalf("archived %v, want agent-1 alone", got)
	}
	if got := f.rotated(turn); got.Reason != breakHighContextIdle || !got.Handoff {
		t.Errorf("once started = %+v", got)
	}
	f.clock.Add(time.Hour)
	f.want("the next goes on in the new one", f.chat("chief", ""), began{route: gpt, reuse: "agent-2"})
}

func TestALargeSessionIsReplacedAfterHoursOfSteadyTurnsAndKeptWhileItWorks(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	var turn string
	say := func() rotation {
		turn = f.say("chief", "", "More")
		f.pass()
		return f.rotated(turn)
	}
	say()
	f.startAgent("agent-1")
	f.fills("agent-1", 250_000)
	for i := range 10 { // 200 minutes at most
		f.clock.Add(18 * time.Minute)
		if got := say(); got.Reason != "" {
			if i < 8 || got.Reason != breakHighContextSustained || got.Replaced != "agent-1" || !got.Handoff {
				t.Fatalf("turn %d = %+v", i, got)
			}
			if _, a := f.startedOn(turn); !strings.Contains(a.Prompt, "The parser in feed.go drops empty rows.") {
				t.Errorf("no handoff:\n%s", a.Prompt)
			}
			return
		}
		f.startAgent("agent-1")
		f.fills("agent-1", 250_000+int64(i))
	}
	t.Fatal("it was never replaced")
}

// An agent still at work, or with a sub-agent at work, has not reached a boundary: archiving it would lose that.
func TestALargeSessionAtWorkIsNotReplaced(t *testing.T) {
	t.Parallel()
	for _, busy := range []string{"itself", "a sub-agent", "its sub-agent"} {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		f.say("chief", "", "First")
		f.pass()
		f.startAgent("agent-1")
		f.fills("agent-1", 400_000)
		f.clock.Add(time.Hour)
		switch busy {
		case "itself":
			f.report("agent-1", "running", nil)
		case "a sub-agent":
			f.report("sub-1", "running", nil)
			f.exec(`UPDATE agents SET parent_id = 'agent-1' WHERE id = 'sub-1'`)
		default:
			f.report("sub-1", "idle", nil)
			f.report("sub-2", "initializing", nil)
			f.exec(`UPDATE agents SET parent_id = CASE id WHEN 'sub-1' THEN 'agent-1' ELSE 'sub-1' END WHERE id LIKE 'sub-%'`)
		}
		turn := f.say("chief", "", "Second")
		f.pass()
		if _, a := f.startedOn(turn); a.ReuseAgentID != "agent-1" {
			t.Errorf("%s at work: the turn left it", busy)
		}
	}
}

// A topic's turn and a routine's that is not isolated are told nothing of a session they leave for other
// reasons; one left for its size hands over what it did.
func TestATopicsLargeSessionHandsOver(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	p := f.asks("Feed is late", "@alpha-bot why is the feed late?")
	f.pass()
	first := p.Wakes[0].TurnID
	f.run(first, "agent-a")
	f.agent("agent-a", "idle", 1, "The parser stopped at row 40.")
	f.exec(`UPDATE agents SET context_tokens = 300000`)
	for range 3 {
		f.clock.Add(2 * time.Second)
		f.pass()
	}
	f.collect(first, nil)
	f.clock.Add(time.Hour)
	f.asks("Feed is late", "@alpha-bot and now?")
	f.pass()
	var turn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE kind = 'comms' ORDER BY created_at DESC LIMIT 1`).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	if got := f.rotated(turn); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-a"}) {
		t.Fatalf("turn = %+v", got)
	}
	if _, a := f.startedOn(turn); !strings.Contains(a.Prompt, "The parser stopped at row 40.") {
		t.Errorf("no handoff:\n%s", a.Prompt)
	}
}

// A start that failed and is tried again judges its lane's session afresh.
func TestAStartTriedAgainForgetsWhatItWouldHaveReplaced(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.say("chief", "", "First")
	f.pass()
	f.startAgent("agent-1")
	f.fills("agent-1", 400_000)
	f.clock.Add(time.Hour)
	turn := f.say("chief", "", "Second")
	f.pass()
	f.refuseTurn(turn)
	if got := f.rotated(turn); got != (rotation{}) {
		t.Fatalf("waiting = %+v", got)
	}
	if got := f.replacedArchives(); len(got) != 0 {
		t.Fatalf("archived %v with nothing in its place", got)
	}
	f.clock.Add(time.Minute)
	f.pass()
	if got := f.rotated(turn); got.Reason != breakHighContextIdle || got.Replaced != "agent-1" {
		t.Fatalf("tried again = %+v", got)
	}
}

// A lane that is never idle long keeps every turn of its session's in view, however many they are.
func TestALargeSessionOfHundredsOfQuickTurnsIsLeftAfterThreeHours(t *testing.T) {
	t.Parallel()
	const every = 20 * time.Second
	for name, c := range map[string]struct {
		turns  int
		middle string // the context of the turn in the middle
		want   string
	}{
		"three hours and a minute":         {543, "300000", breakHighContextSustained},
		"two minutes less than three":      {534, "300000", ""},
		"four hours":                       {720, "300000", breakHighContextSustained},
		"four hours, a sample missing":     {720, "NULL", breakHighContextSustained},
		"four hours, compacted in between": {720, "40000", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			first := f.say("chief", "", "First")
			f.pass()
			f.startAgent("agent-1")
			f.fills("agent-1", 300_000)
			// the turns before it, which end every 20 seconds, the last 20 seconds before the next message
			f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, outcome, created_by, host, runtime, provider, model, agent_id,
					prompt_rules_hash, reused_agent, context_tokens, context_window, created_at, started_at, finished_at, settled_at)
				SELECT account_id, bot_id, thread_id, lane_id, kind, status, outcome, created_by, host, runtime, provider, model, agent_id, prompt_rules_hash, true,
					CASE WHEN n = $2 / 2 THEN `+c.middle+` ELSE 300000 END, 1000000, at, at, at, at
				FROM bot_turns, generate_series(1, $2 - 1) n, LATERAL (SELECT finished_at - n * $3::interval AS at) x WHERE id = $1`, first, c.turns, every)
			f.clock.Add(every)
			turn := f.say("chief", "", "Second")
			f.pass()
			if got := f.rotated(turn); got.Reason != c.want || (got.Replaced != "") != (c.want != "") {
				t.Fatalf("turn = %+v, want %q", got, c.want)
			}
		})
	}
}

// replacing has a bot's large session agent-1 left for agent-2, whose turn runs; nothing passed since.
func replacing(t *testing.T) (f *engineFixture, turn string) {
	t.Helper()
	f = newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.say("chief", "", "First")
	f.pass()
	f.startAgent("agent-1")
	f.fills("agent-1", 400_000)
	f.clock.Add(time.Hour)
	turn = f.say("chief", "", "Second")
	f.pass()
	f.run(turn, "agent-2")
	return f, turn
}

// ends has turn end with status and its files in, its agent whatever the host last said.
func (f *engineFixture) ends(turn, status string) {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET status = $2, outcome = CASE $2 WHEN 'succeeded' THEN 'done' ELSE $2 END, finished_at = $3, settled_at = $3, collected_at = $3 WHERE id = $1`,
		turn, status, f.clock.Now())
}

// succeeds has turn, on agent-2, answer and end, all of its transcript here; nothing passed since.
func (f *engineFixture) succeeds(turn string) {
	f.t.Helper()
	f.agent("agent-2", "idle", 1, "Fixed.")
	f.ends(turn, TurnSucceeded)
}

// archival answers the newest archive_agent.
func (f *engineFixture) archival(status string, r hostclient.CommandResult) {
	f.t.Helper()
	cs := f.commands(hostclient.ArchiveAgentKind)
	r.AgentID = "agent-1"
	f.finish(cs[len(cs)-1].ID, status, r, "")
}

func (f *engineFixture) wantReplacedArchives(when string, n int, done bool) {
	f.t.Helper()
	if got := f.replacedArchives(); len(got) != n || n > 0 && got[n-1] != "agent-1" {
		f.t.Fatalf("%s: archived %v, want agent-1 asked for %d times", when, got, n)
	}
	if got := f.count(`SELECT count(*) FROM bot_turns WHERE replaced_agent_archived_at IS NOT NULL`) > 0; got != done {
		f.t.Fatalf("%s: known to be archived = %v", when, got)
	}
}

// The agent of a session that was left is archived once, however often its successor's start is told of, and is
// asked for again only when the host did not do it.
func TestAReplacedAgentIsArchivedOnce(t *testing.T) {
	t.Parallel()
	f, turn := replacing(t)
	f.wantReplacedArchives("before a pass", 0, false)
	start := f.startOf(turn)
	for range 3 {
		f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
		f.pass()
	}
	f.wantReplacedArchives("told of its start again, and at work", 0, false)
	f.succeeds(turn)
	for range 3 {
		f.pass()
	}
	f.wantReplacedArchives("its successor's turn succeeded", 1, false)
	f.clock.Add(5 * time.Minute)
	f.pass()
	f.wantReplacedArchives("the host has yet to answer", 1, false)
	f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{})
	f.pass()
	f.wantReplacedArchives("done", 1, true)
	f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
	f.clock.Add(24 * time.Hour)
	f.pass()
	f.wantReplacedArchives("a day later", 1, true)
}

// A replaced agent its host did not archive is asked for again, not at once, until it is archived or gone.
func TestAReplacedAgentIsAskedForUntilItIsArchived(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]func(f *engineFixture){
		"it had work on its host": func(f *engineFixture) {
			f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{AgentBusy: true})
		},
		"the command failed": func(f *engineFixture) { f.archival(hostclient.CommandFailed, hostclient.CommandResult{}) },
		"it expired":         func(f *engineFixture) { f.clock.Add(startTTL + time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := replacing(t)
			f.pass()
			f.wantReplacedArchives("while the next is at work", 0, false)
			f.succeeds(turn)
			f.pass()
			f.wantReplacedArchives("at first", 1, false)
			first(f)
			f.pass()
			f.wantReplacedArchives("at once", 1, false)
			f.clock.Add(archiveRetry)
			f.pass()
			f.wantReplacedArchives("later", 2, false)
			f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{AgentGone: true})
			f.pass()
			f.clock.Add(archiveRetry)
			f.pass()
			f.wantReplacedArchives("gone", 2, true)
		})
	}
}

// Nothing is sent while the agent, or a sub-agent, is known to work or its host is away; then it is.
func TestAReplacedAgentsArchivalWaits(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ wait, end func(f *engineFixture) }{
		"for its own work": {func(f *engineFixture) { f.report("agent-1", "running", nil) }, func(f *engineFixture) { f.report("agent-1", "idle", nil) }},
		"for a sub-agent's": {func(f *engineFixture) {
			f.report("sub-1", "running", nil)
			f.exec(`UPDATE agents SET parent_id = 'agent-1' WHERE id = 'sub-1'`)
		}, func(f *engineFixture) { f.report("sub-1", "idle", nil) }},
		"for its host": {func(f *engineFixture) { f.exec(`UPDATE hosts SET connected = false WHERE name = 'host-1'`) },
			func(f *engineFixture) { f.exec(`UPDATE hosts SET connected = true WHERE name = 'host-1'`) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := replacing(t)
			f.succeeds(turn)
			c.wait(f)
			f.pass()
			f.clock.Add(time.Hour)
			f.pass()
			f.wantReplacedArchives("waiting", 0, false)
			c.end(f)
			f.pass()
			f.wantReplacedArchives("then", 1, false)
		})
	}
	// One the server has lost sight of is the host's to look for.
	f, turn := replacing(t)
	f.exec(`DELETE FROM agents WHERE id = 'agent-1'`)
	f.pass()
	f.wantReplacedArchives("not in the host's report, the next at work", 0, false)
	f.succeeds(turn)
	f.pass()
	f.wantReplacedArchives("not in the host's report", 1, false)
}

// An agent a later turn went on with again is in use, not left over.
func TestAReplacedAgentThatIsUsedAgainIsKept(t *testing.T) {
	t.Parallel()
	f, turn := replacing(t)
	f.succeeds(turn)
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, outcome, created_by, host, runtime, agent_id, created_at, started_at, finished_at, settled_at)
		SELECT account_id, bot_id, thread_id, lane_id, kind, 'succeeded', 'done', created_by, host, runtime, 'agent-1', t.at, t.at, t.at, t.at
		FROM bot_turns, LATERAL (SELECT started_at + interval '1 minute' AS at) t WHERE id = $1`, turn)
	f.clock.Add(time.Hour)
	f.pass()
	f.wantReplacedArchives("used again", 0, false)
}

// A large session whose transcript has not come is gone on with, however long it was left: a new one would know
// nothing of it. It is left once there is something to hand over.
func TestALargeSessionIsKeptUntilItCanHandOver(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	next := func() (string, hostclient.BotTurnStartArgs) {
		f.t.Helper()
		turn := f.say("chief", "", "More")
		f.pass()
		_, a := f.startedOn(turn)
		return turn, a
	}
	kept := func(when string) {
		t.Helper()
		f.clock.Add(time.Hour)
		turn, a := next()
		if got := f.rotated(turn); a.ReuseAgentID != "agent-1" || got.Reason != "" || got.Replaced != "" || got.Handoff {
			t.Fatalf("%s: %+v, reusing %q", when, got, a.ReuseAgentID)
		}
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: true}, "")
		f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $1, settled_at = $1 WHERE status = 'running'`, f.clock.Now())
	}
	next()
	f.startAgent("agent-1")
	f.fillsUnheard("agent-1", 400_000)
	kept("no transcript")
	f.entry("agent-1", 1, f.clock.Now(), map[string]any{"type": "user_message", "text": "More"})
	f.fillsUnheard("agent-1", 400_000)
	kept("only what it was told")
	f.lastWords("agent-1", "NO_REPLY")
	f.fillsUnheard("agent-1", 400_000)
	kept("nothing but its silence")
	f.fills("agent-1", 400_000)
	f.wantReplacedArchives("kept", 0, false)
	f.clock.Add(time.Hour)
	turn, _ := next()
	if got := f.rotated(turn); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-1"}) {
		t.Fatalf("a useful answer: %+v", got)
	}
}

func TestALargeSessionIsLeftOnceItsLastTurnsTranscriptCame(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	f.say("chief", "", "First")
	f.pass()
	f.startAgent("agent-1")
	f.fills("agent-1", 250_000)
	f.clock.Add(time.Minute)
	second := f.say("chief", "", "Second")
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: true}, "")
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2, settled_at = $2 WHERE id = $1`, second, f.clock.Now())
	f.fillsUnheard("agent-1", 260_000)
	f.clock.Add(time.Hour)
	third := f.say("chief", "", "Third")
	f.pass()
	if _, a := f.startedOn(third); a.ReuseAgentID != "agent-1" {
		t.Fatal("left before what its last turn did had come")
	}
	f.refuseTurn(third) // and tried again once it has
	f.lastWords("agent-1", "Row 40 has a stray quote.")
	f.clock.Add(time.Minute)
	f.pass()
	if got := f.rotated(third); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-1"}) {
		t.Fatalf("turn = %+v", got)
	}
	if _, a := f.startedOn(third); !strings.Contains(a.Prompt, "Row 40 has a stray quote.") {
		t.Errorf("no handoff:\n%s", a.Prompt)
	}
}

// A routine that goes on in its session has no chat to fall back on: it hands over, or stays.
func TestARoutinesLargeSessionHandsOverOrStays(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Hourly"), Instructions: str("Look."), Every: str("1h"), IsolatedSession: new(bool)})
	if err != nil {
		t.Fatal(err)
	}
	due := func() (string, hostclient.BotTurnStartArgs) {
		f.t.Helper()
		f.clock.Add(time.Hour + time.Minute)
		f.pass()
		turn := f.routineTurn(r.ID)
		_, a := f.startedOn(turn)
		return turn, a
	}
	due()
	f.startAgent("agent-1")
	f.fillsUnheard("agent-1", 400_000)
	turn, a := due()
	if got := f.rotated(turn); a.ReuseAgentID != "agent-1" || got != (rotation{}) {
		t.Fatalf("with nothing to hand over: %+v, reusing %q", got, a.ReuseAgentID)
	}
	f.startAgent("agent-1")
	f.fills("agent-1", 400_000)
	turn, a = due()
	if got := f.rotated(turn); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-1"}) {
		t.Fatalf("turn = %+v", got)
	}
	has(t, "the new session", a.Prompt, "## Handoff from previous session", "The parser in feed.go drops empty rows.")
}

// The turn that moves to a new session answers its message once, through to its settlement.
func TestATurnInAFreshSessionAnswersOnce(t *testing.T) {
	t.Parallel()
	f, turn := replacing(t)
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Fixed."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-2", "idle", 1, "Fixed.")
	start := f.startOf(turn)
	for range 4 {
		f.clock.Add(2 * time.Second)
		f.pass()
		f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
	}
	f.landCollects()
	f.pass()
	f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{})
	f.pass()
	if got, _ := f.turn(turn); got.Status != TurnSucceeded || !got.Replied {
		t.Fatalf("turn = %+v", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND settled_at IS NOT NULL`, turn); n != 1 {
		t.Fatal("not settled")
	}
	if got := f.botSaid(turn); !slices.Equal(got, []string{"Fixed."}) {
		t.Fatalf("it said %q", got)
	}
	f.wantReplacedArchives("settled", 1, true)
}

// A session compacted in the middle of a turn that filled it again by its end has not been large since before.
func TestAContextThatWasSmallWithinATurnStartsAgain(t *testing.T) {
	t.Parallel()
	for _, dips := range []bool{true, false} {
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		f.say("chief", "", "First")
		f.pass()
		f.startAgent("agent-1")
		f.fills("agent-1", 360_000)
		again := func(during func()) string {
			turn := f.say("chief", "", "More")
			f.pass()
			f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: true}, "")
			during()
			f.fills("agent-1", 300_000)
			f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $1, settled_at = $1 WHERE status = 'running'`, f.clock.Now())
			return turn
		}
		for i := range 9 { // 180 minutes
			f.clock.Add(20 * time.Minute)
			if i == 8 {
				break
			}
			again(func() {
				if dips && i == 3 {
					f.exec(`UPDATE agents SET context_tokens = 40000 WHERE id = 'agent-1'`)
					f.pass()
				}
			})
		}
		turn := f.say("chief", "", "And now")
		f.pass()
		want := breakHighContextSustained
		if dips {
			want = ""
		}
		if got := f.rotated(turn); got.Reason != want {
			t.Errorf("small for a time %v: left for %q, want %q", dips, got.Reason, want)
		}
	}
}

// The two that archive sessions, archiveReplaced and archiveOneTimeSessions, each ask for their own alone: neither
// for the agent of a turn at work, nor for the warm one the chat goes on with.
func TestAReplacedAgentAndAOneTimeSessionAreArchivedApart(t *testing.T) {
	t.Parallel()
	f, turn := replacing(t)
	want := func(when string, replaced []string, oneTime int) {
		t.Helper()
		if got := f.replacedArchives(); !slices.Equal(got, replaced) {
			t.Fatalf("%s: replaced agents archived = %v, want %v", when, got, replaced)
		}
		f.wantArchives(when, "agent-r", oneTime)
		if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1`, hostclient.ParkAgentsKind); n != oneTime {
			t.Fatalf("%s: %d one-time sessions archived, want %d", when, n, oneTime)
		}
	}
	f.agent("agent-2", "running", 0, "")
	f.later(time.Minute)
	want("the new session at work", nil, 0)
	f.answer("agent-2", "Fixed.")
	f.landCollects()
	f.later(time.Minute)
	want("the new session's turn succeeded", []string{"agent-1"}, 0)
	f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{})
	if got, _ := f.turn(turn); got.Status != TurnSucceeded {
		t.Fatalf("the chat's turn = %+v", got)
	}

	if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Look"), Instructions: str("Look."), Every: str("1h")}); err != nil {
		t.Fatal(err)
	}
	look := f.fire("agent-r")
	f.agent("agent-r", "running", 0, "")
	f.exec(`UPDATE agents SET context_tokens = 400000 WHERE id = 'agent-r'`) // large, and still nobody's to leave
	f.later(time.Minute)
	want("the one-time session at work", []string{"agent-1"}, 0)
	f.answer("agent-r", "All clear.")
	f.collect(look, nil)
	f.later(time.Minute)
	want("the one-time session is over", []string{"agent-1"}, 1)
	if got := f.rotated(look); got.Replaced != "" {
		t.Fatalf("the one-time turn left %+v", got)
	}

	next := f.say("chief", "", "Third")
	f.pass()
	if _, a := f.startedOn(next); a.ReuseAgentID != "agent-2" {
		t.Fatalf("the chat goes on in %q, want agent-2", a.ReuseAgentID)
	}
}

// An agent that was left, and that the lane went back to as the new session's turn failed, is the chat's warm one again.
func TestAReplacedAgentTheChatWentBackToIsKept(t *testing.T) {
	t.Parallel()
	f, turn := replacing(t)
	f.exec(`UPDATE hosts SET connected = false WHERE name = 'host-1'`) // so nothing was sent yet
	f.exec(`UPDATE bot_turns SET status = 'failed', finished_at = $2, settled_at = $2, collected_at = $2 WHERE id = $1`, turn, f.clock.Now())
	f.exec(`UPDATE bot_turns SET context_tokens = 1000 WHERE agent_id = 'agent-1'`) // small, so it is gone on with
	f.exec(`UPDATE agents SET context_tokens = 1000 WHERE id = 'agent-1'`)
	f.clock.Add(time.Minute)
	back := f.say("chief", "", "Third")
	f.exec(`UPDATE hosts SET connected = true, last_seen = $1 WHERE name = 'host-1'`, f.clock.Now())
	if err := f.e.dispatch(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, a := f.startedOn(back); a.ReuseAgentID != "agent-1" {
		t.Fatalf("the chat goes on in %q, want agent-1", a.ReuseAgentID)
	}
	f.pass()
	f.wantReplacedArchives("a turn is starting on it", 0, false)
	f.run(back, "agent-1")
	f.pass()
	f.wantReplacedArchives("a turn runs on it", 0, false)
	f.answer("agent-1", "Done.")
	f.landCollects()
	f.later(10 * time.Minute)
	f.wantReplacedArchives("it is warm", 0, false)
	if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1`, hostclient.ParkAgentsKind); n != 0 {
		t.Fatalf("%d one-time archives of a warm session", n)
	}
}

// A routine that leaves a large session may start on the host with more room: it is told of that session there, and
// the old agent is archived where it was.
func TestARoutineLeavesALargeSessionForAnotherHost(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.exec(`UPDATE bots SET keep_host = false`)
	r := f.dueNow("")
	f.exec(`UPDATE bot_routines SET isolated_session = false`)
	first := f.firing(r)
	f.pass()
	f.wantOn(first, "host-1")
	f.run(first, "agent-1")
	f.fills("agent-1", 400_000)
	f.answer("agent-1", "The heron nests by the weir.")
	f.collect(first, nil)
	f.clock.Add(time.Hour)
	f.loads(busier, calm)
	f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
	f.pass()
	f.pass()
	next := f.routineTurn(r.ID)
	a := f.wantOn(next, "host-2")
	if n := strings.Count(a.Prompt, "## Handoff from previous session"); n != 1 || !strings.Contains(a.Prompt, "The heron nests by the weir.") {
		t.Fatalf("the new session is told of the last %d times:\n%s", n, a.Prompt)
	}
	if got := f.rotated(next); got != (rotation{Reason: breakHighContextIdle, Handoff: true, Replaced: "agent-1"}) {
		t.Fatalf("turn = %+v", got)
	}
	f.run(next, "agent-2")
	f.pass()
	if got := f.replacedArchives(); len(got) != 0 {
		t.Fatalf("archived %v while the new session is at work", got)
	}
	f.ends(next, TurnSucceeded)
	f.pass()
	if got := f.replacedArchives(); !slices.Equal(got, []string{"agent-1"}) { // which fails on any host but host-1
		t.Fatalf("archived %v, want agent-1", got)
	}
}

// While the end of its last turn's answer may still come and be put right (mendCut), the old agent is not archived:
// its host could copy no more of its transcript then. With all of it here, or no hope of it, nothing is waited for.
func TestAReplacedAgentWaitsForTheRestOfItsTranscript(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(f *engineFixture)
		waits  bool
	}{
		"its host has yet to say that it is whole": {func(*engineFixture) {}, true},
		"it is whole":            {func(f *engineFixture) { f.synced("agent-1") }, false},
		"Paseo closed the agent": {func(f *engineFixture) { f.exec(`UPDATE agents SET status = 'closed' WHERE id = 'agent-1'`) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := replacing(t)
			f.succeeds(turn)
			now := f.clock.Now()
			f.report("agent-1", "idle", &now)
			f.exec(`UPDATE bot_turns SET settled_at = $1 WHERE agent_id = 'agent-1'`, now)
			c.change(f)
			f.pass()
			if !c.waits {
				f.wantReplacedArchives("at once", 1, false)
				return
			}
			f.wantReplacedArchives("at first", 0, false)
			f.clock.Add(cutLook)
			f.pass()
			f.wantReplacedArchives("once it no longer counts", 1, false)
		})
	}
}

// The chat, or the routine, goes on with the agent of its last turn that succeeded. One left for a new session is that
// still when the new one's turn fails or is canceled, and is kept; only a turn that succeeded takes its place.
func TestAReplacedAgentStaysWarmUntilItsSuccessorSucceeds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"chat", "routine"} {
		for _, end := range []string{TurnFailed, TurnCanceled, TurnSucceeded} {
			t.Run(kind+" "+end, func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.bot(f.ann, "chief")
				next := func() string {
					f.clock.Add(time.Hour + time.Minute)
					turn := f.say("chief", "", "More")
					f.pass()
					return turn
				}
				if kind == "routine" {
					r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Hourly"), Instructions: str("Look."), Every: str("1h"), IsolatedSession: new(bool)})
					if err != nil {
						t.Fatal(err)
					}
					next = func() string {
						f.clock.Add(time.Hour + time.Minute)
						f.pass()
						return f.routineTurn(r.ID)
					}
				}
				next()
				f.startAgent("agent-1")
				f.fills("agent-1", 400_000)
				turn := next()
				if got := f.rotated(turn); got.Replaced != "agent-1" {
					t.Fatalf("turn = %+v, want agent-1 left", got)
				}
				f.run(turn, "agent-2")
				f.pass()
				f.wantReplacedArchives("at work", 0, false)

				var err error
				switch end {
				case TurnFailed:
					_, err = f.s.Fail(f.ctx, f.ann, "host-1", turn, "It broke.")
				case TurnCanceled:
					_, err = f.s.CancelTurn(f.ctx, f.ann, owner, "chief", turn)
				default:
					f.succeeds(turn)
				}
				if err != nil {
					t.Fatal(err)
				}
				f.agent("agent-2", "idle", 0, "")
				f.pass()
				f.landCollects()
				if end == TurnSucceeded {
					f.archival(hostclient.CommandSucceeded, hostclient.CommandResult{})
				}
				f.later(cutLook + time.Minute)
				if got, _ := f.turn(turn); got.Status != end {
					t.Fatalf("the turn is %s, want %s", got.Status, end)
				}
				want, warm := 0, "agent-1"
				if end == TurnSucceeded {
					want, warm = 1, "agent-2"
				}
				f.wantReplacedArchives("afterwards", want, end == TurnSucceeded)
				f.exec(`UPDATE bot_turns SET context_tokens = 1000`) // small, so that the next turn goes on with the warm one
				f.exec(`UPDATE agents SET context_tokens = 1000`)
				if _, a := f.startedOn(next()); a.ReuseAgentID != warm {
					t.Fatalf("the next turn goes on in %q, want %s", a.ReuseAgentID, warm)
				}
			})
		}
	}
}

// A turn that succeeded can fail yet: as it settles, or as the end of an answer that was held back comes and is an error
// (mendCut). Until that is ruled out its lane may go back to the agent it left.
func TestAReplacedAgentIsKeptWhileItsSuccessorsTurnMayYetFail(t *testing.T) {
	t.Parallel()
	for name, unsure := range map[string]string{
		"not settled":              `UPDATE bot_turns SET settled_at = NULL, collected_at = NULL WHERE id = $1`,
		"its transcript not whole": `UPDATE transcripts SET whole_at = NULL WHERE agent_id = (SELECT agent_id FROM bot_turns WHERE id = $1)`,
		"its answer held back":     `UPDATE bot_turns SET summary = '` + cutOff + `' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := replacing(t)
			f.succeeds(turn)
			f.exec(unsure, turn)
			archive := func() {
				t.Helper()
				if err := f.e.archiveReplaced(f.ctx); err != nil { // not pass, which would settle it
					t.Fatal(err)
				}
			}
			archive()
			f.wantReplacedArchives("not sure yet", 0, false)
			if name != "not settled" {
				f.clock.Add(cutLook)
				f.exec(`UPDATE hosts SET last_seen = $1`, f.clock.Now())
				archive()
				f.wantReplacedArchives("once it is", 1, false)
			}
		})
	}
}
