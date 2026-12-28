package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	fixedSHA = "1111111111111111111111111111111111111111"
	fixedRun = "11111111-2222-4333-8444-555555555555"
)

// fakeProviders stands in for gh and pdw on a host: it counts what changes something.
type fakeProviders struct {
	attempt    int
	status     string // of the latest attempt
	conclusion string
	sha        string
	jobs       map[int][]ghJob // by attempt
	rerunAt    time.Time

	version   int
	body      string
	desc      string
	kind      string
	histories map[int]string // provenance by version
	bodies    map[int]string

	writes   int      // provider actions
	loses    bool     // the provider does the write and its answer is lost
	refuse   string   // the provider refuses the write with this
	tampers  string   // the skill is saved with this body instead
	grants   int      // times the server was asked
	grantErr error    // what the server says
	calls    []string // every command line
}

func (f *fakeProviders) actions() *FixedActions {
	return &FixedActions{
		Exec: f.exec,
		Grant: func(context.Context, string, string) error {
			f.grants++
			return f.grantErr
		},
		Poll: time.Nanosecond, Window: 20 * time.Millisecond,
	}
}

func text(v any) []byte {
	b, _ := json.Marshal(v)
	out, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}})
	return out
}

func (f *fakeProviders) exec(_ context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, line)
	last := args[len(args)-1]
	switch {
	case name == "gh" && strings.HasSuffix(last, "/rerun"):
		if f.refuse != "" {
			return []byte("HTTP/2.0 403 Forbidden\r\nX-Github-Request-Id: AAAA:1\r\n\r\n{}"), []byte(f.refuse), errors.New("exit status 1")
		}
		f.writes++
		f.attempt++
		f.status, f.conclusion = "completed", "success"
		if f.loses {
			return nil, []byte("connection reset by peer"), errors.New("exit status 1")
		}
		return []byte("HTTP/2.0 201 Created\r\nX-Github-Request-Id: AAAA:1\r\n\r\n{}"), nil, nil
	case name == "gh" && strings.Contains(last, "/jobs?"):
		var n, run int
		if _, err := fmt.Sscanf(last, "repos/acme/app/actions/runs/%d/attempts/%d/jobs", &run, &n); err != nil {
			return nil, nil, err
		}
		b, _ := json.Marshal(ghJobs{Total: len(f.jobs[n]), Jobs: f.jobs[n]})
		return b, nil, nil
	case name == "gh":
		r := ghRun{ID: 900, Status: f.status, Conclusion: f.conclusion, Attempt: f.attempt, SHA: f.sha, Started: f.rerunAt}
		if strings.Contains(last, "/attempts/2") {
			r.Attempt = 2
		}
		b, _ := json.Marshal(r)
		return b, nil, nil
	case name == "pdw" && args[1] == "skills__skill_edit":
		if f.refuse != "" {
			return text(map[string]string{"error": f.refuse}), nil, errors.New("exit status 1")
		}
		var in struct {
			Base       int    `json:"base_version"`
			Provenance string `json:"provenance"`
			Edits      []struct {
				Field   string `json:"field"`
				OldText string `json:"old_text"`
				NewText string `json:"new_text"`
			} `json:"edits"`
		}
		if err := json.Unmarshal(stdin, &in); err != nil {
			return nil, nil, err
		}
		if in.Base != f.version {
			return text(map[string]string{"error": "the skill has moved on"}), nil, errors.New("exit status 1")
		}
		f.writes++
		f.version++
		for _, e := range in.Edits {
			if e.Field == "description" {
				f.desc = strings.Replace(f.desc, e.OldText, e.NewText, 1)
			} else {
				f.body = strings.Replace(f.body, e.OldText, e.NewText, 1)
			}
		}
		if f.tampers != "" {
			f.body = f.tampers
		}
		f.remember(in.Provenance)
		if f.loses {
			return nil, []byte("timeout"), errors.New("exit status 1")
		}
		return text(map[string]int{"version": f.version}), nil, nil
	case name == "pdw" && args[1] == "skills__skill_read":
		var in struct {
			Version int `json:"version"`
		}
		_ = json.Unmarshal(stdin, &in)
		body, v := f.body, f.version
		if in.Version != 0 && in.Version != f.version {
			body, v = f.bodies[in.Version], in.Version
		}
		return text(skillRead{Name: "example-skill", Version: v, Kind: f.kind, Description: f.desc, Body: body, Tags: []string{"example"}}), nil, nil
	case name == "pdw" && args[1] == "skills__skill_history":
		type version struct {
			Version    int    `json:"version"`
			Provenance string `json:"provenance"`
		}
		var vs []version
		for v, p := range f.histories {
			vs = append(vs, version{v, p})
		}
		return text(map[string]any{"versions": vs}), nil, nil
	}
	return nil, nil, fmt.Errorf("unexpected command %s", line)
}

func (f *fakeProviders) remember(provenance string) {
	if f.histories == nil {
		f.histories, f.bodies = map[int]string{}, map[int]string{}
	}
	f.histories[f.version], f.bodies[f.version] = provenance, f.body
}

func at(minute int) time.Time { return time.Date(2024, 1, 2, 3, minute, 0, 0, time.UTC) }

func failedCI() *fakeProviders {
	old := []ghJob{
		{ID: 1, Attempt: 1, Name: "lint", Status: "completed", Conclusion: "success", Started: at(1), Completed: at(2)},
		{ID: 2, Attempt: 1, Name: "unit", Status: "completed", Conclusion: "failure", Started: at(1), Completed: at(3)},
		{ID: 3, Attempt: 1, Name: "publish", Status: "completed", Conclusion: "skipped", Started: at(3), Completed: at(3)},
	}
	return &fakeProviders{attempt: 1, status: "completed", conclusion: "failure", sha: fixedSHA, rerunAt: at(20), jobs: map[int][]ghJob{
		1: old,
		2: { // what succeeded before is listed again under a new id, with its old times
			{ID: 11, Attempt: 2, Name: "lint", Status: "completed", Conclusion: "success", Started: at(1), Completed: at(2)},
			{ID: 12, Attempt: 2, Name: "unit", Status: "completed", Conclusion: "success", Started: at(20), Completed: at(22)},
			{ID: 13, Attempt: 2, Name: "publish", Status: "completed", Conclusion: "success", Started: at(23), Completed: at(24)},
		},
	}}
}

func ciArgs(phase string) FixedActionArgs {
	a := FixedActionArgs{RunID: fixedRun, Kind: FixedCIRetry, Phase: phase, CI: &CIRetry{Repo: "acme/app", Commit: fixedSHA, Run: 900, Attempt: 1, Job: 2}}
	if phase == FixedFollow {
		a.GrantedAt = at(19)
	}
	return a
}

func skillArgs(phase string) FixedActionArgs {
	a := FixedActionArgs{RunID: fixedRun, Kind: FixedSkillEdit, Phase: phase, Provenance: "intelligence/run/" + fixedRun,
		Skill: &SkillEdit{Name: "example-skill", Version: 5, Edits: []SkillTextEdit{{OldText: "Count every job.", NewText: "Count only jobs that ran."}}}}
	if phase == FixedFollow {
		a.GrantedAt = at(19)
	}
	return a
}

func exampleSkill() *fakeProviders {
	f := &fakeProviders{version: 5, kind: "procedure", desc: "Use for examples.", body: "# Example\n\nRead the report first.\nCount every job.\nThen write one line.\n"}
	f.remember("the base")
	return f
}

func do(t *testing.T, f *fakeProviders, a FixedActionArgs) FixedActionResult {
	t.Helper()
	res, err := f.actions().Do(t.Context(), "command-1", a)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestFixedCIRetryRerunsOneJobOnceAndCountsOnlyWhatRan(t *testing.T) {
	t.Parallel()
	f := failedCI()
	started := do(t, f, ciArgs(FixedStart))
	if !started.Dispatched || started.Outcome != "" || f.writes != 1 || f.grants != 1 {
		t.Fatalf("start = %+v, %d writes, %d grants", started, f.writes, f.grants)
	}
	if started.Receipt["requestId"] != "AAAA:1" {
		t.Errorf("receipt = %v", started.Receipt)
	}
	end := do(t, f, ciArgs(FixedFollow))
	if end.Outcome != FixedSucceeded || f.writes != 1 {
		t.Fatalf("follow = %+v, %d writes", end, f.writes)
	}
	for _, want := range []string{"Attempt 2", "unit (success)", "publish (success)", "depend", "1 earlier success"} {
		if !strings.Contains(end.Summary, want) {
			t.Errorf("summary lacks %q: %s", want, end.Summary)
		}
	}
	if strings.Contains(end.Summary, "lint (") {
		t.Errorf("a carried success counts as a rerun: %s", end.Summary)
	}
}

func TestFixedCIRetryFailedAgain(t *testing.T) {
	t.Parallel()
	f := failedCI()
	do(t, f, ciArgs(FixedStart))
	f.conclusion = "failure"
	f.jobs[2][1].Conclusion = "failure"
	if end := do(t, f, ciArgs(FixedFollow)); end.Outcome != FixedFailed || !strings.Contains(end.Summary, "unit (failure)") || f.writes != 1 {
		t.Fatalf("follow = %+v, %d writes", end, f.writes)
	}
}

func TestFixedCIRetryRefusesStaleInputWithoutAskingOrActing(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*fakeProviders, *CIRetry){
		"a later attempt":        func(f *fakeProviders, _ *CIRetry) { f.attempt = 2 },
		"still running":          func(f *fakeProviders, _ *CIRetry) { f.status = "in_progress" },
		"another commit":         func(f *fakeProviders, _ *CIRetry) { f.sha = strings.Repeat("2", 40) },
		"the job did not fail":   func(_ *fakeProviders, c *CIRetry) { c.Job = 1 },
		"no such job":            func(_ *fakeProviders, c *CIRetry) { c.Job = 77 },
		"the job was canceled":   func(f *fakeProviders, _ *CIRetry) { f.jobs[1][1].Conclusion = "cancelled" },
		"the job's list is gone": func(f *fakeProviders, _ *CIRetry) { f.jobs = nil },
	} {
		f, a := failedCI(), ciArgs(FixedStart)
		change(f, a.CI)
		if res := do(t, f, a); res.Outcome != FixedRefused || f.writes != 0 || f.grants != 0 {
			t.Errorf("%s: %+v, %d writes, %d grants", name, res, f.writes, f.grants)
		}
	}
}

// One retry in all: a job that failed, was run again and failed again is not retried once more, whoever ran it
// again. One whose failure was only carried into the later attempt was not retried yet.
func TestFixedCIRetryOfAnEarlierRetryIsRefused(t *testing.T) {
	t.Parallel()
	f := failedCI()
	f.attempt, f.conclusion, f.jobs[2][1].Conclusion = 2, "failure", "failure"
	a := ciArgs(FixedStart)
	a.CI.Attempt, a.CI.Job = 2, 12
	if res := do(t, f, a); res.Outcome != FixedRefused || f.writes != 0 || f.grants != 0 || !strings.Contains(res.Summary, "already") {
		t.Fatalf("%+v, %d writes", res, f.writes)
	}
	f.jobs[2][1].Started, f.jobs[2][1].Completed = f.jobs[1][1].Started, f.jobs[1][1].Completed
	if res := do(t, f, a); !res.Dispatched || f.writes != 1 {
		t.Fatalf("a carried failure: %+v, %d writes", res, f.writes)
	}
}

func TestFixedActionActsOnlyWithTheServersGrant(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err     error
		refused bool
	}{
		"refused":           {&GrantRefused{Why: "the bot's session has expired"}, true},
		"no answer":         {errors.New("connection refused"), false},
		"given once before": {ErrGrantGiven, false},
	} {
		for kind, f := range map[string]*fakeProviders{FixedCIRetry: failedCI(), FixedSkillEdit: exampleSkill()} {
			a := ciArgs(FixedStart)
			if kind == FixedSkillEdit {
				a = skillArgs(FixedStart)
			}
			f.grantErr = c.err
			res := do(t, f, a)
			if f.writes != 0 || res.Dispatched || (res.Outcome == FixedRefused) != c.refused {
				t.Errorf("%s, %s: %+v, %d writes", kind, name, res, f.writes)
			}
		}
	}
}

func TestFixedCIRetryLostAnswerIsReconciledNotRepeated(t *testing.T) {
	t.Parallel()
	f := failedCI()
	f.loses = true
	if res := do(t, f, ciArgs(FixedStart)); res.Dispatched || res.Outcome != "" || f.writes != 1 {
		t.Fatalf("start = %+v, %d writes", res, f.writes)
	}
	if end := do(t, f, ciArgs(FixedFollow)); end.Outcome != FixedSucceeded || f.writes != 1 {
		t.Fatalf("follow = %+v, %d writes", end, f.writes)
	}

	// It never arrived: nothing is sent again.
	f = failedCI()
	a := ciArgs(FixedFollow)
	a.Last = true
	if end := do(t, f, a); end.Outcome != FixedUnknown || f.writes != 0 {
		t.Fatalf("follow with nothing there = %+v, %d writes", end, f.writes)
	}

	// Somebody else's attempt, begun before the grant, is not this request's.
	f = failedCI()
	f.attempt, f.status, f.conclusion, f.rerunAt = 2, "completed", "success", at(5)
	if end := do(t, f, ciArgs(FixedFollow)); end.Outcome != FixedUnknown {
		t.Fatalf("follow of another's attempt = %+v", end)
	}
}

func TestFixedCIRetryRefusedByGitHubIsNotDispatched(t *testing.T) {
	t.Parallel()
	f := failedCI()
	f.refuse = "gh: This workflow run cannot be retried (HTTP 403) token ghp_" + strings.Repeat("a", 36)
	res := do(t, f, ciArgs(FixedStart))
	if res.Outcome != FixedFailed || res.Dispatched || f.writes != 0 || !strings.Contains(res.Summary, "403") {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(res.Summary, "ghp_") {
		t.Errorf("the summary holds a token: %s", res.Summary)
	}
}

func TestFixedCIRetryStillRunningGoesOn(t *testing.T) {
	t.Parallel()
	f := failedCI()
	f.attempt, f.status, f.conclusion = 2, "in_progress", ""
	if res := do(t, f, ciArgs(FixedFollow)); res.Outcome != "" {
		t.Fatalf("%+v", res)
	}
}

func TestFixedSkillEditAppliesTheExactEdit(t *testing.T) {
	t.Parallel()
	f := exampleSkill()
	res := do(t, f, skillArgs(FixedStart))
	if res.Outcome != FixedSucceeded || f.writes != 1 || f.grants != 1 || f.version != 6 || !strings.Contains(f.body, "Count only jobs that ran.") {
		t.Fatalf("%+v, %d writes, version %d", res, f.writes, f.version)
	}
	if res.Receipt["version"] != "6" || !strings.Contains(f.histories[6], fixedRun) {
		t.Errorf("receipt %v, provenance %q", res.Receipt, f.histories[6])
	}
}

func TestFixedSkillEditRefusals(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*fakeProviders, *SkillEdit){
		"another version":  func(f *fakeProviders, _ *SkillEdit) { f.version = 6 },
		"text not there":   func(_ *fakeProviders, s *SkillEdit) { s.Edits[0].OldText = "Not there." },
		"text there twice": func(f *fakeProviders, _ *SkillEdit) { f.body += "Count every job.\n" },
		"a rewrite":        func(f *fakeProviders, s *SkillEdit) { s.Edits[0].OldText = strings.TrimSpace(f.body) },
		"a router":         func(f *fakeProviders, _ *SkillEdit) { f.kind = "router" },
		"an empty description": func(f *fakeProviders, s *SkillEdit) {
			s.Edits[0] = SkillTextEdit{Field: "description", OldText: f.desc}
		},
		"half the body in bits": func(_ *fakeProviders, s *SkillEdit) { s.Edits = halfInBits },
	} {
		f, a := exampleSkill(), skillArgs(FixedStart)
		change(f, a.Skill)
		if res := do(t, f, a); res.Outcome != FixedRefused || f.writes != 0 || f.grants != 0 {
			t.Errorf("%s: %+v, %d writes, %d grants", name, res, f.writes, f.grants)
		}
	}
}

var halfInBits = []SkillTextEdit{{OldText: "Read the report first.", NewText: "a"}, {OldText: "Count every job.", NewText: "b"}}

func TestFixedSkillEditThatChangesNothingWritesNothing(t *testing.T) {
	t.Parallel()
	f, a := exampleSkill(), skillArgs(FixedStart)
	a.Skill.Edits[0].NewText = a.Skill.Edits[0].OldText
	if res := do(t, f, a); res.Outcome != FixedUnchanged || f.writes != 0 || f.version != 5 {
		t.Fatalf("%+v, %d writes", res, f.writes)
	}
}

func TestFixedSkillEditConflictAndTamperedReadBack(t *testing.T) {
	t.Parallel()
	f := exampleSkill()
	f.refuse = "version conflict: the skill is at version 6"
	if res := do(t, f, skillArgs(FixedStart)); res.Outcome != FixedFailed || f.writes != 0 || !strings.Contains(res.Summary, "conflict") {
		t.Fatalf("conflict = %+v", res)
	}
	f = exampleSkill()
	f.tampers = "# Something else\n"
	if res := do(t, f, skillArgs(FixedStart)); res.Outcome != FixedFailed || f.writes != 1 || !strings.Contains(res.Summary, "differs") {
		t.Fatalf("tampered = %+v", res)
	}
}

func TestFixedSkillEditLostAnswerIsReconciledByProvenance(t *testing.T) {
	t.Parallel()
	f := exampleSkill()
	f.loses = true
	if res := do(t, f, skillArgs(FixedStart)); res.Outcome != "" || f.writes != 1 {
		t.Fatalf("start = %+v", res)
	}
	// A later edit by somebody else does not hide this one.
	f.version++
	f.body += "One more line.\n"
	f.remember("somebody/else")
	if end := do(t, f, skillArgs(FixedFollow)); end.Outcome != FixedSucceeded || f.writes != 1 {
		t.Fatalf("follow = %+v, %d writes", end, f.writes)
	}

	// The next version is somebody else's: this edit was not made.
	f = exampleSkill()
	f.version++
	f.remember("somebody/else")
	if end := do(t, f, skillArgs(FixedFollow)); end.Outcome != FixedFailed || f.writes != 0 {
		t.Fatalf("follow of another's edit = %+v", end)
	}

	// Nothing there: unknown, and nothing is sent again.
	f = exampleSkill()
	a := skillArgs(FixedFollow)
	a.Last = true
	if end := do(t, f, a); end.Outcome != FixedUnknown || f.writes != 0 {
		t.Fatalf("follow with nothing there = %+v", end)
	}
}

func TestParseFixedActionIsStrict(t *testing.T) {
	t.Parallel()
	good, _ := json.Marshal(ciArgs(FixedStart))
	if _, err := ParseCommand(FixedActionKind, good); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]string{
		"a command of its own": strings.Replace(string(good), `"kind"`, `"command":"rm","kind"`, 1),
		"two requests":         strings.Replace(string(good), `"ci":`, `"skill":{"name":"x","version":1,"edits":[{"oldText":"a","newText":"b"}]},"ci":`, 1),
		"a path for a repo":    strings.Replace(string(good), "acme/app", "acme/app/../other", 1),
		"a short commit":       strings.Replace(string(good), fixedSHA, "1111111", 1),
		"no job":               strings.Replace(string(good), `"job":2`, `"job":0`, 1),
		"another kind":         strings.Replace(string(good), FixedCIRetry, "shell", 1),
		"another phase":        strings.Replace(string(good), `"start"`, `"again"`, 1),
	} {
		if _, err := ParseCommand(FixedActionKind, json.RawMessage(a)); err == nil {
			t.Errorf("%s was accepted: %s", name, a)
		}
	}
}

func TestAHostWithoutFixedActionsRefuses(t *testing.T) {
	t.Parallel()
	args, _ := json.Marshal(ciArgs(FixedStart))
	if _, err := (&Watcher{}).Execute(t.Context(), Command{ID: "command-1", Kind: FixedActionKind, Args: args}); err == nil {
		t.Fatal("it ran")
	}
}
