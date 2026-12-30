// Package hostclient is the host side of Intelligence. A Client watches the local Paseo daemon over
// its own protocol (Watcher), holds one stream to the server (Link) for its reports, transcripts
// (TranscriptSync), plan usage (UsageSync) and the server's commands (Runner), and keeps itself on
// the server's version
// (Updater). A host dials out to the server, so it needs no inbound port.
package hostclient

import (
	"regexp"
	"time"
)

type Report struct {
	Name           string        `json:"name"`        // the host's name, unique in the fleet (ValidName)
	CollectedAt    time.Time     `json:"collectedAt"` // when the host read it
	Version        string        `json:"version"`     // the client binary's commit
	Paseo          PaseoStatus   `json:"paseo"`
	StartRetryKeys bool          `json:"startRetryKeys"`           // understands stable creation keys on retry deliveries
	ScopedRemove   bool          `json:"scopedRemove,omitempty"`   // understands container-scoped abandoned run_container_remove
	BotLanes       bool          `json:"botLanes"`                 // gives each bot thread and routine a folder of its own (laneId)
	BotKeepFiles   bool          `json:"botKeepFiles,omitempty"`   // syncs companion skill files, and keeps those a bot command names (keepFiles)
	BotSessions    bool          `json:"botSessions,omitempty"`    // keeps a container bot's session from one turn to the next (bot_sessions.go)
	RunTranscripts bool          `json:"runTranscripts,omitempty"` // sends the transcripts of its V2 run containers' agents (run_transcript.go)
	RunHandovers   bool          `json:"runHandovers,omitempty"`   // hands a run's branch to the server and starts one from there (handover.go)
	Identity       *HostIdentity `json:"identity,omitempty"`
}

// PaseoStatus is the host's Paseo daemon: its status, workspaces and agents.
type PaseoStatus struct {
	Connected   bool        `json:"connected"`             // the host holds a connection to its daemon
	Error       string      `json:"error,omitempty"`       // why it is not connected; workspaces and agents are then empty
	StatusError string      `json:"statusError,omitempty"` // the last status read failed; the fields below are from the one before
	Version     string      `json:"version"`
	Hostname    string      `json:"hostname"`
	Listen      string      `json:"listen"`
	PID         int         `json:"pid"`
	StartedAt   time.Time   `json:"startedAt,omitzero"`
	Providers   []Provider  `json:"providers,omitempty"`
	ProvidersAt time.Time   `json:"providersAt,omitzero"` // when the status (and Providers) was read
	Workspaces  []Workspace `json:"workspaces,omitempty"`
	Projects    []Project   `json:"projects,omitempty"`
	Agents      []Agent     `json:"agents,omitempty"` // every unarchived agent
}

// Project is a registered Paseo project, including those without a workspace.
type Project struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Directory string `json:"directory"`
	OriginURL string `json:"originUrl,omitempty"`
	// Visibility is its origin's, once known: public or private (Watcher.Visibility).
	Visibility string `json:"visibility,omitempty"`
	// Checkout is what git says Directory is (CheckoutOwn and the others), for a project with an
	// origin. It is "" when git did not answer, and from a client older than this field.
	Checkout string `json:"checkout,omitempty"`
}

// What a project's directory is, as git says (checkoutOf). Paseo lists any directory an agent
// worked in as a project of kind git, and git gives a folder inside a checkout the origin of the
// checkout around it, so an origin alone does not make a directory a copy of the repository.
const (
	CheckoutOwn      = "own"      // the top of a clone, outside every linked worktree
	CheckoutInside   = "inside"   // a folder inside a clone
	CheckoutWorktree = "worktree" // a linked worktree, or anything inside one, a clone included
)

// Provider is one agent provider, whether the daemon can run it, and its catalog: the models
// and modes an agent of it can start with, as the daemon last listed them.
type Provider struct {
	Name        string  `json:"name"`
	Available   bool    `json:"available"`
	Error       string  `json:"error,omitempty"`
	Label       string  `json:"label,omitempty"`
	DefaultMode string  `json:"defaultMode,omitempty"`
	Models      []Model `json:"models,omitempty"`
	Modes       []Mode  `json:"modes,omitempty"`
}

// Model is a model a provider offers, with the thinking levels it takes.
type Model struct {
	ID              string   `json:"id"`
	Label           string   `json:"label,omitempty"`
	Description     string   `json:"description,omitempty"`
	Default         bool     `json:"default,omitempty"` // the provider's default model
	Thinking        []string `json:"thinking,omitempty"`
	DefaultThinking string   `json:"defaultThinking,omitempty"`
}

// Mode is a provider's permission mode.
type Mode struct {
	ID          string `json:"id"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
}

// Workspace is a directory, local checkout or git worktree on the host that agents run in.
type Workspace struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Kind              string    `json:"kind"`   // directory, local_checkout, worktree
	Status            string    `json:"status"` // running, attention, done
	Directory         string    `json:"directory"`
	Project           string    `json:"project"`
	ProjectRoot       string    `json:"projectRoot,omitempty"` // the repository's main checkout, for a new worktree of it
	Branch            string    `json:"branch,omitempty"`
	Dirty             bool      `json:"dirty"`
	Additions         int       `json:"additions"`
	Deletions         int       `json:"deletions"`
	CreatedAt         time.Time `json:"createdAt,omitzero"`
	ActivityAt        time.Time `json:"activityAt,omitzero"`
	LastUserMessageAt time.Time `json:"lastUserMessageAt,omitzero"`
	Tags              []string  `json:"tags,omitempty"` // such as TagPaseoGUI
}

// Agent is one Paseo agent, in one workspace.
type Agent struct {
	ID                string    `json:"id"`
	WorkspaceID       string    `json:"workspaceId"`
	ParentID          string    `json:"parentId,omitempty"` // the agent that started it, for sub-agents
	Title             string    `json:"title"`
	Provider          string    `json:"provider"` // claude, codex, ...
	Model             string    `json:"model"`
	Thinking          string    `json:"thinking"`
	Status            string    `json:"status"`              // running, idle, closed, error, ...
	WaitingOn         int       `json:"waitingOn,omitempty"` // active background work and awaited agents
	Cwd               string    `json:"cwd"`
	RequiresAttention bool      `json:"requiresAttention"`
	AttentionReason   string    `json:"attentionReason,omitempty"`
	CreatedAt         time.Time `json:"createdAt,omitzero"`
	UpdatedAt         time.Time `json:"updatedAt,omitzero"`
	LastUserMessageAt time.Time `json:"lastUserMessageAt,omitzero"`
	// ContextTokens is how many tokens its session's context has now, and ContextWindow the most its model
	// takes: 0 when the daemon does not say (paseo.Usage).
	ContextTokens int64 `json:"contextTokens,omitempty"`
	ContextWindow int64 `json:"contextWindow,omitempty"`
	// Live is the agent's LiveLabel ("" for none): the daemon pushes its timeline, and the host
	// copies it as each push arrives. Not reported: the server knows its own agents.
	Live string `json:"-"`
}

// LiveLabel marks an agent whose transcript someone watches as it happens. The
// host subscribes to the daemon's pushes of its timeline (agent_stream) and copies the transcript
// on each: LiveFast at most every FastGap, any other value every SteadyGap, and the steady ones
// together at most SteadyBudget times a second, so the host's work is bounded whatever the
// number of agents.
const (
	LiveLabel  = "intelligence.live"
	LiveFast   = "fast"
	LiveSteady = "steady"
)

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidName reports whether s can name a host: lowercase letters, digits, '.', '_' and '-', at most 64.
func ValidName(s string) bool { return nameRe.MatchString(s) }
