package web

import (
	"encoding/json"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Named wire structs for the JSON HTTP and SSE APIs used by the TypeScript frontend.
// Each struct is used directly by its Go handler and registered in api_tsgen.go so
// internal/web/ts/api/types.gen.ts stays mechanically in sync with the Go server.

type uploadAttachmentRequest struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

type uploadAttachmentResponse struct {
	ID        string `json:"id"`
	Reference string `json:"reference"`
}

type markWhatsNewSeenRequest struct {
	IDs []string `json:"ids"`
}

type resolveLoginIncidentRequest struct {
	Note string `json:"note"`
}

type pushSubscriptionKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

type savePushSubscriptionRequest struct {
	Endpoint string               `json:"endpoint"`
	Keys     pushSubscriptionKeys `json:"keys"`
}

type savePushSubscriptionResponse struct {
	ID string `json:"id"`
}

type decideProposalRequest struct {
	Reason   string                            `json:"reason,omitempty"`
	Secrets  []workflow.LaunchSecretSubmission `json:"secrets,omitempty"`
	Revision int                               `json:"revision,omitempty"`
	// AcceptNoLogins (approve) says the reviewer read that the run's host, a burst devbox, has none
	// of the account's logins. Without it such an approval answers 409 with that warning.
	AcceptNoLogins bool `json:"acceptNoLogins,omitempty"`
}

type decideProposalResponse struct {
	Decision string `json:"decision"`
}

// approveProposalsBatchRequest is POST /api/workflow-proposals/approve-batch: up to
// maxBatchApprove proposal IDs, each different, with optional reviewed revisions.
type approveProposalsBatchRequest struct {
	IDs       []string       `json:"ids"`
	Revisions map[string]int `json:"revisions,omitempty" tstype:"Record<string, number>"`
}

// approveProposalsBatchResult is one proposal's outcome: "approved", "conflict" (no longer
// pending: already decided, expired or stale; or its run names a burst devbox, whose warning is read
// on its own page), "not_found", "needs_individual" (it declares
// secret slots, filled one proposal at a time) or "error".
type approveProposalsBatchResult struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type approveProposalsBatchResponse struct {
	Results []approveProposalsBatchResult `json:"results"`
}

// rejectProposalsBatchRequest is POST /api/workflow-proposals/reject-batch: up to
// maxBatchApprove proposal IDs, each different, with optional reviewed revisions and reason.
type rejectProposalsBatchRequest struct {
	IDs       []string       `json:"ids"`
	Revisions map[string]int `json:"revisions,omitempty" tstype:"Record<string, number>"`
	Reason    string         `json:"reason,omitempty"`
}

// rejectProposalsBatchResult is one proposal's outcome: "rejected", "conflict", "not_found", or "error".
type rejectProposalsBatchResult struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type rejectProposalsBatchResponse struct {
	Results []rejectProposalsBatchResult `json:"results"`
}

type replyToRunRequest struct {
	Text       string `json:"text"`
	Approve    bool   `json:"approve,omitempty"`
	AskEventID int64  `json:"askEventId,omitempty"`
	// Choice is the key of one of ask AskEventID's choices, whose text is then the reply. It goes
	// with AskEventID alone.
	Choice string `json:"choice,omitempty"`
	// Hold has the approved run land after another one: "land after run <id> lands" or
	// "land after run <id>'s watch ends". Only with approve.
	Hold string `json:"hold,omitempty"`
}

// bulkReplyRequest is POST /api/workflow-runs/replies: up to maxBulkReplies replies, each to a
// different run, each sent as the run page's reply box sends it.
type bulkReplyRequest struct {
	Replies []bulkReplyItem `json:"replies"`
}

type bulkReplyItem struct {
	RunID string `json:"runId"`
	Text  string `json:"text"`
}

// bulkReplyResult is one run's outcome: "sent", "conflict" (it no longer waits on a reply),
// "not_found", "needs_individual" (sign-off or secrets: answer it on its page) or "error" (the
// reply was refused, for example empty text).
type bulkReplyResult struct {
	RunID   string `json:"runId"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type bulkReplyResponse struct {
	Results []bulkReplyResult `json:"results"`
}

type submitRunSecretsRequest struct {
	Secrets []workflow.SecretSubmission `json:"secrets"`
	Text    string                      `json:"text,omitempty"`
	Approve bool                        `json:"approve,omitempty"`
}

// saveDevboxSpendLimitRequest is PUT /api/devbox/spend-limits/{monthly|box}: usd is required, and
// null brings the server's value back. confirm answers a 409 with confirmNeeded.
type saveDevboxSpendLimitRequest struct {
	USD     json.RawMessage `json:"usd" tstype:"number | null"`
	Confirm bool            `json:"confirm,omitempty"`
}

// devboxLargeRaise is the 409 to a large raise no one confirmed: nothing was saved.
type devboxLargeRaise struct {
	Error         string  `json:"error"`
	ConfirmNeeded bool    `json:"confirmNeeded"`
	FromUSD       float64 `json:"fromUsd"`
	ToUSD         float64 `json:"toUsd"`
}

// removeFromQueueRequest is POST /api/queue/items/{run_id}/remove: with undo the change comes back.
type removeFromQueueRequest struct {
	Why  string `json:"why,omitempty"`
	Undo bool   `json:"undo,omitempty"`
}

// stopQueueRequest is POST /api/queue/stop and /api/queue/start.
type stopQueueRequest struct {
	Repo string `json:"repo"`
	Why  string `json:"why,omitempty"`
}

// switchMergingRequest is POST /api/merges/switch: on is required.
type switchMergingRequest struct {
	On  *bool  `json:"on" tstype:"boolean"`
	Why string `json:"why,omitempty"`
}

// removeMergeRequest is POST /api/merges/{id}/remove.
type removeMergeRequest struct {
	Why string `json:"why,omitempty"`
}

// gateReviewsSetting is PUT /api/gate-reviews, and its answer: enforced is required.
type gateReviewsSetting struct {
	Enforced *bool `json:"enforced" tstype:"boolean"`
}

// saveDevboxMaxActiveRequest is PUT /api/devbox/max-active: count is required, and null brings the
// server's value back. confirm answers a 409 with confirmNeeded.
type saveDevboxMaxActiveRequest struct {
	Count   json.RawMessage `json:"count" tstype:"number | null"`
	Confirm bool            `json:"confirm,omitempty"`
}

// devboxLargeActiveRaise is the 409 to many more devboxes at once that no one confirmed: nothing
// was saved.
type devboxLargeActiveRaise struct {
	Error         string `json:"error"`
	ConfirmNeeded bool   `json:"confirmNeeded"`
	From          int    `json:"from"`
	To            int    `json:"to"`
}

type proposeDevboxRequest struct {
	Repos []devbox.RepoSpec `json:"repos,omitempty"`
	// Quote is the specs and price ceiling for this proposal; each unset field takes the account's
	// saved default, else the server's.
	Quote *devbox.QuoteOverrides `json:"quote,omitempty"`
	// Reason is why the person wants the box, at most devbox.MaxReasonLen characters. Needed when
	// nothing waits for one and no machine is full.
	Reason string `json:"reason,omitempty"`
}

type proposeDevboxResponse struct {
	ProposalID      string            `json:"proposalId"`
	Provider        string            `json:"provider"`
	CPUs            int               `json:"cpus"`
	RAMGiB          int               `json:"ramGiB"`
	HourlyUSD       float64           `json:"hourlyUsd"`
	EstTotalUSD     float64           `json:"estTotalUsd"`
	IdleTimeoutMin  int               `json:"idleTimeoutMin"`
	HardLifetimeMin int               `json:"hardLifetimeMin"`
	SpendCapUSD     float64           `json:"spendCapUsd"`
	TriggerReason   string            `json:"triggerReason"`
	Repos           []devbox.RepoSpec `json:"repos,omitempty"`
	ExpiresAt       string            `json:"expiresAt"`
	// Limits is what the quote asked for: the request with the defaults filled in.
	Limits devbox.QuoteRequest `json:"limits"`
	// Matches is the listing proposed, or empty when none met Limits: then no proposal was made
	// (ProposalID is empty), Note says so and Closest has the nearest listings, cheapest first.
	Matches []devbox.Spec `json:"matches"`
	Closest []devbox.Spec `json:"closest"`
	Note    string        `json:"note,omitempty"`
}

// devboxProposeDefaults is what the propose form shows: the specs and ceiling a proposal asks for
// when it sets none (the account's saved defaults, else the server's) and the bounds on them.
type devboxProposeDefaults struct {
	Defaults devbox.QuoteRequest `json:"defaults"`
	Saved    bool                `json:"saved"`
	// SavedFields are the account's saved fields alone; an absent one takes the server's default.
	SavedFields       devbox.QuoteOverrides `json:"saved_fields"`
	MaxHourlyLimitUSD float64               `json:"max_hourly_limit_usd"`
	Locations         []string              `json:"locations"`
	HardLifetimeMin   int                   `json:"hard_lifetime_min"`
}

type approveDevboxProposalRequest struct {
	IdleTimeoutMin  *int              `json:"idleTimeoutMin,omitempty"`
	HardLifetimeMin *int              `json:"hardLifetimeMin,omitempty"`
	SpendCapUSD     *float64          `json:"spendCapUsd,omitempty"`
	Repos           []devbox.RepoSpec `json:"repos,omitempty"`
}

type approveDevboxProposalResponse struct {
	ProposalID         string  `json:"proposalId"`
	DevboxID           string  `json:"devboxId"`
	HostName           string  `json:"hostName"`
	Provider           string  `json:"provider"`
	ProviderInstanceID string  `json:"providerInstanceId"`
	State              string  `json:"state"`
	HourlyUSD          float64 `json:"hourlyUsd"`
	IdleTimeoutMin     int     `json:"idleTimeoutMin"`
	HardLifetimeMin    int     `json:"hardLifetimeMin"`
	SpendCapUSD        float64 `json:"spendCapUsd"`
}

// allowDevboxWorkRequest is POST /api/devbox/allowed-work: the workflow needs no login on the
// GitHub repository (owner/name), so its runs there may go to a burst devbox.
type allowDevboxWorkRequest struct {
	WorkflowID string `json:"workflowId"`
	Repository string `json:"repository"`
}

type addDevboxRepoRequest struct {
	Repo      string `json:"repo"`
	Directory string `json:"directory,omitempty"`
}

type addDevboxRepoResponse struct {
	DevboxID  string            `json:"devboxId"`
	HostName  string            `json:"hostName"`
	Repo      string            `json:"repo"`
	Directory string            `json:"directory,omitempty"`
	Repos     []devbox.RepoSpec `json:"repos"`
	CommandID string            `json:"commandId,omitempty"`
}

type verifyDevboxResponse struct {
	DevboxID string `json:"devboxId"`
	HostName string `json:"hostName"`
	State    string `json:"state"`
}

// endDevboxResponse is POST /api/devboxes/{id}/end: the box as it is now, on its way out.
type endDevboxResponse struct {
	DevboxID string `json:"devboxId"`
	HostName string `json:"hostName"`
	State    string `json:"state"`
}

// The run page's stream (GET /api/workflow-runs/{id}/stream): what it sends, by event name.

// runStreamRun is the run's state: "run" when it changes, and "done" when the stream ends.
type runStreamRun struct {
	Status          string `json:"status"`
	StatusLabel     string `json:"statusLabel"`
	Step            int    `json:"step"`
	StepTitle       string `json:"stepTitle"`
	CurrentActivity string `json:"currentActivity"`
	Terminal        bool   `json:"terminal"`
}

// runStreamAgent is one of the run's agents: its project finder, its orchestrator, or a sub-agent.
type runStreamAgent struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Status   string `json:"status"`
	ParentID string `json:"parentId"`
	Depth    int    `json:"depth"`
	Role     string `json:"role"` // project, orchestrator, sub-agent
	URL      string `json:"url"`  // its transcript page
}

// runStreamAgents is "agents": the run's agents, in tree order, whenever they change.
type runStreamAgents struct {
	Agents []runStreamAgent `json:"agents"`
	Note   string           `json:"note"` // why none of their messages are there, or what is missing from them; "" for nothing
}

// runStreamEvent is "run_event": one of the run's events (a move, an ask, a reply, an activity
// update), rendered as the page shows it.
type runStreamEvent struct {
	ID          int64     `json:"id"`
	Kind        string    `json:"kind"`
	Step        *int      `json:"step"`
	ToStep      *int      `json:"toStep"`
	StepTitle   string    `json:"stepTitle"`
	ToStepTitle string    `json:"toStepTitle"`
	At          time.Time `json:"at" tstype:"string"`
	HTML        string    `json:"html"`
	Transition  bool      `json:"transition"` // a move between steps, an ask, a reply, the start or the end
}

// runStreamBlock is one transcript block (a message, reasoning, or a run of tool calls), rendered
// as the agent's transcript page shows it.
type runStreamBlock struct {
	Seq  int        `json:"seq"`
	At   *time.Time `json:"at" tstype:"string | null"`
	Kind string     `json:"kind"`
	HTML string     `json:"html"`
}

// runStreamBlocks is "blocks": an agent's blocks from seq From on, which replace the ones the page
// has from there (all of them when Reset: a new transcript). Truncated: earlier blocks were left
// out; the whole transcript is at URL.
type runStreamBlocks struct {
	AgentID   string           `json:"agentId"`
	Epoch     string           `json:"epoch"`
	From      int              `json:"from"`
	Reset     bool             `json:"reset"`
	Truncated bool             `json:"truncated"`
	URL       string           `json:"url"`
	Blocks    []runStreamBlock `json:"blocks"`
}
