package web

import (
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

type proposeDevboxRequest struct {
	Repos []devbox.RepoSpec `json:"repos,omitempty"`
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
