package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeDispatch stands in for GitHub's side of starting test.yml of acme/app on branch topic/one.
type fakeDispatch struct {
	*fakeProviders
	state, sha string // of the workflow, and where the branch is
	moves      string // the branch moves here before the start
	names      bool   // GitHub's answer names the run it made
	runs       []ghDispatched
	sent       string
	query      url.Values
}

func dispatchable() *fakeDispatch {
	return &fakeDispatch{fakeProviders: &fakeProviders{}, state: "active", sha: fixedSHA, names: true}
}

func (f *fakeDispatch) exec(_ context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	last := args[len(args)-1]
	say := func(v any) ([]byte, []byte, error) { b, err := json.Marshal(v); return b, nil, err }
	switch {
	case name != "gh":
	case last == "repos/acme/app/actions/workflows/test.yml":
		return say(map[string]string{"state": f.state, "path": ".github/workflows/test.yml"})
	case last == "repos/acme/app/git/ref/heads/topic/one":
		return say(map[string]any{"ref": "refs/heads/topic/one", "object": map[string]string{"sha": f.sha}})
	case last == "repos/acme/app/actions/workflows/test.yml/dispatches":
		f.sent = string(stdin)
		if f.refuse != "" {
			return []byte("HTTP/2.0 422 Unprocessable Entity\r\n\r\n{}"), []byte(f.refuse), errors.New("exit status 1")
		}
		f.writes++
		if f.moves != "" {
			f.sha = f.moves
		}
		f.runs = append(f.runs, ghDispatched{ID: 70, Event: "workflow_dispatch", Status: "completed", Conclusion: "success", SHA: f.sha, Created: at(20)})
		if f.loses {
			return nil, []byte("connection reset by peer"), errors.New("exit status 1")
		}
		if !f.names {
			return []byte("HTTP/2.0 204 No Content\r\nX-Github-Request-Id: AAAA:1\r\n\r\n"), nil, nil
		}
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: AAAA:1\r\n\r\n{\"workflow_run_id\":70}"), nil, nil
	case strings.HasPrefix(last, "repos/acme/app/actions/workflows/test.yml/runs?"):
		_, q, _ := strings.Cut(last, "?")
		f.query, _ = url.ParseQuery(q)
		return say(map[string]any{"workflow_runs": f.runs})
	case strings.HasPrefix(last, "repos/acme/app/actions/runs/"):
		for _, r := range f.runs {
			if strings.HasSuffix(last, fmt.Sprintf("/%d", r.ID)) {
				return say(r)
			}
		}
	}
	return nil, []byte("HTTP 404"), errors.New("exit status 1")
}

func (f *fakeDispatch) do(t *testing.T, a FixedActionArgs) FixedActionResult {
	t.Helper()
	fa := f.actions()
	fa.Exec = f.exec
	res, err := fa.Do(t.Context(), "command-1", a)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func startArgs(phase string) FixedActionArgs {
	a := FixedActionArgs{RunID: fixedRun, Kind: FixedWorkflowStart, Phase: phase, Start: &WorkflowStart{Repo: "acme/app", File: "test.yml", Branch: "topic/one", Commit: fixedSHA}}
	if phase == FixedFollow {
		a.GrantedAt = at(19)
	}
	return a
}

func TestFixedWorkflowStartStartsOnceAndFollowsThatRun(t *testing.T) {
	t.Parallel()
	f, a := dispatchable(), startArgs(FixedStart)
	a.Start.Inputs = map[string]string{"suite": "slow"}
	got := f.do(t, a)
	if !got.Dispatched || got.Outcome != "" || got.Receipt["run"] != "70" || got.Receipt["requestId"] != "AAAA:1" || f.writes != 1 || f.grants != 1 {
		t.Fatalf("start = %+v, %d writes, %d grants", got, f.writes, f.grants)
	}
	if f.sent != `{"inputs":{"suite":"slow"},"ref":"refs/heads/topic/one","return_run_details":true}` {
		t.Errorf("sent %s", f.sent)
	}
	// Somebody else's start beside it does not matter: GitHub named this one.
	f.runs = append(f.runs, ghDispatched{ID: 71, Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", SHA: fixedSHA, Created: at(20)})
	a = startArgs(FixedFollow)
	a.StartedRun = 70
	if end := f.do(t, a); end.Outcome != FixedSucceeded || !strings.Contains(end.Summary, "https://github.com/acme/app/actions/runs/70") || f.writes != 1 {
		t.Fatalf("follow = %+v, %d writes", end, f.writes)
	}
	a.StartedRun = 71
	if end := f.do(t, a); end.Outcome != FixedFailed || end.Receipt["conclusion"] != "failure" {
		t.Fatalf("follow of one that failed = %+v", end)
	}
	f.runs[0].Status, f.runs[0].Conclusion = "in_progress", ""
	a.StartedRun = 70
	if end := f.do(t, a); end.Outcome != "" || !strings.Contains(end.Summary, "in progress") {
		t.Fatalf("follow of one at work = %+v", end)
	}
}

func TestFixedWorkflowStartRefusesWithoutAskingOrActing(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*fakeDispatch){
		"the branch is at another commit": func(f *fakeDispatch) { f.sha = strings.Repeat("2", 40) },
		"the workflow is disabled":        func(f *fakeDispatch) { f.state = "disabled_manually" },
	} {
		f := dispatchable()
		change(f)
		if got := f.do(t, startArgs(FixedStart)); got.Outcome != FixedRefused || f.writes != 0 || f.grants != 0 {
			t.Errorf("%s: %+v, %d writes, %d grants", name, got, f.writes, f.grants)
		}
	}
	f, a := dispatchable(), startArgs(FixedStart)
	a.Start.Branch = "gone"
	fa := f.actions()
	fa.Exec = f.exec
	if _, err := fa.Do(t.Context(), "command-1", a); err == nil || f.writes != 0 || f.grants != 0 {
		t.Errorf("a branch that is gone: %v, %d writes, %d grants", err, f.writes, f.grants)
	}
	f = dispatchable()
	f.grantErr = &GrantRefused{Why: "the run is over"}
	if got := f.do(t, startArgs(FixedStart)); got.Outcome != FixedRefused || f.writes != 0 {
		t.Errorf("without the grant: %+v, %d writes", got, f.writes)
	}
	f = dispatchable()
	f.refuse = "Workflow does not have 'workflow_dispatch' trigger"
	if got := f.do(t, startArgs(FixedStart)); got.Outcome != FixedFailed || got.Dispatched || !strings.Contains(got.Summary, "workflow_dispatch") {
		t.Errorf("GitHub's refusal: %+v", got)
	}
}

// GitHub's answer was lost, or named no run: only reads follow, by the branch, the commit and the time.
func TestFixedWorkflowStartIsFoundWhenGitHubNamedNoRun(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*fakeDispatch){"no name": func(f *fakeDispatch) { f.names = false }, "lost": func(f *fakeDispatch) { f.loses = true }} {
		f := dispatchable()
		change(f)
		f.runs = []ghDispatched{{ID: 60, Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", SHA: fixedSHA, Created: at(10)}} // long before
		if got := f.do(t, startArgs(FixedStart)); got.Outcome != "" || got.Receipt["run"] != "" {
			t.Fatalf("%s: start = %+v", name, got)
		}
		end := f.do(t, startArgs(FixedFollow))
		if end.Outcome != FixedSucceeded || end.Receipt["run"] != "70" || f.writes != 1 {
			t.Errorf("%s: follow = %+v, %d writes", name, end, f.writes)
		}
		if f.query.Get("branch") != "topic/one" || f.query.Get("head_sha") != fixedSHA || f.query.Get("created") != ">="+at(18).Format(time.RFC3339) {
			t.Errorf("%s: looked for %v", name, f.query)
		}
		f.runs = append(f.runs, ghDispatched{ID: 71, Event: "workflow_dispatch", Status: "queued", SHA: fixedSHA, Created: at(20)})
		if end := f.do(t, startArgs(FixedFollow)); end.Outcome != FixedUnknown || f.writes != 1 {
			t.Errorf("%s: two that cannot be told apart = %+v", name, end)
		}
		f.runs = nil
		if end := f.do(t, startArgs(FixedFollow)); end.Outcome != FixedUnknown || !strings.Contains(end.Summary, "not started again") || f.writes != 1 {
			t.Errorf("%s: none, late = %+v", name, end)
		}
	}
}

// GitHub starts a branch, not a commit: one that moved in between is said, not passed off as what was asked for.
func TestFixedWorkflowStartOfABranchThatMovedInBetweenFails(t *testing.T) {
	t.Parallel()
	f := dispatchable()
	f.moves = strings.Repeat("2", 40)
	f.do(t, startArgs(FixedStart))
	a := startArgs(FixedFollow)
	a.StartedRun = 70
	if end := f.do(t, a); end.Outcome != FixedFailed || !strings.Contains(end.Summary, "moved") {
		t.Fatalf("follow = %+v", end)
	}
}

func TestParseWorkflowStartIsStrict(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*FixedActionArgs){
		"a path for a file":     func(a *FixedActionArgs) { a.Start.File = "../test.yml" },
		"a file of no workflow": func(a *FixedActionArgs) { a.Start.File = "test.sh" },
		"a query in the file":   func(a *FixedActionArgs) { a.Start.File = "test.yml?x=.yml" },
		"a path for a repo":     func(a *FixedActionArgs) { a.Start.Repo = "acme/.." },
		"a full ref":            func(a *FixedActionArgs) { a.Start.Branch = "refs/heads/main" },
		"a branch that climbs":  func(a *FixedActionArgs) { a.Start.Branch = "a/../../b" },
		"no branch":             func(a *FixedActionArgs) { a.Start.Branch = "" },
		"a short commit":        func(a *FixedActionArgs) { a.Start.Commit = "1111111" },
		"an input of no name":   func(a *FixedActionArgs) { a.Start.Inputs = map[string]string{"a b": "x"} },
		"a long input":          func(a *FixedActionArgs) { a.Start.Inputs = map[string]string{"a": strings.Repeat("x", 1001)} },
		"no target":             func(a *FixedActionArgs) { a.Start = nil },
		"two targets":           func(a *FixedActionArgs) { a.CI = ciArgs(FixedStart).CI },
	} {
		a := startArgs(FixedStart)
		change(&a)
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseCommand(FixedActionKind, raw); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	raw, _ := json.Marshal(startArgs(FixedStart))
	if _, err := ParseCommand(FixedActionKind, raw); err != nil {
		t.Error(err)
	}
}
