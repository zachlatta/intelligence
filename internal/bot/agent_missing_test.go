package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A host's report replaces all its agents, and one sent while its Paseo daemon is away has none: a turn's
// agent is then missing though it works on. These tests send such reports, as a host does.

// hostReports records a report of host-1: with its daemon there, and agent-1 unless status is "", or away.
func (f *endFixture) hostReports(daemon bool, status string) {
	f.t.Helper()
	p := hostclient.PaseoStatus{Connected: daemon}
	if !daemon {
		p.Error = "connecting to the Paseo daemon"
	}
	if status != "" {
		p.Workspaces = []hostclient.Workspace{{ID: "wks-bot", Name: "Bot", Kind: "directory", Status: "running", Directory: "/b"}}
		p.Agents = []hostclient.Agent{{ID: "agent-1", WorkspaceID: "wks-bot", Provider: "claude", Status: status, Cwd: "/b", UpdatedAt: f.clock.Now()}}
	}
	if err := fleet.New(f.d.Owner).Record(f.ctx, hostclient.Report{Name: "host-1", CollectedAt: f.clock.Now(), Paseo: p}, f.clock.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *endFixture) away() { f.t.Helper(); f.hostReports(false, "") }
func (f *endFixture) back(status string) {
	f.t.Helper()
	f.hostReports(true, status)
	if status == "idle" {
		f.synced("agent-1")
	}
}

// passes has the engine look periodically across d, the turn open each time.
func (f *endFixture) passes(d time.Duration, when string) {
	f.t.Helper()
	for rem := d; rem > 0; {
		step := min(time.Minute, rem)
		rem -= step
		f.after(step)
		f.open(when)
	}
}

// sixMinutes is a turn whose agent has worked for six minutes, having said text (or nothing).
func sixMinutes(t *testing.T, text string) *endFixture {
	t.Helper()
	f := newEndFixture(t)
	f.e.TurnTimeout = 24 * time.Hour // no word to wrap up in between
	f.ask("What is on this week?")
	f.confirm(false)
	f.back("running")
	f.entry("agent-1", 1, f.clock.Now(), asked("first"))
	if text != "" {
		f.entry("agent-1", 2, f.clock.Now(), said(text))
	}
	f.entry("agent-1", 3, f.clock.Now(), used("shell", "running"))
	f.passes(6*time.Minute, "while its agent works")
	return f
}

// answers has the agent finish with whole, which must be the turn's one reply.
func (f *endFixture) answers() {
	f.t.Helper()
	if _, err := f.s.HostFiles(f.ctx, f.ann, "host-1", f.turnID, ""); err != nil {
		f.t.Fatalf("the agent's own command is refused: %v", err)
	}
	f.entry("agent-1", 4, f.clock.Now(), said(whole))
	f.back("idle")
	f.after(0)
	f.after(time.Second)
	f.ended("at its real end", whole)
	f.after(agentGoneGrace)
	f.ended("later", whole)
}

func TestATurnStaysOpenWhileItsHostIsAwayForAMoment(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{"it had said something": progress, "it had said nothing": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := sixMinutes(t, text)
			f.away()
			f.after(0)
			f.open("at the first report without its agent")
			f.passes(40*time.Second, "while its host is away")
			f.back("running")
			f.passes(time.Minute, "once its agent is back")
			f.answers()
		})
	}
}

// Each time the agent is back the count starts again, also when no pass came by to see it.
func TestAnAgentMissingTwiceIsNotMissingForTheSum(t *testing.T) {
	t.Parallel()
	for name, seen := range map[string]bool{"a pass sees it back": true, "no pass sees it back": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := sixMinutes(t, progress)
			f.away()
			f.after(0)
			f.passes(3*time.Minute, "missing once")
			f.back("running")
			if seen {
				f.after(0)
			}
			f.clock.Add(200 * time.Millisecond)
			f.away()
			f.after(0)
			f.passes(3*time.Minute, "missing again")
			f.back("running")
			f.after(0)
			f.answers()
		})
	}
}

// An agent that is really gone ends its turn five minutes after it went missing, whatever the turn's age: with
// the last it said, or as failed. Its transcript stays when a daemon that is there no longer has it.
func TestATurnWhoseAgentIsGoneEndsAfterFiveMinutes(t *testing.T) {
	t.Parallel()
	for name, daemon := range map[string]bool{"its daemon is away": false, "its daemon no longer has it": true} {
		for _, text := range []string{whole, ""} {
			t.Run(name+", having said "+text, func(t *testing.T) {
				t.Parallel()
				f := sixMinutes(t, text)
				f.hostReports(daemon, "")
				f.after(0)
				f.passes(agentGoneGrace-10*time.Second, "missing")
				f.after(9 * time.Second)
				f.open("a second before five minutes")
				f.after(time.Second)
				if text == "" {
					f.failed("at five minutes", "its agent is gone")
				} else {
					f.ended("at five minutes", whole)
				}
			})
		}
	}
}

// What was read may have changed by the time the turn is to end: it is looked at again, with the turn locked.
func TestATurnIsNotEndedForAnAgentThatCameBackMeanwhile(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*endFixture){
		"it is back": func(f *endFixture) { f.back("running") },
		"it was back, and its host is away again": func(f *endFixture) {
			f.back("running")
			f.clock.Add(200 * time.Millisecond)
			f.away()
		},
	} {
		for _, text := range []string{progress, ""} {
			t.Run(name+", having said "+text, func(t *testing.T) {
				t.Parallel()
				f := sixMinutes(t, text)
				f.away()
				f.after(0)
				f.passes(agentGoneGrace-10*time.Second, "missing")
				f.clock.Add(10 * time.Second)
				read, err := runningTurns(f.ctx, f.d.Owner, f.turnID)
				if err != nil || len(read) != 1 || read[0].agentKnown {
					t.Fatalf("read = %+v (%v)", read, err)
				}
				change(f)
				if err := f.e.reconcileOne(f.ctx, read[0], f.clock.Now()); err != nil {
					t.Fatal(err)
				}
				f.open("after the change")
				f.back("running")
				f.after(0)
				f.answers()
			})
		}
	}
}

// The turn was to end as its agent was idle, and by then its host is away: it waits, as for any missing agent.
func TestAnIdleAgentGoneMissingAtTheEndIsWaitedFor(t *testing.T) {
	t.Parallel()
	f := sixMinutes(t, progress)
	f.entry("agent-1", 4, f.clock.Now(), said(whole))
	f.back("idle")
	f.after(0)
	f.clock.Add(time.Second)
	f.away()
	if err := f.e.finalize(f.ctx, f.ann, f.turnID); err != nil {
		t.Fatal(err)
	}
	f.open("with its host away")
	f.back("idle")
	f.after(0)
	f.after(time.Second)
	f.ended("once its host is back", whole)
}

// Each server process counts for itself, from when it first looked: one that starts while the agent is missing
// ends nothing early, and the turn still ends.
func TestAServerRestartOnlyStartsTheCountAgain(t *testing.T) {
	t.Parallel()
	f := sixMinutes(t, whole)
	f.away()
	f.after(0)
	f.passes(4*time.Minute, "missing")
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.after(0)
	f.passes(agentGoneGrace-10*time.Second, "missing since before the restart")
	f.after(10 * time.Second)
	f.ended("five minutes after the restart", whole)
}
