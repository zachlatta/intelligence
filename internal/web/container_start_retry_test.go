package web

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// scriptedRunContainers wraps a real runner.Manager so tests can inject specific Create failures
// (such as a git clone auth error, deadline exceeded, or unknown image) while delegating successful
// creates (swapping the GitHub URL for the rig's local bare repo) and removals to the real manager.
type scriptedRunContainers struct {
	hostclient.RunContainers
	localRepo string

	mu          sync.Mutex
	failErrors  []error
	createSpecs []runner.CreateSpec
	events      []string // ordered log of "create:g<N>" and "remove:collect=<bool>"
}

func (s *scriptedRunContainers) Create(ctx context.Context, spec runner.CreateSpec) (runner.CreateResult, error) {
	s.mu.Lock()
	s.createSpecs = append(s.createSpecs, spec)
	s.events = append(s.events, "create:g"+string(rune('0'+spec.Generation)))
	var failErr error
	if len(s.failErrors) > 0 {
		failErr = s.failErrors[0]
		s.failErrors = s.failErrors[1:]
	}
	s.mu.Unlock()
	if failErr != nil {
		return runner.CreateResult{}, failErr
	}
	spec.Repo = s.localRepo
	return s.RunContainers.Create(ctx, spec)
}

func (s *scriptedRunContainers) Remove(ctx context.Context, runID string, collect bool) (runner.RemoveResult, error) {
	s.mu.Lock()
	if collect {
		s.events = append(s.events, "remove:collect=true")
	} else {
		s.events = append(s.events, "remove:collect=false")
	}
	s.mu.Unlock()
	return s.RunContainers.Remove(ctx, runID, collect)
}

func (s *scriptedRunContainers) RemoveCommand(ctx context.Context, req runner.RemoveRequest) (runner.RemoveResult, error) {
	s.mu.Lock()
	if req.Collect {
		s.events = append(s.events, "remove:collect=true")
	} else {
		s.events = append(s.events, "remove:collect=false")
	}
	s.mu.Unlock()
	return s.RunContainers.RemoveCommand(ctx, req)
}

func v2GitHubDefinition() workflow.Definition {
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/acme/app"})
	d.Trigger = workflow.TriggerVoiceMemo // sets answer_expected = true so failure alerts would be recorded
	d.VoiceMemo = &workflow.VoiceMemoFilter{}
	return d
}

// A V2 container start that fails once with a transient git clone authentication error removes the
// failed container, retries once at the next generation with freshly minted credentials, reaches
// its orchestrator start, records start_retries = 1 and exactly one retry event, and raises no
// failure alert.
func TestV2ContainerStartRetrySucceedsOnSecondAttempt(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	rc := &scriptedRunContainers{
		RunContainers: g.m,
		localRepo:     g.repo,
		failErrors: []error{
			errors.New("the run container failed: git clone: exit status 128: remote: Invalid username or token. Password authentication is not supported for Git operations."),
		},
	}
	g.w.RunContainers = rc

	wf := g.workflow("Factory Task", v2GitHubDefinition())
	run := g.start(wf, "Fix the bug")
	g.pass()

	kinds := g.deliver()
	wantKinds := "run_container_create,run_container_remove,run_container_create,create_workspace"
	if got := strings.Join(kinds, ","); got != wantKinds {
		t.Fatalf("commands = %q, want %q", got, wantKinds)
	}

	status, _, step := g.run(run)
	var orch string
	var startRetries int
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id, start_retries FROM workflow_runs WHERE id = $1`, run).Scan(&orch, &startRetries); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Running || step != 0 || orch == "" {
		t.Fatalf("after retry: status=%s step=%d orchestrator=%q, want running at step 0 with orchestrator", status, step, orch)
	}
	if startRetries != 1 {
		t.Fatalf("start_retries = %d, want 1", startRetries)
	}

	// Verify removal ran before the next generation create, and generation advanced 0 -> 1.
	if len(rc.createSpecs) != 2 || rc.createSpecs[0].Generation != 0 || rc.createSpecs[1].Generation != 1 {
		t.Fatalf("create specs = %+v, want generations 0 then 1", rc.createSpecs)
	}
	wantEvents := "create:g0,remove:collect=false,create:g1"
	if got := strings.Join(rc.events, ","); got != wantEvents {
		t.Fatalf("container lifecycle = %q, want %q", got, wantEvents)
	}

	// Verify the second create waited on the remove command via afterCommand.
	var removeID string
	if err := g.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE kind = 'run_container_remove' AND args->>'runId' = $1`, run).Scan(&removeID); err != nil {
		t.Fatalf("remove command: %v", err)
	}
	var secondCreateArgs json.RawMessage
	if err := g.d.Owner.QueryRow(ctx, `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1 AND (args->>'generation')::int = 1`, run).Scan(&secondCreateArgs); err != nil {
		t.Fatalf("second create command: %v", err)
	}
	var ca hostclient.RunContainerCreateArgs
	if err := json.Unmarshal(secondCreateArgs, &ca); err != nil {
		t.Fatal(err)
	}
	if ca.AfterCommand == nil || *ca.AfterCommand != removeID {
		t.Fatalf("second create afterCommand = %v, want %q", ca.AfterCommand, removeID)
	}

	// Verify fresh root credential was minted for generation 1.
	var liveGen int
	if err := g.d.Owner.QueryRow(ctx, `SELECT generation FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, run).Scan(&liveGen); err != nil {
		t.Fatalf("live run_credential: %v", err)
	}
	if liveGen != 1 {
		t.Fatalf("live credential generation = %d, want 1", liveGen)
	}

	// Exactly one retry event, plain text, no error event, and no failure alert.
	var retryText string
	var retryCount int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*), coalesce(max(text), '') FROM workflow_run_events WHERE run_id = $1 AND kind = 'start_retry'`, run).Scan(&retryCount, &retryText); err != nil {
		t.Fatal(err)
	}
	if retryCount != 1 {
		t.Fatalf("start_retry event count = %d, want 1", retryCount)
	}
	wantRetryText := "Retry 1 of 1 now, in a new container. The container start failed (git authentication failed)."
	if retryText != wantRetryText {
		t.Fatalf("retry event text = %q, want %q", retryText, wantRetryText)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'error'`, run); n != 0 {
		t.Fatalf("error event count = %d, want 0", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id = $1`, run); n != 0 {
		t.Fatalf("failure alert count = %d, want 0", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE conversation = $1 AND kind = 'workflow_failed'`, "workflow-"+run); n != 0 {
		t.Fatalf("workflow_failed notification count = %d, want 0", n)
	}
}

// Two transient container start failures in a row fail the run with the second error and raise the
// failure alert.
func TestV2ContainerStartRetryFailsOnSecondFailure(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	rc := &scriptedRunContainers{
		RunContainers: g.m,
		localRepo:     g.repo,
		failErrors: []error{
			errors.New("context deadline exceeded"),
			errors.New("the run container failed: git clone: exit status 128: fatal: Authentication failed for 'https://github.com/acme/app'"),
		},
	}
	g.w.RunContainers = rc

	wf := g.workflow("Factory Task", v2GitHubDefinition())
	run := g.start(wf, "Fix the bug")
	g.pass()

	kinds := g.deliver()
	wantKinds := "run_container_create,run_container_remove,run_container_create,run_container_remove"
	if got := strings.Join(kinds, ","); got != wantKinds {
		t.Fatalf("commands = %q, want %q", got, wantKinds)
	}

	status, _, _ := g.run(run)
	var errMsg string
	var startRetries int
	if err := g.d.Owner.QueryRow(ctx, `SELECT error, start_retries FROM workflow_runs WHERE id = $1`, run).Scan(&errMsg, &startRetries); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Failed {
		t.Fatalf("status = %s, want failed", status)
	}
	if startRetries != 1 {
		t.Fatalf("start_retries = %d, want 1", startRetries)
	}
	if !strings.Contains(errMsg, "Authentication failed") {
		t.Fatalf("error = %q, want the second error (Authentication failed)", errMsg)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'start_retry'`, run); n != 1 {
		t.Fatalf("start_retry event count = %d, want 1", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id = $1`, run); n != 1 {
		t.Fatalf("failure alert count = %d, want 1", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE conversation = $1 AND kind = 'workflow_failed'`, "workflow-"+run); n != 1 {
		t.Fatalf("workflow_failed notification count = %d, want 1", n)
	}
}

// A non-transient container start error (such as an unknown image) fails the run at once without
// retrying.
func TestV2ContainerStartNonTransientFailsImmediately(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	rc := &scriptedRunContainers{
		RunContainers: g.m,
		localRepo:     g.repo,
		failErrors: []error{
			errors.New("unknown image: ghcr.io/acme/missing@sha256:0000"),
		},
	}
	g.w.RunContainers = rc

	wf := g.workflow("Factory Task", v2GitHubDefinition())
	run := g.start(wf, "Fix the bug")
	g.pass()

	kinds := g.deliver()
	wantKinds := "run_container_create,run_container_remove"
	if got := strings.Join(kinds, ","); got != wantKinds {
		t.Fatalf("commands = %q, want %q", got, wantKinds)
	}

	status, _, _ := g.run(run)
	var errMsg string
	var startRetries int
	if err := g.d.Owner.QueryRow(ctx, `SELECT error, start_retries FROM workflow_runs WHERE id = $1`, run).Scan(&errMsg, &startRetries); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Failed {
		t.Fatalf("status = %s, want failed", status)
	}
	if startRetries != 0 {
		t.Fatalf("start_retries = %d, want 0", startRetries)
	}
	if !strings.Contains(errMsg, "unknown image") {
		t.Fatalf("error = %q, want unknown image", errMsg)
	}
	if len(rc.createSpecs) != 1 {
		t.Fatalf("create count = %d, want 1", len(rc.createSpecs))
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'start_retry'`, run); n != 0 {
		t.Fatalf("start_retry event count = %d, want 0", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE kind IN ('run.failed', 'run.stalled') AND run_id = $1`, run); n != 1 {
		t.Fatalf("failure alert count = %d, want 1", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE conversation = $1 AND kind = 'workflow_failed'`, "workflow-"+run); n != 1 {
		t.Fatalf("workflow_failed notification count = %d, want 1", n)
	}
}
