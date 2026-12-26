package workflow

import (
	"strings"
	"testing"
	"time"
)

func TestWhoWorkedOnAV1Run(t *testing.T) {
	t.Parallel()
	at := func(minute int) time.Time { return time.Date(2026, 1, 1, 9, minute, 0, 0, time.UTC) }
	c := reviewCase{
		Def: Definition{Steps: []Step{{ID: "build", Kind: KindStep, Title: "Build"}, {ID: "meets", Kind: KindGate, Title: "Meets"},
			{ID: "signoff", Kind: KindSignoff, Title: "Sign-off"}, {ID: "public", Kind: KindGate, Title: "Public"}}},
		Orchestrator: "orch", Started: at(0), WorkDone: at(35),
		Entries: []stepEntry{{1, at(10)}, {2, at(20)}, {3, at(40)}},
		Worked:  map[string]int{"fixer": 0, "tidy": 0},
		Agents:  map[string]hostAgent{},
	}
	add := func(id, parent string, minute int) {
		c.Agents[id] = hostAgent{ID: id, Parent: parent, Created: at(minute), Live: true}
	}
	add("builder", "orch", 5)
	add("gate-checker", "orch", 12)
	add("fixer", "orch", 13)           // a checker that was then given a fix to make
	add("signoff-worker", "orch", 25)  // before the last commit
	add("early-checker", "orch", 36)   // after it, before the gate
	add("tidy", "orch", 37)            // the same, though it did something else at a work step
	add("builders-own", "builder", 45) // at the gate, by a builder
	add("loop-a", "loop-b", 45)
	add("loop-b", "loop-a", 45)
	add("from-before", "orch", -5)
	for id, want := range map[string]string{
		"builder":        "worked on step 1 (Build)",
		"gate-checker":   "",
		"fixer":          "worked on step 1 (Build)",
		"signoff-worker": "worked on step 3 (Sign-off)",
		"early-checker":  "",
		"tidy":           "",
		"builders-own":   "was started by builder",
		"loop-a":         "does not link",
		"from-before":    "from before this run",
	} {
		if got := c.refusal(id); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: refusal %q, want %q", id, got, want)
		}
	}
	c.WorkDone = time.Time{} // when the work was done is not known: only the step it started at says
	if got := c.refusal("early-checker"); !strings.Contains(got, "worked on step 3") {
		t.Errorf("with no time for the work, early-checker: %q", got)
	}
}

func TestGateWorkIsOneCommitOrOneReport(t *testing.T) {
	t.Parallel()
	head, report := strings.Repeat("a", 40), strings.Repeat("b", 64)
	none, two := 0, 2
	for _, c := range []struct {
		name string
		w    GateWork
		kind string
		says string
	}{
		{"commits of its own", GateWork{Dir: "/w", Head: head, Ahead: &two, Report: report}, workCommit, ""},
		{"no origin", GateWork{Dir: "/w", Head: head}, workCommit, ""},
		{"none of its own", GateWork{Dir: "/w", Head: head, Ahead: &none}, "", "--report <file>"},
		{"a report", GateWork{Dir: "/w", Head: head, Ahead: &none, Report: report}, workReport, ""},
		{"no checkout", GateWork{Report: report}, workReport, ""},
		{"nothing", GateWork{}, "", "--report <file>"},
		{"uncommitted", GateWork{Dir: "/w", Head: head, Ahead: &none, Uncommitted: 1, Report: report}, "", "1 uncommitted change "},
		{"unreadable", GateWork{Dir: "/w", Report: report}, "", "could not read"},
	} {
		got, why := c.w.bind()
		if got.kind != c.kind || (c.says == "") != (why == "") || !strings.Contains(why, c.says) {
			t.Errorf("%s: %q, %q; want %q, %q", c.name, got.kind, why, c.kind, c.says)
		}
	}
	for _, w := range []GateWork{{Head: "main"}, {Report: head}, {Uncommitted: -1}, {ReportName: "a\nb"}} {
		if validGateWork(&w) == nil {
			t.Errorf("%+v is taken as work", w)
		}
	}
}

func TestV1GateInstructionsNameTheVerdictCommand(t *testing.T) {
	t.Parallel()
	const run = "00000000-0000-4000-8000-000000000001"
	gate := Starting.Index("fit")
	held, err := StepMessage(Starting, gate, Vars{Run: run, GateReviews: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "intelligence workflow review --run " + run + " --gate fit pass|fail"; !strings.Contains(held, want) {
		t.Errorf("the gate does not say %q", want)
	}
	v2 := Starting
	v2.Runtime = RuntimeV2
	for name, m := range map[string]struct {
		d Definition
		i int
		v Vars
	}{
		"a run from before the rule": {Starting, gate, Vars{Run: run}},
		"a step that is no gate":     {Starting, 0, Vars{Run: run, GateReviews: true}},
		"a V2 run":                   {v2, gate, Vars{Run: run, GateReviews: true}},
	} {
		got, err := StepMessage(m.d, m.i, m.v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "Gate verdict:") {
			t.Errorf("%s gets the V1 rule", name)
		}
	}
	for _, on := range []bool{true, false} {
		prompt, err := OrchestratorPrompt("x", Starting, Vars{Run: run, GateReviews: on})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(prompt, V1ReviewerContract) != on {
			t.Errorf("held to verdicts %t: the contract says the reviewer records its own: %t", on, !on)
		}
	}
}

// Work has whole seconds, agents and moves have fractions.
func TestABriefTurnIsWorkOnceTheWorkChanged(t *testing.T) {
	t.Parallel()
	at := func(seconds float64) time.Time {
		return time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(seconds * float64(time.Second)))
	}
	def := Definition{Steps: []Step{{ID: "build", Kind: KindStep, Title: "Build"}, {ID: "meets", Kind: KindGate, Title: "Meets"}}}
	entries := []stepEntry{{1, at(100)}, {0, at(200.6)}, {1, at(900)}}
	for _, c := range []struct {
		name    string
		active  float64
		brief   []time.Time
		done    float64
		changes []time.Time
		worked  bool
	}{
		{"ended its turn before the commit", 230, nil, 290, []time.Time{at(290)}, false},
		{"committed and ended its turn", 290.4, nil, 290, []time.Time{at(290)}, true},
		{"committed in the second the step began", 200.9, nil, 200, []time.Time{at(200)}, true},
		{"committed, and another did after", 290, nil, 600, []time.Time{at(600), at(289)}, true},
		{"the commit is from before the step", 230, nil, 150, []time.Time{at(150)}, false},
		{"active long after the step began", 321, nil, 600, []time.Time{at(600)}, true},
		{"recorded then, active at the gate now", 950, []time.Time{at(290)}, 290, []time.Time{at(290)}, true},
		{"recorded before the commit, active at the gate now", 950, []time.Time{at(230)}, 290, []time.Time{at(290)}, false},
		{"a report changed in the step", 230, nil, 600, nil, true},
		{"a report from before the step", 230, nil, 150, nil, false},
	} {
		rc := reviewCase{Def: def, Entries: entries, WorkDone: at(c.done), Changes: c.changes, Brief: map[string][]time.Time{"a": c.brief}}
		if _, got := rc.worked(hostAgent{ID: "a", Created: at(120), Active: at(c.active)}); got != c.worked {
			t.Errorf("%s: worked %t, want %t", c.name, got, c.worked)
		}
	}
	same := reviewCase{Def: def, WorkDone: at(50), Changes: []time.Time{at(50)}}
	if _, got := same.worked(hostAgent{ID: "a", Created: at(50.2), Active: at(50.8)}); !got {
		t.Error("an agent started in the second of the commit counts as started after it")
	}
}
