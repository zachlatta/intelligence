package hostclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// WorkflowStart names one GitHub Actions workflow to start by hand (workflow_dispatch) on a branch, and the commit that the
// branch must be at. The owner lists which bot may start which file, and with which inputs (startable_workflows).
type WorkflowStart struct {
	Repo   string            `json:"repo"`     // owner/name
	File   string            `json:"workflow"` // its file in .github/workflows
	Branch string            `json:"branch"`
	Commit string            `json:"commit"`
	Inputs map[string]string `json:"inputs,omitempty"`
}

var (
	workflowFileRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}\.ya?ml$`)
	workflowInputRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,99}$`)
	workflowRefRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/+@-]{0,199}$`)
)

const maxWorkflowInputs, maxWorkflowInputBytes = 25, 1000

// CheckStartable says why file of repo, with the inputs named, is not a workflow that can be listed, if it is not.
func CheckStartable(repo, file string, inputs []string) error {
	_, name, _ := strings.Cut(repo, "/")
	switch {
	case !fixedRepoRe.MatchString(repo) || name == "." || name == "..":
		return errors.New("repo is the GitHub repository, as owner/name")
	case !workflowFileRe.MatchString(file):
		return errors.New("workflow is the name of its file in .github/workflows, such as test.yml")
	case len(inputs) > maxWorkflowInputs:
		return fmt.Errorf("a workflow takes at most %d inputs", maxWorkflowInputs)
	}
	for _, in := range inputs {
		if !workflowInputRe.MatchString(in) {
			return fmt.Errorf("%q is not the name of a workflow input", in)
		}
	}
	return nil
}

func (s WorkflowStart) check() error {
	var names []string
	for name, value := range s.Inputs {
		names = append(names, name)
		if len(value) > maxWorkflowInputBytes {
			return fmt.Errorf("start.inputs: %s is over %d bytes", name, maxWorkflowInputBytes)
		}
	}
	if err := CheckStartable(s.Repo, s.File, names); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	switch {
	case !workflowRefRe.MatchString(s.Branch) || strings.Contains(s.Branch, "..") || strings.Contains(s.Branch, "//") || strings.HasSuffix(s.Branch, "/") || strings.HasPrefix(s.Branch, "refs/"):
		return errors.New("start.branch is the branch's name, without refs/heads/")
	case !gitCommitSHARe.MatchString(s.Commit):
		return errors.New("start.commit is the full 40-character commit that the branch is at")
	}
	return nil
}

type ghDispatched struct {
	ID         int64     `json:"id"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	SHA        string    `json:"head_sha"`
	Created    time.Time `json:"created_at"`
}

func (f *FixedActions) startWorkflow(ctx context.Context, command string, a FixedActionArgs) (FixedActionResult, error) {
	s := *a.Start
	var wf struct {
		State string `json:"state"`
		Path  string `json:"path"`
	}
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/workflows/%s", s.Repo, s.File), &wf); err != nil {
		return FixedActionResult{}, err
	}
	if wf.State != "active" || wf.Path != ".github/workflows/"+s.File {
		return refused("The workflow %s cannot be started (%s).", s.File, cmp.Or(wf.State, "unknown")), nil
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	branch := (&url.URL{Path: s.Branch}).EscapedPath()
	if err := f.github(ctx, fmt.Sprintf("repos/%s/git/ref/heads/%s", s.Repo, branch), &ref); err != nil {
		return FixedActionResult{}, err
	}
	if ref.Ref != "refs/heads/"+s.Branch || ref.Object.SHA != s.Commit {
		return refused("The branch %s is at %s, not at the commit named.", s.Branch, cmp.Or(ref.Object.SHA, "no commit")), nil
	}
	send := map[string]any{"ref": "refs/heads/" + s.Branch, "return_run_details": true}
	if len(s.Inputs) > 0 {
		send["inputs"] = s.Inputs
	}
	body, err := json.Marshal(send)
	if err != nil {
		return FixedActionResult{}, err
	}
	if r, ok := f.grant(ctx, a, command); !ok {
		return r, nil
	}
	out, stderr, err := f.Exec(ctx, body, "gh", "api", "-i", "-X", http.MethodPost, "--input", "-", fmt.Sprintf("repos/%s/actions/workflows/%s/dispatches", s.Repo, s.File))
	status, receipt := githubAnswer(out)
	switch {
	case status/100 == 2:
		var made struct {
			Run int64 `json:"workflow_run_id"`
		}
		if i := strings.IndexByte(string(out), '{'); i >= 0 && json.Unmarshal(out[i:], &made) == nil && made.Run > 0 {
			receipt["run"] = strconv.FormatInt(made.Run, 10)
		}
		return FixedActionResult{Dispatched: true, Receipt: receipt, Summary: fmt.Sprintf("GitHub took the start of %s on %s.", s.File, s.Branch)}, nil
	case status/100 == 4:
		return FixedActionResult{Outcome: FixedFailed, Receipt: receipt, Summary: fmt.Sprintf("GitHub refused the start (HTTP %d): %s", status, providerError(stderr, err))}, nil
	}
	return FixedActionResult{Receipt: receipt, Summary: "GitHub's answer to the start was lost: " + providerError(stderr, err)}, nil
}

// lookWorkflow looks for the GitHub run that a started, and at how it ended. When GitHub's answer named none, it is the one
// started by hand on that branch and commit since a was let act; two of those cannot be told apart.
func (f *FixedActions) lookWorkflow(ctx context.Context, a *FixedActionArgs, late bool) (FixedActionResult, error) {
	s := *a.Start
	if a.StartedRun == 0 {
		var list struct {
			Runs []ghDispatched `json:"workflow_runs"`
		}
		since := a.GrantedAt.Add(-fixedClockSkew)
		q := url.Values{"event": {"workflow_dispatch"}, "branch": {s.Branch}, "head_sha": {s.Commit}, "created": {">=" + since.UTC().Format(time.RFC3339)}, "per_page": {"100"}}
		if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/workflows/%s/runs?%s", s.Repo, s.File, q.Encode()), &list); err != nil {
			return FixedActionResult{}, err
		}
		var ids []int64
		for _, r := range list.Runs {
			if r.Event == "workflow_dispatch" && r.SHA == s.Commit && !r.Created.Before(since) {
				ids = append(ids, r.ID)
			}
		}
		switch len(ids) {
		case 0:
			r := FixedActionResult{Summary: fmt.Sprintf("GitHub shows no run of %s started on %s at that commit.", s.File, s.Branch)}
			if late {
				r.Outcome = FixedUnknown
				r.Summary += " It was not started again."
			}
			return r, nil
		case 1:
			a.StartedRun = ids[0]
		default:
			return FixedActionResult{Outcome: FixedUnknown, Summary: fmt.Sprintf("GitHub shows %d runs of %s started at that commit since this run was let act, and which one it started cannot be told.", len(ids), s.File)}, nil
		}
	}
	var run ghDispatched
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs/%d", s.Repo, a.StartedRun), &run); err != nil {
		return FixedActionResult{}, err
	}
	link := fmt.Sprintf("https://github.com/%s/actions/runs/%d", s.Repo, a.StartedRun)
	r := FixedActionResult{Receipt: map[string]string{"run": strconv.FormatInt(a.StartedRun, 10), "url": link}}
	switch {
	case run.SHA != s.Commit: // the branch moved between the check and the start, which takes a branch and no commit
		r.Outcome = FixedFailed
		r.Summary = fmt.Sprintf("The branch %s moved just before the start: %s runs at %s, not at the commit named.", s.Branch, link, run.SHA)
	case run.Status != "completed":
		r.Summary = fmt.Sprintf("%s is %s: %s.", s.File, strings.ReplaceAll(run.Status, "_", " "), link)
	default:
		r.Outcome, r.Receipt["conclusion"] = FixedFailed, run.Conclusion
		if run.Conclusion == "success" {
			r.Outcome = FixedSucceeded
		}
		r.Summary = fmt.Sprintf("%s ended as %s: %s.", s.File, run.Conclusion, link)
	}
	return r, nil
}
