package grimm

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Grimm passes plain fix/add/build requests straight to a workflow with a crisp brief, and keeps
// worker fan-outs for swarms, investigations and genuinely unknown targets.
func TestManagerPromptFastPassThroughAndDeepResearchModes(t *testing.T) {
	t.Parallel()
	sess := Session{ID: "11111111-1111-4111-8111-111111111111", Host: "host-1", Repo: "/w/desk", Branch: "grimm/11111111", MaxWorkers: 10}
	mp := managerPrompt(sess, []string{SeedDirective}, []string{"Fix the login button"})
	for _, want := range []string{
		// Item 1: two modes.
		"## Two modes",
		"**Fast Pass-Through (default)**",
		"at most 2–3 quick read-only checks",
		"300–1,000 characters",
		"the human's goal in their words",
		"without hiring a pre-flight researcher",
		"**Deep Research / Swarm**",
		"swarm, investigate or analyze",
		"genuinely unknown",
		"link the report path",
		// Item 2: relaxed inline rule.
		"up to 3–5 fast read-only commands",
		"under 15 seconds",
		"multi-file codebase reads, parallel fan-outs, or heavy research",
		// Item 3 (prompt side): the soft length warning.
		"over 1,500 characters",
		// Item 4: low interruption and true dependencies.
		"prefer reasonable defaults",
		"working or partial functionality",
		"credentials or an irreversible decision",
		"`--after` only for a true dependency",
		"independent tasks",
	} {
		if !strings.Contains(mp, want) {
			t.Errorf("managerPrompt missing %q", want)
		}
	}
	for _, gone := range []string{
		"If a second command would follow, hire instead.",
		"If it takes more than one quick command, hire a worker for the pre-flight",
	} {
		if strings.Contains(mp, gone) {
			t.Errorf("managerPrompt still has the old over-delegating rule %q", gone)
		}
	}
	// The modes frame the work, so they come before the tool reference.
	if m, tools := strings.Index(mp, "## Two modes"), strings.Index(mp, "## Tools:"); m < 0 || tools < 0 || m > tools {
		t.Errorf("modes section at %d, tools at %d: want modes first", m, tools)
	}
}

func TestPromptVersionAnnouncesFastPassThrough(t *testing.T) {
	t.Parallel()
	if v := CurrentPromptVersion(); v < 9 {
		t.Fatalf("CurrentPromptVersion() = %d, want >= 9 for the fast pass-through rules", v)
	}
	s := PromptUpdateSummary(8)
	for _, want := range []string{"Fast Pass-Through", "Deep Research", "1,500", "--after"} {
		if !strings.Contains(s, want) {
			t.Errorf("PromptUpdateSummary(8) = %q, missing %q", s, want)
		}
	}
	// Version 9's own note; later versions add theirs to PromptUpdateSummary(8).
	for _, ch := range promptChanges {
		if ch.Version == 9 {
			if n := len(ch.Summary); n > 700 {
				t.Errorf("version 9's update note is %d chars; keep it concise", n)
			}
		}
	}
}

func TestBriefLengthWarning(t *testing.T) {
	t.Parallel()
	if w := briefLengthWarning(strings.Repeat("a", maxCrispBriefChars)); w != "" {
		t.Errorf("warning at exactly the limit: %q", w)
	}
	// Characters, not bytes: 1,500 multi-byte runes are within the limit.
	if w := briefLengthWarning(strings.Repeat("é", maxCrispBriefChars)); w != "" {
		t.Errorf("warning for 1,500 multi-byte characters: %q", w)
	}
	w := briefLengthWarning(strings.Repeat("a", maxCrispBriefChars+1))
	for _, want := range []string{"warning", "1501", "1,500", "crisp", "link"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q missing %q", w, want)
		}
	}
}

// A long brief still files the proposal (the warning never blocks) and the output tells Grimm to
// keep briefs crisp; a short brief gets no warning.
func TestWorkflowRequestWarnsOnLongBriefWithoutBlocking(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	def := workflow.Starting
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it"}}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Builds things", def); err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	sid := r.ready()
	r.setAgent("mgr", "idle")

	short, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Text: "Repo: /w/app\n\nFix the login button colour.",
	})
	if err != nil {
		t.Fatalf("short request: %v", err)
	}
	if strings.Contains(short, "warning") {
		t.Errorf("short brief got a warning: %q", short)
	}

	long, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Text: "Repo: /w/app\n\n" + strings.Repeat("Step: do one more detailed thing. ", 60),
	})
	if err != nil {
		t.Fatalf("long request must not be blocked: %v", err)
	}
	if !strings.Contains(long, "pending approval") || !strings.Contains(long, "warning") || !strings.Contains(long, "1,500") {
		t.Errorf("long request output = %q, want the proposal line and a length warning", long)
	}
	var n int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_workflow_runs WHERE session_id = $1`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("proposals filed = %d, want 2 (the warning never blocks)", n)
	}
}
