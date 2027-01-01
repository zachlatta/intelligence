package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

// V2 run container commands (README, Run containers). A host runs them only with its runner on
// (HOST_RUNNER=on); any other host refuses them. Nothing in V1 enqueues them.
const (
	RunContainerCreateKind     = "run_container_create"
	RunContainerExecKind       = "run_container_exec"
	RunContainerCheckpointKind = "run_container_checkpoint"
	RunContainerRemoveKind     = "run_container_remove"
	// RunContainerGateKind runs the checks the run's repository declares (.intelligence/gates.yaml)
	// at one commit, in its container on a scratch checkout of it; the server keeps the outcomes as
	// that commit's gate attestations. It may run as long as the command lives.
	RunContainerGateKind = "run_container_gate"
	// RunContainerLandKind lands a run's commit while the server holds its repository's land lease:
	// rebase on the base branch, recheck, public checks on the rebased range, push. It may run as
	// long as the command lives.
	RunContainerLandKind = "run_container_land"
	// RunContainerVerifyKind verifies the deploy of a landed commit: it waits for the deploy to
	// report it, runs the smoke checks, and under auto_revert leaves a revert commit. It may run as
	// long as the command lives.
	RunContainerVerifyKind = "run_container_verify"
	// RunContainerTrainKind executes a V2 merge queue release train inside an ephemeral fenced
	// container: Phase 1 prepares, checks and bisects with read-only git access; Phase 2 acquires
	// the land lease and pushes with --force-with-lease. It may run as long as the command lives.
	RunContainerTrainKind = "run_container_train"
	// RunContainerDirectTurnKind runs one Builder or fresh Reviewer turn in a direct (no-orchestrator)
	// V2 coding workflow and waits in Go until the agent finishes its turn.
	RunContainerDirectTurnKind = "run_container_direct_turn"
	// RunContainerDirectCheckKind runs deterministic checks (preflight, lint-go, test-unit,
	// test-affected) at one commit in a clean scratch worktree inside the run container.
	RunContainerDirectCheckKind = "run_container_direct_check"
	// RunContainerMergePushKind pushes an approved, verified commit to the container's Git proxy
	// merge queue ref (refs/heads/merge/<target>/<runId>).
	RunContainerMergePushKind = "run_container_merge_push"
)

// RunContainers runs a host's V2 run containers (runner.Manager).
type RunContainers interface {
	Create(ctx context.Context, spec runner.CreateSpec) (runner.CreateResult, error)
	Exec(ctx context.Context, runID string, argv []string) (runner.ExecResult, error)
	Checkpoint(ctx context.Context, runID, reason string, step *int) (runner.CheckpointResult, error)
	Remove(ctx context.Context, runID string, collect bool) (runner.RemoveResult, error)
	RemoveCommand(ctx context.Context, req runner.RemoveRequest) (runner.RemoveResult, error)
	// Gate runs the run's declared checks at sha, tracked under cmdID.
	Gate(ctx context.Context, runID, cmdID, sha string, reviewed, passed []string) (runner.GateResult, error)
	// Land lands q.Sha, rechecking unless its rebased tree is q.Attested's, at most once per
	// request (runner.LandReceipt).
	Land(ctx context.Context, q runner.LandRequest) (runner.LandResult, error)
	// Verify verifies the deploy of the landed commit sha, which landed on base, tracked under cmdID.
	Verify(ctx context.Context, runID, cmdID, sha, base string) (runner.VerifyResult, error)
	// Paseo is the run's own Paseo daemon, over the socket its container serves.
	Paseo(ctx context.Context, runID string) (*paseo.Client, error)
	// RunWorkDir is the host directory mounted at runner.WorkDir in the run's container.
	RunWorkDir(runID string) (string, error)
}

// TrainContainers is the optional interface a host with its runner on (runner.Manager) implements
// to execute V2 container merge queue trains (mirroring BotContainers so existing mocks stay valid).
type TrainContainers interface {
	Train(ctx context.Context, cmdID string, attempt int, args ContainerTrainArgs) (ContainerTrainResult, error)
}

var _ TrainContainers = (*runner.Manager)(nil)

// DirectRunContainers is the optional interface a host with its runner on (runner.Manager)
// implements for direct (orchestrator-free) V2 coding workflow operations.
type DirectRunContainers interface {
	DirectTurn(ctx context.Context, spec runner.DirectTurnSpec) (runner.DirectTurnResult, error)
	DirectCheck(ctx context.Context, spec runner.DirectCheckSpec) (runner.DirectCheckResult, error)
	MergePush(ctx context.Context, spec runner.MergePushSpec) (runner.MergePushResult, error)
}

var _ DirectRunContainers = (*runner.Manager)(nil)

// ContainerTrainArgs, ContainerTrainItem, ContainerTrainItemResult and ContainerTrainResult alias
// runner's canonical container train command payload and result types.
type (
	ContainerTrainArgs       = runner.ContainerTrainArgs
	ContainerTrainItem       = runner.ContainerTrainItem
	ContainerTrainItemResult = runner.ContainerTrainItemResult
	ContainerTrainResult     = runner.ContainerTrainResult
)

// RunContainerCreateArgs starts a run's container at Generation, replacing any older one on this
// host, and restores its latest checkpoint into a new checkout.
type RunContainerCreateArgs struct {
	RunID        string   `json:"runId"`
	Generation   int      `json:"generation"`
	Image        string   `json:"image"`
	Repo         string   `json:"repo"`
	Branch       string   `json:"branch"`
	Base         string   `json:"base,omitempty"`
	CPUs         float64  `json:"cpus,omitempty"`
	MemoryMB     int      `json:"memoryMb,omitempty"`
	PidsLimit    int      `json:"pidsLimit,omitempty"`
	Providers    []string `json:"providers,omitempty"`
	Routes       []string `json:"routes,omitempty"`
	CapTokens    int64    `json:"capTokens,omitempty"`
	NoPaseo      bool     `json:"noPaseo,omitempty"`
	NoRestore    bool     `json:"noRestore,omitempty"`
	TTLSeconds   int64    `json:"ttlSeconds,omitempty"`
	AfterCommand *string  `json:"afterCommand,omitempty"`
	// ClaudeModels are the Claude models the account's permanent hosts offer, for the container's
	// Paseo to offer too. Sent only to a host that knows the field (fleet.ContainerClaudeModels).
	ClaudeModels []Model `json:"claudeModels,omitempty"`
}

func (a RunContainerCreateArgs) spec() runner.CreateSpec {
	return runner.CreateSpec{RunID: a.RunID, Generation: a.Generation, Image: a.Image, Repo: a.Repo, Branch: a.Branch, Base: a.Base,
		CPUs: a.CPUs, MemoryMB: a.MemoryMB, PidsLimit: a.PidsLimit, Providers: a.Providers, Routes: a.Routes, CapTokens: a.CapTokens,
		NoPaseo: a.NoPaseo, NoRestore: a.NoRestore, TTL: time.Duration(a.TTLSeconds) * time.Second,
		ClaudeModels: PaseoModels(a.ClaudeModels)}
}

// RunContainerExecArgs runs Argv in the run's container, as the run user, from /work.
type RunContainerExecArgs struct {
	RunID string   `json:"runId"`
	Argv  []string `json:"argv"`
}

// RunContainerCheckpointArgs checkpoints the run's checkout to object storage, for Reason (the
// move: next, back, skip, done; or manual) at Step.
type RunContainerCheckpointArgs struct {
	RunID  string `json:"runId"`
	Reason string `json:"reason"`
	Step   *int   `json:"step,omitempty"`
}

// RunContainerRemoveArgs removes the run's container, its credential, network and directory;
// with Collect, after a last checkpoint. When Abandoned is true (or ContainerID/Generation are
// set), the removal is strictly scoped to that container and generation so a delayed or duplicate
// cleanup never touches a replacement; legacy clients reject these unknown fields and fail closed.
type RunContainerRemoveArgs struct {
	RunID       string `json:"runId"`
	Collect     bool   `json:"collect,omitempty"`
	ContainerID string `json:"containerId,omitempty"`
	Generation  *int   `json:"generation,omitempty"`
	Abandoned   bool   `json:"abandoned,omitempty"`
}

// RunContainerGateArgs runs the run's checks at Sha, for gate Step.
type RunContainerGateArgs struct {
	RunID string `json:"runId"`
	Sha   string `json:"sha"`
	Step  int    `json:"step"`
	// Reviewed is the run's other commits its gates reviewed or its sign-offs decided on: the
	// result says which of them Sha is an ordinary rebase of.
	Reviewed []string `json:"reviewed,omitempty"`
	// Passed is the commands of the checks that passed at Sha before, which don't run again there.
	Passed []string `json:"passed,omitempty"`
}

// RunContainerLandArgs lands the run's commit Sha under land request RequestID; Attested is a
// commit whose checks passed ("" none). Generation and Repo are the run's container generation and
// repository the land was granted for (absent from an older server): a host whose container is
// another runs nothing.
type RunContainerLandArgs struct {
	RunID      string `json:"runId"`
	Sha        string `json:"sha"`
	Attested   string `json:"attested,omitempty"`
	RequestID  int64  `json:"requestId"`
	Generation *int   `json:"generation,omitempty"`
	Repo       string `json:"repo,omitempty"`
	// Approval is the sign-off approval the commit lands on (absent: nothing to compare it with, or
	// an older server).
	Approval *runner.LandApproval `json:"approval,omitempty"`
}

// RunContainerVerifyArgs verifies the deploy of Sha, which land request RequestID landed on Base
// ("" when unknown), under deploy verification VerificationID.
type RunContainerVerifyArgs struct {
	RunID          string `json:"runId"`
	Sha            string `json:"sha"`
	Base           string `json:"base,omitempty"`
	VerificationID int64  `json:"verificationId"`
}

// RunContainerDirectTurnArgs runs one Builder or fresh Reviewer turn inside a direct V2 coding run.
type RunContainerDirectTurnArgs struct {
	RunID          string `json:"runId"`
	Role           string `json:"role"`
	Prompt         string `json:"prompt"`
	ReuseAgentID   string `json:"reuseAgentId,omitempty"`
	ExcludeAgentID string `json:"excludeAgentId,omitempty"`
	Title          string `json:"title,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Model          string `json:"model,omitempty"`
	Thinking       string `json:"thinking,omitempty"`
	ServiceTier    string `json:"serviceTier,omitempty"`
	TimeoutSeconds int64  `json:"timeoutSeconds,omitempty"`
}

// RunContainerDirectCheckArgs runs deterministic checks on commit Sha in a clean scratch worktree.
type RunContainerDirectCheckArgs struct {
	RunID  string             `json:"runId"`
	Sha    string             `json:"sha"`
	Checks []runner.GateCheck `json:"checks,omitempty"`
}

// RunContainerMergePushArgs pushes verified, signed-off commit Sha to refs/heads/merge/<target>/<runId>.
type RunContainerMergePushArgs struct {
	RunID  string `json:"runId"`
	Sha    string `json:"sha"`
	Target string `json:"target"`
}

var commitIDPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// RunContainerResult carries the one outcome its command kind has; the others stay nil.
type RunContainerResult struct {
	Create      *runner.CreateResult      `json:"create,omitempty"`
	Exec        *runner.ExecResult        `json:"exec,omitempty"`
	Checkpoint  *runner.CheckpointResult  `json:"checkpoint,omitempty"`
	Remove      *runner.RemoveResult      `json:"remove,omitempty"`
	Gate        *runner.GateResult        `json:"gate,omitempty"`
	Land        *runner.LandResult        `json:"land,omitempty"`
	Verify      *runner.VerifyResult      `json:"verify,omitempty"`
	Train       *ContainerTrainResult     `json:"train,omitempty"`
	DirectTurn  *runner.DirectTurnResult  `json:"directTurn,omitempty"`
	DirectCheck *runner.DirectCheckResult `json:"directCheck,omitempty"`
	MergePush   *runner.MergePushResult   `json:"mergePush,omitempty"`
}

var checkpointReasons = map[string]bool{"next": true, "back": true, "skip": true, "done": true, "manual": true}

var runIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func runIDOK(id string) bool { return runIDPattern.MatchString(id) }

// parseRunContainer decodes and checks one of the run container commands.
func parseRunContainer(kind string, decode func(any) error) (any, error) {
	switch kind {
	case RunContainerCreateKind:
		var a RunContainerCreateArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.TTLSeconds < 0 || a.TTLSeconds > 7*24*3600 {
			return nil, errors.New("run_container_create ttlSeconds out of range")
		}
		if err := a.spec().Validate(); err != nil {
			return nil, fmt.Errorf("run_container_create: %w", err)
		}
		return a, nil
	case RunContainerExecKind:
		var a RunContainerExecArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || len(a.Argv) == 0 || len(a.Argv) > 256 || strings.TrimSpace(a.Argv[0]) == "" {
			return nil, errors.New("run_container_exec needs runId and argv")
		}
		for _, s := range a.Argv {
			if strings.ContainsRune(s, 0) {
				return nil, errors.New("run_container_exec argv holds a NUL")
			}
		}
		return a, nil
	case RunContainerCheckpointKind:
		var a RunContainerCheckpointArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !checkpointReasons[a.Reason] || (a.Step != nil && *a.Step < 0) {
			return nil, errors.New("run_container_checkpoint needs runId and a reason (next, back, skip, done or manual)")
		}
		return a, nil
	case RunContainerRemoveKind:
		var a RunContainerRemoveArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) {
			return nil, errors.New("run_container_remove needs runId")
		}
		scoped := a.Abandoned || a.ContainerID != "" || a.Generation != nil
		if scoped {
			if a.ContainerID == "" || a.Generation == nil || *a.Generation < 0 {
				return nil, errors.New("scoped run_container_remove needs both containerId and generation >= 0")
			}
			wantContainer, err := runner.ContainerName(a.RunID, *a.Generation)
			if err != nil || a.ContainerID != wantContainer {
				return nil, errors.New("scoped run_container_remove containerId does not match runId and generation")
			}
			if a.Abandoned && a.Collect {
				return nil, errors.New("abandoned run_container_remove must not set collect")
			}
		}
		return a, nil
	case RunContainerGateKind:
		var a RunContainerGateArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !commitIDPattern.MatchString(a.Sha) || a.Step < 0 {
			return nil, errors.New("run_container_gate needs runId, a commit's sha and a step")
		}
		for _, c := range a.Reviewed {
			if !commitIDPattern.MatchString(c) {
				return nil, errors.New("run_container_gate's reviewed are commits' ids")
			}
		}
		return a, nil
	case RunContainerLandKind:
		var a RunContainerLandArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !commitIDPattern.MatchString(a.Sha) || (a.Attested != "" && !commitIDPattern.MatchString(a.Attested)) || a.RequestID <= 0 ||
			(a.Generation != nil && *a.Generation < 0) || (a.Approval != nil && !commitIDPattern.MatchString(a.Approval.Sha)) {
			return nil, errors.New("run_container_land needs runId, a commit's sha and a requestId")
		}
		return a, nil
	case RunContainerVerifyKind:
		var a RunContainerVerifyArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !commitIDPattern.MatchString(a.Sha) || (a.Base != "" && !commitIDPattern.MatchString(a.Base)) || a.VerificationID <= 0 {
			return nil, errors.New("run_container_verify needs runId, a commit's sha and a verificationId")
		}
		return a, nil
	case RunContainerTrainKind:
		var a ContainerTrainArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if err := a.Validate(); err != nil {
			return nil, fmt.Errorf("run_container_train: %w", err)
		}
		return a, nil
	case RunContainerDirectTurnKind:
		var a RunContainerDirectTurnArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || (a.Role != runner.DirectRoleBuilder && a.Role != runner.DirectRoleReviewer) || strings.TrimSpace(a.Prompt) == "" {
			return nil, errors.New("run_container_direct_turn needs runId, role (builder or reviewer) and prompt")
		}
		if a.Role == runner.DirectRoleReviewer && a.ReuseAgentID != "" {
			return nil, errors.New("run_container_direct_turn reviewer cannot reuse an agent")
		}
		if a.ReuseAgentID == "" && strings.TrimSpace(a.Provider) == "" {
			return nil, errors.New("run_container_direct_turn needs provider when creating an agent")
		}
		if a.TimeoutSeconds < 0 || a.TimeoutSeconds > 6*3600 {
			return nil, errors.New("run_container_direct_turn timeoutSeconds out of range")
		}
		return a, nil
	case RunContainerDirectCheckKind:
		var a RunContainerDirectCheckArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !commitIDPattern.MatchString(a.Sha) {
			return nil, errors.New("run_container_direct_check needs runId and commit sha")
		}
		return a, nil
	case RunContainerMergePushKind:
		var a RunContainerMergePushArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if !runIDOK(a.RunID) || !commitIDPattern.MatchString(a.Sha) || !runner.ValidBranch(a.Target) {
			return nil, errors.New("run_container_merge_push needs runId, commit sha and valid target branch")
		}
		return a, nil
	}
	return nil, fmt.Errorf("unknown command kind %q", kind)
}

func isRunContainerKind(kind string) bool {
	switch kind {
	case RunContainerCreateKind, RunContainerExecKind, RunContainerCheckpointKind, RunContainerRemoveKind, RunContainerGateKind, RunContainerLandKind,
		RunContainerVerifyKind, RunContainerTrainKind, RunContainerDirectTurnKind, RunContainerDirectCheckKind, RunContainerMergePushKind:
		return true
	}
	return false
}

// executeRunContainer runs a parsed run container command on rc.
func executeRunContainer(ctx context.Context, rc RunContainers, cmd Command, parsed any) (CommandResult, error) {
	if rc == nil {
		return CommandResult{}, errors.New("this host does not run V2 run containers (HOST_RUNNER is off)")
	}
	var out RunContainerResult
	var err error
	switch a := parsed.(type) {
	case RunContainerCreateArgs:
		var r runner.CreateResult
		r, err = rc.Create(ctx, a.spec())
		out.Create = &r
	case RunContainerExecArgs:
		var r runner.ExecResult
		r, err = rc.Exec(ctx, a.RunID, a.Argv)
		out.Exec = &r
	case RunContainerCheckpointArgs:
		var r runner.CheckpointResult
		r, err = rc.Checkpoint(ctx, a.RunID, a.Reason, a.Step)
		out.Checkpoint = &r
	case RunContainerRemoveArgs:
		var r runner.RemoveResult
		r, err = rc.RemoveCommand(ctx, runner.RemoveRequest{
			RunID:       a.RunID,
			Collect:     a.Collect,
			ContainerID: a.ContainerID,
			Generation:  a.Generation,
			Abandoned:   a.Abandoned,
			CommandID:   cmd.ID,
			Redelivery:  cmd.Attempt > 1,
			CreatedAt:   cmd.CreatedAt,
			ExpiresAt:   cmd.ExpiresAt,
		})
		out.Remove = &r
	case RunContainerGateArgs:
		if !runner.ValidCommandID(cmd.ID) {
			return CommandResult{}, errors.New("run_container_gate needs a valid command id")
		}
		var r runner.GateResult
		r, err = rc.Gate(ctx, a.RunID, cmd.ID, a.Sha, a.Reviewed, a.Passed)
		if err != nil {
			return CommandResult{}, err
		}
		out.Gate = &r
	case RunContainerLandArgs:
		if !runner.ValidCommandID(cmd.ID) {
			return CommandResult{}, errors.New("run_container_land needs a valid command id")
		}
		var r runner.LandResult
		r, err = rc.Land(ctx, runner.LandRequest{RunID: a.RunID, Sha: a.Sha, Attested: a.Attested, RequestID: a.RequestID,
			CommandID: cmd.ID, Generation: a.Generation, Repo: a.Repo, Approval: a.Approval, Redelivery: cmd.Attempt > 1})
		if err != nil {
			return CommandResult{}, err
		}
		out.Land = &r
	case RunContainerVerifyArgs:
		if !runner.ValidCommandID(cmd.ID) {
			return CommandResult{}, errors.New("run_container_verify needs a valid command id")
		}
		var r runner.VerifyResult
		r, err = rc.Verify(ctx, a.RunID, cmd.ID, a.Sha, a.Base)
		if err != nil {
			return CommandResult{}, err
		}
		out.Verify = &r
	case ContainerTrainArgs:
		if !runner.ValidCommandID(cmd.ID) {
			return CommandResult{}, errors.New("run_container_train needs a valid command id")
		}
		tc, ok := rc.(TrainContainers)
		if !ok {
			return CommandResult{}, errors.New("this host does not run container merge queue trains")
		}
		attempt := cmd.Attempt
		if attempt <= 0 {
			attempt = 1
		}
		var r ContainerTrainResult
		r, err = tc.Train(ctx, cmd.ID, attempt, a)
		if err != nil {
			return CommandResult{}, err
		}
		out.Train = &r
	case RunContainerDirectTurnArgs:
		dc, ok := rc.(DirectRunContainers)
		if !ok {
			return CommandResult{}, errors.New("this host does not run direct V2 coding turns")
		}
		var r runner.DirectTurnResult
		r, err = dc.DirectTurn(ctx, runner.DirectTurnSpec{
			RunID:          a.RunID,
			CommandID:      cmd.ID,
			Role:           a.Role,
			Prompt:         a.Prompt,
			ReuseAgentID:   a.ReuseAgentID,
			ExcludeAgentID: a.ExcludeAgentID,
			Title:          a.Title,
			Provider:       a.Provider,
			Model:          a.Model,
			Thinking:       a.Thinking,
			ServiceTier:    a.ServiceTier,
			Timeout:        time.Duration(a.TimeoutSeconds) * time.Second,
		})
		if err != nil {
			return CommandResult{}, err
		}
		out.DirectTurn = &r
	case RunContainerDirectCheckArgs:
		if !runner.ValidCommandID(cmd.ID) {
			return CommandResult{}, errors.New("run_container_direct_check needs a valid command id")
		}
		dc, ok := rc.(DirectRunContainers)
		if !ok {
			return CommandResult{}, errors.New("this host does not run direct V2 checks")
		}
		var r runner.DirectCheckResult
		r, err = dc.DirectCheck(ctx, runner.DirectCheckSpec{
			RunID:     a.RunID,
			CommandID: cmd.ID,
			Sha:       a.Sha,
			Checks:    a.Checks,
		})
		if err != nil {
			return CommandResult{}, err
		}
		out.DirectCheck = &r
	case RunContainerMergePushArgs:
		dc, ok := rc.(DirectRunContainers)
		if !ok {
			return CommandResult{}, errors.New("this host does not run direct merge pushes")
		}
		var r runner.MergePushResult
		r, err = dc.MergePush(ctx, runner.MergePushSpec{
			RunID:  a.RunID,
			Sha:    a.Sha,
			Target: a.Target,
		})
		if err != nil {
			return CommandResult{}, err
		}
		out.MergePush = &r
	default:
		return CommandResult{}, errors.New("not a run container command")
	}
	return CommandResult{RunContainer: &out}, err
}

// RunContainerArg is the key a V2 run's agent command carries beside its own arguments: the run
// whose container's Paseo daemon runs it (README, V2 workflow runs). The host reaches that daemon
// over the run's socket (RunContainers.Paseo), never its own.
const RunContainerArg = "runContainer"

// runContainerKinds are the agent commands a V2 run sends into its container.
var runContainerKinds = map[string]bool{
	CreateWorkspaceKind: true, ArchiveWorkspaceKind: true, CreateAgentKind: true, ArchiveAgentKind: true,
	SendMessageKind: true, CancelAgentKind: true, RenameAgentKind: true, RefreshAgentKind: true, WatchAgentKind: true,
}

// splitRunContainer takes runContainer out of args: the run (or "") and the arguments without it.
func splitRunContainer(kind string, args json.RawMessage) (string, json.RawMessage, error) {
	if !bytes.Contains(args, []byte(`"`+RunContainerArg+`"`)) {
		return "", args, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return "", args, nil // the kind's own decoding says what is wrong
	}
	raw, ok := m[RunContainerArg]
	if !ok {
		return "", args, nil
	}
	var run string
	if err := json.Unmarshal(raw, &run); err != nil || !runIDOK(run) {
		return "", nil, fmt.Errorf("%s args: %s must be a run's id", kind, RunContainerArg)
	}
	if !runContainerKinds[kind] {
		return "", nil, fmt.Errorf("%s does not run in a run container", kind)
	}
	delete(m, RunContainerArg)
	rest, err := json.Marshal(m)
	return run, rest, err
}

// RunContainerOf is the run whose container an agent command of kind with args runs in, "" for none.
func RunContainerOf(kind string, args json.RawMessage) (string, error) {
	run, _, err := splitRunContainer(kind, args)
	return run, err
}

// WithRunContainer adds runContainer to an agent command's args, so its host runs it in run's
// container.
func WithRunContainer(args json.RawMessage, run string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	v, _ := json.Marshal(run)
	m[RunContainerArg] = v
	return json.Marshal(m)
}

// executeInRunContainer runs a V2 run's agent command in its container's Paseo daemon. The
// container's daemon has the run's gateway logins and checkout, so no login lease, provider
// check or host worktree applies.
func (w *Watcher) executeInRunContainer(ctx context.Context, cmd Command, run string, parsed any) (CommandResult, error) {
	if w.RunContainers == nil {
		return CommandResult{}, errors.New("this host does not run V2 run containers (HOST_RUNNER is off)")
	}
	c, err := w.RunContainers.Paseo(ctx, run)
	if err != nil {
		return CommandResult{}, fmt.Errorf("the run's Paseo daemon: %w", err)
	}
	key := cmd.IdempotencyKey
	if key == "" {
		key = cmd.ID
	}
	create := func(a CreateAgentArgs, agentKey, freshKey string) (CommandResult, error) {
		if err := w.materializeInRun(run, a.Cwd, a.Attachments); err != nil {
			return CommandResult{}, err
		}
		a.Attachments = nil // there already: createAgent writes to a directory of the host
		return createAgent(ctx, c, nil, nil, a, key, agentKey, freshKey)
	}
	switch a := parsed.(type) {
	case CreateWorkspaceArgs:
		ws, err := c.CreateWorkspace(ctx, paseo.CreateWorkspace{Cwd: a.Cwd, Title: a.Title, IdempotencyKey: key})
		if err != nil || a.Agent == nil {
			return CommandResult{WorkspaceID: ws.ID}, err
		}
		ag := *a.Agent
		ag.WorkspaceID, ag.Cwd = ws.ID, ws.Directory
		if ag.Cwd == "" {
			ag.Cwd = a.Cwd
		}
		res, err := create(ag, key+":agent", key+":agent:retry:"+cmd.ID)
		res.WorkspaceID = ws.ID
		if err != nil {
			err = fmt.Errorf("made workspace %s, but its agent: %w", ws.ID, err)
		}
		return res, err
	case CreateAgentArgs:
		return create(a, key, key+":retry:"+cmd.ID)
	case WorkspaceArgs:
		if cmd.Kind == ArchiveWorkspaceKind {
			return CommandResult{WorkspaceID: a.WorkspaceID}, c.ArchiveWorkspace(ctx, a.WorkspaceID)
		}
	case AgentArgs:
		r := CommandResult{AgentID: a.AgentID}
		switch cmd.Kind {
		case ArchiveAgentKind:
			return r, c.ArchiveAgent(ctx, a.AgentID)
		case CancelAgentKind:
			return r, c.CancelAgent(ctx, a.AgentID)
		case RenameAgentKind:
			return r, c.RenameAgent(ctx, a.AgentID, a.Title)
		case RefreshAgentKind:
			unlock, err := w.lockAgent(ctx, run+":"+a.AgentID)
			if err != nil {
				return r, err
			}
			defer unlock()
			// As on the host's own daemon: resume a parked agent, or say it is gone.
			ag, err := c.InspectAgent(ctx, a.AgentID)
			if err != nil {
				r.AgentGone = strings.Contains(err.Error(), "Agent not found:")
				return r, err
			}
			if ag == nil {
				r.AgentGone = true
				return r, fmt.Errorf("Agent not found: %s", a.AgentID)
			}
			r.WorkspaceID = ag.WorkspaceID
			if ag.ArchivedAt.IsZero() && busy(ag.Status) {
				// Never reload an agent while a turn is running or initializing.
				return r, nil
			}
			if err := c.RefreshAgent(ctx, a.AgentID); err != nil {
				r.AgentGone = strings.Contains(err.Error(), "Agent not found:")
				return r, err
			}
			return r, nil
		case WatchAgentKind:
			return r, c.SetAgentLabels(ctx, a.AgentID, map[string]string{LiveLabel: a.Live})
		case SendMessageKind:
			unlock, err := w.lockAgent(ctx, run+":"+a.AgentID)
			if err != nil {
				return r, err
			}
			defer unlock()
			if len(a.Attachments) > 0 {
				ag, err := c.InspectAgent(ctx, a.AgentID)
				if err != nil {
					return r, err
				}
				if ag == nil {
					return r, fmt.Errorf("Agent not found: %s", a.AgentID)
				}
				if err := w.materializeInRun(run, ag.Cwd, a.Attachments); err != nil {
					return r, err
				}
			}
			behavior := paseo.Steer
			if a.Behavior == Interrupt {
				behavior = paseo.Interrupt
			}
			return r, c.SendMessage(ctx, a.AgentID, a.Text, cmd.ID, behavior)
		}
	}
	return CommandResult{}, fmt.Errorf("%s does not run in a run container", cmd.Kind)
}
