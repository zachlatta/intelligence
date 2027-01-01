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

// fakeGitHub stands in for gh on a host: it counts what changes something.
type fakeGitHub struct {
	attempt    int
	status     string // of the latest attempt
	conclusion string
	sha        string
	jobs       map[int][]ghJob // by attempt
	rerunAt    time.Time

	writes   int    // provider actions
	loses    bool   // GitHub does the write and its answer is lost
	refuse   string // GitHub refuses the write with this
	grants   int    // times the server was asked
	grantErr error  // what the server says
}

func (f *fakeGitHub) actions() *FixedActions {
	return &FixedActions{
		Exec: f.exec,
		Grant: func(context.Context, string, string) error {
			f.grants++
			return f.grantErr
		},
		Poll: time.Nanosecond, Window: 20 * time.Millisecond,
	}
}

func (f *fakeGitHub) exec(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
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
	}
	return nil, nil, fmt.Errorf("unexpected command %s %v", name, args)
}

func at(minute int) time.Time { return time.Date(2024, 1, 2, 3, minute, 0, 0, time.UTC) }

func failedCI() *fakeGitHub {
	old := []ghJob{
		{ID: 1, Attempt: 1, Name: "lint", Status: "completed", Conclusion: "success", Started: at(1), Completed: at(2)},
		{ID: 2, Attempt: 1, Name: "unit", Status: "completed", Conclusion: "failure", Started: at(1), Completed: at(3)},
		{ID: 3, Attempt: 1, Name: "publish", Status: "completed", Conclusion: "skipped", Started: at(3), Completed: at(3)},
	}
	return &fakeGitHub{attempt: 1, status: "completed", conclusion: "failure", sha: fixedSHA, rerunAt: at(20), jobs: map[int][]ghJob{
		1: old,
		2: { // what succeeded before is listed again under a new id, with its old times
			{ID: 11, Attempt: 2, Name: "lint", Status: "completed", Conclusion: "success", Started: at(1), Completed: at(2)},
			{ID: 12, Attempt: 2, Name: "unit", Status: "completed", Conclusion: "success", Started: at(20), Completed: at(22)},
			{ID: 13, Attempt: 2, Name: "publish", Status: "completed", Conclusion: "success", Started: at(23), Completed: at(24)},
		},
	}}
}

func ciArgs(phase string) FixedActionArgs {
	a := FixedActionArgs{RunID: fixedRun, Kind: FixedCIRetry, Phase: phase, CI: CIRetry{Repo: "acme/app", Commit: fixedSHA, Run: 900, Attempt: 1, Job: 2}}
	if phase == FixedFollow {
		a.GrantedAt = at(19)
	}
	return a
}

func do(t *testing.T, f *fakeGitHub, a FixedActionArgs) FixedActionResult {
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
	for name, change := range map[string]func(*fakeGitHub, *CIRetry){
		"a later attempt":        func(f *fakeGitHub, _ *CIRetry) { f.attempt = 2 },
		"still running":          func(f *fakeGitHub, _ *CIRetry) { f.status = "in_progress" },
		"another commit":         func(f *fakeGitHub, _ *CIRetry) { f.sha = strings.Repeat("2", 40) },
		"the job did not fail":   func(_ *fakeGitHub, c *CIRetry) { c.Job = 1 },
		"no such job":            func(_ *fakeGitHub, c *CIRetry) { c.Job = 77 },
		"the job was canceled":   func(f *fakeGitHub, _ *CIRetry) { f.jobs[1][1].Conclusion = "cancelled" },
		"the job's list is gone": func(f *fakeGitHub, _ *CIRetry) { f.jobs = nil },
	} {
		f, a := failedCI(), ciArgs(FixedStart)
		change(f, &a.CI)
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
		f := failedCI()
		f.grantErr = c.err
		if res := do(t, f, ciArgs(FixedStart)); f.writes != 0 || res.Dispatched || (res.Outcome == FixedRefused) != c.refused {
			t.Errorf("%s: %+v, %d writes", name, res, f.writes)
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

func TestParseFixedActionIsStrict(t *testing.T) {
	t.Parallel()
	good, _ := json.Marshal(ciArgs(FixedStart))
	if _, err := ParseCommand(FixedActionKind, good); err != nil {
		t.Fatal(err)
	}
	// What a server from when a skill edit was a kind too sent with every command.
	if _, err := ParseCommand(FixedActionKind, json.RawMessage(strings.Replace(string(good), `"ci":`, `"provenance":"intelligence/run/`+fixedRun+`","ci":`, 1))); err != nil {
		t.Errorf("an older server's command: %v", err)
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
