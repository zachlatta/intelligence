package hostclient

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// V2 run container commands (README, Run containers). A host runs them only with its runner on
// (HOST_RUNNER=on); any other host refuses them. Nothing in V1 enqueues them.
const (
	RunContainerCreateKind     = "run_container_create"
	RunContainerExecKind       = "run_container_exec"
	RunContainerCheckpointKind = "run_container_checkpoint"
	RunContainerRemoveKind     = "run_container_remove"
)

// RunContainers runs a host's V2 run containers (runner.Manager).
type RunContainers interface {
	Create(ctx context.Context, spec runner.CreateSpec) (runner.CreateResult, error)
	Exec(ctx context.Context, runID string, argv []string) (runner.ExecResult, error)
	Checkpoint(ctx context.Context, runID, reason string, step *int) (runner.CheckpointResult, error)
	Remove(ctx context.Context, runID string, collect bool) (runner.RemoveResult, error)
}

// RunContainerCreateArgs starts a run's container at Generation, replacing any older one on this
// host, and restores its latest checkpoint into a new checkout.
type RunContainerCreateArgs struct {
	RunID      string   `json:"runId"`
	Generation int      `json:"generation"`
	Image      string   `json:"image"`
	Repo       string   `json:"repo"`
	Branch     string   `json:"branch"`
	Base       string   `json:"base,omitempty"`
	CPUs       float64  `json:"cpus,omitempty"`
	MemoryMB   int      `json:"memoryMb,omitempty"`
	PidsLimit  int      `json:"pidsLimit,omitempty"`
	Providers  []string `json:"providers,omitempty"`
	Routes     []string `json:"routes,omitempty"`
	CapTokens  int64    `json:"capTokens,omitempty"`
	NoPaseo    bool     `json:"noPaseo,omitempty"`
	NoRestore  bool     `json:"noRestore,omitempty"`
	TTLSeconds int64    `json:"ttlSeconds,omitempty"`
	// Session makes it a V2 Grimm session's container: RunID is the session's id.
	Session bool `json:"session,omitempty"`
}

func (a RunContainerCreateArgs) spec() runner.CreateSpec {
	return runner.CreateSpec{RunID: a.RunID, Generation: a.Generation, Image: a.Image, Repo: a.Repo, Branch: a.Branch, Base: a.Base,
		CPUs: a.CPUs, MemoryMB: a.MemoryMB, PidsLimit: a.PidsLimit, Providers: a.Providers, Routes: a.Routes, CapTokens: a.CapTokens,
		NoPaseo: a.NoPaseo, NoRestore: a.NoRestore, TTL: time.Duration(a.TTLSeconds) * time.Second, Session: a.Session}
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
// with Collect, after a last checkpoint.
type RunContainerRemoveArgs struct {
	RunID   string `json:"runId"`
	Collect bool   `json:"collect,omitempty"`
}

// RunContainerResult carries the one outcome its command kind has; the others stay nil.
type RunContainerResult struct {
	Create     *runner.CreateResult     `json:"create,omitempty"`
	Exec       *runner.ExecResult       `json:"exec,omitempty"`
	Checkpoint *runner.CheckpointResult `json:"checkpoint,omitempty"`
	Remove     *runner.RemoveResult     `json:"remove,omitempty"`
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
		return a, nil
	}
	return nil, fmt.Errorf("unknown command kind %q", kind)
}

func isRunContainerKind(kind string) bool {
	switch kind {
	case RunContainerCreateKind, RunContainerExecKind, RunContainerCheckpointKind, RunContainerRemoveKind:
		return true
	}
	return false
}

// executeRunContainer runs a parsed run container command on rc.
func executeRunContainer(ctx context.Context, rc RunContainers, parsed any) (CommandResult, error) {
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
		r, err = rc.Remove(ctx, a.RunID, a.Collect)
		out.Remove = &r
	default:
		return CommandResult{}, errors.New("not a run container command")
	}
	return CommandResult{RunContainer: &out}, err
}
