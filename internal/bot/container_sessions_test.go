package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const boxSession = "0123abcd-0000-4000-8000-0000000b0a01"

// boxFixture has one bot, boxed, that runs in containers, and two hosts for them that keep sessions.
type boxFixture struct {
	*engineFixture
	b Bot
	n int
}

func newBoxFixture(t *testing.T) *boxFixture {
	f := &boxFixture{engineFixture: newEngineFixture(t)}
	f.e.Container = ContainerLauncher{}
	f.publishImage()
	for _, h := range []string{"box-1", "box-2"} {
		f.containerHost(f.ann, h)
		f.exec(`UPDATE hosts SET features = array_append(features, 'bot_sessions') WHERE name = $1`, h)
	}
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	f.b = b
	return f
}

// starts has turn's start sent, and returns its host and arguments.
func (f *boxFixture) starts(turn string) (string, hostclient.BotTurnStartArgs) {
	f.t.Helper()
	f.pass()
	id := f.startOf(turn)
	for _, c := range f.commands(hostclient.BotTurnStartKind) {
		if c.ID == id {
			return c.Host, startArgs(f.t, c)
		}
	}
	tn, _ := f.turn(turn)
	f.t.Fatalf("turn %s did not start: %+v", turn, tn)
	return "", hostclient.BotTurnStartArgs{}
}

// says is the owner's message to the bot's thread ("": its main chat), whose turn starts.
func (f *boxFixture) says(thread, text string) (turn, host string, a hostclient.BotTurnStartArgs) {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, thread, text)
	if err != nil {
		f.t.Fatal(err)
	}
	host, a = f.starts(m.TurnID)
	return m.TurnID, host, a
}

// runs reports turn's agent at work: gone on with its session if it was to.
func (f *boxFixture) runs(turn string, a hostclient.BotTurnStartArgs) {
	f.t.Helper()
	f.n++
	f.finish(f.startOf(turn), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: fmt.Sprintf("agent-%d", f.n), WorkspaceID: "wks", Reused: a.Container.Resumes()}, "")
}

var fine = &runner.BotTurnSession{ID: boxSession, ContextTokens: 20_000, ContextWindow: 1_000_000}

// ends has turn's agent answer with s as its session, and returns the collect sent for it.
func (f *boxFixture) ends(turn string, s *runner.BotTurnSession) hostclient.BotWorkspaceCollectArgs {
	f.t.Helper()
	tn, _ := f.turn(turn)
	if _, err := f.s.FinishContainer(f.ctx, f.ann, tn.Host, turn, hostclient.BotContainerFinish{Answer: "Fine. " + turn, Session: s}); err != nil {
		f.t.Fatal(err)
	}
	f.settles()
	id := f.collectOf(turn)
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		if c.ID == id {
			v, err := hostclient.ParseCommand(c.Kind, c.Args)
			if err != nil {
				f.t.Fatal(err)
			}
			return v.(hostclient.BotWorkspaceCollectArgs)
		}
	}
	f.t.Fatalf("turn %s has no collect", turn)
	return hostclient.BotWorkspaceCollectArgs{}
}

func (f *boxFixture) settles() {
	f.t.Helper()
	for range 2 {
		f.pass()
		f.clock.Add(2 * time.Second)
	}
	f.pass()
}

func (f *boxFixture) collected(turn string, kept *hostclient.BotSessionKept) {
	f.t.Helper()
	f.finish(f.collectOf(turn), hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}, BotSession: kept}, "")
}

// first is a first turn that succeeded on box-1, whose session is kept.
func (f *boxFixture) first(thread string) string {
	f.t.Helper()
	turn, host, a := f.says(thread, "The word is maple.")
	if host != "box-1" || a.Container.Session == nil || a.Container.Session.Resume != nil {
		f.t.Fatalf("the first turn, on %s = %+v", host, a.Container)
	}
	f.runs(turn, a)
	if c := f.ends(turn, fine); c.KeepSession == nil || c.KeepSession.SessionID != boxSession || c.KeepSession.LaneID != a.Container.Session.LaneID {
		f.t.Fatalf("its collect = %+v", c.KeepSession)
	}
	f.collected(turn, &hostclient.BotSessionKept{Kept: true})
	return turn
}

func (f *boxFixture) column(turn, column string) string {
	f.t.Helper()
	var v string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(`+column+`::text, '') FROM bot_turns WHERE id = $1`, turn).Scan(&v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

// The lane's next turn goes on with its last one's session, on the host that has it, with the turn's own prompt as a warm agent's.
func TestAContainerTurnIsToldOfItsLanesSession(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	one := f.first("")
	two, host, a := f.says("", "What was the word?")
	r := a.Container.Session
	if host != "box-1" || r == nil || r.Resume == nil || r.Resume.TurnID != one || r.Resume.SessionID != boxSession || a.ReuseAgentID != "" {
		t.Fatalf("the second turn, on %s = %+v %+v", host, a.Container, r)
	}
	if !strings.Contains(a.TurnPrompt, "What was the word?") || strings.Contains(a.TurnPrompt, "The word is maple.") || len(a.TurnPrompt) >= len(a.Prompt) {
		t.Errorf("its turn prompt = %q", a.TurnPrompt)
	}
	f.runs(two, a)
	if got := f.column(two, "session_break_reason") + "/" + f.column(two, "reused_agent"); got != "/true" {
		t.Errorf("break reason and reused = %s", got)
	}
	f.pass()
	if f.column(one, "session_dropped_at") == "" || len(f.commands(hostclient.BotSessionDropKind)) != 0 {
		t.Error("the first turn's session still counts as kept, or its host was asked to delete what it gave")
	}
	f.ends(two, fine)
	f.collected(two, &hostclient.BotSessionKept{Kept: true})
	if _, _, a := f.says("", "And again?"); a.Container.Session.Resume == nil || a.Container.Session.Resume.TurnID != two {
		t.Errorf("the third turn = %+v", a.Container.Session)
	}
}

// Its host goes first though another comes first by name; when it is away, or may not run bots, the turn starts anew elsewhere at once.
func TestAContainerTurnPrefersTheHostWithItsSession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sql, host, why string
	}{
		"a host before it by name": {`SELECT 1`, "box-2", ""},
		"it is off":                {`UPDATE hosts SET connected = false, last_seen = '2020-01-01' WHERE name = 'box-2'`, "box-1", "host_moved"},
		"it may not run bots":      {`UPDATE hosts SET bot_turns_allowed = false WHERE name = 'box-2'`, "box-1", "host_moved"},
		"it is drained":            {`UPDATE hosts SET archived_at = now() WHERE name = 'box-2'`, "box-1", "host_moved"},
		"its client is older now":  {`UPDATE hosts SET features = array_remove(features, 'bot_sessions') WHERE name = 'box-2'`, "box-2", breakSessionNotKept},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			f.exec(`UPDATE hosts SET bot_turns_allowed = false WHERE name = 'box-1'`)
			turn, host, a := f.says("", "One")
			if host != "box-2" {
				t.Fatalf("on %s", host)
			}
			f.runs(turn, a)
			f.ends(turn, fine)
			f.collected(turn, &hostclient.BotSessionKept{Kept: true})
			f.exec(`UPDATE hosts SET bot_turns_allowed = true WHERE name = 'box-1'`)
			if strings.Contains(tc.sql, "connected = false") {
				f.dead = append(f.dead, "box-2")
			}
			f.exec(tc.sql)
			two, host, a := f.says("", "Two")
			if host != tc.host || a.Container.Resumes() != (tc.why == "") || f.column(two, "session_break_reason") != tc.why {
				t.Fatalf("on %s, session %+v, %q", host, a.Container.Session, f.column(two, "session_break_reason"))
			}
			if tc.why == "" {
				return
			}
			f.runs(two, a)
			f.pass()
			drops := f.commands(hostclient.BotSessionDropKind)
			if tc.why == "host_moved" && (len(drops) != 1 || drops[0].Host != "box-2" || !strings.Contains(string(drops[0].Args), turn)) {
				t.Errorf("drops = %+v", drops)
			}
		})
	}
}

// Each rule by which a turn starts anew, and what it says.
func TestWhenAContainerTurnStartsAnew(t *testing.T) {
	t.Parallel()
	later := func(d time.Duration) func(*boxFixture, string) {
		return func(f *boxFixture, _ string) { f.clock.Add(d) }
	}
	sized := func(tokens, window int64, idle time.Duration) func(*boxFixture, string) {
		return func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET context_tokens = $2, context_window = $3 WHERE id = $1`, one, tokens, window)
			f.clock.Add(idle)
		}
	}
	for name, tc := range map[string]struct {
		before func(f *boxFixture, one string)
		why    string // "": it goes on
	}{
		"nothing happened":      {later(time.Minute), ""},
		"a second before a day": {later(24*time.Hour - 10*time.Second), ""},
		"after a day":           {later(24 * time.Hour), breakSessionExpired},
		"the shared rules changed": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET prompt_rules_hash = 'old' WHERE id = $1`, one)
		}, "rules_changed"},
		"the rules are not known": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET prompt_rules_hash = '' WHERE id = $1`, one)
		}, "rules_untracked"},
		"the bot's model changed": {func(f *boxFixture, _ string) { f.exec(`UPDATE bots SET model = 'claude-sonnet-5-5'`) }, "model_changed"},
		"the bot's provider changed": {func(f *boxFixture, _ string) {
			f.exec(`UPDATE bots SET provider = 'example-provider', model = 'example-model'`)
		}, "model_changed"},
		"large, left alone":         {sized(200_000, 1_000_000, highIdle), breakHighContextIdle},
		"just under, left alone":    {sized(199_999, 1_000_000, highIdle), ""},
		"large, in use":             {sized(200_000, 1_000_000, time.Minute), ""},
		"a small window, full":      {sized(150_000, 200_000, highIdle), breakHighContextIdle},
		"a small window, with room": {sized(149_999, 200_000, highIdle), ""},
		"it was not kept": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET session_kept_at = NULL, session_not_kept = 'too_large' WHERE id = $1`, one)
		}, breakSessionNotKept},
		"its size is not known": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET session_kept_at = NULL, session_not_kept = 'context_unknown' WHERE id = $1`, one)
		}, breakContextUnknown},
		"from before": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET session_kept_at = NULL, session_id = '' WHERE id = $1`, one)
		}, breakSessionNotKept},
		"it was on a host's own": {func(f *boxFixture, one string) { f.exec(`UPDATE bot_turns SET runtime = 'paseo' WHERE id = $1`, one) }, breakRuntimeChanged},
		"it was on a host's own, and failed": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET runtime = 'paseo', status = 'failed' WHERE id = $1`, one)
		}, breakPrevTurnFailed},
		"it was on a host's own, and was canceled": {func(f *boxFixture, one string) {
			f.exec(`UPDATE bot_turns SET runtime = 'paseo', status = 'canceled' WHERE id = $1`, one)
		}, breakPrevTurnFailed},
		"one on a host's own failed before one that did not": {func(f *boxFixture, one string) {
			f.between(TurnFailed)
			f.exec(`UPDATE bot_turns SET runtime = 'paseo', finished_at = finished_at - interval '1 hour' WHERE id <> $1`, one)
			f.exec(`UPDATE bot_turns SET runtime = 'paseo' WHERE id = $1`, one)
		}, breakRuntimeChanged},
		"the turn since failed":       {func(f *boxFixture, _ string) { f.between(TurnFailed) }, breakPrevTurnFailed},
		"the turn since was canceled": {func(f *boxFixture, _ string) { f.between(TurnCanceled) }, breakPrevTurnFailed},
		"canceled before it started": {func(f *boxFixture, _ string) {
			f.exec(`UPDATE hosts SET bot_turns_allowed = false`)
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, "", "Never mind")
			if err != nil {
				f.t.Fatal(err)
			}
			f.pass()
			if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, f.b.ID, m.TurnID); err != nil {
				f.t.Fatal(err)
			}
			f.exec(`UPDATE hosts SET bot_turns_allowed = true`)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			one := f.first("")
			tc.before(f, one)
			two, _, a := f.says("", "Next")
			if a.Container.Resumes() != (tc.why == "") || a.Container.Session == nil {
				t.Errorf("session = %+v", a.Container.Session)
			}
			if got := f.column(two, "session_break_reason"); got != tc.why {
				t.Errorf("reason = %q, want %q", got, tc.why)
			}
		})
	}
}

// between is a turn of the main chat that ended with status.
func (f *boxFixture) between(status string) {
	f.t.Helper()
	turn, host, a := f.says("", "In between")
	if !a.Container.Resumes() {
		f.t.Fatal("it did not go on")
	}
	f.runs(turn, a)
	if status == TurnFailed {
		if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Error: "its agent closed", Session: fine}); err != nil {
			f.t.Fatal(err)
		}
	} else if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, f.b.ID, turn); err != nil {
		f.t.Fatal(err)
	}
	f.settles()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		if strings.Contains(string(c.Args), turn) && strings.Contains(string(c.Args), "keepSession") {
			f.t.Errorf("a turn that is %s has its session kept", status)
		}
	}
	f.collected(turn, nil)
	if got, _ := f.turn(turn); got.Status != status {
		f.t.Fatalf("it is %s", got.Status)
	}
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE status = 'queued'`) // a retry of its own
}

func TestLargeContainerRoutineHandoff(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	name, inst, every, isolated := "Inventory", "Check supplies.", "3h", false
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, f.b.ID, RoutineSpec{Name: &name, Instructions: &inst, Every: &every, IsolatedSession: &isolated})
	if err != nil {
		t.Fatal(err)
	}
	run := func() string {
		id, err := f.s.RunRoutine(f.ctx, f.ann, owner, f.b.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	one := run()
	host, a := f.starts(one)
	f.runs(one, a)
	f.ends(one, &runner.BotTurnSession{ID: boxSession, ContextTokens: 300_000, ContextWindow: 1_000_000})
	f.collected(one, &hostclient.BotSessionKept{Kept: true})
	agent := f.column(one, "agent_id")
	f.exec(`INSERT INTO transcripts(host,agent_id,epoch,synced_at) VALUES($1,$2,'epoch',now())`, host, agent)
	f.exec(`INSERT INTO transcript_entries(host,agent_id,seq_start,seq_end,item,received_at)
 VALUES($1,$2,1,1,'{"type":"assistant_message","text":"Plums counted."}',now())`, host, agent)
	f.clock.Add(highIdle)
	two := run()
	_, next := f.starts(two)
	if next.Container.Resumes() || !strings.Contains(next.Prompt, "Plums counted.") || !strings.Contains(next.Prompt, "FROM transcript_entries") || f.column(two, "replaced_agent_id") != "" {
		t.Fatal("expected a fresh session with the last turn's work and no host archive")
	}
}

// A session that has been large for three hours, over all the turns that went on with it, is left; and one that a turn
// went on with only counts from there.
func TestAContainerSessionLargeForHoursIsLeft(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	big := &runner.BotTurnSession{ID: boxSession, ContextTokens: 300_000, ContextWindow: 1_000_000}
	for i := range 8 {
		turn, _, a := f.says("", "More")
		if want := i < 7; a.Container.Resumes() != want {
			t.Fatalf("turn %d goes on: %v (%s)", i, !want, f.column(turn, "session_break_reason"))
		}
		if i == 7 {
			if got := f.column(turn, "session_break_reason"); got != breakHighContextSustained {
				t.Errorf("reason = %q", got)
			}
			return
		}
		f.runs(turn, a)
		f.ends(turn, big)
		f.collected(turn, &hostclient.BotSessionKept{Kept: true})
		f.clock.Add(29 * time.Minute)
	}
}

// Another thread of the bot, another bot and an isolated routine have none of it, nor does a routine that is not isolated.
func TestAContainerSessionIsItsLanesAlone(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, f.b.ID, "Another")
	if err != nil {
		t.Fatal(err)
	}
	turn, _, a := f.says(th.ID, "What was the word?")
	if a.Container.Resumes() || a.Container.Session == nil || a.Container.Session.LaneID == f.b.DefaultThreadID {
		t.Errorf("another thread = %+v", a.Container.Session)
	}
	if got := f.column(turn, "session_break_reason"); got != "no_prior_session" {
		t.Errorf("another thread's reason = %q", got)
	}
	f.runs(turn, a)
	f.ends(turn, fine)
	f.collected(turn, &hostclient.BotSessionKept{Kept: true})

	sp := spec("other")
	sp.Runtime = RuntimeContainer
	o, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, o.ID, "", "What was the word?")
	if err != nil {
		t.Fatal(err)
	}
	if _, a := f.starts(m.TurnID); a.Container.Resumes() {
		t.Errorf("another bot = %+v", a.Container.Session)
	}

	for _, isolated := range []bool{true, false} {
		name, inst, every := fmt.Sprintf("Check %v", isolated), "Check things", "3h"
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, f.b.ID, RoutineSpec{Name: &name, Instructions: &inst, Every: &every, IsolatedSession: &isolated})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			id, err := f.s.RunRoutine(f.ctx, f.ann, owner, f.b.ID, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, a := f.starts(id)
			reason := f.column(id, "session_break_reason")
			switch {
			case isolated && (a.Container.Session != nil || reason != "isolated_session"),
				!isolated && i == 0 && (a.Container.Resumes() || a.Container.Session == nil),
				!isolated && i == 1 && !a.Container.Resumes(),
				!isolated && i == 2 && (a.Container.Resumes() || reason != breakRoutineIdle):
				t.Fatalf("isolated %v, turn %d = %+v (%s)", isolated, i, a.Container.Session, reason)
			}
			f.runs(id, a)
			if c := f.ends(id, fine); (c.KeepSession == nil) != isolated {
				t.Errorf("isolated %v: collect = %+v", isolated, c.KeepSession)
			}
			f.collected(id, &hostclient.BotSessionKept{Kept: true})
			if i == 1 {
				f.clock.Add(routineIdle)
			}
		}
	}
}

// What a host is asked to keep, and what the turn says when it is asked for nothing.
func TestWhichContainerSessionsAreKept(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		s    *runner.BotTurnSession
		sql  string
		want string
	}{
		"said nothing":      {nil, "", "not_reported"},
		"no size":           {&runner.BotTurnSession{ID: boxSession}, "", breakContextUnknown},
		"no size it can be": {&runner.BotTurnSession{ID: boxSession, ContextTokens: 1 << 40}, "", breakContextUnknown},
		"a size below zero": {&runner.BotTurnSession{ID: boxSession, ContextTokens: -1}, "", breakContextUnknown},
		"a path as its id":  {&runner.BotTurnSession{ID: "../../x", ContextTokens: 5}, "", "not_reported"},
		"an older host":     {fine, `UPDATE hosts SET features = array_remove(features, 'bot_sessions')`, "host_too_old"},
		"another provider":  {fine, `UPDATE bot_turns SET provider = 'example-provider'`, "provider_unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			turn, _, a := f.says("", "One")
			f.runs(turn, a)
			if tc.sql != "" {
				f.exec(tc.sql)
			}
			if c := f.ends(turn, tc.s); c.KeepSession != nil || f.column(turn, "session_not_kept") != tc.want {
				t.Errorf("keep %+v, not kept %q", c.KeepSession, f.column(turn, "session_not_kept"))
			}
			f.collected(turn, nil)
			if _, _, a := f.says("", "Two"); a.Container.Resumes() {
				t.Error("the next goes on")
			}
		})
	}
	for name, tc := range map[string]struct {
		status string
		kept   *hostclient.BotSessionKept
		want   string
	}{
		"too large":        {hostclient.CommandSucceeded, &hostclient.BotSessionKept{Reason: "too_large"}, "too_large"},
		"says nothing":     {hostclient.CommandSucceeded, nil, "collect_failed"},
		"the sync failed":  {hostclient.CommandFailed, nil, "collect_failed"},
		"failed, and kept": {hostclient.CommandFailed, &hostclient.BotSessionKept{Kept: true}, "collect_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			turn, _, a := f.says("", "One")
			f.runs(turn, a)
			f.ends(turn, fine)
			f.finish(f.collectOf(turn), tc.status, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}, BotSession: tc.kept}, "")
			if got := f.column(turn, "session_not_kept"); got != tc.want || f.column(turn, "session_kept_at") != "" {
				t.Errorf("not kept %q, kept %q", got, f.column(turn, "session_kept_at"))
			}
		})
	}
}

// A turn whose session went wrong says so, whether its host found out before its message or after.
func TestAContainerTurnSaysThatItsSessionWentWrong(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	two, _, _ := f.says("", "Two")
	f.finish(f.startOf(two), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-x", ReuseSkipReason: "session_missing"}, "")
	if got := f.column(two, "session_break_reason") + "/" + f.column(two, "reused_agent"); got != "session_missing/false" {
		t.Errorf("before its message: %s", got)
	}
	f.ends(two, fine)
	f.collected(two, &hostclient.BotSessionKept{Kept: true})
	three, host, a := f.says("", "Three")
	f.runs(three, a)
	s := *fine
	s.AgentID, s.ResumeFailed = "agent-y", "session_failed"
	f.ends(three, &s)
	if got := f.column(three, "session_break_reason") + "/" + f.column(three, "reused_agent") + "/" + f.column(three, "agent_id"); got != "session_failed/false/agent-y" {
		t.Errorf("after it: %s", got)
	}
	// a finish that comes twice changes nothing
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, three, hostclient.BotContainerFinish{Answer: "Again", Session: &runner.BotTurnSession{ID: "0123abcd-0000-4000-8000-0000000b0a09", ContextTokens: 1}}); err != nil {
		t.Fatal(err)
	}
	if got := f.column(three, "session_id"); got != boxSession {
		t.Errorf("the second finish changed its session to %s", got)
	}
}

// A start that failed may have had the session, so the same turn's next start begins anew.
func TestAContainerTurnStartedAgainStartsAnew(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	two, _, a := f.says("", "Two")
	if !a.Container.Resumes() {
		t.Fatal("it does not go on")
	}
	f.finish(f.startOf(two), hostclient.CommandFailed, hostclient.CommandResult{NotStarted: true}, "no space left on device")
	f.clock.Add(10 * time.Minute)
	_, a = f.starts(two)
	if a.Container.Generation == 0 || a.Container.Resumes() || a.Container.Session == nil || f.column(two, "session_break_reason") != breakStartFailed {
		t.Errorf("started again = %+v (%s)", a.Container, f.column(two, "session_break_reason"))
	}
}

// Kept sessions that nothing will go on with are deleted, each asked for once.
func TestUnusedContainerSessionsAreDropped(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		do    func(f *boxFixture)
		drops int
	}{
		"nothing happened": {func(*boxFixture) {}, 0},
		"the bot is archived": {func(f *boxFixture) {
			if err := f.s.Delete(f.ctx, f.ann, owner, f.b.ID); err != nil {
				f.t.Fatal(err)
			}
		}, 1},
		"the bot left containers": {func(f *boxFixture) { f.exec(`UPDATE bots SET runtime = 'paseo'`) }, 1},
		"the next turn failed":    {func(f *boxFixture) { f.between(TurnFailed) }, 0}, // it had it
		"a day went by":           {func(f *boxFixture) { f.clock.Add(sessionTTL) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBoxFixture(t)
			one := f.first("")
			tc.do(f)
			f.pass()
			f.pass()
			drops := f.commands(hostclient.BotSessionDropKind)
			if len(drops) != tc.drops || (f.column(one, "session_dropped_at") == "") != (name == "nothing happened") {
				t.Fatalf("drops = %+v, dropped at %q", drops, f.column(one, "session_dropped_at"))
			}
			if tc.drops == 1 {
				if _, err := hostclient.ParseCommand(drops[0].Kind, drops[0].Args); err != nil || drops[0].Host != "box-1" {
					t.Errorf("drop on %s: %v", drops[0].Host, err)
				}
			}
		})
	}
}

// A bot archived while a turn of it runs, or before its host says it kept the session, leaves none.
func TestAnArchivedBotLeavesNoContainerSession(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	turn, _, a := f.says("", "One")
	f.runs(turn, a)
	f.ends(turn, fine)
	if err := f.s.Delete(f.ctx, f.ann, owner, f.b.ID); err != nil {
		t.Fatal(err)
	}
	f.collected(turn, &hostclient.BotSessionKept{Kept: true})
	f.pass()
	if n := len(f.commands(hostclient.BotSessionDropKind)); n != 1 {
		t.Errorf("%d drops", n)
	}

	f = newBoxFixture(t)
	turn, _, a = f.says("", "One")
	f.runs(turn, a)
	if err := f.s.Delete(f.ctx, f.ann, owner, f.b.ID); err != nil {
		t.Fatal(err)
	}
	f.settles()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		if strings.Contains(string(c.Args), "keepSession") || !strings.Contains(string(c.Args), `"discard"`) {
			t.Errorf("collect = %s", c.Args)
		}
	}
}

// Two threads at work at once each have their own.
func TestTwoLanesKeepTheirOwnContainerSessions(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.exec(`UPDATE bots SET max_turns = 3`)
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, f.b.ID, "Another")
	if err != nil {
		t.Fatal(err)
	}
	other := &runner.BotTurnSession{ID: "0123abcd-0000-4000-8000-0000000b0a02", ContextTokens: 5}
	t1, _, a1 := f.says("", "One")
	t2, _, a2 := f.says(th.ID, "Two")
	f.runs(t1, a1)
	f.runs(t2, a2)
	f.ends(t1, fine)
	f.ends(t2, other)
	f.collected(t2, &hostclient.BotSessionKept{Kept: true})
	f.collected(t1, &hostclient.BotSessionKept{Kept: true})
	_, _, a1 = f.says("", "Three")
	_, _, a2 = f.says(th.ID, "Four")
	if r := a1.Container.Session.Resume; r == nil || r.TurnID != t1 || r.SessionID != boxSession {
		t.Errorf("the main chat = %+v", r)
	}
	if r := a2.Container.Session.Resume; r == nil || r.TurnID != t2 || r.SessionID != other.ID {
		t.Errorf("the other thread = %+v", r)
	}
}

// When the main chat is no longer the owner's alone, a warm agent on a host passes from the background to it. A session in a
// container does not: its host keeps it for its own lane.
func TestAContainerSessionDoesNotPassBetweenTheMainChatAndTheBackground(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first(f.b.BackgroundThreadID)
	off := false
	if _, err := f.s.Update(f.ctx, f.ann, owner, f.b.ID, Patch{OwnerMain: &off}); err != nil {
		t.Fatal(err)
	}
	turn, _, a := f.says("", "What was the word?")
	if got := f.column(turn, "session_break_reason"); a.Container.Resumes() || got != breakMainChatChanged {
		t.Fatalf("the main chat = %+v (%s)", a.Container.Session, got)
	}
}

// A routine's turn says why too: it had a session on a host's own Paseo.
func TestARoutineThatMovedToContainersSaysSo(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	name, inst, every, isolated := "Check", "Check things", "3h", false
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, f.b.ID, RoutineSpec{Name: &name, Instructions: &inst, Every: &every, IsolatedSession: &isolated})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no_prior_session", breakRuntimeChanged} {
		id, err := f.s.RunRoutine(f.ctx, f.ann, owner, f.b.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, a := f.starts(id)
		if got := f.column(id, "session_break_reason"); got != want {
			t.Errorf("reason = %q, want %q", got, want)
		}
		f.runs(id, a)
		f.ends(id, fine)
		f.collected(id, nil)
		f.exec(`UPDATE bot_turns SET runtime = 'paseo' WHERE id = $1`, id)
	}
}

// answers is how many answers of the bot turn has.
func (f *boxFixture) answers(turn string) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, turn).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// A turn's end and its start command's result come from its host apart, so either may be first: the turn ends the same.
func TestAContainerTurnMayEndBeforeItsStartsResult(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		finish       hostclient.BotContainerFinish
		cancel, done bool // it is canceled, or ends itself, before it all
		status       string
		answers      int
		keeps        bool
	}{
		"succeeded":          {finish: hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}, status: TurnSucceeded, answers: 1, keeps: true},
		"by an older host":   {finish: hostclient.BotContainerFinish{Answer: "Fine."}, status: TurnSucceeded, answers: 1},
		"ended itself":       {finish: hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}, done: true, status: TurnSucceeded, answers: 1, keeps: true},
		"failed":             {finish: hostclient.BotContainerFinish{Error: "its agent closed", Session: fine}, status: TurnFailed},
		"canceled":           {finish: hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}, cancel: true, status: TurnCanceled},
		"a provider's error": {finish: hostclient.BotContainerFinish{Answer: "API Error: 529 Overloaded", Session: fine}, status: TurnFailed},
	} {
		for _, order := range []string{"the result first", "the end first", "the end first, in a folder of its own"} {
			t.Run(name+", "+order, func(t *testing.T) {
				t.Parallel()
				f := newBoxFixture(t)
				thread := ""
				if strings.HasSuffix(order, "own") {
					f.exec(`UPDATE bots SET max_turns = 3`)
					th, err := f.s.CreateThread(f.ctx, f.ann, owner, f.b.ID, "Another")
					if err != nil {
						t.Fatal(err)
					}
					thread = th.ID
				}
				turn, host, a := f.says(thread, "One")
				ends := func() {
					t.Helper()
					_, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, tc.finish)
					if (err != nil) != tc.cancel && tc.status != TurnFailed {
						t.Fatalf("it ends: %v", err)
					}
				}
				first := order == "the result first"
				if first {
					f.runs(turn, a)
				}
				if tc.cancel {
					if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, f.b.ID, turn); err != nil {
						t.Fatal(err)
					}
				}
				if tc.done {
					if _, err := f.s.Done(f.ctx, f.ann, host, turn, ""); err != nil {
						t.Fatal(err)
					}
				}
				ends()
				ends() // its host sends it again when it had no answer
				if tc.status == TurnFailed {
					f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE status = 'queued'`) // a retry of its own
				}
				m, err := f.s.PostMessage(f.ctx, f.ann, owner, f.b.ID, thread, "Two")
				if err != nil {
					t.Fatal(err)
				}
				if !first {
					f.settles()
					if got := f.column(m.TurnID, "status"); got != TurnQueued && !tc.cancel {
						t.Fatalf("the next turn is %s before this one's files are back", got)
					}
					if c := f.collectOf(turn); c != "" {
						t.Error("its container is collected while its start is under way")
					}
					f.runs(turn, a)
				}
				f.settles()
				f.finish(f.startOf(turn), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1", WorkspaceID: "wks"}, "") // told twice
				if got := f.column(turn, "status"); got != tc.status || f.answers(turn) != tc.answers || f.column(turn, "agent_id") != "agent-1" {
					t.Errorf("it is %s with %d answers of agent %q", got, f.answers(turn), f.column(turn, "agent_id"))
				}
				id, collects := f.collectOf(turn), 0
				for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
					if !strings.Contains(string(c.Args), turn) {
						continue
					}
					if collects++; c.ID != id || strings.Contains(string(c.Args), "keepSession") != tc.keeps || strings.Contains(string(c.Args), `"discard"`) != tc.cancel {
						t.Errorf("collect = %s", c.Args)
					}
				}
				if collects != 1 {
					t.Fatalf("%d collects of its container", collects)
				}
				var kept *hostclient.BotSessionKept
				if tc.keeps {
					kept = &hostclient.BotSessionKept{Kept: true}
				}
				f.collected(turn, kept)
				if _, b := f.starts(m.TurnID); b.Container.Resumes() != tc.keeps {
					t.Errorf("the next turn = %+v (%s)", b.Container.Session, f.column(m.TurnID, "session_break_reason"))
				} else if why := f.column(m.TurnID, "session_break_reason"); (tc.status == TurnFailed || tc.cancel) && why != breakPrevTurnFailed {
					t.Errorf("the next turn says %q", why)
				}
			})
		}
	}
}

// A start whose result never comes holds its ended turn for a short while only; one that comes after that counts still.
func TestAnEndedContainerTurnIsCollectedWithoutItsStartsResult(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	turn, host, a := f.says("", "One")
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}); err != nil {
		t.Fatal(err)
	}
	f.settles()
	if f.collectOf(turn) != "" {
		t.Error("its container is collected at once")
	}
	f.clock.Add(doneWaitMax)
	f.settles()
	if f.column(turn, "status") != TurnSucceeded || f.answers(turn) != 1 || f.collectOf(turn) == "" {
		t.Fatalf("it is %s with %d answers, collect %q", f.column(turn, "status"), f.answers(turn), f.collectOf(turn))
	}
	f.runs(turn, a)
	f.collected(turn, &hostclient.BotSessionKept{Kept: true})
	if two, _, a := f.says("", "Two"); !a.Container.Resumes() {
		t.Errorf("the next turn = %+v (%s)", a.Container.Session, f.column(two, "session_break_reason"))
	}
}

// A server that restarted as the start's result came still learns of it, though the turn has ended.
func TestAMissedStartResultOfAnEndedContainerTurnIsFound(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	turn, host, _ := f.says("", "One")
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turn, hostclient.BotContainerFinish{Answer: "Fine.", Session: fine}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE commands SET status = 'succeeded', result = '{"agentId":"agent-1","workspaceId":"wks"}', finished_at = $2 WHERE id = $1`, f.startOf(turn), f.clock.Now())
	f.settles()
	if f.column(turn, "agent_id") != "agent-1" || f.collectOf(turn) == "" {
		t.Errorf("its agent is %q, its collect %q", f.column(turn, "agent_id"), f.collectOf(turn))
	}
}

// What the host says at the end of a session that went wrong stands, though the start's result comes after.
func TestALateStartResultKeepsWhatTheEndSaid(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	two, host, a := f.says("", "Two")
	s := *fine
	s.AgentID, s.ResumeFailed = "agent-y", "session_failed"
	if _, err := f.s.FinishContainer(f.ctx, f.ann, host, two, hostclient.BotContainerFinish{Answer: "Fine.", Session: &s}); err != nil {
		t.Fatal(err)
	}
	f.runs(two, a)
	if got := f.column(two, "session_break_reason") + "/" + f.column(two, "reused_agent") + "/" + f.column(two, "agent_id"); got != "session_failed/false/agent-y" {
		t.Errorf("it says %s", got)
	}
}

// A gate between two turns, one that wakes nobody included, has no part in a session: the chat and the routine go on with their own.
func TestAContainerGateLeavesTheSessionsAlone(t *testing.T) {
	t.Parallel()
	f := newBoxFixture(t)
	f.first("")
	name, inst, every, gate, isolated := "Check", "Check things", "15m", "./check", false
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, f.b.ID, RoutineSpec{Name: &name, Instructions: &inst, Every: &every, GateCommand: &gate, IsolatedSession: &isolated})
	if err != nil {
		t.Fatal(err)
	}
	for i, wakes := range []bool{true, false, true} {
		f.clock.Add(16 * time.Minute)
		f.exec(`UPDATE hosts SET last_seen = $1`, f.clock.Now())
		f.pass()
		gates := f.commands(hostclient.BotGateRunKind)
		if len(gates) != i+1 || strings.Contains(strings.ToLower(string(gates[i].Args)), "session") {
			t.Fatalf("gate %d of %d = %s", i, len(gates), gates[len(gates)-1].Args)
		}
		f.finish(gates[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ValidJSON: true, WakeAgent: wakes}}, "")
		if !wakes {
			continue
		}
		var turn string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC LIMIT 1`, r.ID).Scan(&turn); err != nil {
			t.Fatal(err)
		}
		_, a := f.starts(turn)
		if a.Container.Resumes() != (i > 0) {
			t.Fatalf("the routine's turn after gate %d = %+v (%s)", i, a.Container.Session, f.column(turn, "session_break_reason"))
		}
		f.runs(turn, a)
		f.ends(turn, fine)
		f.collected(turn, &hostclient.BotSessionKept{Kept: true})
	}
	if n := len(f.commands(hostclient.BotSessionDropKind)); n != 0 {
		t.Fatalf("%d sessions dropped", n)
	}
	if turn, _, a := f.says("", "What was the word?"); !a.Container.Resumes() {
		t.Fatalf("the chat = %+v (%s)", a.Container.Session, f.column(turn, "session_break_reason"))
	}
}
