package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A Command is something the server asks a host to do to its Paseo daemon. The server queues it
// in Postgres and sends it down the host's stream; the host runs it and streams back CommandUpdates.
// A command can arrive more than once (a stream that dropped before its result was acknowledged),
// so each kind is safe to repeat: creations and messages carry the command's ID to the daemon as
// their idempotency key, and the rest are idempotent by nature. Two are not: the daemon takes no
// idempotency key for creating or running a schedule, so only the Runner's memory of finished
// commands keeps a repeat of those from running twice.
type Command struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"`
	Args           json.RawMessage `json:"args"`
	CreatedAt      time.Time       `json:"createdAt,omitzero"`
	ExpiresAt      time.Time       `json:"expiresAt,omitzero"`       // a host does not start a command after this
	IdempotencyKey string          `json:"idempotencyKey,omitempty"` // stable across workflow start retries
	// Attempt is which delivery of the command this is (1 the first; 0 from a server that does not
	// say). A land delivered again never runs on a host that lost what the first left.
	Attempt int `json:"attempt,omitempty"`
	// ServerTime is the server's clock as it sent this, so a host whose own is off can still tell
	// what happened before CreatedAt (stop_run_agents). Zero from a server that does not say.
	ServerTime     time.Time `json:"serverTime,omitzero"`
	TrainSignature []byte    `json:"trainSignature,omitempty"`
	// BotTurnKey, with a bot_turn_start, proves to the server that a request is from that turn. It comes only
	// down the host's stream: commands.args, which any agent can read with SQL, never has it.
	BotTurnKey string `json:"botTurnKey,omitempty"`
	// received is when it came here, on this host's clock: before it waited for anything.
	received time.Time
	// mark is this delivery's, of a bot_turn_start (bot_start_marks.go).
	mark *botStartMark
}

// arrived notes when the command came, unless that is known.
func (c *Command) arrived() {
	if c.received.IsZero() {
		c.received = time.Now()
	}
}

// CommandUpdate is a command's progress: running, then succeeded (with Result) or failed (with Error).
type CommandUpdate struct {
	ID     string          `json:"id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Command statuses. Queued, sent and expired are the server's; a host reports the others.
const (
	CommandQueued    = "queued"
	CommandSent      = "sent"
	CommandRunning   = "running"
	CommandSucceeded = "succeeded"
	CommandFailed    = "failed"
	CommandExpired   = "expired"
)

// The command kinds and their arguments.
const (
	CreateWorkspaceKind  = "create_workspace"
	ArchiveWorkspaceKind = "archive_workspace"
	RenameWorkspaceKind  = "rename_workspace"
	WorktreeDiffKind     = "worktree_diff"
	CreateAgentKind      = "create_agent"
	ArchiveAgentKind     = "archive_agent"
	ParkAgentsKind       = "park_agents"
	RenameAgentKind      = "rename_agent"
	WatchAgentKind       = "watch_agent" // set the agent's LiveLabel: how fast the host copies its transcript
	SendMessageKind      = "send_message"
	CancelAgentKind      = "cancel_agent"
	// StopRunAgentsKind stops an ended V1 run's agents and what they left running (stoprun.go).
	// Only the workflow engine queues it.
	StopRunAgentsKind = "stop_run_agents"
	RefreshAgentKind  = "refresh_agent"
	ContinueEmailKind = "continue_email"
	SwitchLoginKind   = "switch_login"
	ReadGitFileKind   = "read_git_file"
	// DevboxHeaderWipeKind: a devbox destroys its own LUKS header before teardown (headerwipe.go).
	// Only the devbox reconciler queues it, and only a devbox host runs it.
	DevboxHeaderWipeKind     = "devbox_header_wipe"
	DevboxSyncSSHKind        = "devbox_sync_ssh"
	DevboxEnsureRepoKind     = "devbox_ensure_repo"
	DevboxCheckReadinessKind = "devbox_check_readiness"
	// DevboxUploadSessionsKind: a devbox stops its PDW uploader and sends its agents' last session
	// lines before it is wiped (sessionupload.go). Only devbox teardown queues it.
	DevboxUploadSessionsKind = "devbox_upload_sessions"
)

// ReadGitFileArgs reads a single UTF-8 file from a verified commit on origin's default branch
// (whose file blob matches the current origin default tip) in an enrolled Git repository on the
// host. It refreshes the origin tracking ref without changing the checkout.
type ReadGitFileArgs struct {
	Directory string `json:"directory"`
	Commit    string `json:"commit"`
	Path      string `json:"path"`
}

var gitCommitSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SwitchLoginArgs: make Login the login the host's Provider tool uses, for every agent of that
// provider on the host. Only Claude, through cswap, can switch. The host finds the login's cswap
// slot when it runs the command, since slots can change. From and Why say what the server saw
// when it asked, for the record.
type SwitchLoginArgs struct {
	Provider string `json:"provider"`
	Login    string `json:"login"`
	From     string `json:"from,omitempty"`
	Why      string `json:"why,omitempty"`
}

// ContinueEmailArgs restores a finished task's agent before sending the new run's prompt.
// AfterCommand serializes restoration after the earlier workspace cleanup on the server. Unlike a
// send_message's, that command need not succeed: one that failed or expired releases it too.
// UnparkAgents and Behavior are as in AgentArgs.
type ContinueEmailArgs struct {
	RunID        string   `json:"runId,omitempty"`
	AgentID      string   `json:"agentId"`
	Text         string   `json:"text"`
	AfterCommand *string  `json:"afterCommand,omitempty"`
	UnparkAgents []string `json:"unparkAgents,omitempty"`
	Behavior     string   `json:"behavior,omitempty"`
}

// CreateWorkspaceArgs: a workspace on Cwd, or with Worktree a new git worktree of the repository at
// Cwd on a new Branch from Base, or from Handover, a run's branch as its devbox handed it over. With
// Agent, an agent is then started in it (Agent names no workspace or directory of its own).
type CreateWorkspaceArgs struct {
	Cwd          string           `json:"cwd"`
	Worktree     bool             `json:"worktree,omitempty"`
	Branch       string           `json:"branch,omitempty"`
	Base         string           `json:"base,omitempty"`
	Handover     *Handover        `json:"handover,omitempty"`
	WorktreeSlug string           `json:"worktreeSlug,omitempty"`
	Title        string           `json:"title,omitempty"`
	Agent        *CreateAgentArgs `json:"agent,omitempty"`
}

// CreateAgentArgs: an agent in WorkspaceID (its directory unless Cwd is given), or in Cwd.
type CreateAgentArgs struct {
	Attachments []attachment.Image `json:"attachments,omitempty"`
	WorkspaceID string             `json:"workspaceId,omitempty"`
	Cwd         string             `json:"cwd,omitempty"`
	Provider    string             `json:"provider"`
	Model       string             `json:"model,omitempty"`
	Thinking    string             `json:"thinking,omitempty"`
	Mode        string             `json:"mode,omitempty"`
	ServiceTier string             `json:"serviceTier,omitempty"` // codex speed (priority, ultrafast)
	Title       string             `json:"title,omitempty"`
	Prompt      string             `json:"prompt,omitempty"`
	Labels      map[string]string  `json:"labels,omitempty"`
	// Login is the plan login the agent runs on (the balancer's pick). On a host holding broker
	// leases of Provider it picks the login's own RAM credential directory (LoginEnv); elsewhere
	// it only names it.
	Login string `json:"login,omitempty"`
}

// WorkspaceArgs name a workspace: archive_workspace, worktree_diff, and rename_workspace with Title ("" resets it).
type WorkspaceArgs struct {
	WorkspaceID  string `json:"workspaceId"`
	Title        string `json:"title,omitempty"`
	WaitForAgent string `json:"waitForAgent,omitempty"` // archive: let this agent finish its turn first
}

// ParkAgentsArgs archives a waiting run's agents (after WaitForAgent and any busy run agents end
// their turns) to free host memory without archiving its workspace or removing its worktree.
type ParkAgentsArgs struct {
	WorkspaceID  string   `json:"workspaceId,omitempty"`
	AgentID      string   `json:"agentId,omitempty"`
	AgentIDs     []string `json:"agentIds,omitempty"`
	WaitForAgent string   `json:"waitForAgent,omitempty"`
	// DoneAt, with AgentID alone, archives that agent only if nothing would be cut off (archivedone.go): it
	// is where the server's copy of its transcript ends. A host too old to look refuses the field.
	DoneAt *paseo.Cursor `json:"doneAt,omitempty"`
}

// AgentArgs name an agent: archive_agent, cancel_agent, rename_agent with Title, send_message with
// Text and, optionally, Behavior and UnparkAgents. OnlyIfIdle is archive_agent's (archiveIfIdle).
type AgentArgs struct {
	AfterCommand *string            `json:"afterCommand,omitempty"` // send after this command succeeds
	Attachments  []attachment.Image `json:"attachments,omitempty"`
	AgentID      string             `json:"agentId"`
	UnparkAgents []string           `json:"unparkAgents,omitempty"` // send_message: parked sub-agents to unpark alongside AgentID
	Title        string             `json:"title,omitempty"`
	Text         string             `json:"text,omitempty"`
	Behavior     string             `json:"behavior,omitempty"`   // send_message: steer (""), interrupt or queue
	Live         string             `json:"live,omitempty"`       // watch_agent: LiveFast while someone watches, else LiveSteady
	OnlyIfIdle   bool               `json:"onlyIfIdle,omitempty"` // archive_agent: not while it or a sub-agent of it is in use (AgentBusy)
	IfStalled    *StallCheck        `json:"ifStalled,omitempty"`
	// BotTurnID has a send_message steer the agent at work on that container bot turn (bot_steer.go), whichever agent
	// that is by then. A host from before it refuses the field, and so sends nothing.
	BotTurnID     string `json:"botTurnId,omitempty"`
	OnlyIfRunning bool   `json:"onlyIfRunning,omitempty"` // with BotTurnID: not to an agent that is idle, which may be done
}

// How a message treats the agent's running turn. Each starts a turn when the agent is not running.
const (
	Steer     = "steer"     // joins the running turn (Paseo interrupts when the provider cannot steer)
	Interrupt = "interrupt" // stops the running turn and starts a new one
	Queue     = "queue"     // waits for the running turn, and the messages queued before it, to end
)

func validBehavior(b string) bool {
	return b == "" || b == Steer || b == Interrupt || b == Queue
}

// waitsForTurn: a queued message, deferred archive or deferred park may wait as long as the command lives.
func (c Command) waitsForTurn() bool {
	if c.Kind == ArchiveWorkspaceKind {
		var a WorkspaceArgs
		return json.Unmarshal(c.Args, &a) == nil && a.WaitForAgent != ""
	}
	if c.Kind == ParkAgentsKind {
		var a ParkAgentsArgs
		return json.Unmarshal(c.Args, &a) == nil && a.WaitForAgent != ""
	}
	if c.Kind != SendMessageKind && c.Kind != ContinueEmailKind {
		return false
	}
	var a struct {
		Behavior string `json:"behavior"`
	}
	return json.Unmarshal(c.Args, &a) == nil && a.Behavior == Queue
}

type CommandResult struct {
	StallStopped         bool                `json:"stallStopped,omitempty"`
	NotDelivered         bool                `json:"notDelivered,omitempty"` // failure before calling SendMessage
	FailureStage         string              `json:"failureStage,omitempty"`
	AgentGone            bool                `json:"agentGone,omitempty"`
	AgentBusy            bool                `json:"agentBusy,omitempty"` // archive_agent onlyIfIdle: left alone, as it or a sub-agent of it is in use
	WorkspaceID          string              `json:"workspaceId,omitempty"`
	AgentID              string              `json:"agentId,omitempty"`
	ScheduleID           string              `json:"scheduleId,omitempty"`
	RunID                string              `json:"runId,omitempty"`          // run_schedule: the run it started
	ArchivedAgents       int                 `json:"archivedAgents,omitempty"` // archive_workspace / park_agents: how many agents went with it
	ParkedAgents         *[]string           `json:"parkedAgents,omitempty"`   // park_agents: IDs of agents actually archived
	NotArchived          string              `json:"notArchived,omitempty"`    // park_agents with doneAt: why it left the agent alone
	WorktreeDiff         *WorktreeDiffResult `json:"worktreeDiff,omitempty"`   // worktree_diff: uncommitted changes snapshot
	WorktreeBaseFallback bool                `json:"worktreeBaseFallback,omitempty"`
	HandoverHead         string              `json:"handoverHead,omitempty"`    // devbox_save_branch: the branch's head; create_workspace: the handed-over commit its worktree has
	SavedCommit          string              `json:"savedCommit,omitempty"`     // devbox_save_branch: the first commit that saved uncommitted work
	Login                string              `json:"login,omitempty"`           // switch_login: the login now active
	Slot                 int                 `json:"slot,omitempty"`            // switch_login: its cswap slot when switched
	Content              string              `json:"content,omitempty"`         // read_git_file / read_file: UTF-8 or base64 contents
	MediaType            string              `json:"mediaType,omitempty"`       // read_file: detected MIME type
	Encoding             string              `json:"encoding,omitempty"`        // read_file: "utf-8" or "base64"
	Size                 int64               `json:"size,omitempty"`            // read_file: file size in bytes
	SSHHostKey           string              `json:"sshHostKey,omitempty"`      // devbox_sync_ssh: host's OpenSSH ed25519 public key
	SSHFingerprint       string              `json:"sshFingerprint,omitempty"`  // devbox_sync_ssh: SHA256 fingerprint
	Directory            string              `json:"directory,omitempty"`       // devbox_ensure_repo: checkout directory
	ProjectID            string              `json:"projectId,omitempty"`       // devbox_ensure_repo: registered Paseo project id
	Readiness            *ReadinessReport    `json:"readiness,omitempty"`       // devbox_check_readiness: structured gate report
	RunContainer         *RunContainerResult `json:"runContainer,omitempty"`    // run_container_*: what it did
	Reused               bool                `json:"reused,omitempty"`          // bot_turn_start: it continued the bot's warm agent
	ReuseSkipReason      string              `json:"reuseSkipReason,omitempty"` // bot_turn_start: why it did not continue ReuseAgentID
	NotStarted           bool                `json:"notStarted,omitempty"`      // bot_turn_start failed, and certainly no agent got the turn from this delivery
	NeverGiven           bool                `json:"neverGiven,omitempty"`      // with notStarted: nor from any earlier delivery (bot_start_marks.go)
	BotStart             *BotStartTimes      `json:"botStart,omitempty"`        // bot_turn_start: how long each step took (botstarttimes.go)
	BotFiles             *BotFilesResult     `json:"botFiles,omitempty"`        // bot_workspace_collect: what changed (bots.go)
	BotSession           *BotSessionKept     `json:"botSession,omitempty"`      // bot_workspace_collect: whether the turn's session is kept (bot_sessions.go)
	Gate                 *BotGateResult      `json:"gate,omitempty"`            // bot_gate_run: the gate's verdict (bots.go)
	StopRun              *StopRunResult      `json:"stopRun,omitempty"`         // stop_run_agents: what it stopped and left alone
	FixedAction          *FixedActionResult  `json:"fixedAction,omitempty"`     // fixed_action: what its phase found (fixed_action.go)

	SessionUpload *SessionUploadResult `json:"sessionUpload,omitempty"` // devbox_upload_sessions: how the last upload ended

	Train     *TrainResult       `json:"train,omitempty"`
	QueuePlan *runner.PlanResult `json:"queuePlan,omitempty"` // merge_queue_plan: the trains
}

// ParseCommand decodes args for kind strictly (no unknown fields) and checks what it needs. The
// server refuses a command that does not parse, so a host never receives one.
func ParseCommand(kind string, args json.RawMessage) (any, error) {
	if kind == MergeQueueReleaseKind {
		return DecodeTrainArgs(args)
	}
	if err := agenttext.Validate(kind); err != nil {
		return nil, err
	}
	// Decode before checking so JSON escapes cannot hide a credential. Check all
	// string fields, including titles and labels shown alongside agent messages.
	var data any
	if json.NewDecoder(bytes.NewReader(args)).Decode(&data) == nil {
		if err := checkCommandText(data); err != nil {
			return nil, err
		}
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	// A V2 run's agent command names its run's container beside its own arguments.
	run, args, err := splitRunContainer(kind, args)
	if err != nil {
		return nil, err
	}
	decode := func(v any) error {
		d := json.NewDecoder(bytes.NewReader(args))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			return fmt.Errorf("%s args: %w", kind, err)
		}
		return nil
	}
	switch kind {
	case ContinueEmailKind:
		var a ContinueEmailArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.AgentID == "" || a.Text == "" {
			return nil, errors.New("continue_email needs agentId and text")
		}
		if !validBehavior(a.Behavior) {
			return nil, fmt.Errorf("continue_email: behavior %q is not steer, interrupt or queue", a.Behavior)
		}
		return a, nil
	case CreateWorkspaceKind:
		var a CreateWorkspaceArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.Cwd == "" {
			return nil, errors.New("create_workspace needs cwd")
		}
		if !a.Worktree && (a.Branch != "" || a.Base != "" || a.WorktreeSlug != "") {
			return nil, errors.New("create_workspace: branch, base and worktreeSlug are for a worktree")
		}
		if a.Handover != nil {
			if !a.Worktree || a.Branch == "" || a.Base != "" {
				return nil, errors.New("create_workspace: handover is for a worktree on a branch, with no base")
			}
			if err := validHandover(*a.Handover); err != nil {
				return nil, fmt.Errorf("create_workspace: %w", err)
			}
		}
		if a.Agent != nil && a.Agent.Provider == "" {
			return nil, errors.New("create_workspace: its agent needs a provider")
		}
		if a.Agent != nil && (a.Agent.WorkspaceID != "" || a.Agent.Cwd != "") {
			return nil, errors.New("create_workspace: its agent runs in the new workspace, so it takes no workspaceId or cwd")
		}
		return a, nil
	case CreateAgentKind:
		var a CreateAgentArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.Provider == "" || (a.WorkspaceID == "" && a.Cwd == "") {
			return nil, errors.New("create_agent needs a provider, and a workspaceId or cwd")
		}
		return a, nil
	case ArchiveWorkspaceKind, RenameWorkspaceKind, WorktreeDiffKind:
		var a WorkspaceArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.WorkspaceID == "" {
			return nil, fmt.Errorf("%s needs workspaceId", kind)
		}
		if kind != ArchiveWorkspaceKind && a.WaitForAgent != "" {
			return nil, fmt.Errorf("%s takes no waitForAgent", kind)
		}
		if kind != RenameWorkspaceKind && a.Title != "" {
			return nil, fmt.Errorf("%s takes no title", kind)
		}
		return a, nil
	case ParkAgentsKind:
		var a ParkAgentsArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.WorkspaceID == "" && a.AgentID == "" && len(a.AgentIDs) == 0 {
			return nil, errors.New("park_agents needs workspaceId, agentId or agentIds")
		}
		if a.DoneAt != nil && (a.DoneAt.Epoch == "" || a.AgentID == "" || a.WorkspaceID != "" || len(a.AgentIDs) > 0 || a.WaitForAgent != "") {
			return nil, errors.New("park_agents: doneAt needs an epoch, and agentId alone")
		}
		return a, nil
	case ArchiveAgentKind, CancelAgentKind, RefreshAgentKind, RenameAgentKind, SendMessageKind, WatchAgentKind:
		var a AgentArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		switch {
		case a.AgentID == "":
			return nil, fmt.Errorf("%s needs agentId", kind)
		case a.IfStalled != nil && (kind != CancelAgentKind || run != "" || a.IfStalled.UpdatedAt.IsZero() ||
			a.IfStalled.Epoch == "" || a.IfStalled.After < 0 || a.IfStalled.Seq <= a.IfStalled.After):
			return nil, errors.New("ifStalled requires a host agent and a valid turn cursor")
		case kind != SendMessageKind && a.AfterCommand != nil:
			return nil, fmt.Errorf("%s takes no afterCommand", kind)
		case kind != SendMessageKind && len(a.UnparkAgents) > 0:
			return nil, fmt.Errorf("%s takes no unparkAgents", kind)
		case kind != ArchiveAgentKind && a.OnlyIfIdle:
			return nil, fmt.Errorf("%s takes no onlyIfIdle", kind)
		case kind == RenameAgentKind && a.Title == "":
			return nil, errors.New("rename_agent needs title")
		case kind == WatchAgentKind && a.Live != LiveFast && a.Live != LiveSteady:
			return nil, errors.New("watch_agent needs live: fast or steady")
		case kind != WatchAgentKind && a.Live != "":
			return nil, fmt.Errorf("%s takes no live", kind)
		case kind == SendMessageKind && a.Text == "":
			return nil, errors.New("send_message needs text")
		case a.BotTurnID == "" && a.OnlyIfRunning:
			return nil, fmt.Errorf("%s takes onlyIfRunning only with botTurnId", kind)
		case a.BotTurnID != "" && (kind != SendMessageKind || !botUUIDRe.MatchString(a.BotTurnID) || a.Behavior != Steer || len(a.UnparkAgents)+len(a.Attachments) > 0):
			return nil, errors.New("botTurnId is the lower-case UUID of the turn that a send_message steers with text alone")
		case kind == SendMessageKind && !validBehavior(a.Behavior):
			return nil, fmt.Errorf("send_message: behavior %q is not steer, interrupt or queue", a.Behavior)
		case kind != SendMessageKind && len(a.Attachments) > 0:
			return nil, fmt.Errorf("%s takes no attachments", kind)
		case kind != SendMessageKind && a.Behavior != "":
			return nil, fmt.Errorf("%s takes no behavior", kind)
		case kind != RenameAgentKind && a.Title != "", kind != SendMessageKind && a.Text != "":
			return nil, fmt.Errorf("%s takes only agentId", kind)
		}
		return a, nil
	case StopRunAgentsKind:
		return parseStopRunAgents(decode) // stoprun.go
	case FixedActionKind:
		return parseFixedAction(decode) // fixed_action.go
	case SwitchLoginKind:
		var a SwitchLoginArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.Provider != "claude" || strings.TrimSpace(a.Login) == "" {
			return nil, errors.New("switch_login needs provider claude and a login")
		}
		return a, nil
	case ReadGitFileKind:
		var a ReadGitFileArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		dir := strings.TrimSpace(a.Directory)
		if dir == "" || !path.IsAbs(dir) || slices.Contains(strings.Split(dir, "/"), "..") {
			return nil, errors.New("read_git_file needs a clean absolute repository directory")
		}
		commit := strings.ToLower(strings.TrimSpace(a.Commit))
		if !gitCommitSHARe.MatchString(commit) {
			return nil, errors.New("read_git_file needs a 40-character hex commit SHA")
		}
		rel := strings.TrimSpace(a.Path)
		if rel == "" || path.IsAbs(rel) || strings.Contains(rel, ":") || slices.Contains(strings.Split(rel, "/"), "..") || path.Clean(rel) != rel || rel == "." {
			return nil, errors.New("read_git_file needs a clean repo-relative file path")
		}
		a.Directory = path.Clean(dir)
		a.Commit = commit
		a.Path = rel
		return a, nil
	case CreateScheduleKind, UpdateScheduleKind, PauseScheduleKind, ResumeScheduleKind, DeleteScheduleKind, RunScheduleKind:
		return parseSchedule(kind, decode) // schedules.go
	case DevboxHeaderWipeKind:
		var a HeaderWipeArgs
		return a, decode(&a)
	case DevboxUploadSessionsKind:
		var a UploadSessionsArgs
		return a, decode(&a)
	case DevboxSyncSSHKind:
		var a DevboxSyncSSHArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		for _, k := range a.AuthorizedKeys {
			if _, _, err := NormalizeSSHPublicKey(k); err != nil {
				return nil, fmt.Errorf("devbox_sync_ssh: %w", err)
			}
		}
		return a, nil
	case DevboxEnsureRepoKind:
		var a DevboxEnsureRepoArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		a.Repo = strings.TrimSpace(a.Repo)
		a.Directory = strings.TrimSpace(a.Directory)
		a.Branch = strings.TrimSpace(a.Branch)
		if a.Repo == "" {
			return nil, errors.New("devbox_ensure_repo needs repo")
		}
		return a, nil
	case DevboxCheckReadinessKind:
		var a DevboxCheckReadinessArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		return a, nil
	case DevboxSaveBranchKind:
		var a DevboxSaveBranchArgs
		if err := decode(&a); err != nil {
			return nil, err
		}
		if a.RunID == "" || a.WorkspaceID == "" || a.Branch == "" || a.Branch == "HEAD" {
			return nil, errors.New("devbox_save_branch needs runId, workspaceId and branch")
		}
		return a, nil
	case RunContainerCreateKind, RunContainerExecKind, RunContainerCheckpointKind, RunContainerRemoveKind, RunContainerGateKind, RunContainerLandKind,
		RunContainerVerifyKind, RunContainerTrainKind, RunContainerDirectTurnKind, RunContainerDirectCheckKind, RunContainerMergePushKind:
		return parseRunContainer(kind, decode) // run_containers.go
	case BotTurnStartKind, BotWorkspaceCollectKind, BotGateRunKind, BotSessionDropKind:
		return parseBot(kind, decode) // bots.go
	case MergeQueuePlanKind:
		if len(args) > MaxPlanBytes {
			return nil, errors.New("merge queue plan exceeds the command limit")
		}
		return parseQueuePlan(decode) // queueplan.go
	}
	return nil, fmt.Errorf("unknown command kind %q", kind)
}

func checkCommandText(v any) error {
	switch v := v.(type) {
	case string:
		return agenttext.Validate(v)
	case map[string]any:
		for k, child := range v {
			if err := agenttext.Validate(k); err != nil {
				return err
			}
			if err := checkCommandText(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range v {
			if err := checkCommandText(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Watcher) Execute(ctx context.Context, cmd Command) (CommandResult, error) {
	cmd.arrived()
	parsed, err := ParseCommand(cmd.Kind, cmd.Args)
	if err != nil {
		start := cmd.Kind == BotTurnStartKind
		return CommandResult{NotStarted: start, NeverGiven: start && w.BotStartMarks.NeverGiven(cmd)}, err
	}
	if a, ok := parsed.(TrainArgs); ok {
		return w.executeTrain(ctx, cmd, a)
	}
	if a, ok := parsed.(ReadGitFileArgs); ok {
		content, err := ReadGitFile(ctx, a)
		return CommandResult{Content: content}, err
	}
	if _, ok := parsed.(HeaderWipeArgs); ok {
		return CommandResult{}, w.headerWipe(ctx)
	}
	if _, ok := parsed.(UploadSessionsArgs); ok {
		if w.SessionUploader == nil {
			return CommandResult{}, errors.New("this host is not a devbox (HOST_DEVBOX_WIPE is not on)")
		}
		res := w.SessionUploader.Final(ctx)
		return CommandResult{SessionUpload: &res}, nil
	}
	if a, ok := parsed.(DevboxSyncSSHArgs); ok {
		return w.devboxSyncSSH(a)
	}
	if a, ok := parsed.(DevboxSaveBranchArgs); ok {
		return w.saveBranch(ctx, cmd, a) // handover.go
	}
	if a, ok := parsed.(FixedActionArgs); ok {
		if w.FixedActions == nil {
			return CommandResult{}, errors.New("this host runs no fixed actions")
		}
		res, err := w.FixedActions.Do(ctx, cmd.ID, a)
		return CommandResult{FixedAction: &res}, err
	}
	if a, ok := parsed.(runner.PlanRequest); ok {
		plan, err := w.QueuePlanner.plan(ctx, cmd.ID, a) // queueplan.go
		return CommandResult{QueuePlan: plan}, err
	}
	if isBotKind(cmd.Kind) {
		return w.executeBot(ctx, cmd, parsed) // bots.go
	}
	if isRunContainerKind(cmd.Kind) {
		return executeRunContainer(ctx, w.RunContainers, cmd, parsed)
	}
	if a, ok := parsed.(AgentArgs); ok && a.BotTurnID != "" {
		return w.steerBotContainer(ctx, cmd, a) // bot_steer.go
	}
	if run, _, _ := splitRunContainer(cmd.Kind, cmd.Args); run != "" {
		return w.executeInRunContainer(ctx, cmd, run, parsed)
	}
	if a, ok := parsed.(WorkspaceArgs); ok && cmd.Kind == ArchiveWorkspaceKind && a.WaitForAgent != "" {
		return w.archiveAfterTurn(ctx, a)
	}
	if a, ok := parsed.(ParkAgentsArgs); ok && a.WaitForAgent != "" {
		return w.parkAfterTurn(ctx, a)
	}
	switch a := parsed.(type) { // before they go: stop_run_agents leaves an agent in use again alone
	case AgentArgs:
		if cmd.Kind == SendMessageKind {
			w.noteMessage(a.AgentID, cmd.CreatedAt)
		}
	case ContinueEmailArgs:
		w.noteMessage(a.AgentID, cmd.CreatedAt)
	}
	c := w.waitClient(ctx, cmd)
	if c == nil {
		if a, ok := parsed.(ContinueEmailArgs); ok {
			return CommandResult{AgentID: a.AgentID, NotDelivered: true, FailureStage: "connect"}, errors.New("not connected to the Paseo daemon")
		}
		return CommandResult{}, errors.New("not connected to the Paseo daemon")
	}
	if IsScheduleKind(cmd.Kind) {
		return executeSchedule(ctx, c, cmd, w.withStartModel(parsed))
	}
	home, _ := os.UserHomeDir()
	key := cmd.IdempotencyKey
	if key == "" {
		key = cmd.ID
	}
	switch a := parsed.(type) {
	case DevboxEnsureRepoArgs:
		return w.devboxEnsureRepo(ctx, c, a)
	case DevboxCheckReadinessArgs:
		return w.devboxCheckReadiness(ctx, c, a)
	case ContinueEmailArgs:
		result := CommandResult{AgentID: a.AgentID}
		beforeSend := func(stage string, err error) (CommandResult, error) {
			result.NotDelivered = true
			result.FailureStage = stage
			return result, err
		}
		release, err := w.lockAgent(ctx, a.AgentID)
		if err != nil {
			return beforeSend("lock_agent", err)
		}
		unlock := sync.OnceFunc(release)
		defer unlock()
		ag, err := c.InspectAgent(ctx, a.AgentID)
		if err != nil {
			result.AgentGone = strings.Contains(err.Error(), "Agent not found:")
			return beforeSend("inspect_agent", err)
		}
		if ag == nil {
			result.AgentGone = true
			return beforeSend("inspect_agent", fmt.Errorf("Agent not found: %s", a.AgentID))
		}
		result.WorkspaceID = ag.WorkspaceID
		if ag.WorkspaceID == "" {
			return beforeSend("inspect_workspace", errors.New("agent has no owning workspace"))
		}
		// archive_workspace removes a worktree. Modern Paseo clients receive no
		// implicit recovery from refresh_agent_request, so recover it explicitly.
		recovery, err := c.InspectWorkspaceRecovery(ctx, ag.WorkspaceID)
		if err != nil {
			return beforeSend("inspect_workspace", err)
		}
		switch {
		case recovery.Kind == "recoverable":
			if err := c.RestoreWorkspace(ctx, ag.WorkspaceID); err != nil {
				return beforeSend("restore_workspace", err)
			}
		case recovery.Kind == "unavailable" && recovery.Reason == "workspace_not_archived":
			// Already active, including a replay after an earlier successful send.
		default:
			return beforeSend("inspect_workspace", fmt.Errorf("workspace cannot be recovered (%s): %s", recovery.Reason, recovery.Message))
		}
		if !ag.ArchivedAt.IsZero() {
			gen := w.antigravityLeaseGen()
			if err := c.RefreshAgent(ctx, a.AgentID); err != nil {
				return beforeSend("refresh_agent", err)
			}
			if ag.Provider == "antigravity" {
				w.noteAntigravityAgentFresh(a.AgentID, gen)
			}
			w.mu.Lock()
			if w.agents != nil { // sendQueued looks for it here, before the daemon reports it back
				ag.ArchivedAt = time.Time{}
				w.agents[a.AgentID] = *ag
			}
			w.mu.Unlock()
		} else if err := w.refreshLeasedAntigravityBeforeSend(ctx, c, a.AgentID); err != nil {
			return beforeSend("refresh_agent", err)
		}
		// After the workspace is back: the sub-agents may live in it.
		a.Text += w.unparkSubAgents(ctx, c, a.AgentID, a.UnparkAgents)
		switch a.Behavior {
		case Queue:
			unlock() // sendQueued takes it when the agent's turn has ended
			err = w.sendQueued(ctx, cmd, AgentArgs{AgentID: a.AgentID, Text: a.Text, Behavior: a.Behavior})
		case Interrupt:
			err = w.sendMessage(ctx, c, cmd, a.AgentID, a.Text, paseo.Interrupt)
		default:
			err = w.sendMessage(ctx, c, cmd, a.AgentID, a.Text, paseo.Steer)
		}
		if err != nil {
			result.FailureStage = "send_message"
			return result, err
		}
		return result, nil
	case CreateWorkspaceArgs:
		a.Cwd = expandHome(a.Cwd, home)
		workflowWorktree := a.Worktree && a.Agent != nil &&
			a.Agent.Labels["intelligence.run"] != "" && a.Agent.Labels["intelligence.role"] == "orchestrator"
		if a.Handover != nil {
			// The run left a burst devbox: its worktree starts from the work saved there, never from
			// the default branch in its place.
			forget, err := w.fetchHandover(ctx, a.Cwd, a.Branch, *a.Handover)
			defer forget()
			if err != nil {
				return CommandResult{}, fmt.Errorf("could not bring the run's saved work here: %w", err)
			}
			a.Base = a.Handover.Head
		} else if workflowWorktree && a.Branch != "" && a.Base == "origin/"+a.Branch {
			// The same, for a run that an older server moved: the box had pushed the branch.
			if a.Base = refreshWorkflowBranch(ctx, a.Cwd, a.Branch); a.Base == "" {
				return CommandResult{}, fmt.Errorf("the run's branch %s, pushed from its devbox, could not be fetched from origin", a.Branch)
			}
		}
		workflowBase := workflowWorktree && a.Base == ""
		if workflowBase {
			a.Base = refreshWorkflowBase(ctx, a.Cwd)
		}
		fallback := workflowBase && a.Base == ""
		request := paseo.CreateWorkspace{Cwd: a.Cwd, Worktree: a.Worktree, Branch: a.Branch, Base: a.Base,
			WorktreeSlug: a.WorktreeSlug, Title: a.Title, IdempotencyKey: key}
		ws, err := c.CreateWorkspace(ctx, request)
		if workflowBase && a.Base != "" && errors.Is(err, paseo.ErrWorkspaceCreationKeyConflict) {
			// An earlier delivery may have fallen back. Replay that exact
			// request under the same key, including after an unreported result.
			request.Base = ""
			ws, err = c.CreateWorkspace(ctx, request)
			fallback = !errors.Is(err, paseo.ErrWorkspaceCreationKeyConflict)
		}
		if workflowBase && errors.Is(err, paseo.ErrWorkspaceCreationKeyConflict) {
			// An earlier delivery may have made the workspace with a different base
			// if origin's default or its availability changed. Resume that creation.
			fallback = false
			ws, err = c.WorkspaceCreation(ctx, key)
		}
		if err == nil && workflowWorktree && ws.Directory != "" {
			// before the orchestrator starts, so no commit in the run skips the repository's hooks
			if herr := w.installWorktreeHooks(ctx, ws.Directory, a.Agent.Labels["intelligence.run"]); herr != nil {
				log.Printf("workspace %s: commit hooks not installed: %v", ws.ID, herr)
			}
			// and before any Claude agent there can call a wake-up tool that never wakes it
			if serr := installAgentSettings(ws.Directory); serr != nil {
				log.Printf("workspace %s: agent settings not installed: %v", ws.ID, serr)
			}
		}
		handedOver := ""
		if err == nil && a.Handover != nil {
			if err = checkHandedOver(ctx, ws.Directory, *a.Handover); err != nil {
				err = fmt.Errorf("made workspace %s, but %w", ws.ID, err)
			} else {
				handedOver = a.Handover.Head
			}
		}
		if err != nil || a.Agent == nil {
			return CommandResult{WorkspaceID: ws.ID, WorktreeBaseFallback: fallback, HandoverHead: handedOver}, err
		}
		ag := *a.Agent
		ag.WorkspaceID, ag.Cwd = ws.ID, ws.Directory
		if err := w.ensureProviderReady(ctx, ag.Provider); err != nil {
			return CommandResult{WorkspaceID: ws.ID, WorktreeBaseFallback: fallback, HandoverHead: handedOver}, fmt.Errorf("made workspace %s, but its agent: %w", ws.ID, err)
		}
		ag.Model, ag.Thinking = w.startModel(ag.Provider, ag.Model, ag.Thinking)
		// its own idempotency key: a repeat returns the same agent, never the workspace
		gen := w.antigravityLeaseGen()
		res, err := createAgent(ctx, c, w.Credentials, w.AgentEnv, ag, key, key+":agent", key+":agent:retry:"+cmd.ID)
		res.WorkspaceID = ws.ID
		res.WorktreeBaseFallback = fallback
		res.HandoverHead = handedOver
		if err != nil {
			err = fmt.Errorf("made workspace %s, but its agent: %w", ws.ID, err)
		} else if ag.Provider == "antigravity" {
			w.noteAntigravityAgentFresh(res.AgentID, gen)
		}
		return res, err
	case CreateAgentArgs:
		a.Cwd = expandHome(a.Cwd, home)
		if a.Cwd == "" {
			w.mu.Lock()
			a.Cwd = w.workspaces[a.WorkspaceID].Directory
			w.mu.Unlock()
			if a.Cwd == "" {
				return CommandResult{}, fmt.Errorf("no workspace %s on this host", a.WorkspaceID)
			}
		}
		if a.Labels["intelligence.run"] != "" && a.Labels["intelligence.role"] == "project" {
			a.Prompt = prepareProjectFinderPrompt(ctx, a.Prompt)
		}
		if err := w.ensureProviderReady(ctx, a.Provider); err != nil {
			return CommandResult{}, err
		}
		a.Model, a.Thinking = w.startModel(a.Provider, a.Model, a.Thinking)
		gen := w.antigravityLeaseGen()
		res, err := createAgent(ctx, c, w.Credentials, w.AgentEnv, a, key, key, key+":retry:"+cmd.ID)
		if err == nil && a.Provider == "antigravity" {
			w.noteAntigravityAgentFresh(res.AgentID, gen)
		}
		return res, err
	case StopRunAgentsArgs:
		return w.stopRunAgents(ctx, cmd, a)
	case ParkAgentsArgs:
		if a.DoneAt != nil {
			return w.archiveDone(ctx, c, a)
		}
		return w.parkAgents(ctx, c, a)
	case WorkspaceArgs:
		if cmd.Kind == WorktreeDiffKind {
			w.mu.Lock()
			dir := w.workspaces[a.WorkspaceID].Directory
			w.mu.Unlock()
			diff := inspectWorktreeDiff(ctx, dir)
			return CommandResult{WorkspaceID: a.WorkspaceID, WorktreeDiff: &diff}, nil
		}
		if cmd.Kind == ArchiveWorkspaceKind {
			return w.archiveWorkspace(ctx, c, a.WorkspaceID)
		}
		return CommandResult{WorkspaceID: a.WorkspaceID}, c.SetWorkspaceTitle(ctx, a.WorkspaceID, a.Title)
	case AgentArgs:
		r := CommandResult{AgentID: a.AgentID}
		switch cmd.Kind {
		case ArchiveAgentKind:
			if a.OnlyIfIdle {
				return w.archiveIfIdle(ctx, c, a.AgentID)
			}
			return r, c.ArchiveAgent(ctx, a.AgentID)
		case CancelAgentKind:
			if a.IfStalled != nil {
				return w.stopStalled(ctx, c, a.AgentID, *a.IfStalled)
			}
			return r, c.CancelAgent(ctx, a.AgentID)
		case RefreshAgentKind:
			unlock, err := w.lockAgent(ctx, a.AgentID)
			if err != nil {
				return r, err
			}
			defer unlock()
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
			gen := w.antigravityLeaseGen()
			if err := c.RefreshAgent(ctx, a.AgentID); err != nil {
				r.AgentGone = strings.Contains(err.Error(), "Agent not found:")
				return r, err
			}
			if ag.Provider == "antigravity" {
				w.noteAntigravityAgentFresh(a.AgentID, gen)
			}
			w.mu.Lock()
			if w.agents != nil {
				ag.ArchivedAt = time.Time{}
				w.agents[a.AgentID] = *ag
			}
			w.mu.Unlock()
			return r, nil
		case RenameAgentKind:
			return r, c.RenameAgent(ctx, a.AgentID, a.Title)
		case WatchAgentKind:
			return r, c.SetAgentLabels(ctx, a.AgentID, map[string]string{LiveLabel: a.Live})
		case SendMessageKind:
			a.Text += w.unparkSubAgents(ctx, c, a.AgentID, a.UnparkAgents)
			if a.Behavior == Queue {
				unlock, err := w.lockAgent(ctx, a.AgentID)
				if err != nil {
					return r, err
				}
				_, uerr := w.unparkIfArchived(ctx, c, a.AgentID)
				unlock()
				if uerr != nil {
					return r, uerr
				}
				return r, w.sendQueued(ctx, cmd, a)
			}
			unlock, err := w.lockAgent(ctx, a.AgentID)
			if err != nil {
				return r, err
			}
			defer unlock()
			unparked, err := w.unparkIfArchived(ctx, c, a.AgentID)
			if err != nil {
				return r, err
			}
			if !unparked {
				if err := w.refreshLeasedAntigravityBeforeSend(ctx, c, a.AgentID); err != nil {
					return r, err
				}
			}
			if err := w.prepareMessageImages(a); err != nil {
				return r, err
			}
			if a.Behavior == Interrupt {
				return r, w.sendMessage(ctx, c, cmd, a.AgentID, a.Text, paseo.Interrupt)
			}
			return r, w.sendMessage(ctx, c, cmd, a.AgentID, a.Text, paseo.Steer)
		}
	}
	return CommandResult{}, fmt.Errorf("unknown command kind %q", cmd.Kind)
}

// archiveAfterTurn uses the current connection on each attempt: a daemon restart or
// self-update while the orchestrator finishes must not abandon durable cleanup.
func (w *Watcher) archiveAfterTurn(ctx context.Context, a WorkspaceArgs) (CommandResult, error) {
	for {
		w.mu.Lock()
		c := w.client
		w.mu.Unlock()
		if c != nil {
			agents, err := c.Agents(ctx)
			if err == nil {
				running := false
				for _, ag := range agents {
					if ag.ID == a.WaitForAgent {
						running = busy(ag.Status)
						break
					}
				}
				w.mu.Lock()
				current := w.client
				w.mu.Unlock()
				if !running && current != nil && current == c {
					result, err := w.archiveWorkspace(ctx, current, a.WorkspaceID)
					if err == nil {
						return result, nil
					}
					select {
					case <-current.Done(): // retry after a transport failure; archives are idempotent
					default:
						return result, err
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return CommandResult{WorkspaceID: a.WorkspaceID}, fmt.Errorf("waiting for orchestrator's turn to end: %w", ctx.Err())
		case <-time.After(w.turnPoll()):
		}
	}
}

// archiveWorkspace archives each agent in the workspace, then the workspace. Paseo 0.15 archives a
// workspace's agents itself, but an older daemon leaves them running in a workspace it no longer
// lists, so the host does it first. An agent already gone (archived elsewhere) is skipped.
func (w *Watcher) archiveWorkspace(ctx context.Context, c *paseo.Client, id string) (CommandResult, error) {
	w.mu.Lock()
	var agents []string
	for _, ag := range w.agents {
		if ag.WorkspaceID == id {
			agents = append(agents, ag.ID)
		}
	}
	w.mu.Unlock()
	slices.Sort(agents)
	r := CommandResult{WorkspaceID: id}
	for _, ag := range agents {
		if err := c.ArchiveAgent(ctx, ag); err != nil {
			if strings.Contains(err.Error(), "not found") {
				continue
			}
			return r, fmt.Errorf("archive agent %s: %w", ag, err)
		}
		r.ArchivedAgents++
	}
	return r, c.ArchiveWorkspace(ctx, id)
}

// collectParkTargets returns all live agents belonging to the run: those in WorkspaceID,
// AgentID, AgentIDs, and any live descendants of those agents (even in other workspaces).
func collectParkTargets(agents []paseo.Agent, a ParkAgentsArgs) map[string]paseo.Agent {
	byID := make(map[string]paseo.Agent, len(agents))
	for _, ag := range agents {
		byID[ag.ID] = ag
	}
	targets := map[string]paseo.Agent{}
	add := func(id string) {
		if ag, ok := byID[id]; ok {
			targets[id] = ag
		}
	}
	for _, ag := range agents {
		if a.WorkspaceID != "" && ag.WorkspaceID == a.WorkspaceID {
			targets[ag.ID] = ag
		}
	}
	if a.AgentID != "" {
		add(a.AgentID)
	}
	if a.WaitForAgent != "" {
		add(a.WaitForAgent)
	}
	for _, id := range a.AgentIDs {
		if id != "" {
			add(id)
		}
	}
	// Expand recursively to any live child/descendant agents (including those in other workspaces).
	for changed := true; changed; {
		changed = false
		for _, ag := range agents {
			if _, ok := targets[ag.ID]; ok {
				continue
			}
			if parent := ag.ParentAgentID(); parent != "" {
				if _, ok := targets[parent]; ok {
					targets[ag.ID] = ag
					changed = true
				}
			}
		}
	}
	return targets
}

// parkAfterTurn waits until WaitForAgent and every other live agent of the run ends its turn,
// then archives them without archiving the workspace so its worktree stays intact while waiting.
func (w *Watcher) parkAfterTurn(ctx context.Context, a ParkAgentsArgs) (CommandResult, error) {
	for {
		w.mu.Lock()
		c := w.client
		w.mu.Unlock()
		if c != nil {
			agents, err := c.Agents(ctx)
			if err == nil {
				targets := collectParkTargets(agents, a)
				running := false
				for _, ag := range targets {
					if busy(ag.Status) {
						running = true
						break
					}
				}
				w.mu.Lock()
				current := w.client
				w.mu.Unlock()
				if !running && current != nil && current == c {
					result, err := w.parkAgents(ctx, current, a)
					if err == nil {
						return result, nil
					}
					select {
					case <-current.Done():
					default:
						return result, err
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return CommandResult{WorkspaceID: a.WorkspaceID, AgentID: a.AgentID}, fmt.Errorf("waiting for run agents' turns to end: %w", ctx.Err())
		case <-time.After(w.turnPoll()):
		}
	}
}

// parkAgents archives each idle live agent of the run (in WorkspaceID, AgentID, AgentIDs, and
// their descendants in any workspace) without archiving any workspace. Busy agents are skipped.
func (w *Watcher) parkAgents(ctx context.Context, c *paseo.Client, a ParkAgentsArgs) (CommandResult, error) {
	live, err := c.Agents(ctx)
	if err != nil {
		return CommandResult{WorkspaceID: a.WorkspaceID, AgentID: a.AgentID}, fmt.Errorf("list agents: %w", err)
	}
	targets := collectParkTargets(live, a)
	var ids []string
	for id, ag := range targets {
		if busy(ag.Status) {
			continue // never archive a busy agent mid-turn
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	r := CommandResult{WorkspaceID: a.WorkspaceID, AgentID: a.AgentID}
	var parked []string
	for _, id := range ids {
		if err := c.ArchiveAgent(ctx, id); err != nil {
			if strings.Contains(err.Error(), "not found") {
				continue
			}
			if len(parked) > 0 {
				r.ParkedAgents = &parked
			}
			return r, fmt.Errorf("park agent %s: %w", id, err)
		}
		parked = append(parked, id)
		r.ArchivedAgents++
	}
	if len(parked) > 0 {
		r.ParkedAgents = &parked
	}
	return r, nil
}

// unparkSubAgents unparks ids, the sub-agents parked with orchestrator, and returns what to add to
// the message to it: a note naming those that could not be, or "".
func (w *Watcher) unparkSubAgents(ctx context.Context, c *paseo.Client, orchestrator string, ids []string) string {
	var failed []string
	for _, id := range ids {
		if id == "" || id == orchestrator {
			continue
		}
		unlock, err := w.lockAgent(ctx, id)
		if err == nil {
			_, err = w.unparkIfArchived(ctx, c, id)
			unlock()
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", id, err))
		}
	}
	if len(failed) == 0 {
		return ""
	}
	return "\n\nNote: Intelligence could not unpark the following previously parked sub-agent(s): " +
		strings.Join(failed, ", ") + ". Start a replacement if you still need them."
}

// unparkIfArchived refreshes a parked (archived) agent before sending a message so a resumed
// waiting run picks up its existing orchestrator cleanly. Live agents skip the inspect RPC.
// It reports whether it refreshed the agent.
func (w *Watcher) unparkIfArchived(ctx context.Context, c *paseo.Client, agentID string) (bool, error) {
	w.mu.Lock()
	_, live := w.agents[agentID]
	w.mu.Unlock()
	if live {
		return false, nil
	}
	ag, err := c.InspectAgent(ctx, agentID)
	if err != nil || ag == nil || ag.ArchivedAt.IsZero() {
		return false, nil
	}
	gen := w.antigravityLeaseGen()
	if err := c.RefreshAgent(ctx, agentID); err != nil {
		return false, fmt.Errorf("refresh parked agent %s: %w", agentID, err)
	}
	if ag.Provider == "antigravity" {
		w.noteAntigravityAgentFresh(agentID, gen)
	}
	w.mu.Lock()
	if w.agents != nil {
		ag.ArchivedAt = time.Time{}
		w.agents[agentID] = *ag
	}
	w.mu.Unlock()
	return true, nil
}

// refreshLeasedAntigravityBeforeSend lazily reloads a leased Antigravity agent right before
// delivering a message when it is idle after a lease rotation or in error state, so only agents
// that actually receive work pay the reload cost. It re-verifies the daemon's live state right
// before reloading and never reloads an agent while a turn is running or initializing.
// Caller must hold lockAgent(agentID).
func (w *Watcher) refreshLeasedAntigravityBeforeSend(ctx context.Context, c *paseo.Client, agentID string) error {
	w.mu.Lock()
	ag, live := w.agents[agentID]
	w.mu.Unlock()
	if !live || ag.Provider != "antigravity" {
		return nil
	}
	stale := w.antigravityAgentStale(agentID)
	needsReload := func(status string) bool {
		return status == "idle" && stale || status == "error" && (stale || w.Credentials != nil)
	}
	// A turn the cached status still has running may have ended, so a stale agent's is checked too.
	if !needsReload(ag.Status) && !(stale && busy(ag.Status)) {
		return nil
	}
	// Decide from the daemon's live state at this moment, never only an earlier snapshot, so a
	// turn that started after our cached update is never killed.
	liveAg, err := c.InspectAgent(ctx, agentID)
	if err != nil || liveAg == nil || !liveAg.ArchivedAt.IsZero() || liveAg.Provider != "antigravity" {
		return nil
	}
	if busy(liveAg.Status) {
		w.mu.Lock()
		if _, ok := w.agents[agentID]; ok {
			w.agents[agentID] = *liveAg // so a queued message waits for this turn
		}
		w.mu.Unlock()
	}
	if !needsReload(liveAg.Status) {
		return nil
	}
	refreshGen := w.antigravityLeaseGen()
	if err := c.RefreshAgent(ctx, agentID); err != nil {
		return fmt.Errorf("refresh leased antigravity agent %s: %w", agentID, err)
	}
	w.noteAntigravityAgentFresh(agentID, refreshGen)
	return nil
}

// expandHome reads a leading "~" in path as the home directory: the server does not know it.
func expandHome(path, home string) string {
	if home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return path
}

// createAgent starts a in a.Cwd, labelled with the command that asked for it, with base (the
// host's env for every agent) and its login's pointers as its env.
func createAgent(ctx context.Context, c *paseo.Client, creds *devboxsecrets.Dir, base map[string]string, a CreateAgentArgs, cmdID, key, freshKey string) (CommandResult, error) {
	env, err := LoginEnv(creds, a.Provider, a.Login)
	if err != nil {
		return CommandResult{}, err
	}
	env = withAgentEnv(base, env)
	if a.Provider == "claude" {
		env = withAgentEnv(promptcache.Env(promptCacheTTL(a.Labels)), env)
		if labels := a.Labels; labels["intelligence.run"] != "" && labels["intelligence.role"] == "orchestrator" {
			env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] = "150000"
		}
	}
	if err := materializeImages(a.Cwd, a.Attachments); err != nil {
		return CommandResult{}, err
	}
	labels := map[string]string{"intelligence.command": cmdID}
	for k, v := range a.Labels {
		labels[k] = v
	}
	req := paseo.CreateAgent{WorkspaceID: a.WorkspaceID, Cwd: a.Cwd, Provider: a.Provider, Model: a.Model,
		Thinking: a.Thinking, Mode: a.Mode, ServiceTier: a.ServiceTier, Title: a.Title, Prompt: a.Prompt, Labels: labels, Env: env, IdempotencyKey: key}
	if a.Provider == "claude" && a.Labels["intelligence.run"] != "" {
		// a run's agent, in any runtime and directory, never gets a wake-up tool (WakeupRule)
		req.DisallowedTools = slices.Clone(wakeupTools)
	}
	ag, err := c.CreateAgent(ctx, req)
	if err != nil && strings.Contains(err.Error(), keyConflict) {
		// A start retry after a lost connection rebuilds its request (an orchestrator's prompt lists
		// the live runs), and Paseo refuses a different request under the key it already saw. If that
		// earlier request made an agent, attach to it; if Paseo refused the earlier request and no
		// agent carries this command's label, retry with a fresh idempotency key.
		made, ok, listErr := agentMadeBy(ctx, c, cmdID, a.WorkspaceID)
		if ok {
			return CommandResult{AgentID: made.ID, WorkspaceID: made.WorkspaceID}, nil
		}
		if listErr == nil && freshKey != "" && freshKey != key {
			req.IdempotencyKey = freshKey
			ag, err = c.CreateAgent(ctx, req)
		}
	}
	return CommandResult{AgentID: ag.ID, WorkspaceID: ag.WorkspaceID}, err
}

// SingleStepScheduleLabel travels in the existing labels map so older hosts can ignore it.
const SingleStepScheduleLabel = "intelligence.singleStepSchedule"

// Keep the long default for orchestrators from older servers. A bot's own env takes precedence.
func promptCacheTTL(labels map[string]string) string {
	if labels["intelligence.run"] != "" && labels["intelligence.role"] == "orchestrator" && labels[SingleStepScheduleLabel] != "true" {
		return promptcache.Long
	}
	return promptcache.Short
}

// keyConflict is Paseo's refusal of a creation key reused with a different request.
const keyConflict = "agent_request_key_conflict"

// agentMadeBy finds the live agent a command made, by the label createAgent gives it, in workspace
// (any, if ""). Returns a non-nil error if the daemon could not list agents.
func agentMadeBy(ctx context.Context, c *paseo.Client, cmdID, workspace string) (paseo.Agent, bool, error) {
	agents, err := c.Agents(ctx)
	if err != nil {
		return paseo.Agent{}, false, err
	}
	for _, ag := range agents {
		if ag.Labels["intelligence.command"] == cmdID && (workspace == "" || ag.WorkspaceID == workspace) {
			return ag, true, nil
		}
	}
	return paseo.Agent{}, false, nil
}

// Runner runs the commands a host receives, each once: a command delivered again while it runs is
// ignored, and one delivered again after it finished gets its result reported again rather than
// running twice. Results are reported until the server acknowledges them.
type Runner struct {
	Exec    func(ctx context.Context, cmd Command) (CommandResult, error)
	Report  func(ctx context.Context, u CommandUpdate) error // fails while the host is not connected
	Now     func() time.Time
	Timeout time.Duration // per command; default 5 minutes
	Retry   time.Duration // between attempts to report a result; default 2s
	// NeverGiven is BotStartMarks.NeverGiven, for a bot_turn_start that expired before Exec; nil: not known.
	NeverGiven func(cmd Command) bool

	mu       sync.Mutex
	running  map[string]bool
	finished map[string]CommandUpdate
	order    []string // finished, oldest first, to bound the map
	starts   int      // bot turn starts under way, their results not yet reported
	wg       sync.WaitGroup
}

// keepFinished is how many finished commands a runner remembers to answer redeliveries.
const keepFinished = 1000

// Handle starts cmd unless it is running or finished. It returns at once.
func (r *Runner) Handle(ctx context.Context, cmd Command) {
	cmd.arrived()
	r.mu.Lock()
	if r.running == nil {
		r.running, r.finished = map[string]bool{}, map[string]CommandUpdate{}
	}
	if r.running[cmd.ID] {
		r.mu.Unlock()
		return
	}
	done, ok := r.finished[cmd.ID]
	start := !ok && cmd.Kind == BotTurnStartKind
	if !ok {
		r.running[cmd.ID] = true
	}
	if start {
		r.starts++
	}
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		if start {
			defer func() {
				r.mu.Lock()
				r.starts--
				r.mu.Unlock()
			}()
		}
		if ok {
			r.report(ctx, done)
			return
		}
		u := r.run(ctx, cmd)
		r.mu.Lock()
		delete(r.running, cmd.ID)
		r.finished[cmd.ID] = u
		r.order = append(r.order, cmd.ID)
		if len(r.order) > keepFinished {
			delete(r.finished, r.order[0])
			r.order = r.order[1:]
		}
		r.mu.Unlock()
		r.report(ctx, u)
	}()
}

// awaitBotStarts returns once no bot turn's start is under way, or after most.
func (r *Runner) awaitBotStarts(ctx context.Context, most time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		r.mu.Lock()
		n := r.starts
		r.mu.Unlock()
		if n == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Wait waits for every command's goroutine to end (tests).
func (r *Runner) Wait() { r.wg.Wait() }

func (r *Runner) run(ctx context.Context, cmd Command) CommandUpdate {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	if !cmd.ExpiresAt.IsZero() && now().After(cmd.ExpiresAt) {
		u := CommandUpdate{ID: cmd.ID, Status: CommandFailed, Error: "expired before the host could start it"}
		if cmd.Kind == BotTurnStartKind {
			u.Result, _ = json.Marshal(CommandResult{NotStarted: true, NeverGiven: r.NeverGiven != nil && r.NeverGiven(cmd)})
		}
		return u
	}
	progress := time.Now()
	_ = r.Report(ctx, CommandUpdate{ID: cmd.ID, Status: CommandRunning}) // progress only: the result is what must arrive
	progressWait := time.Since(progress)
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	deadline := now().Add(timeout)
	if cmd.Kind == MergeQueueReleaseKind || (cmd.waitsForTurn() || cmd.Kind == RunContainerGateKind || cmd.Kind == RunContainerLandKind || cmd.Kind == RunContainerVerifyKind || cmd.Kind == RunContainerTrainKind || cmd.Kind == RunContainerDirectTurnKind || cmd.Kind == RunContainerDirectCheckKind || cmd.Kind == RunContainerMergePushKind || cmd.Kind == MergeQueuePlanKind || cmd.Kind == FixedActionKind) && cmd.ExpiresAt.After(deadline) {
		deadline = cmd.ExpiresAt
	}
	if cmd.Kind == RunContainerCreateKind {
		deadline = createDeadline(now(), deadline, cmd.ExpiresAt)
	}
	ectx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	res, err := r.Exec(ectx, cmd)
	if res.BotStart != nil && !cmd.received.IsZero() {
		res.BotStart.PickupMs = progress.Sub(cmd.received).Milliseconds()
		res.BotStart.ProgressMs = progressWait.Milliseconds()
	}
	if cmd.Kind == MergeQueueReleaseKind && err != nil {
		return CommandUpdate{ID: cmd.ID, Status: CommandFailed, Error: "release_failed"}
	}
	var b json.RawMessage
	if res != (CommandResult{}) {
		b, _ = json.Marshal(res)
	}
	if err != nil { // keep what it made before it failed: a workspace whose agent did not start
		return CommandUpdate{ID: cmd.ID, Status: CommandFailed, Result: b, Error: err.Error()}
	}
	if b == nil {
		b = json.RawMessage("{}")
	}
	return CommandUpdate{ID: cmd.ID, Status: CommandSucceeded, Result: b}
}

// createTeardownReserve is what a run container's create leaves of its command's life for a
// failed start's teardown and its report, so the failure, not an expiry, reaches the server.
const createTeardownReserve = 2 * time.Minute

// createDeadline is a run_container_create's deadline: a container's start (a clone or a
// checkpoint's restore, then Paseo) may take most of an hour, the runner bounding it with its
// ReadyTimeout, so it runs until its command expires, less createTeardownReserve (a tenth of
// what is left, when that is less), longer or shorter than the ordinary deadline: never past its
// expiry. A command with no expiry keeps the ordinary deadline.
func createDeadline(now, deadline, expires time.Time) time.Time {
	if expires.IsZero() {
		return deadline
	}
	return expires.Add(-min(createTeardownReserve, expires.Sub(now)/10))
}

func (r *Runner) report(ctx context.Context, u CommandUpdate) {
	retry := r.Retry
	if retry <= 0 {
		retry = 2 * time.Second
	}
	for ctx.Err() == nil {
		if r.Report(ctx, u) == nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(retry):
		}
	}
}

func (w *Watcher) turnPoll() time.Duration {
	if w.TurnPoll > 0 {
		return w.TurnPoll
	}
	return time.Second
}
