package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (a *app) proposalURL(r *http.Request, id string) string {
	return requestOrigin(a.cfg, r) + "/workflow-proposals/" + id
}

// proposedAnswer is what the proposer hears: the proposal, and where the owner decides it, or, when a grant of
// the owner's pre-approved it, what it made. Of a change for several bots (botIds) it is the first one, whose
// page shows all that are the same change, with each in Proposals.
type proposedAnswer struct {
	ID           string        `json:"id"`
	Status       string        `json:"status"` // pending, or applied when autoApproved
	ApprovalURL  string        `json:"approvalURL"`
	EmbedURL     string        `json:"embedURL,omitempty"` // the MCP tool's, for the card in the chat
	Warning      string        `json:"warning,omitempty"`
	AutoApproved bool          `json:"autoApproved"`
	OnBehalfOf   bool          `json:"onBehalfOf,omitempty"`  // approved for the owner, with agentTokenId and its action grant
	PreApproval  string        `json:"preApproval,omitempty"` // own_routine: a bot's change to its own routine, which takes no grant
	AgentTokenID string        `json:"agentTokenId,omitempty"`
	Grant        string        `json:"grant,omitempty"`
	StartedRunID string        `json:"startedRunId,omitempty"`
	WorkflowID   string        `json:"workflowId,omitempty"`
	BotID        string        `json:"botId,omitempty"`
	Replayed     bool          `json:"replayed,omitempty"`         // filed by an earlier request with the same idempotency key
	Note         string        `json:"autoApprovalNote,omitempty"` // why it waits, when it might have been pre-approved
	Proposals    []proposedBot `json:"proposals,omitempty"`
}

type proposedBot struct {
	Bot         string `json:"bot"` // as the request names it
	ID          string `json:"id"`
	ApprovalURL string `json:"approvalURL"`
}

// propose files req as proposer's, for each bot when it names several, and applies it at once when with covers it.
func (a *app) propose(ctx context.Context, r *http.Request, account int64, proposer string, req workflow.ProposalRequest, with workflow.Preapproval) (proposedAnswer, error) {
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		if named := strings.TrimSpace(req.IdempotencyKey); named != "" && named != key {
			return proposedAnswer{}, &workflow.Refusal{Msg: "idempotencyKey and the Idempotency-Key header differ: send one"}
		}
		req.IdempotencyKey = key
	}
	filing, err := a.wf.File(ctx, account, proposer, req, with)
	if err != nil {
		return proposedAnswer{}, err
	}
	first := filing.Proposals[0]
	out := proposedAnswer{ID: first.ID, Status: first.Status, ApprovalURL: a.proposalURL(r, first.ID),
		AutoApproved: filing.Grant != "", OnBehalfOf: filing.Grant != "", AgentTokenID: filing.TokenID, Grant: filing.Grant,
		StartedRunID: first.StartedRunID, WorkflowID: first.WorkflowID, BotID: first.BotID, Replayed: filing.Replayed, Note: filing.Note}
	if filing.OwnRoutine {
		out.AutoApproved, out.PreApproval = true, "own_routine"
	}
	if req.BotIDs == nil {
		out.Warning = a.proposalHostWarning(ctx, req)
		return out, nil
	}
	for _, p := range filing.Proposals {
		out.Proposals = append(out.Proposals, proposedBot{Bot: p.Bot, ID: p.ID, ApprovalURL: a.proposalURL(r, p.ID)})
	}
	return out, nil
}

// proposeWorkflow: POST /api/workflow-proposals (workflow.ProposalRequest) with a host's key, and an agent
// approval token (X-Intelligence-Agent-Token) or the bot turn it is from (X-Intelligence-Bot-Turn) for a change
// that a grant pre-approves: 201, or 200 for a request made before with the same idempotency key.
func (a *app) proposeWorkflow(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.ProposalRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		ctx, with, err := a.hostPreapproval(r, acct.ID, host, &req)
		if err != nil {
			workflowError(w, err)
			return
		}
		a.answerProposed(w, r.WithContext(ctx), acct.ID, host, req, with)
	}
}

// answerProposed files req from host's agent and answers with what became of it.
func (a *app) answerProposed(w http.ResponseWriter, r *http.Request, account int64, host string, req workflow.ProposalRequest, with workflow.Preapproval) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := workflow.WithProposalFilerAgent(r.Context(), r.Header.Get(workflow.AgentHeader))
	if id := cmp.Or(r.PathValue("id"), strings.TrimSpace(r.Header.Get(workflow.BotTurnHeader))); a.provenTurn(r, id) || r.PathValue("id") != "" && workflow.FromTurnContainer(ctx) {
		ctx = workflow.WithProvenTurn(ctx, id)
	}
	turn, b, err := a.proposalTurn(r, account, host)
	if err != nil {
		botAnswer(w, err)
		return
	}
	// A covered change or a replay asks nobody. If it would wait, release the
	// filing locks before GateAsk and recheck under the lock in filingStillAsks.
	with.CheckPending = turn != ""
	out, err := a.propose(ctx, r, account, "host:"+host, req, with)
	if errors.Is(err, workflow.ErrProposalNeedsCheck) {
		if _, err := a.bots.GateAsk(ctx, account, host, turn, bot.AskGate{Check: req.Check, Filing: &req}); err != nil {
			botAnswer(w, err)
			return
		}
		with.CheckPending = false
		out, err = a.propose(a.liveChecked(ctx, b), r, account, "host:"+host, req, with)
	}
	switch {
	case errors.Is(err, workflow.ErrAgentTokenInvalid) || errors.Is(err, workflow.ErrNoBotAgentSession):
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	case err != nil:
		workflowError(w, err)
		return
	}
	w.Header().Set("Location", out.ApprovalURL)
	w.Header().Set("Content-Type", "application/json")
	if !out.Replayed {
		w.WriteHeader(http.StatusCreated)
	}
	_ = json.NewEncoder(w).Encode(out)
}

// tokenPreapproval is the agent approval token r shows beside its own credential, for account.
func (a *app) tokenPreapproval(r *http.Request, account int64) (workflow.Preapproval, error) {
	raw := strings.TrimSpace(r.Header.Get(workflow.AgentTokenHeader))
	if raw == "" {
		return workflow.Preapproval{}, nil
	}
	t, err := a.wf.AgentTokenByToken(r.Context(), raw)
	if err != nil && !errors.Is(err, workflow.ErrAgentTokenInvalid) {
		return workflow.Preapproval{}, err
	}
	if t.Account != account { // another account's is no more than an unknown one, and leaves no trace there
		t, err = workflow.AgentToken{}, workflow.ErrAgentTokenInvalid
	}
	return workflow.Preapproval{Token: t, AgentID: r.Header.Get(workflow.AgentHeader), Err: err}, nil
}

// hostPreapproval is what a request with host's key shows for having its proposal approved at once: a token, or
// the turn of a bot that host runs, whose session then counts. The bot of a turn it names is the filer on record
// (workflow.WithFilingBot) all the same when the turn is over or in a container, or a token is shown.
func (a *app) hostPreapproval(r *http.Request, account int64, host string, req *workflow.ProposalRequest) (context.Context, workflow.Preapproval, error) {
	ctx := r.Context()
	id := strings.TrimSpace(r.Header.Get(workflow.BotTurnHeader))
	if id != "" {
		filer, err := a.bots.TurnBot(ctx, account, host, id)
		if err != nil && !errors.Is(err, bot.ErrNotFound) {
			return ctx, workflow.Preapproval{}, err
		}
		if filer != "" {
			ctx = workflow.WithFilingBot(ctx, filer)
		}
	}
	if r.Header.Get(workflow.AgentTokenHeader) != "" || id == "" {
		with, err := a.tokenPreapproval(r, account)
		return ctx, with, err
	}
	nothing := func(err error) (context.Context, workflow.Preapproval, error) {
		var no *bot.Error
		if errors.Is(err, bot.ErrNotFound) || errors.As(err, &no) {
			return ctx, workflow.Preapproval{Err: &workflow.Refusal{Forbidden: true, Msg: "no bot's session pre-approves this: " + err.Error(), Reason: audit.Reason("no bot's session pre-approves this: %s", err)}}, nil
		}
		return ctx, workflow.Preapproval{}, err
	}
	turn, err := a.bots.OutwardTurn(ctx, account, host, id)
	if err != nil {
		return nothing(err)
	}
	if runtime, _, _, err := a.bots.TurnContainer(ctx, account, host, id); err != nil {
		return nothing(err)
	} else if runtime == bot.RuntimeContainer { // only its own route binds the caller to its container
		return nothing(bot.Refuse(http.StatusForbidden, "a container turn files with its own route"))
	}
	b, err := a.bots.Get(ctx, account, turn.BotID)
	if err != nil {
		return nothing(err)
	}
	return a.turnPreapproval(r, account, turn, b, req)
}

// turnPreapproval is the live session of b, whose turn files req, or the last one that ended with Err set.
func (a *app) turnPreapproval(r *http.Request, account int64, turn bot.Turn, b bot.Bot, req *workflow.ProposalRequest) (context.Context, workflow.Preapproval, error) {
	ctx := workflow.WithTurnCallerAgent(workflow.WithBotTurn(workflow.WithFilingBot(r.Context(), b.ID), turn.ID), r.Header.Get(workflow.AgentHeader))
	as := workflow.BotSessionAgentID(b.Slug)
	if strings.TrimSpace(req.ProposedBy) == "" {
		req.ProposedBy = as
	}
	t, err := a.wf.BotAgentSession(ctx, account, b.ID)
	if err != nil && !errors.Is(err, workflow.ErrNoBotAgentSession) {
		return ctx, workflow.Preapproval{}, err
	}
	if err != nil { // what is refused for want of a session is in the log of the last one
		ended, eerr := a.wf.EndedBotAgentSession(ctx, account, b.ID)
		if eerr != nil && !errors.Is(eerr, workflow.ErrNotFound) {
			return ctx, workflow.Preapproval{}, eerr
		}
		t = ended
	}
	return ctx, workflow.Preapproval{Token: t, AgentID: as, Err: err}, nil
}

// proposalHostWarning is what the proposer of a run on a burst devbox is told ("" for any other):
// the box has none of the account's logins. The reviewer sees the same before approving.
func (a *app) proposalHostWarning(ctx context.Context, req workflow.ProposalRequest) string {
	host := strings.TrimSpace(req.Host)
	if req.Operation != "run" || host == "" || host == workflow.HostAuto {
		return ""
	}
	if box, err := workflow.IsDevbox(ctx, a.cfg.DB, host); err != nil || !box {
		return ""
	}
	return workflow.DevboxNoLogins(host)
}

func (a *app) withdrawProposal(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		if err := a.wf.Withdraw(r.Context(), acct.ID, "host:"+host, r.PathValue("id"), body.Reason); err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]string{"status": "withdrawn"})
	}
}

func (a *app) decideProposal(action string) func(viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			var body decideProposalRequest
			if !decodeJSON(w, r, &body) {
				return
			}
			if body.Revision < 0 {
				http.Error(w, "revision must be positive", http.StatusBadRequest)
				return
			}
			var err error
			if action == "reopen" {
				if len(body.Secrets) > 0 {
					http.Error(w, "secrets can only be attached when approving a run proposal", http.StatusBadRequest)
					return
				}
				err = a.wf.Reopen(r.Context(), v.acct.ID, r.PathValue("id"))
			} else {
				err = a.decideShownProposal(r, v, r.PathValue("id"), action, body)
			}
			if err != nil {
				workflowError(w, err)
				return
			}
			writeJSON(w, decideProposalResponse{Decision: action})
		}
	}
}

// maxBatchApprove is the most proposals one batch decision takes. Only changes to bots may go over
// maxBatchMixed: one card shows one change once and lists every bot it is for, so however many bots
// that is, all of it was read. Other proposals each say something of their own.
const (
	maxBatchApprove = workflow.MaxBotsAtOnce
	maxBatchMixed   = 10
)

// checkBatch checks a batch decision's proposal ids and reviewed revisions, writes them in one
// spelling, and answers for one it refuses.
func checkBatch(w http.ResponseWriter, r *http.Request, v viewer, ids []string, reviewed map[string]int) (map[string]int, bool) {
	refuse := func(format string, args ...any) (map[string]int, bool) {
		http.Error(w, fmt.Sprintf(format, args...), http.StatusBadRequest)
		return nil, false
	}
	if len(ids) == 0 {
		return refuse("ids: give at least one proposal id")
	}
	if len(ids) > maxBatchApprove {
		return refuse("ids: at most %d proposals at once", maxBatchApprove)
	}
	seen := map[string]bool{}
	for i, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if !proposalIDRe.MatchString(id) {
			return refuse("ids[%d]: %q is not a proposal id", i, ids[i])
		}
		if seen[id] {
			return refuse("ids[%d]: %s is listed twice", i, id)
		}
		seen[id] = true
		ids[i] = id
	}
	revisions := make(map[string]int, len(reviewed))
	for k, rev := range reviewed {
		if rev <= 0 {
			return refuse("revisions[%q]: revision must be positive", k)
		}
		revisions[strings.ToLower(strings.TrimSpace(k))] = rev
	}
	if len(ids) > maxBatchMixed {
		var other bool
		if err := v.pool.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM workflow_proposals WHERE id = ANY($1::uuid[]) AND operation <> 'bot_update')`, ids).Scan(&other); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return nil, false
		}
		if other {
			return refuse("ids: at most %d proposals at once (%d when all of them change bots)", maxBatchMixed, maxBatchApprove)
		}
	}
	return revisions, true
}

// approveProposalsBatch is POST /api/workflow-proposals/approve-batch {"ids": [...]}: a signed-in
// human approves several pending proposals in one click. Each is approved as the single approve
// does, in its own transaction, upstream proposals before their dependents; one that fails leaves
// the rest. A proposal with secret slots, or for a burst devbox (whose warning is on its own page),
// is left for individual review.
func (a *app) approveProposalsBatch(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var body approveProposalsBatchRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		revisions, ok := checkBatch(w, r, v, body.IDs, body.Revisions)
		if !ok {
			return
		}
		plan, err := a.wf.PlanBatchApproval(r.Context(), v.acct.ID, body.IDs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		results := make([]approveProposalsBatchResult, 0, len(plan.Order))
		for _, id := range plan.Order {
			if n := plan.SecretSlots[id]; n > 0 {
				slots := "secret slots"
				if n == 1 {
					slots = "a secret slot"
				}
				results = append(results, approveProposalsBatchResult{ID: id, Status: "needs_individual",
					Message: "declares " + slots + "; approve it on its own"})
				continue
			}
			ctx := workflow.DecidedTogether(r.Context())
			if rev := revisions[id]; rev > 0 {
				ctx = workflow.WithExpectedProposalRevision(ctx, rev)
			}
			err := a.wf.DecideWithSecrets(ctx, v.acct.ID, v.acct.Username, id, "approve", "", nil)
			results = append(results, batchApproveResult(id, err))
		}
		a.wf.TellOfDecisions(r.Context())
		writeJSON(w, approveProposalsBatchResponse{Results: results})
	}
}

// rejectProposalsBatch is POST /api/workflow-proposals/reject-batch {"ids": [...], "revisions": {...}, "reason": "..."}:
// a signed-in human turns down several pending proposals in one click (leaving any unticked proposal open).
func (a *app) rejectProposalsBatch(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var body rejectProposalsBatchRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		revisions, ok := checkBatch(w, r, v, body.IDs, body.Revisions)
		if !ok {
			return
		}
		reason := strings.TrimSpace(body.Reason)
		if reason == "" {
			reason = "Not now"
		}
		results := make([]rejectProposalsBatchResult, 0, len(body.IDs))
		for _, id := range body.IDs {
			ctx := workflow.DecidedTogether(r.Context())
			if rev := revisions[id]; rev > 0 {
				ctx = workflow.WithExpectedProposalRevision(ctx, rev)
			}
			err := a.wf.DecideWithSecrets(ctx, v.acct.ID, v.acct.Username, id, "reject", reason, nil)
			results = append(results, batchRejectResult(id, err))
		}
		a.wf.TellOfDecisions(r.Context())
		writeJSON(w, rejectProposalsBatchResponse{Results: results})
	}
}

func batchRejectResult(id string, err error) rejectProposalsBatchResult {
	var ref *workflow.Refusal
	switch {
	case err == nil:
		return rejectProposalsBatchResult{ID: id, Status: "rejected"}
	case errors.Is(err, workflow.ErrNotFound):
		return rejectProposalsBatchResult{ID: id, Status: "not_found", Message: "no such proposal in this account"}
	case errors.As(err, &ref) && ref.Conflict:
		return rejectProposalsBatchResult{ID: id, Status: "conflict", Message: ref.Msg}
	case errors.As(err, &ref):
		return rejectProposalsBatchResult{ID: id, Status: "error", Message: ref.Msg}
	default:
		return rejectProposalsBatchResult{ID: id, Status: "error", Message: err.Error()}
	}
}

var proposalIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func batchApproveResult(id string, err error) approveProposalsBatchResult {
	var ref *workflow.Refusal
	switch {
	case err == nil:
		return approveProposalsBatchResult{ID: id, Status: "approved"}
	case errors.Is(err, workflow.ErrNotFound):
		return approveProposalsBatchResult{ID: id, Status: "not_found", Message: "no such proposal in this account"}
	case errors.As(err, &ref) && ref.Conflict:
		return approveProposalsBatchResult{ID: id, Status: "conflict", Message: ref.Msg}
	case errors.As(err, &ref):
		return approveProposalsBatchResult{ID: id, Status: "error", Message: ref.Msg}
	default:
		return approveProposalsBatchResult{ID: id, Status: "error", Message: err.Error()}
	}
}

// decideShownProposal keeps the authenticated caller and the reviewed revision together
// through the transaction, whether the decision came from the page, a form or JSON.
func (a *app) decideShownProposal(r *http.Request, v viewer, id, action string, body decideProposalRequest) error {
	ctx := workflow.WithExpectedProposalRevision(r.Context(), body.Revision)
	if action == "approve" && body.AcceptNoLogins {
		ctx = workflow.WithDevboxAccepted(ctx)
	}
	return a.wf.DecideWithSecrets(ctx, v.acct.ID, v.acct.Username, id, action, body.Reason, body.Secrets)
}
