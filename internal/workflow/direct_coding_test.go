package workflow

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/signoff"
)

func directTestDefinition(repo string, cfg *DirectCodingConfig) Definition {
	return Definition{
		Runtime: RuntimeV2,
		Driver:  DriverDirect,
		Direct:  cfg,
		Trigger: TriggerTask,
		Project: Project{Mode: ProjectFixed, Directory: repo},
		Orchestrator: Orchestrator{
			Provider: "claude",
			Model:    "claude-opus-5-6",
		},
	}
}

func TestDirectDefinitionValidationAndNormalization(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/app"

	// Valid direct V2 coding workflow auto-populates canonical steps and allows empty orchestrator instructions.
	raw, _ := json.Marshal(directTestDefinition(repo, &DirectCodingConfig{
		MaxCheckRetries:    3,
		MaxReviewSendBacks: 2,
		BuildTokenCap:      30_000_000,
		ReviewTokenCap:     10_000_000,
	}))
	d, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse valid direct workflow: %v", err)
	}
	if !d.IsDirect() || len(d.Steps) != 4 || d.Index("build") != 0 || d.Index("review") != 1 || d.Index("signoff") != 2 || d.Index(LandStepID) != 3 {
		t.Fatalf("unexpected normalized steps: %+v", d.Steps)
	}

	// Refusals: V1 runtime, retry cap > 3, send-back cap > 2, direct config without driver=direct.
	for _, tc := range []struct {
		name string
		def  Definition
		want string
	}{
		{
			name: "v1 rejected",
			def: Definition{
				Host: "host-1", Runtime: RuntimeV1, Driver: DriverDirect, Trigger: TriggerTask,
				Project:      Project{Mode: ProjectFixed, Directory: "/repo"},
				Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-6"},
			},
			want: "V2 runtime",
		},
		{
			name: "check retries over hard cap",
			def:  directTestDefinition(repo, &DirectCodingConfig{MaxCheckRetries: 4}),
			want: "maxCheckRetries",
		},
		{
			name: "review sendbacks over hard cap",
			def:  directTestDefinition(repo, &DirectCodingConfig{MaxReviewSendBacks: 3}),
			want: "maxReviewSendBacks",
		},
		{
			name: "direct config on orchestrator driver",
			def: Definition{
				Runtime: RuntimeV2, Trigger: TriggerTask,
				Project:      Project{Mode: ProjectFixed, Directory: repo},
				Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-6", Instructions: "run"},
				Steps:        DirectCodingSteps(),
				Direct:       &DirectCodingConfig{MaxCheckRetries: 2},
			},
			want: "only valid when driver is direct",
		},
		{
			name: "custom steps missing land step",
			def: Definition{
				Runtime: RuntimeV2, Driver: DriverDirect, Trigger: TriggerTask,
				Project:      Project{Mode: ProjectFixed, Directory: repo},
				Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-6"},
				Steps: []Step{
					{ID: "build", Kind: KindStep, Title: "Build", Instructions: "build"},
					{ID: "review", Kind: KindGate, Title: "Review", Instructions: "review"},
					{ID: "signoff", Kind: KindSignoff, Title: "Signoff", Instructions: "signoff"},
				},
			},
			want: "must include a gate step, a signoff step, and a land step in order",
		},
		{
			name: "custom steps wrong order",
			def: Definition{
				Runtime: RuntimeV2, Driver: DriverDirect, Trigger: TriggerTask,
				Project:      Project{Mode: ProjectFixed, Directory: repo},
				Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-6"},
				Steps: []Step{
					{ID: "signoff", Kind: KindSignoff, Title: "Signoff", Instructions: "signoff"},
					{ID: "review", Kind: KindGate, Title: "Review", Instructions: "review"},
					{ID: LandStepID, Kind: KindStep, Title: "Land", Instructions: "land"},
				},
			},
			want: "must include a gate step, a signoff step, and a land step in order",
		},
	} {
		if err := tc.def.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Validate() = %v, want error containing %q", tc.name, err, tc.want)
		}
	}
}

type directHarness struct {
	t       *testing.T
	d       dbtest.DB
	e       *Engine
	reg     *fleet.Registry
	account int64
	host    string
	repo    string
	now     time.Time
}

func newDirectHarness(t *testing.T) *directHarness {
	t.Helper()
	ctx := t.Context()
	d := dbtest.New(t)
	h := &directHarness{
		t:    t,
		d:    d,
		host: "host-direct",
		repo: "https://github.com/example/app",
		now:  time.Date(2026, 12, 30, 22, 0, 0, 0, time.UTC),
	}
	h.e = NewEngine(d.Owner, func() time.Time { return h.now })
	h.e.ContainerRuntime = true
	h.reg = fleet.New(d.Owner)

	if err := d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('owner-direct', 'hash', 'owner_direct_reader') RETURNING id`).Scan(&h.account); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO host_keys (account_id, host, key_hash, created_at) VALUES ($1, $2, 'h', $3)`, h.account, h.host, h.now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (stream_id, name, client_version, last_seen, connected, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at, system_reserved)
		VALUES (gen_random_uuid(), $1, 'current', $2, true, 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', $2, '{"cpus":0,"mem":0,"disk":0}'::jsonb)`, h.host, h.now); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'example.com/runtime', 'example.com/runtime@'||$1, 'v1', $2, 'linux/amd64', '{}'::jsonb, $3, '[]'::jsonb, $4, '{}'::jsonb, $5, $4)
		ON CONFLICT DO NOTHING`, digest, strings.Repeat("c", 40), strings.Repeat("b", 64), h.now, h.host); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *directHarness) startDirectRun(cfg *DirectCodingConfig, input string) string {
	h.t.Helper()
	ctx := h.t.Context()
	wfID, err := h.e.CreateWorkflow(ctx, h.account, "Direct Coding V2", "", directTestDefinition(h.repo, cfg))
	if err != nil {
		h.t.Fatalf("CreateWorkflow: %v", err)
	}
	runID, err := h.e.StartRun(ctx, h.account, wfID, input, "")
	if err != nil {
		h.t.Fatalf("StartRun: %v", err)
	}
	sched := &scheduler.Scheduler{DB: h.d.Owner, Launch: h.e.LaunchContainer, Now: func() time.Time { return h.now }}
	if err := sched.Pass(ctx); err != nil {
		h.t.Fatalf("scheduler.Pass: %v", err)
	}
	// Complete run_container_create so the container becomes ready and starts the Go state machine.
	createCmd := h.latestCommand(hostclient.RunContainerCreateKind)
	h.finishCommand(createCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Create: &runner.CreateResult{Container: "ctr-1", Generation: 0, Base: "main"},
		},
	}, "")
	return runID
}

func (h *directHarness) latestCommand(kind string) fleet.Command {
	h.t.Helper()
	var id string
	if err := h.d.Owner.QueryRow(h.t.Context(), `SELECT id::text FROM commands WHERE host = $1 AND kind = $2 ORDER BY created_at DESC, id DESC LIMIT 1`,
		h.host, kind).Scan(&id); err != nil {
		h.t.Fatalf("latestCommand(%s): %v", kind, err)
	}
	c, err := h.reg.Command(h.t.Context(), id)
	if err != nil {
		h.t.Fatalf("reg.Command(%s): %v", id, err)
	}
	return c
}

func (h *directHarness) finishCommand(cmdID, status string, res hostclient.CommandResult, errMsg string) {
	h.t.Helper()
	h.now = h.now.Add(time.Second)
	b, _ := json.Marshal(res)
	if _, err := h.d.Owner.Exec(h.t.Context(), `UPDATE commands SET status = $2, result = $3, error = $4, finished_at = $5 WHERE id = $1`,
		cmdID, status, b, errMsg, h.now); err != nil {
		h.t.Fatalf("update command %s: %v", cmdID, err)
	}
	if err := h.e.CommandUpdated(h.t.Context(), cmdID); err != nil {
		h.t.Fatalf("CommandUpdated(%s): %v", cmdID, err)
	}
}

func (h *directHarness) runState(runID string) (status, orchID, phase string, checkRetries, reviewRound, reviewSendBacks int) {
	h.t.Helper()
	if err := h.d.Owner.QueryRow(h.t.Context(), `SELECT r.status, r.orchestrator_id, d.phase, d.check_retries, d.review_round, d.review_sendbacks
		FROM workflow_runs r JOIN workflow_direct_runs d ON d.run_id = r.id WHERE r.id = $1`, runID).
		Scan(&status, &orchID, &phase, &checkRetries, &reviewRound, &reviewSendBacks); err != nil {
		h.t.Fatalf("runState(%s): %v", runID, err)
	}
	return
}

// End-to-end low-risk flow: zero LLM orchestrator, check failure feeds back to SAME Builder,
// fresh combined Reviewer send-back re-reviews ONLY prior blockers + regressions, non-blocking
// nits go to follow-ups, low-risk sign-off auto-approves and pushes directly to merge queue.
func TestDirectCodingWorkflowLowRiskEndToEnd(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()

	runID := h.startDirectRun(nil, "Add greeting helper with unit tests")

	// Zero LLM orchestrator created!
	var wsCount int
	if err := h.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = $1`, hostclient.CreateWorkspaceKind).Scan(&wsCount); err != nil || wsCount != 0 {
		t.Fatalf("expected 0 create_workspace orchestrator commands, got %d (%v)", wsCount, err)
	}
	status, orchID, phase, _, _, _ := h.runState(runID)
	if status != Running || orchID != "" || phase != DirectPhaseBuilding {
		t.Fatalf("after start: status=%s orch=%q phase=%s", status, orchID, phase)
	}

	// Step (a): Builder commits sha1 -> deterministic check fails -> feeds truncated output back to SAME Builder.
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	base := strings.Repeat("0", 40)

	buildCmd1 := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	h.finishCommand(buildCmd1.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectTurn: &runner.DirectTurnResult{AgentID: "builder-1", Status: "idle", Head: sha1, Base: base, Ahead: 1},
		},
	}, "")

	_, _, phase, _, _, _ = h.runState(runID)
	if phase != DirectPhaseChecking {
		t.Fatalf("after builder commit: phase=%s, want %s", phase, DirectPhaseChecking)
	}
	checkCmd1 := h.latestCommand(hostclient.RunContainerDirectCheckKind)
	h.finishCommand(checkCmd1.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectCheck: &runner.DirectCheckResult{
				Head: sha1, Passed: false, FailedCheck: "lint-go",
				Feedback: "Check \"lint-go\" failed: unused var x",
				Checks:   []runner.GateOutcome{{Name: "preflight", Result: runner.GatePass, Required: true}, {Name: "lint-go", Result: runner.GateFail, Required: true, ExitCode: 1, Output: "unused var x"}},
			},
		},
	}, "")

	// Must feed back to the SAME Builder agent!
	_, _, phase, checkRetries, _, _ := h.runState(runID)
	if phase != DirectPhaseBuilding || checkRetries != 1 {
		t.Fatalf("after check fail: phase=%s retries=%d", phase, checkRetries)
	}
	buildCmd2 := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var b2Args hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(buildCmd2.Args, &b2Args)
	if b2Args.ReuseAgentID != "builder-1" || !strings.Contains(b2Args.Prompt, "unused var x") {
		t.Fatalf("expected retry on same builder-1 with failure output, got %+v", b2Args)
	}

	// Builder fixes and commits sha2 -> deterministic checks PASS!
	h.finishCommand(buildCmd2.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectTurn: &runner.DirectTurnResult{AgentID: "builder-1", Status: "idle", Head: sha2, Base: base, Ahead: 1},
		},
	}, "")
	checkCmd2 := h.latestCommand(hostclient.RunContainerDirectCheckKind)
	h.finishCommand(checkCmd2.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectCheck: &runner.DirectCheckResult{
				Head: sha2, Passed: true,
				Checks: []runner.GateOutcome{
					{Name: "preflight", Result: runner.GatePass, Required: true},
					{Name: "lint-go", Result: runner.GatePass, Required: true},
					{Name: "test-unit", Result: runner.GatePass, Required: true},
					{Name: "test-affected", Result: runner.GatePass, Required: true},
				},
			},
		},
	}, "")

	// Step (b): One fresh combined reviewer spawns (independent of builder-1) checking (i), (ii), (iii).
	_, _, phase, _, reviewRound, _ := h.runState(runID)
	if phase != DirectPhaseReviewing || reviewRound != 1 {
		t.Fatalf("after checks pass: phase=%s reviewRound=%d", phase, reviewRound)
	}
	revCmd1 := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var r1Args hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(revCmd1.Args, &r1Args)
	if r1Args.Role != runner.DirectRoleReviewer || r1Args.ReuseAgentID != "" || r1Args.ExcludeAgentID != "builder-1" {
		t.Fatalf("reviewer must be fresh and exclude builder-1: %+v", r1Args)
	}
	for _, want := range []string{"(i) Correctness", "(ii) Codebase fit", "(iii) Risk / hygiene", "FOLLOWUPS"} {
		if !strings.Contains(r1Args.Prompt, want) {
			t.Errorf("reviewer round 1 prompt missing %q", want)
		}
	}

	// Reviewer round 1 returns FAIL with 1 real blocker -> sends back to SAME builder-1.
	h.finishCommand(revCmd1.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectTurn: &runner.DirectTurnResult{
				AgentID: "reviewer-1", Status: "idle", Head: sha2, Base: base, Ahead: 1,
				Reply: "VERDICT: FAIL\nSUMMARY: Missing empty-name check.\nBLOCKERS:\n- Greeting panics when name is empty\nFOLLOWUPS:\n- Minor naming nit\n",
			},
		},
	}, "")
	_, _, phase, _, _, sendBacks := h.runState(runID)
	if phase != DirectPhaseBuilding || sendBacks != 1 {
		t.Fatalf("after review send-back: phase=%s sendBacks=%d", phase, sendBacks)
	}
	buildCmd3 := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var b3Args hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(buildCmd3.Args, &b3Args)
	if b3Args.ReuseAgentID != "builder-1" || !strings.Contains(b3Args.Prompt, "Greeting panics when name is empty") {
		t.Fatalf("review send-back must reuse builder-1 with blocker: %+v", b3Args)
	}

	// Builder fixes and commits sha3 -> checks pass -> fresh reviewer round 2 checks ONLY prior blockers + regressions.
	h.finishCommand(buildCmd3.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectTurn: &runner.DirectTurnResult{AgentID: "builder-1", Status: "idle", Head: sha3, Base: base, Ahead: 1},
		},
	}, "")
	checkCmd3 := h.latestCommand(hostclient.RunContainerDirectCheckKind)
	h.finishCommand(checkCmd3.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectCheck: &runner.DirectCheckResult{Head: sha3, Passed: true},
		},
	}, "")
	revCmd2 := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var r2Args hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(revCmd2.Args, &r2Args)
	if !strings.Contains(r2Args.Prompt, "RE-REVIEW SCOPE") || !strings.Contains(r2Args.Prompt, "Greeting panics when name is empty") {
		t.Fatalf("re-review prompt must scope strictly to prior blockers + regressions: %s", r2Args.Prompt)
	}

	// Reviewer round 2 returns PASS with non-blocking follow-up nit -> enters signoff_reading.
	h.finishCommand(revCmd2.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectTurn: &runner.DirectTurnResult{
				AgentID: "reviewer-2", Status: "idle", Head: sha3, Base: base, Ahead: 1,
				Reply: "VERDICT: PASS\nSUMMARY: Blocker fixed cleanly with regression test.\nBLOCKERS:\n- none\nFOLLOWUPS:\n- Consider extracting constant\n",
			},
		},
	}, "")
	_, _, phase, _, _, _ = h.runState(runID)
	if phase != DirectPhaseSignoffReading {
		t.Fatalf("after review pass: phase=%s, want %s", phase, DirectPhaseSignoffReading)
	}

	// Step (c): Risk sign-off reads low-risk diff -> auto-approves -> pushes to Git-proxy merge queue -> finishes!
	cpCmd := h.latestCommand(hostclient.RunContainerCheckpointKind)
	h.finishCommand(cpCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: sha3,
				Change: &signoff.Diff{
					Head:  sha3,
					Base:  base,
					Files: []signoff.File{{Path: "internal/greet/greet.go", Status: "A", Added: 20}},
					Added: "+++ b/internal/greet/greet.go\n+package greet\n+func Hello(name string) string { return name }\n",
				},
			},
		},
	}, "")

	_, _, phase, _, _, _ = h.runState(runID)
	if phase != DirectPhasePushing {
		t.Fatalf("after low-risk signoff: phase=%s, want %s", phase, DirectPhasePushing)
	}
	pushCmd := h.latestCommand(hostclient.RunContainerMergePushKind)
	var pArgs hostclient.RunContainerMergePushArgs
	_ = json.Unmarshal(pushCmd.Args, &pArgs)
	if pArgs.Sha != sha3 || pArgs.Target != "main" {
		t.Fatalf("unexpected merge push args: %+v", pArgs)
	}
	h.finishCommand(pushCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			MergePush: &runner.MergePushResult{Sha: sha3, Ref: "refs/heads/merge/main/" + runID, Pushed: true},
		},
	}, "")

	status, orchID, phase, _, _, _ = h.runState(runID)
	if status != Succeeded || orchID != "" || phase != DirectPhaseSucceeded {
		t.Fatalf("final state: status=%s orch=%q phase=%s, want succeeded", status, orchID, phase)
	}
	var transitions int
	if err := h.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_direct_transitions WHERE run_id = $1`, runID).Scan(&transitions); err != nil || transitions < 7 {
		t.Fatalf("expected full persisted transition audit trail (>=7), got %d (%v)", transitions, err)
	}
}

// High-risk change parks at 0 tokens with a decidable inline approval card (SignoffAskOf),
// and owner approval pushes directly to the merge queue without any LLM orchestrator.
func TestDirectCodingWorkflowHighRiskSignoffInlineCardAndApproval(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()

	runID := h.startDirectRun(nil, "Tighten sign-in rate limit")
	sha := strings.Repeat("4", 40)
	base := strings.Repeat("0", 40)

	// Fast-forward Builder -> Checks Pass -> Reviewer Pass.
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha, Base: base, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha, Passed: true}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r1", Status: "idle", Head: sha, Base: base, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: Solid.\n"}},
	}, "")

	// Checkpoint reports a high-risk auth file (internal/accounts/sign_in.go).
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: sha,
				Change: &signoff.Diff{
					Head:  sha,
					Base:  base,
					Files: []signoff.File{{Path: "internal/accounts/sign_in.go", Status: "M", Added: 5, Deleted: 2}},
					Added: "+++ b/internal/accounts/sign_in.go\n+// rate limit\n",
				},
			},
		},
	}, "")

	status, orchID, phase, _, _, _ := h.runState(runID)
	if status != ParkedSignoff || orchID != "" || phase != DirectPhaseParkedSignoff {
		t.Fatalf("high-risk parked state: status=%s orch=%q phase=%s", status, orchID, phase)
	}
	// Inline approval card (show_signoff) reads cleanly and is decidable!
	ask, err := h.e.SignoffAskOf(ctx, h.account, runID, 0)
	if err != nil {
		t.Fatalf("SignoffAskOf: %v", err)
	}
	if !ask.Decidable() || ask.Kind != SignoffParked || ask.Review == nil || ask.Review.Decision != reviewHuman {
		t.Fatalf("unexpected inline signoff card: %+v", ask)
	}
	// Zero active commands while parked (0 tokens).
	var activeCmd *string
	_ = h.d.Owner.QueryRow(ctx, `SELECT active_command_id::text FROM workflow_direct_runs WHERE run_id = $1`, runID).Scan(&activeCmd)
	if activeCmd != nil {
		t.Fatalf("parked container must have nil active_command_id, got %q", *activeCmd)
	}

	// Owner approves sign-off -> Go pushes straight to merge queue with ZERO LLM orchestrator tokens!
	if err := h.e.ReplyFromBrowser(ctx, h.account, runID, "Approved", true); err != nil {
		t.Fatalf("ReplyFromBrowser approve: %v", err)
	}
	status, _, phase, _, _, _ = h.runState(runID)
	if status != Running || phase != DirectPhasePushing {
		t.Fatalf("after approve: status=%s phase=%s, want running/pushing", status, phase)
	}
	// land_approvals must record the exact approved commit SHA so MergeGate's checkSignoffStands passes.
	var approvedSHA string
	if err := h.d.Owner.QueryRow(ctx, `SELECT sha FROM land_approvals WHERE run_id = $1`, runID).Scan(&approvedSHA); err != nil || approvedSHA != sha {
		t.Fatalf("land_approvals.sha = %q (%v), want %s", approvedSHA, err, sha)
	}
	pushCmd := h.latestCommand(hostclient.RunContainerMergePushKind)
	h.finishCommand(pushCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{MergePush: &runner.MergePushResult{Sha: sha, Ref: "refs/heads/merge/main/" + runID, Pushed: true}},
	}, "")
	status, _, phase, _, _, _ = h.runState(runID)
	if status != Succeeded || phase != DirectPhaseSucceeded {
		t.Fatalf("after merge push: status=%s phase=%s", status, phase)
	}
}

// High-risk sign-off feedback (approve=false) resumes the SAME Builder, and when the revised
// commit is low-risk it auto-approves cleanly with signoff_changes recording the NEW commit SHA.
func TestDirectCodingWorkflowSignoffFeedbackAndBuilderRecovery(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()

	runID := h.startDirectRun(nil, "Adjust greeting")
	sha1 := strings.Repeat("d", 40)
	sha2 := strings.Repeat("e", 40)
	base := strings.Repeat("0", 40)

	// Builder commits sha1 -> checks pass -> reviewer passes -> high-risk signoff parks.
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha1, Base: base, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha1, Passed: true}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r1", Status: "idle", Head: sha1, Base: base, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: OK\n"}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: sha1,
				Change: &signoff.Diff{
					Head:  sha1,
					Base:  base,
					Files: []signoff.File{{Path: "internal/accounts/sign_in.go", Status: "M", Added: 2}},
				},
			},
		},
	}, "")

	// Owner sends feedback without approving -> resumes SAME builder b1.
	if err := h.e.ReplyFromBrowser(ctx, h.account, runID, "Move this out of accounts into greet", false); err != nil {
		t.Fatalf("ReplyFromBrowser feedback: %v", err)
	}
	bCmd := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var bArgs hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(bCmd.Args, &bArgs)
	if bArgs.ReuseAgentID != "b1" {
		t.Fatalf("feedback must reuse builder b1, got %q", bArgs.ReuseAgentID)
	}
	// Simulate daemon reporting "Agent not found" on b1 -> retry clears BuilderAgentID to spawn fresh builder.
	h.finishCommand(bCmd.ID, hostclient.CommandFailed, hostclient.CommandResult{}, "send message to builder b1: Request failed: Agent not found: b1")
	bRetry := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	var bRetryArgs hostclient.RunContainerDirectTurnArgs
	_ = json.Unmarshal(bRetry.Args, &bRetryArgs)
	if bRetryArgs.ReuseAgentID != "" {
		t.Fatalf("Agent not found retry must clear ReuseAgentID, got %q", bRetryArgs.ReuseAgentID)
	}

	// Fresh builder b2 commits low-risk sha2 -> checks pass -> reviewer passes -> auto signoff!
	h.finishCommand(bRetry.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b2", Status: "idle", Head: sha2, Base: base, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha2, Passed: true}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r2", Status: "idle", Head: sha2, Base: base, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: Clean\n"}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: sha2,
				Change: &signoff.Diff{
					Head:  sha2,
					Base:  base,
					Files: []signoff.File{{Path: "internal/greet/greet.go", Status: "A", Added: 10}},
				},
			},
		},
	}, "")

	var approvedSHA string
	if err := h.d.Owner.QueryRow(ctx, `SELECT sha FROM land_approvals WHERE run_id = $1`, runID).Scan(&approvedSHA); err != nil || approvedSHA != sha2 {
		t.Fatalf("land_approvals.sha after low-risk revision = %q (%v), want %s", approvedSHA, err, sha2)
	}
}

// Hard caps: check retry cap, review send-back cap, reviewer independence, and per-step token cap.
func TestDirectCodingWorkflowCapsAndIndependence(t *testing.T) {
	t.Parallel()
	t.Run("check retry cap exhausted", func(t *testing.T) {
		t.Parallel()
		h := newDirectHarness(t)
		runID := h.startDirectRun(&DirectCodingConfig{MaxCheckRetries: 2}, "Fix bug")
		sha := strings.Repeat("5", 40)
		base := strings.Repeat("0", 40)

		for attempt := 0; attempt <= 2; attempt++ {
			h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha, Base: base, Ahead: 1}},
			}, "")
			h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha, Passed: false, FailedCheck: "test-unit", Feedback: "FAIL TestX"}},
			}, "")
		}
		status, _, phase, retries, _, _ := h.runState(runID)
		if status != Failed || phase != DirectPhaseFailed || retries != 2 {
			t.Fatalf("expected failed at retry cap 2, got status=%s phase=%s retries=%d", status, phase, retries)
		}
	})

	t.Run("review send-back cap exhausted", func(t *testing.T) {
		t.Parallel()
		h := newDirectHarness(t)
		runID := h.startDirectRun(&DirectCodingConfig{MaxReviewSendBacks: 1}, "Fix bug")
		sha := strings.Repeat("6", 40)
		base := strings.Repeat("0", 40)

		for round := 0; round <= 1; round++ {
			h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha, Base: base, Ahead: 1}},
			}, "")
			h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha, Passed: true}},
			}, "")
			h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
				RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r-" + string(rune('1'+round)), Status: "idle", Head: sha, Base: base, Ahead: 1, Reply: "VERDICT: FAIL\nBLOCKERS:\n- Still broken\n"}},
			}, "")
		}
		status, _, phase, _, _, sendBacks := h.runState(runID)
		if status != Failed || phase != DirectPhaseFailed || sendBacks != 1 {
			t.Fatalf("expected failed at sendback cap 1, got status=%s phase=%s sendBacks=%d", status, phase, sendBacks)
		}
	})

	t.Run("per-step token cap enforced", func(t *testing.T) {
		t.Parallel()
		h := newDirectHarness(t)
		runID := h.startDirectRun(&DirectCodingConfig{BuildTokenCap: 5_000_000}, "Big refactor")
		// Record gateway token usage exceeding 5M for the builder step.
		if _, err := h.d.Owner.Exec(t.Context(), `INSERT INTO gateway_requests (account_id, run_id, host, provider, model, path, status, input_tokens, output_tokens, started_at)
			VALUES ($1, $2, $3, 'claude', 'claude-opus-5-6', '/v1/messages', 200, 4000000, 1500000, $4)`, h.account, runID, h.host, h.now); err != nil {
			t.Fatal(err)
		}
		sha := strings.Repeat("7", 40)
		base := strings.Repeat("0", 40)
		h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha, Base: base, Ahead: 1}},
		}, "")
		status, _, phase, _, _, _ := h.runState(runID)
		if status != Failed || phase != DirectPhaseFailed {
			t.Fatalf("expected failed on builder token cap, got status=%s phase=%s", status, phase)
		}
	})

	t.Run("reviewer independence enforced fail-closed", func(t *testing.T) {
		t.Parallel()
		h := newDirectHarness(t)
		runID := h.startDirectRun(nil, "Feature")
		sha := strings.Repeat("a", 40)
		base := strings.Repeat("0", 40)
		h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "same-agent", Status: "idle", Head: sha, Base: base, Ahead: 1}},
		}, "")
		h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha, Passed: true}},
		}, "")
		// Runner reports same-agent as reviewer -> must fail closed!
		h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "same-agent", Status: "idle", Head: sha, Base: base, Ahead: 1, Reply: "VERDICT: PASS\n"}},
		}, "")
		status, _, phase, _, _, _ := h.runState(runID)
		if status != Failed || phase != DirectPhaseFailed {
			t.Fatalf("expected failed on non-independent reviewer, got status=%s phase=%s", status, phase)
		}
	})
}

// Active Builder/Reviewer in a direct V2 run must NEVER be woken or interrupted by unrelated main lands,
// and ReconcileDirectRuns recovers persisted transitions cleanly after a simulated server restart.
func TestDirectCodingWorkflowNoSiblingWakeAndRestartReconcile(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()

	runID := h.startDirectRun(nil, "Independent feature")
	sha := strings.Repeat("8", 40)
	base := strings.Repeat("0", 40)

	// Simulate an unrelated sibling run landing on main while Builder is active.
	told, _, err := h.e.tellSiblings(ctx, landNotice{
		account: h.account,
		runID:   "99999999-9999-4999-8999-999999999999",
		host:    h.host,
		repo:    h.repo,
		title:   "Sibling land",
		base:    base,
		landed:  strings.Repeat("9", 40),
		files:   3,
		renamed: []string{"old.go → new.go"},
	})
	if err != nil {
		t.Fatalf("tellSiblings: %v", err)
	}
	if told != 0 {
		t.Fatalf("sibling land woke %d direct run(s), want 0", told)
	}
	var msgCmds int
	_ = h.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = $1`, hostclient.SendMessageKind).Scan(&msgCmds)
	if msgCmds != 0 {
		t.Fatalf("expected 0 send_message interruptions to direct run, got %d", msgCmds)
	}

	// Simulate server restart: complete Builder turn + Check directly in Postgres WITHOUT calling CommandUpdated,
	// then call ReconcileDirectRuns to prove restart durability!
	buildCmd := h.latestCommand(hostclient.RunContainerDirectTurnKind)
	turnRes, _ := json.Marshal(hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b1", Status: "idle", Head: sha, Base: base, Ahead: 1}},
	})
	if _, err := h.d.Owner.Exec(ctx, `UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, buildCmd.ID, turnRes, h.now); err != nil {
		t.Fatal(err)
	}
	if err := h.e.ReconcileDirectRuns(ctx); err != nil {
		t.Fatalf("ReconcileDirectRuns: %v", err)
	}
	_, _, phase, _, _, _ := h.runState(runID)
	if phase != DirectPhaseChecking {
		t.Fatalf("after restart reconcile: phase=%s, want %s", phase, DirectPhaseChecking)
	}
}

// Live integration test exercising Slice 4b's low-risk and post-approval high-risk push paths
// directly through Slice 3a's real MergeGate + gitproxy.Server over HTTP with real git push.
func TestDirectCodingWorkflowLiveMergeGateAndGitProxy(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()
	h.e.SecretBox = releaseBox(t)

	// Record a live push-capable gateway heartbeat so container creation populates merge_target = 'main'.
	if _, err := h.d.Owner.Exec(ctx, `INSERT INTO gateway_heartbeats (instance, version, started_at, last_seen_at, takes_pushes)
		VALUES ('gw-direct-test', 'v1', $1, $1, true)`, h.now); err != nil {
		t.Fatalf("insert gateway_heartbeats: %v", err)
	}

	dir := t.TempDir()
	githubRepo := filepath.Join(dir, "github.git")
	checkout := filepath.Join(dir, "checkout")
	cache := filepath.Join(dir, "proxy-cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(wd string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = wd
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
			"LC_ALL=C",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	mustGit := func(wd string, args ...string) string {
		t.Helper()
		out, err := runGit(wd, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}

	mustGit(dir, "init", "-q", "--bare", "--initial-branch=main", githubRepo)
	mustGit(dir, "clone", "-q", githubRepo, checkout)
	mustGit(checkout, "checkout", "-q", "-B", "main")
	if err := os.WriteFile(filepath.Join(checkout, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(checkout, "add", "-A")
	mustGit(checkout, "commit", "-q", "-m", "init")
	baseSHA := mustGit(checkout, "rev-parse", "HEAD")
	mustGit(checkout, "push", "-q", "origin", "main")
	githubBefore := mustGit(githubRepo, "for-each-ref")

	commitOnMain := func(branch, relPath, content string) string {
		t.Helper()
		mustGit(checkout, "checkout", "-q", "-B", branch, baseSHA)
		full := filepath.Join(checkout, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		mustGit(checkout, "add", "-A")
		mustGit(checkout, "commit", "-q", "-m", "update "+relPath)
		return mustGit(checkout, "rev-parse", "HEAD")
	}

	lowRiskSHA := commitOnMain("low-risk", "internal/greet/hello.go", "package greet\nfunc Hello() string { return \"hi\" }\n")
	unreviewedSHA := commitOnMain("unreviewed", "internal/greet/unreviewed.go", "package greet\nfunc Nope() {}\n")
	highRiskSHA := commitOnMain("high-risk", "internal/accounts/sign_in.go", "package accounts\n// rate limit\n")

	repoKey, err := landRepoKey(h.repo)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &gitproxy.Server{Dir: cache, Rules: MergeGate{E: h.e}, Logf: t.Logf}
	from := gitproxy.Remote{URL: "file://" + githubRepo}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{run}/info/refs", func(w http.ResponseWriter, r *http.Request) {
		proxy.Refs(w, r, h.account, r.PathValue("run"), repoKey, from)
	})
	mux.HandleFunc("POST /{run}/git-receive-pack", func(w http.ResponseWriter, r *http.Request) {
		proxy.Receive(w, r, h.account, r.PathValue("run"), repoKey, from)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// 1. Low-risk path: auto sign-off -> real git push through gitproxy + MergeGate -> merge_branches waiting -> run succeeded.
	lowRun := h.startDirectRun(nil, "Add greeting helper")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b-low", Status: "idle", Head: lowRiskSHA, Base: baseSHA, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectCheck: &runner.DirectCheckResult{
				Head: lowRiskSHA, Passed: true,
				Checks: []runner.GateOutcome{
					{Name: "preflight", Result: runner.GatePass, Required: true},
					{Name: "test-unit", Result: runner.GatePass, Required: true},
				},
			},
		},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r-low", Status: "idle", Head: lowRiskSHA, Base: baseSHA, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: Clean.\n"}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: lowRiskSHA,
				Change: &signoff.Diff{
					Head:  lowRiskSHA,
					Base:  baseSHA,
					Files: []signoff.File{{Path: "internal/greet/hello.go", Status: "A", Added: 2}},
				},
			},
		},
	}, "")

	pushCmd := h.latestCommand(hostclient.RunContainerMergePushKind)
	var pArgs hostclient.RunContainerMergePushArgs
	if err := json.Unmarshal(pushCmd.Args, &pArgs); err != nil {
		t.Fatal(err)
	}
	if pArgs.Sha != lowRiskSHA || pArgs.Target != "main" {
		t.Fatalf("low-risk push args = %+v, want sha=%s target=main", pArgs, lowRiskSHA)
	}
	lowRef, err := runner.DirectMergeRef(pArgs.Target, lowRun)
	if err != nil {
		t.Fatal(err)
	}
	// Fail closed: pushing an unreviewed commit for lowRun must be refused by MergeGate.
	if out, err := runGit(checkout, "-c", "credential.interactive=never", "push", srv.URL+"/"+lowRun, unreviewedSHA+":"+lowRef); err == nil {
		t.Fatalf("expected unreviewed SHA push to be refused by MergeGate, got success: %s", out)
	}
	// Pushing the verified, auto-approved commit succeeds through gitproxy -> MergeGate.Accept!
	if out, err := runGit(checkout, "-c", "credential.interactive=never", "push", srv.URL+"/"+lowRun, lowRiskSHA+":"+lowRef); err != nil {
		t.Fatalf("low-risk live gitproxy push failed: %v\n%s", err, out)
	}
	var mbState, mbSHA string
	var bundleBytes int
	if err := h.d.Owner.QueryRow(ctx, `SELECT b.state, b.sha, u.bytes FROM merge_branches b JOIN merge_bundles u ON u.branch_id = b.id WHERE b.run_id = $1`, lowRun).Scan(&mbState, &mbSHA, &bundleBytes); err != nil {
		t.Fatalf("query merge_branches/merge_bundles for lowRun: %v", err)
	}
	if mbState != mergeWaiting || mbSHA != lowRiskSHA || bundleBytes <= 0 {
		t.Fatalf("lowRun merge_branches = (%s, %s, %d bytes), want (waiting, %s, >0)", mbState, mbSHA, bundleBytes, lowRiskSHA)
	}
	h.finishCommand(pushCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{MergePush: &runner.MergePushResult{Sha: lowRiskSHA, Ref: lowRef, Pushed: true}},
	}, "")
	if status, orch, phase, _, _, _ := h.runState(lowRun); status != Succeeded || orch != "" || phase != DirectPhaseSucceeded {
		t.Fatalf("lowRun final state = (%s, %q, %s), want (succeeded, \"\", succeeded)", status, orch, phase)
	}

	// 2. High-risk path: parked at 0 tokens -> push refused before approval -> owner approves -> live gitproxy push succeeds!
	highRun := h.startDirectRun(nil, "Tighten sign-in rate limit")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b-high", Status: "idle", Head: highRiskSHA, Base: baseSHA, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			DirectCheck: &runner.DirectCheckResult{
				Head: highRiskSHA, Passed: true,
				Checks: []runner.GateOutcome{{Name: "test-unit", Result: runner.GatePass, Required: true}},
			},
		},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r-high", Status: "idle", Head: highRiskSHA, Base: baseSHA, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: Verified.\n"}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head: highRiskSHA,
				Change: &signoff.Diff{
					Head:  highRiskSHA,
					Base:  baseSHA,
					Files: []signoff.File{{Path: "internal/accounts/sign_in.go", Status: "M", Added: 2}},
				},
			},
		},
	}, "")

	highRef, err := runner.DirectMergeRef("main", highRun)
	if err != nil {
		t.Fatal(err)
	}
	// Fail closed: before human approval, MergeGate refuses any push for highRun!
	if out, err := runGit(checkout, "-c", "credential.interactive=never", "push", srv.URL+"/"+highRun, highRiskSHA+":"+highRef); err == nil {
		t.Fatalf("expected parked high-risk push before approval to be refused, got success: %s", out)
	}
	// Owner approves inline card -> Go transitions directly to pushing (land step) -> live gitproxy push succeeds!
	if err := h.e.ReplyFromBrowser(ctx, h.account, highRun, "Approved", true); err != nil {
		t.Fatalf("ReplyFromBrowser approve highRun: %v", err)
	}
	highPushCmd := h.latestCommand(hostclient.RunContainerMergePushKind)
	if out, err := runGit(checkout, "-c", "credential.interactive=never", "push", srv.URL+"/"+highRun, highRiskSHA+":"+highRef); err != nil {
		t.Fatalf("high-risk post-approval live gitproxy push failed: %v\n%s", err, out)
	}
	if err := h.d.Owner.QueryRow(ctx, `SELECT b.state, b.sha, u.bytes FROM merge_branches b JOIN merge_bundles u ON u.branch_id = b.id WHERE b.run_id = $1`, highRun).Scan(&mbState, &mbSHA, &bundleBytes); err != nil {
		t.Fatalf("query merge_branches/merge_bundles for highRun: %v", err)
	}
	if mbState != mergeWaiting || mbSHA != highRiskSHA || bundleBytes <= 0 {
		t.Fatalf("highRun merge_branches = (%s, %s, %d bytes), want (waiting, %s, >0)", mbState, mbSHA, bundleBytes, highRiskSHA)
	}
	h.finishCommand(highPushCmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{MergePush: &runner.MergePushResult{Sha: highRiskSHA, Ref: highRef, Pushed: true}},
	}, "")
	if status, orch, phase, _, _, _ := h.runState(highRun); status != Succeeded || orch != "" || phase != DirectPhaseSucceeded {
		t.Fatalf("highRun final state = (%s, %q, %s), want (succeeded, \"\", succeeded)", status, orch, phase)
	}

	// Neither push ever touched the upstream GitHub bare repo directly!
	if after := mustGit(githubRepo, "for-each-ref"); after != githubBefore {
		t.Fatalf("upstream repo refs changed directly:\nbefore:\n%s\nafter:\n%s", githubBefore, after)
	}
}

// Custom step IDs (not "build"/"review") must record step indices and gate attestations on the
// KindStep/KindGate steps (never falling back to land), approval with a sign-off hold must fail
// closed, and applyDirectStepTokenCap must never raise a tighter workflow_runs.token_cap_tokens
// or clear cap_exceeded_at unless raising the credential cap.
func TestDirectCodingWorkflowCustomStepIDsAndHoldRefusalAndTokenCapClamp(t *testing.T) {
	t.Parallel()
	h := newDirectHarness(t)
	ctx := t.Context()

	if _, err := h.d.Owner.Exec(ctx, `INSERT INTO gateway_heartbeats (instance, version, started_at, last_seen_at, takes_pushes)
		VALUES ('gw-custom-test', 'v1', $1, $1, true)`, h.now); err != nil {
		t.Fatalf("insert gateway_heartbeats: %v", err)
	}

	def := directTestDefinition(h.repo, nil)
	def.Steps = []Step{
		{ID: "implement", Kind: KindStep, Title: "Implement", Instructions: "build"},
		{ID: "verify", Kind: KindGate, Title: "Verify", Instructions: "review"},
		{ID: "approve", Kind: KindSignoff, Title: "Approve", Instructions: "signoff"},
		{ID: LandStepID, Kind: KindStep, Title: "Merge", Instructions: "land"},
	}
	wfID, err := h.e.CreateWorkflow(ctx, h.account, "Custom Direct V2", "", def)
	if err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	runID, err := h.e.StartRun(ctx, h.account, wfID, "Custom step IDs task", "")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	sched := &scheduler.Scheduler{DB: h.d.Owner, Launch: h.e.LaunchContainer, Now: func() time.Time { return h.now }}
	if err := sched.Pass(ctx); err != nil {
		t.Fatalf("scheduler.Pass: %v", err)
	}
	h.finishCommand(h.latestCommand(hostclient.RunContainerCreateKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{Create: &runner.CreateResult{Container: "ctr-custom", Generation: 0, Base: "main"}},
	}, "")

	// During building, workflow_runs.step must be 0 ("implement"), NOT 3 ("land")!
	var step int
	if err := h.d.Owner.QueryRow(ctx, `SELECT step FROM workflow_runs WHERE id = $1`, runID).Scan(&step); err != nil || step != 0 {
		t.Fatalf("step while building = %d (%v), want 0", step, err)
	}

	// Token cap clamp: tighter workflow_runs.token_cap_tokens (2M) must never be raised to 40M,
	// and cap_exceeded_at must NOT be cleared unless the active cap actually increases.
	var credID string
	if err := h.d.Owner.QueryRow(ctx, `INSERT INTO run_credentials (account_id, run_id, host, container_id, generation, token_hash, created_at, hard_expires_at)
		VALUES ($1, $2, $3, 'ctr-custom', 0, $4, $5, $6) RETURNING id::text`,
		h.account, runID, h.host, bytes.Repeat([]byte{0x0c}, 32), h.now, h.now.Add(time.Hour)).Scan(&credID); err != nil {
		t.Fatalf("insert run_credentials: %v", err)
	}
	if _, err := h.d.Owner.Exec(ctx, `INSERT INTO derived_credentials (account_id, run_credential_id, kind, host, token_hash, delivery, cap_tokens, cap_source, cap_exceeded_at)
		VALUES ($1, $2, 'gateway', $3, $4, 'proxy', 2000000, 'requested', $5)`,
		h.account, credID, h.host, bytes.Repeat([]byte{0x0d}, 32), h.now); err != nil {
		t.Fatalf("insert derived_credentials: %v", err)
	}
	if _, err := h.d.Owner.Exec(ctx, `UPDATE workflow_runs SET token_cap_tokens = 2000000 WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, h.d.Owner, func(tx pgx.Tx) error {
		return applyDirectStepTokenCap(ctx, tx, runID, 0, DefaultDirectBuildTokenCap)
	}); err != nil {
		t.Fatalf("applyDirectStepTokenCap (clamped): %v", err)
	}
	var gotCap int64
	var exceededAt *time.Time
	if err := h.d.Owner.QueryRow(ctx, `SELECT cap_tokens, cap_exceeded_at FROM derived_credentials WHERE run_credential_id = $1`, credID).Scan(&gotCap, &exceededAt); err != nil {
		t.Fatal(err)
	}
	if gotCap != 2_000_000 || exceededAt == nil {
		t.Fatalf("clamped cap = (%d, exceeded=%v), want (2000000, non-nil)", gotCap, exceededAt)
	}
	// Raising workflow_runs.token_cap_tokens to 10M still clamps below 40M and clears cap_exceeded_at.
	if _, err := h.d.Owner.Exec(ctx, `UPDATE workflow_runs SET token_cap_tokens = 10000000 WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, h.d.Owner, func(tx pgx.Tx) error {
		return applyDirectStepTokenCap(ctx, tx, runID, 0, DefaultDirectBuildTokenCap)
	}); err != nil {
		t.Fatalf("applyDirectStepTokenCap (raised): %v", err)
	}
	if err := h.d.Owner.QueryRow(ctx, `SELECT cap_tokens, cap_exceeded_at FROM derived_credentials WHERE run_credential_id = $1`, credID).Scan(&gotCap, &exceededAt); err != nil {
		t.Fatal(err)
	}
	if gotCap != 10_000_000 || exceededAt != nil {
		t.Fatalf("raised clamped cap = (%d, exceeded=%v), want (10000000, nil)", gotCap, exceededAt)
	}

	// Progress through build -> checks -> review -> high-risk signoff.
	sha := strings.Repeat("f", 40)
	base := strings.Repeat("0", 40)
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "b-custom", Status: "idle", Head: sha, Base: base, Ahead: 1}},
	}, "")
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectCheckKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectCheck: &runner.DirectCheckResult{Head: sha, Passed: true, Checks: []runner.GateOutcome{{Name: "test-unit", Result: runner.GatePass, Required: true}}}},
	}, "")
	if err := h.d.Owner.QueryRow(ctx, `SELECT step FROM workflow_runs WHERE id = $1`, runID).Scan(&step); err != nil || step != 1 {
		t.Fatalf("step while reviewing = %d (%v), want 1 (KindGate)", step, err)
	}
	h.finishCommand(h.latestCommand(hostclient.RunContainerDirectTurnKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{DirectTurn: &runner.DirectTurnResult{AgentID: "r-custom", Status: "idle", Head: sha, Base: base, Ahead: 1, Reply: "VERDICT: PASS\nSUMMARY: Clean.\n"}},
	}, "")
	// Both check and review gate_attestations must be recorded on step 1 ("verify", KindGate).
	var badSteps int
	if err := h.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND step <> 1`, runID).Scan(&badSteps); err != nil || badSteps != 0 {
		t.Fatalf("expected all gate_attestations on step 1, found %d on other steps (%v)", badSteps, err)
	}
	h.finishCommand(h.latestCommand(hostclient.RunContainerCheckpointKind).ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Checkpoint: &runner.CheckpointResult{
				Head:   sha,
				Change: &signoff.Diff{Head: sha, Base: base, Files: []signoff.File{{Path: "internal/accounts/sign_in.go", Status: "M", Added: 2}}},
			},
		},
	}, "")

	// Approval with a sign-off hold must fail closed and NOT enqueue MergePush.
	holdCtx := WithSignoffHold(ctx, "hold until "+runID[:8]+" lands")
	if err := h.e.ReplyFromBrowser(holdCtx, h.account, runID, "Approved", true); err == nil {
		t.Fatal("expected ReplyFromBrowser with sign-off hold to fail closed")
	}
	if status, _, phase, _, _, _ := h.runState(runID); status != ParkedSignoff || phase != DirectPhaseParkedSignoff {
		t.Fatalf("after refused hold: status=%s phase=%s, want parked_signoff", status, phase)
	}
	var pushCmds int
	_ = h.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = $1 AND args->>'runId' = $2`, hostclient.RunContainerMergePushKind, runID).Scan(&pushCmds)
	if pushCmds != 0 {
		t.Fatalf("refused hold enqueued %d merge push commands, want 0", pushCmds)
	}

	// Plain approval succeeds and MergeGate.Check passes on the custom-step-ID run!
	if err := h.e.ReplyFromBrowser(ctx, h.account, runID, "Approved", true); err != nil {
		t.Fatalf("ReplyFromBrowser approve: %v", err)
	}
	repoKey, err := landRepoKey(h.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := (MergeGate{E: h.e}).Check(ctx, gitproxy.Push{
		Account: h.account, Run: runID, Repo: repoKey, Ref: "refs/heads/merge/main/" + runID, SHA: sha, RefsCount: 1,
	}); err != nil {
		t.Fatalf("MergeGate.Check on custom-step-ID direct run failed: %v", err)
	}
}
