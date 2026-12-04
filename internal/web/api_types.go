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

type grimmCreateSessionResponse struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type grimmWorktreeDiffResponse struct {
	CommandID   string `json:"commandId"`
	NoWorkspace bool   `json:"noWorkspace,omitempty"`
}

type grimmArchiveSessionRequest struct {
	DeleteWorktree bool `json:"deleteWorktree"`
}

type grimmArchiveSessionResponse struct {
	Status  string `json:"status"`
	NextURL string `json:"nextUrl"`
}

type grimmMessageRequest struct {
	Text           string `json:"text"`
	DeviceID       string `json:"deviceId,omitempty"`
	SubscriptionID string `json:"subscriptionId,omitempty"`
	IsPhone        *bool  `json:"isPhone,omitempty"`
}

type grimmMessageResponse struct {
	MessageID int64 `json:"messageId"`
}

type grimmPresenceRequest struct {
	SubscriptionID string `json:"subscriptionId"`
	Visible        bool   `json:"visible"`
	Focused        bool   `json:"focused"`
}

type grimmWorkerMessageRequest struct {
	Text string `json:"text"`
}

type grimmMessageTextResponse struct {
	Message string `json:"message"`
}

type grimmArchiveWorkersResponse struct {
	Archived []string `json:"archived"`
}

type grimmDirectiveAddRequest struct {
	Text string `json:"text"`
}

type grimmDirectiveAddResponse struct {
	Seq      int      `json:"seq"`
	PushedTo []string `json:"pushedTo"`
}

type grimmReadFileRequest struct {
	Path string `json:"path"`
}

type grimmReadFileResponse struct {
	CommandID string `json:"commandId"`
	Path      string `json:"path"`
	Name      string `json:"name"`
}

type decideProposalRequest struct {
	Reason  string                            `json:"reason,omitempty"`
	Secrets []workflow.LaunchSecretSubmission `json:"secrets,omitempty"`
}

type decideProposalResponse struct {
	Decision string `json:"decision"`
}

// approveProposalsBatchRequest is POST /api/workflow-proposals/approve-batch: up to
// maxBatchApprove proposal IDs, each different.
type approveProposalsBatchRequest struct {
	IDs []string `json:"ids"`
}

// approveProposalsBatchResult is one proposal's outcome: "approved", "conflict" (no longer
// pending: already decided, expired or stale), "not_found", "needs_individual" (it declares
// secret slots, filled one proposal at a time) or "error".
type approveProposalsBatchResult struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type approveProposalsBatchResponse struct {
	Results []approveProposalsBatchResult `json:"results"`
}

type replyToRunRequest struct {
	Text    string `json:"text"`
	Approve bool   `json:"approve,omitempty"`
}

type submitRunSecretsRequest struct {
	Secrets []workflow.SecretSubmission `json:"secrets"`
	Text    string                      `json:"text,omitempty"`
	Approve bool                        `json:"approve,omitempty"`
}

// SSE payloads for GET /api/grimm/sessions/{id}/stream and
// GET /api/grimm/sessions/{id}/workers/{name}/stream.

type grimmThreadDelta struct {
	ItemID string `json:"item_id"`
	Kind   string `json:"kind"`
	Offset int    `json:"offset"`
	Append string `json:"append"`
}

type grimmStreamStateEvent struct {
	Session    json.RawMessage   `json:"session" tstype:"GrimmSession"`
	Workers    []json.RawMessage `json:"workers" tstype:"GrimmWorker[]"`
	Directives []json.RawMessage `json:"directives" tstype:"GrimmDirective[]"`
	Quota      []json.RawMessage `json:"quota" tstype:"GrimmQuotaCandidate[]"`
}

type grimmStreamThreadEvent struct {
	Items  []json.RawMessage  `json:"items" tstype:"GrimmThreadItem[] | null"`
	Deltas []grimmThreadDelta `json:"deltas,omitempty"`
	Reset  bool               `json:"reset"`
	More   bool               `json:"more"`
	Before string             `json:"before,omitempty"`
}

type grimmStreamBusEvent struct {
	Items []json.RawMessage `json:"items" tstype:"GrimmBusMessage[] | null"`
}

type grimmStreamActivityEvent struct {
	Items []json.RawMessage `json:"items" tstype:"unknown[] | null"`
}

type grimmStreamWorkflowRunsEvent struct {
	Items []json.RawMessage `json:"items" tstype:"GrimmWorkflowItem[] | null"`
}

// grimmNowRunningItem is one grimm_now_running row: a working worker or an unfinished linked run.
type grimmNowRunningItem struct {
	Kind         string     `json:"kind"` // worker or run
	ItemKey      string     `json:"item_key"`
	Title        string     `json:"title"`
	Role         string     `json:"role"`
	Status       string     `json:"status"`
	Host         string     `json:"host"`
	RunID        string     `json:"run_id"`
	Since        *time.Time `json:"since" tstype:"string | null"`
	Step         *int       `json:"step"`
	StepCount    *int       `json:"step_count"`
	StepTitle    string     `json:"step_title"`
	StepSince    *time.Time `json:"step_since" tstype:"string | null"`
	ETA          *time.Time `json:"eta" tstype:"string | null"`
	ETAEstimated bool       `json:"eta_estimated"`
	WaitKind     string     `json:"wait_kind"`
	WaitReason   string     `json:"wait_reason"`
}

// grimmSessionConnection is the session's grimm_session_connection row, for the reconnect banner.
type grimmSessionConnection struct {
	State            string `json:"state"` // ok, host_offline, paseo_down, reconnecting, restarting or retrying
	Host             string `json:"host"`
	HostAvailability string `json:"host_availability"`
	PaseoError       string `json:"paseo_error"`
	QueuedMessages   int    `json:"queued_messages"`
}

type grimmStreamNowEvent struct {
	Items      []grimmNowRunningItem  `json:"items"`
	Connection grimmSessionConnection `json:"connection"`
}

type grimmStreamDevboxProposalsEvent struct {
	Items []json.RawMessage `json:"items" tstype:"DevboxProposal[] | null"`
}

type proposeDevboxRequest struct {
	// SessionID is the Grimm session to post the card in; default: the latest active one.
	SessionID string            `json:"sessionId,omitempty"`
	Repos     []devbox.RepoSpec `json:"repos,omitempty"`
}

type proposeDevboxResponse struct {
	ProposalID      string            `json:"proposalId"`
	SessionID       string            `json:"sessionId"`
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

type grimmStreamHostResourcesEvent struct {
	Host string `json:"host"`
}

type grimmWorkerStreamEntriesEvent struct {
	Items []json.RawMessage `json:"items" tstype:"GrimmLogEntry[]"`
	Reset bool              `json:"reset"`
}
