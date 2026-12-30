package hostclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/redact"
)

// Fixed actions (docs/workflows.md#fixed-actions): one retry of a failed CI job, one start of a GitHub
// workflow, or one reviewed edit of a shared skill, that a workflow run makes with no agent. The server queues the command after it recorded the
// run; this host checks the provider with the login its owner already gave it (gh, pdw), asks the server for
// the run's one grant, and acts once. A command can arrive twice and an answer can be lost, so nothing here
// ever acts without that grant, the server gives it once, and what follows only reads.

// FixedActionKind is the host command. Only the workflow engine queues it.
const FixedActionKind = "fixed_action"

// The kinds of fixed action.
const (
	FixedCIRetry       = "ci_retry"
	FixedSkillEdit     = "skill_edit"
	FixedWorkflowStart = "workflow_start" // fixed_start.go
)

// The phases of one: start checks, asks for the grant and acts; follow only reads what came of it.
const (
	FixedStart  = "start"
	FixedFollow = "follow"
)

// How one ended. An empty outcome goes on: the server queues another follow.
const (
	FixedSucceeded = "succeeded"
	FixedFailed    = "failed"
	FixedUnchanged = "unchanged" // there was nothing to change, and nothing was sent
	FixedRefused   = "refused"   // nothing was sent: what was asked for is not how things are
	FixedUnknown   = "unknown"   // something may have been sent, and nothing shows what came of it
)

// CIRetry names one failed job of one attempt of a GitHub Actions run.
type CIRetry struct {
	Repo    string `json:"repo"` // owner/name
	Commit  string `json:"commit"`
	Run     int64  `json:"run"`
	Attempt int    `json:"attempt"`
	Job     int64  `json:"job"`
}

// SkillEdit is an exact edit of one version of a shared skill.
type SkillEdit struct {
	Name    string          `json:"name"`
	Version int             `json:"version"`
	Edits   []SkillTextEdit `json:"edits"`
}

// SkillTextEdit replaces OldText, which must be there exactly once, in the body or the description.
type SkillTextEdit struct {
	Field   string `json:"field,omitempty"` // body (or empty), or description
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
}

// FixedActionArgs are the command's arguments. There is no field for a command, a path or a URL.
type FixedActionArgs struct {
	RunID      string           `json:"runId"`
	Kind       string           `json:"kind"`
	Phase      string           `json:"phase"`
	Provenance string           `json:"provenance,omitempty"` // skill_edit: what the skill's history says of it
	GrantedAt  time.Time        `json:"grantedAt,omitzero"`   // follow: when the server let it act
	Last       bool             `json:"last,omitempty"`       // follow: the last look, so say what is known
	CI         *CIRetry         `json:"ci,omitempty"`
	Skill      *SkillEdit       `json:"skill,omitempty"`
	Production *ProductionRetry `json:"production,omitempty"`
	Start      *WorkflowStart   `json:"start,omitempty"`
	StartedRun int64            `json:"startedRun,omitempty"` // workflow_start, follow: the GitHub run it started, once known
}

type FixedActionResult struct {
	Outcome    string            `json:"outcome,omitempty"`
	Dispatched bool              `json:"dispatched,omitempty"` // the provider said that it took the action
	Summary    string            `json:"summary,omitempty"`
	Receipt    map[string]string `json:"receipt,omitempty"`
	Live       bool              `json:"live,omitempty"` // production_retry: the commit is live now, and the watch begins
}

var (
	fixedRepoRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	fixedSkillRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
	fixedRunIDRe  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	httpStatusRe  = regexp.MustCompile(`^HTTP/[0-9.]+ ([0-9]{3})`)
	githubReceipt = regexp.MustCompile(`(?im)^x-github-request-id:\s*([A-Za-z0-9:]{1,100})\s*$`)
)

const (
	maxSkillEdits     = 20
	maxSkillEditBytes = 64 << 10
	// fixedUnseenAfter is how long an action nobody confirmed may stay unseen at its provider.
	fixedUnseenAfter = 5 * time.Minute
	// fixedClockSkew is how far a provider's clock may be behind the server's.
	fixedClockSkew = time.Minute
)

// Check says why a is not a request of its kind, if it is not.
func (a FixedActionArgs) Check() error {
	switch a.Kind {
	case FixedCIRetry:
		if a.CI == nil || a.targets() != 1 {
			return errors.New("ci_retry needs ci, and only that")
		}
		return a.CI.check()
	case FixedSkillEdit:
		if a.Skill == nil || a.targets() != 1 {
			return errors.New("skill_edit needs skill, and only that")
		}
		return a.Skill.check()
	case FixedProductionRetry:
		if a.Production == nil || a.targets() != 1 {
			return errors.New("production_retry needs production, and only that")
		}
		return a.Production.checkTarget()
	case FixedWorkflowStart:
		if a.Start == nil || a.targets() != 1 {
			return errors.New("workflow_start needs start, and only that")
		}
		return a.Start.check()
	}
	return fmt.Errorf("unknown fixed action %q: want %s, %s, %s or %s", a.Kind, FixedCIRetry, FixedWorkflowStart, FixedSkillEdit, FixedProductionRetry)
}

// targets counts the kinds a names a target for.
func (a FixedActionArgs) targets() int {
	n := 0
	for _, has := range []bool{a.CI != nil, a.Skill != nil, a.Production != nil, a.Start != nil} {
		if has {
			n++
		}
	}
	return n
}

func (c CIRetry) check() error {
	_, name, _ := strings.Cut(c.Repo, "/")
	switch {
	case !fixedRepoRe.MatchString(c.Repo) || name == "." || name == "..":
		return errors.New("ci.repo is the GitHub repository, as owner/name")
	case !gitCommitSHARe.MatchString(c.Commit):
		return errors.New("ci.commit is the full 40-character commit the run is of")
	case c.Run <= 0 || c.Job <= 0 || c.Attempt <= 0:
		return errors.New("ci needs run, attempt and job: the GitHub Actions run's id, its latest attempt's number and the failed job's id")
	}
	return nil
}

func (s SkillEdit) check() error {
	switch {
	case !fixedSkillRe.MatchString(s.Name):
		return errors.New("skill.name is the shared skill's name")
	case s.Version <= 0:
		return errors.New("skill.version is the version the edit was written against")
	case len(s.Edits) == 0 || len(s.Edits) > maxSkillEdits:
		return fmt.Errorf("skill.edits needs 1 to %d edits", maxSkillEdits)
	}
	size := 0
	for _, e := range s.Edits {
		size += len(e.OldText) + len(e.NewText)
		if e.Field != "" && e.Field != "body" && e.Field != "description" {
			return errors.New("a skill edit's field is body or description: files, tags, a new skill and a deletion need an ordinary Factory Task")
		}
		if e.OldText == "" {
			return errors.New("a skill edit needs oldText, copied exactly from the version named")
		}
	}
	if size > maxSkillEditBytes {
		return fmt.Errorf("the skill's edits are over %d bytes", maxSkillEditBytes)
	}
	return nil
}

func parseFixedAction(decode func(any) error) (any, error) {
	var a FixedActionArgs
	if err := decode(&a); err != nil {
		return nil, err
	}
	if !fixedRunIDRe.MatchString(a.RunID) || (a.Phase != FixedStart && a.Phase != FixedFollow) {
		return nil, errors.New("fixed_action needs runId and phase start or follow")
	}
	if a.Phase == FixedFollow && a.GrantedAt.IsZero() {
		return nil, errors.New("fixed_action: follow needs grantedAt")
	}
	if err := a.Check(); err != nil {
		return nil, fmt.Errorf("fixed_action: %w", err)
	}
	return a, nil
}

// GrantRefused is the server's no: the run may not act, and never did.
type GrantRefused struct{ Why string }

func (e *GrantRefused) Error() string { return e.Why }

// ErrGrantGiven is the server's answer to a second request: the run may have acted already.
var ErrGrantGiven = errors.New("this run was already let act once")

type FixedActions struct {
	// Exec runs one provider command with stdin; its output is not trusted.
	Exec func(ctx context.Context, stdin []byte, name string, args ...string) (stdout, stderr []byte, err error)
	// Grant asks the server whether the run of command may act now: nil once, ever.
	Grant func(ctx context.Context, run, command string) error
	Poll  time.Duration // between looks at the provider; default 15s
	// Health reads an app's health page (ReadHealth), and ProductionTools (HOST_PRODUCTION_TOOLS) is the directory of
	// the owner's own deployment scripts. Without it this host rebuilds nothing.
	Health          func(ctx context.Context, url string) ([]byte, error)
	ProductionTools string
	Window          time.Duration // how long one follow looks; default 8m
}

// Do hides secrets in all it returns: a provider's own words are in it.
func (f *FixedActions) Do(ctx context.Context, command string, a FixedActionArgs) (FixedActionResult, error) {
	var r FixedActionResult
	var err error
	switch {
	case a.Kind == FixedCIRetry && a.CI != nil && a.Phase == FixedStart:
		r, err = f.startCI(ctx, command, a)
	case a.Kind == FixedCIRetry && a.CI != nil:
		r, err = f.follow(ctx, a, func(ctx context.Context, last bool) (FixedActionResult, error) { return f.lookCI(ctx, a, last) })
	case a.Kind == FixedWorkflowStart && a.Start != nil && a.Phase == FixedStart:
		r, err = f.startWorkflow(ctx, command, a)
	case a.Kind == FixedWorkflowStart && a.Start != nil:
		r, err = f.follow(ctx, a, func(ctx context.Context, last bool) (FixedActionResult, error) { return f.lookWorkflow(ctx, &a, last) })
	case a.Kind == FixedSkillEdit && a.Skill != nil && a.Phase == FixedStart:
		r, err = f.startSkill(ctx, command, a)
	case a.Kind == FixedSkillEdit && a.Skill != nil:
		r, err = f.follow(ctx, a, func(ctx context.Context, last bool) (FixedActionResult, error) { return f.lookSkill(ctx, a, last) })
	case a.Kind == FixedProductionRetry && a.Production != nil && a.Production.Target != nil && a.Phase == FixedStart:
		r, err = f.startProduction(ctx, command, a, *a.Production)
	case a.Kind == FixedProductionRetry && a.Production != nil && a.Production.Target != nil:
		r, err = f.follow(ctx, a, func(ctx context.Context, last bool) (FixedActionResult, error) {
			return f.lookProduction(ctx, a, *a.Production, last)
		})
	default:
		return r, fmt.Errorf("unknown fixed action %q", a.Kind)
	}
	r.Summary = redact.All(r.Summary)
	if err != nil {
		err = errors.New(redact.All(err.Error()))
	}
	return r, err
}

func refused(format string, args ...any) FixedActionResult {
	return FixedActionResult{Outcome: FixedRefused, Summary: "Nothing was sent. " + fmt.Sprintf(format, args...)}
}

// grant asks for the one grant. go on only with ok; otherwise r and err are the phase's answer.
func (f *FixedActions) grant(ctx context.Context, a FixedActionArgs, command string) (r FixedActionResult, ok bool) {
	err := f.Grant(ctx, a.RunID, command)
	var no *GrantRefused
	switch {
	case err == nil:
		return r, true
	case errors.As(err, &no):
		return refused("%s", no.Why), false
	}
	// Given before, or no answer: it may have been given. The server knows, and has what came of it looked up.
	return FixedActionResult{Summary: "Nothing was sent by this try: " + err.Error()}, false
}

func (f *FixedActions) poll() time.Duration {
	if f.Poll <= 0 {
		return 15 * time.Second
	}
	return f.Poll
}

// follow looks until something is settled or the window ends. A look that fails is tried again.
func (f *FixedActions) follow(ctx context.Context, a FixedActionArgs, look func(context.Context, bool) (FixedActionResult, error)) (FixedActionResult, error) {
	poll, window := f.poll(), f.Window
	if window <= 0 {
		window = 8 * time.Minute
	}
	end := time.Now().Add(window)
	for {
		r, err := look(ctx, a.Last || time.Since(a.GrantedAt) > fixedUnseenAfter)
		if err == nil && (r.Outcome != "" || r.Live) {
			return r, nil
		}
		if a.Last || !time.Now().Add(poll).Before(end) {
			if a.Last && r.Outcome == "" {
				r.Outcome = FixedUnknown
				r.Summary = strings.TrimSpace(r.Summary + " It was still not settled at the last look.")
				if err != nil {
					r.Summary += " The provider could not be read: " + err.Error()
				}
				return r, nil
			}
			return r, err
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(poll):
		}
	}
}

type ghRun struct {
	ID         int64     `json:"id"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Attempt    int       `json:"run_attempt"`
	SHA        string    `json:"head_sha"`
	Started    time.Time `json:"run_started_at"`
}

type ghJob struct {
	ID         int64     `json:"id"`
	Attempt    int       `json:"run_attempt"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
}

// ranAs says whether j and k, one job listed in two attempts, are one time that it ran: what does not run
// again is listed under a new id, with the times of the attempt it ran in.
func (j ghJob) ranAs(k ghJob) bool {
	return j.Started.Equal(k.Started) && j.Completed.Equal(k.Completed)
}

type ghJobs struct {
	Total int     `json:"total_count"`
	Jobs  []ghJob `json:"jobs"`
}

func (f *FixedActions) github(ctx context.Context, path string, v any) error {
	out, stderr, err := f.Exec(ctx, nil, "gh", "api", path)
	if err != nil {
		return fmt.Errorf("GitHub could not be read: %s", providerError(stderr, err))
	}
	if err := json.Unmarshal(out, v); err != nil {
		return errors.New("GitHub's answer could not be read")
	}
	return nil
}

func (f *FixedActions) ciJobs(ctx context.Context, c CIRetry, attempt int) ([]ghJob, error) {
	var all []ghJob
	for page := 1; page <= 10; page++ {
		var p ghJobs
		if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", c.Repo, c.Run, attempt, page), &p); err != nil {
			return nil, err
		}
		all = append(all, p.Jobs...)
		if len(all) >= p.Total || len(p.Jobs) == 0 {
			return all, nil
		}
	}
	return nil, errors.New("the run has more jobs than this can read")
}

func (f *FixedActions) startCI(ctx context.Context, command string, a FixedActionArgs) (FixedActionResult, error) {
	c := *a.CI
	var run ghRun
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs/%d", c.Repo, c.Run), &run); err != nil {
		return FixedActionResult{}, err
	}
	switch {
	case run.SHA != c.Commit:
		return refused("The run is of commit %s, not the one named.", run.SHA), nil
	case run.Attempt != c.Attempt:
		return refused("The run's latest attempt is %d, not %d.", run.Attempt, c.Attempt), nil
	case run.Status != "completed":
		return refused("Attempt %d has not finished (%s).", run.Attempt, run.Status), nil
	}
	jobs, err := f.ciJobs(ctx, c, c.Attempt)
	if err != nil {
		return FixedActionResult{}, err
	}
	i := slices.IndexFunc(jobs, func(j ghJob) bool { return j.ID == c.Job })
	switch {
	case i < 0:
		return refused("Attempt %d has no job %d.", c.Attempt, c.Job), nil
	case jobs[i].Status != "completed" || jobs[i].Conclusion != "failure" && jobs[i].Conclusion != "timed_out":
		return refused("Job %s did not fail (%s).", jobs[i].Name, cmp.Or(jobs[i].Conclusion, jobs[i].Status)), nil
	}
	for n := c.Attempt - 1; n >= 1; n-- { // one retry of a job in all, whoever made it
		earlier, err := f.ciJobs(ctx, c, n)
		if err != nil {
			return FixedActionResult{}, err
		}
		if slices.ContainsFunc(earlier, func(j ghJob) bool {
			return j.Name == jobs[i].Name && !j.ranAs(jobs[i]) && (j.Conclusion == "failure" || j.Conclusion == "timed_out")
		}) {
			return refused("Job %s already failed in attempt %d and was run again since: it has had its one retry.", jobs[i].Name, n), nil
		}
	}
	if r, ok := f.grant(ctx, a, command); !ok {
		return r, nil
	}
	out, stderr, err := f.Exec(ctx, nil, "gh", "api", "-i", "-X", http.MethodPost, fmt.Sprintf("repos/%s/actions/jobs/%d/rerun", c.Repo, c.Job))
	status, receipt := githubAnswer(out)
	switch {
	case status/100 == 2:
		return FixedActionResult{Dispatched: true, Receipt: receipt,
			Summary: fmt.Sprintf("GitHub took the retry of job %s. It also runs again whatever depends on that job.", jobs[i].Name)}, nil
	case status/100 == 4:
		return FixedActionResult{Outcome: FixedFailed, Receipt: receipt, Summary: fmt.Sprintf("GitHub refused the retry (HTTP %d): %s", status, providerError(stderr, err))}, nil
	}
	return FixedActionResult{Receipt: receipt, Summary: "GitHub's answer to the retry was lost: " + providerError(stderr, err)}, nil
}

// githubAnswer is the status of an answer that gh printed with its headers (0 for none), and its receipt.
func githubAnswer(out []byte) (int, map[string]string) {
	status := 0
	if m := httpStatusRe.FindSubmatch(out); m != nil {
		status, _ = strconv.Atoi(string(m[1]))
	}
	receipt := map[string]string{"httpStatus": strconv.Itoa(status)}
	if m := githubReceipt.FindSubmatch(out); m != nil {
		receipt["requestId"] = string(m[1])
	}
	return status, receipt
}

// lookCI looks for the attempt after a's, and at what ran in it.
func (f *FixedActions) lookCI(ctx context.Context, a FixedActionArgs, late bool) (FixedActionResult, error) {
	c := *a.CI
	var run ghRun
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs/%d", c.Repo, c.Run), &run); err != nil {
		return FixedActionResult{}, err
	}
	next := c.Attempt + 1
	if run.Attempt < next {
		r := FixedActionResult{Summary: fmt.Sprintf("GitHub shows no attempt %d.", next)}
		if late {
			r.Outcome = FixedUnknown
			r.Summary += " The retry was not sent again."
		}
		return r, nil
	}
	if err := f.github(ctx, fmt.Sprintf("repos/%s/actions/runs/%d/attempts/%d", c.Repo, c.Run, next), &run); err != nil {
		return FixedActionResult{}, err
	}
	receipt := map[string]string{"attempt": strconv.Itoa(next)}
	if run.Started.Before(a.GrantedAt.Add(-fixedClockSkew)) {
		return FixedActionResult{Outcome: FixedUnknown, Receipt: receipt,
			Summary: fmt.Sprintf("Attempt %d began before this run was let act: somebody else started it.", next)}, nil
	}
	if run.Status != "completed" {
		return FixedActionResult{Receipt: receipt, Summary: fmt.Sprintf("Attempt %d is %s.", next, strings.ReplaceAll(run.Status, "_", " "))}, nil
	}
	before, err := f.ciJobs(ctx, c, c.Attempt)
	if err != nil {
		return FixedActionResult{}, err
	}
	after, err := f.ciJobs(ctx, c, next)
	if err != nil {
		return FixedActionResult{}, err
	}
	retried := ""
	for _, j := range before {
		if j.ID == c.Job {
			retried = j.Name
		}
	}
	var again, others, still, ids []string
	carried := 0
	for _, j := range after {
		was := slices.ContainsFunc(before, func(b ghJob) bool { return b.Name == j.Name && b.ranAs(j) })
		switch said := fmt.Sprintf("%s (%s)", j.Name, cmp.Or(j.Conclusion, j.Status)); {
		case was && j.Conclusion == "success":
			carried++
		case was && j.Conclusion != "skipped" && j.Conclusion != "neutral":
			still = append(still, said)
		case was || j.Conclusion == "skipped":
		case j.Name == retried:
			again, ids = append(again, said), append(ids, strconv.FormatInt(j.ID, 10))
		default:
			others, ids = append(others, said), append(ids, strconv.FormatInt(j.ID, 10))
		}
	}
	receipt["conclusion"], receipt["jobsRun"], receipt["carried"] = run.Conclusion, strings.Join(ids, ","), strconv.Itoa(carried)
	r := FixedActionResult{Receipt: receipt}
	if len(again) == 0 {
		r.Outcome = FixedUnknown
		r.Summary = fmt.Sprintf("Attempt %d did not run the job this run was to retry: somebody else may have started it. It ended as %s.", next, run.Conclusion)
		return r, nil
	}
	r.Outcome = FixedFailed
	if run.Conclusion == "success" {
		r.Outcome = FixedSucceeded
	}
	r.Summary = fmt.Sprintf("Attempt %d ended as %s. It ran %s again", next, run.Conclusion, strings.Join(again, ", "))
	if len(others) > 0 {
		r.Summary += ", and the jobs that depend on it: " + strings.Join(others, ", ")
	}
	r.Summary += "."
	switch carried {
	case 0:
	case 1:
		r.Summary += " 1 earlier success was carried over and did not run again."
	default:
		r.Summary += fmt.Sprintf(" %d earlier successes were carried over and did not run again.", carried)
	}
	if len(still) > 0 {
		r.Summary += " Not run again, and still not passed: " + strings.Join(still, ", ") + "."
	}
	return r, nil
}

type skillVersion struct {
	Version    int    `json:"version"`
	Provenance string `json:"provenance"`
	Commit     string `json:"commit_sha"`
}

type skillRead struct {
	Name        string          `json:"name"`
	Version     int             `json:"version"`
	Kind        string          `json:"kind"`
	Description string          `json:"description"`
	Tags        []string        `json:"tags"`
	Body        string          `json:"body"`
	Files       json.RawMessage `json:"files"`
}

// errSkillSays is an error the skills library itself gave: it did not do what it was asked.
var errSkillSays = errors.New("the skills library refused")

// pdw calls one of the skills library's tools.
func (f *FixedActions) pdw(ctx context.Context, tool string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	raw, stderr, err := f.Exec(ctx, body, "pdw", "call", "skills__"+tool, "--output", "json", "--data", "@-")
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &res) == nil && len(res.Content) > 0 {
		var says struct {
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(res.Content[0].Text), &says) == nil && says.Error != "" {
			return fmt.Errorf("%w: %s", errSkillSays, clipLine(says.Error))
		}
		if err == nil {
			if json.Unmarshal([]byte(res.Content[0].Text), out) != nil {
				return errors.New("the skills library's answer could not be read")
			}
			return nil
		}
	}
	return fmt.Errorf("the skills library gave no answer: %s", providerError(stderr, err))
}

func (f *FixedActions) readSkill(ctx context.Context, name string, version int) (skillRead, error) {
	in := map[string]any{"name": name, "force": true}
	if version > 0 {
		in["version"] = version
	}
	var s skillRead
	err := f.pdw(ctx, "skill_read", in, &s)
	if err == nil && (s.Name != name || s.Version <= 0) {
		err = errors.New("the skills library answered with another skill")
	}
	return s, err
}

// applied is s with edits made, or why they cannot be.
func (s skillRead) applied(edits []SkillTextEdit) (skillRead, error) {
	body, taken := s.Body, 0
	for i, e := range edits {
		text := &s.Body
		if e.Field == "description" {
			text = &s.Description
		} else {
			taken += len(e.OldText)
		}
		if n := strings.Count(*text, e.OldText); n != 1 {
			return s, fmt.Errorf("edit %d's oldText is there %d times, not once", i+1, n)
		}
		*text = strings.Replace(*text, e.OldText, e.NewText, 1)
	}
	switch {
	case taken*2 > len(body):
		return s, errors.New("the edits replace more than half of the skill: a rewrite needs an ordinary Factory Task")
	case strings.TrimSpace(s.Body) == "" || strings.TrimSpace(s.Description) == "":
		return s, errors.New("the edits leave the skill without a body or a description")
	}
	return s, nil
}

// same says whether s reads as want does. The library may end a body with a line end of its own.
func (s skillRead) same(want skillRead) bool {
	return strings.TrimRight(s.Body, "\n") == strings.TrimRight(want.Body, "\n") && s.Description == want.Description &&
		s.Kind == want.Kind && slices.Equal(s.Tags, want.Tags) && bytes.Equal(s.Files, want.Files)
}

func (f *FixedActions) startSkill(ctx context.Context, command string, a FixedActionArgs) (FixedActionResult, error) {
	e := *a.Skill
	now, err := f.readSkill(ctx, e.Name, 0)
	if errors.Is(err, errSkillSays) {
		return refused("%s.", err), nil
	}
	if err != nil {
		return FixedActionResult{}, err
	}
	switch {
	case now.Version != e.Version:
		return refused("The skill is at version %d, not %d: read it again and write the edit against that.", now.Version, e.Version), nil
	case now.Kind == "router":
		return refused("%s is a router, which every agent reads: changing it needs an ordinary Factory Task.", e.Name), nil
	}
	want, err := now.applied(e.Edits)
	if err != nil {
		return refused("%s.", err), nil
	}
	if want.same(now) {
		return FixedActionResult{Outcome: FixedUnchanged, Receipt: map[string]string{"version": strconv.Itoa(now.Version)},
			Summary: fmt.Sprintf("Version %d of %s already reads as the edit would leave it: nothing was sent.", now.Version, e.Name)}, nil
	}
	if r, ok := f.grant(ctx, a, command); !ok {
		return r, nil
	}
	var edits []map[string]string
	for _, x := range e.Edits {
		edits = append(edits, map[string]string{"field": cmp.Or(x.Field, "body"), "old_text": x.OldText, "new_text": x.NewText})
	}
	err = f.pdw(ctx, "skill_edit", map[string]any{"name": e.Name, "base_version": e.Version, "provenance": a.Provenance, "edits": edits}, &struct{}{})
	switch {
	case errors.Is(err, errSkillSays):
		return FixedActionResult{Outcome: FixedFailed, Summary: fmt.Sprintf("The edit was not made: %s.", err)}, nil
	case err != nil:
		return FixedActionResult{Summary: "The answer to the edit was lost: " + err.Error()}, nil
	}
	r, err := f.lookSkill(ctx, a, false)
	r.Dispatched = true
	if err != nil { // made, but not read back yet: a follow does that
		return FixedActionResult{Dispatched: true, Summary: "The edit was made, and could not be read back yet: " + err.Error()}, nil
	}
	return r, nil
}

// lookSkill looks for the version after a's base, and whether it is this run's edit and nothing else.
func (f *FixedActions) lookSkill(ctx context.Context, a FixedActionArgs, late bool) (FixedActionResult, error) {
	e := *a.Skill
	next := e.Version + 1
	now, err := f.readSkill(ctx, e.Name, 0)
	if err != nil {
		return FixedActionResult{}, err
	}
	if now.Version < next {
		r := FixedActionResult{Summary: fmt.Sprintf("%s is still at version %d.", e.Name, now.Version)}
		if late {
			r.Outcome = FixedUnknown
			r.Summary += " The edit was not sent again."
		}
		return r, nil
	}
	var history struct {
		Versions []skillVersion `json:"versions"`
	}
	if err := f.pdw(ctx, "skill_history", map[string]any{"name": e.Name, "limit": 100}, &history); err != nil {
		return FixedActionResult{}, err
	}
	receipt := map[string]string{"version": strconv.Itoa(next)}
	i := slices.IndexFunc(history.Versions, func(v skillVersion) bool { return v.Version == next })
	if i < 0 {
		return FixedActionResult{Outcome: FixedUnknown, Summary: fmt.Sprintf("The history of %s has no version %d.", e.Name, next)}, nil
	}
	if a.Provenance == "" || history.Versions[i].Provenance != a.Provenance {
		return FixedActionResult{Outcome: FixedFailed, Summary: fmt.Sprintf("The edit was not made: version %d of %s is somebody else's.", next, e.Name)}, nil
	}
	if sha := history.Versions[i].Commit; gitCommitSHARe.MatchString(sha) {
		receipt["commit"] = sha
	}
	base, err := f.readSkill(ctx, e.Name, e.Version)
	if err != nil {
		return FixedActionResult{}, err
	}
	saved, err := f.readSkill(ctx, e.Name, next)
	if err != nil {
		return FixedActionResult{}, err
	}
	want, err := base.applied(e.Edits)
	if err != nil || !saved.same(want) {
		return FixedActionResult{Outcome: FixedFailed, Receipt: receipt,
			Summary: fmt.Sprintf("Version %d of %s differs from the reviewed edit. Its maintainer has to look at it.", next, e.Name)}, nil
	}
	return FixedActionResult{Outcome: FixedSucceeded, Receipt: receipt,
		Summary: fmt.Sprintf("%s is at version %d, and version %d differs from version %d by exactly the reviewed edit.", e.Name, now.Version, next, e.Version)}, nil
}

// providerError is what a provider's command said, in one line, without anything that looks like a secret.
func providerError(stderr []byte, err error) string {
	if s := clipLine(string(stderr)); s != "" {
		return s
	}
	if err != nil {
		return clipLine(err.Error())
	}
	return "it said nothing"
}

func clipLine(s string) string {
	s = strings.Join(strings.Fields(redact.All(s)), " ")
	if r := []rune(s); len(r) > 400 {
		s = string(r[:400]) + "…"
	}
	return s
}

// maxProviderOutput bounds what one provider command may print.
const maxProviderOutput = 8 << 20

type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxProviderOutput {
		return 0, errors.New("the provider's answer is too long")
	}
	return b.Buffer.Write(p)
}

// ProviderExec runs a provider's own command line tool as this host's user, who is signed in to it: no
// credential passes through here.
func ProviderExec(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	path := ""
	if filepath.IsAbs(name) {
		path = name
	}
	for _, dir := range filepath.SplitList(gatePath()) {
		if path != "" {
			break
		}
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			path = p
			break
		}
	}
	if path == "" {
		return nil, nil, fmt.Errorf("%s is not installed on this computer", name)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "PATH="+gatePath(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	cmd.WaitDelay = 5 * time.Second
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	var out, errOut cappedBuffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &out, &errOut
	err := cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

// FixedActionGrantPath is where a host asks for run's one grant.
func FixedActionGrantPath(run string) string { return "/api/fixed-actions/" + run + "/grant" }

// FixedActionGrant asks server for grants with the host's key.
func FixedActionGrant(client *http.Client, server string, key func(context.Context) (string, error)) func(ctx context.Context, run, command string) error {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context, run, command string) error {
		k, err := key(ctx)
		if err != nil {
			return err
		}
		body, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+FixedActionGrantPath(run), bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+k)
		res, err := client.Do(req)
		if err != nil {
			return errors.New("the server did not answer the request to act")
		}
		defer func() { _ = res.Body.Close() }()
		var says struct {
			Granted *bool  `json:"granted"`
			Given   bool   `json:"given"`
			Why     string `json:"why"`
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if res.StatusCode != http.StatusOK || json.Unmarshal(b, &says) != nil || says.Granted == nil {
			return fmt.Errorf("the server's answer to the request to act was %s", res.Status)
		}
		switch {
		case *says.Granted:
			return nil
		case says.Given:
			return ErrGrantGiven
		}
		return &GrantRefused{Why: cmp.Or(says.Why, "the server did not say why")}
	}
}
