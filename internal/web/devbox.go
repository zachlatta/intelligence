package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/devbox"
)

func (a *app) devboxRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/devbox/proposals", a.write(a.devboxPropose))
	mux.HandleFunc("POST /api/devbox/proposals/{id}/approve", a.write(a.devboxProposalApprove))
	mux.HandleFunc("POST /api/devbox/proposals/{id}/deny", a.write(a.devboxProposalDeny))
	mux.HandleFunc("GET /api/devboxes", a.read(a.devboxesGet))
	mux.HandleFunc("GET /api/devboxes/stream", a.read(a.devboxesStream))
}

// devboxPropose quotes a burst devbox now, for the person asking: the detector's checks without its
// queue threshold. The pending proposal shows as a card to approve or deny like any other.
func (a *app) devboxPropose(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxDet == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req proposeDevboxRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		p, err := a.devboxDet.Propose(r.Context(), v.acct.ID, v.acct.Username, req.SessionID)
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(proposeDevboxResponse{
			ProposalID:      p.ID,
			SessionID:       p.SessionID,
			Provider:        p.Provider,
			CPUs:            p.Spec.CPUs,
			RAMGiB:          p.Spec.RAMGiB,
			HourlyUSD:       p.HourlyUSD,
			EstTotalUSD:     p.EstTotalUSD,
			IdleTimeoutMin:  p.IdleTimeoutMin,
			HardLifetimeMin: p.HardLifetimeMin,
			SpendCapUSD:     p.SpendCapUSD,
			TriggerReason:   p.TriggerReason,
			ExpiresAt:       p.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
}

// devboxProposalApprove approves a proposal and returns once the box is recorded (state
// provisioning); Create goes on in the background, so leaving the page does not cancel it.
func (a *app) devboxProposalApprove(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxDet == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req approveDevboxProposalRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		id := r.PathValue("id")
		inst, err := a.devboxDet.ApproveProposal(r.Context(), v.acct.ID, id, v.acct.Username, devbox.ApprovalOpts{
			IdleTimeoutMin:  req.IdleTimeoutMin,
			HardLifetimeMin: req.HardLifetimeMin,
			SpendCapUSD:     req.SpendCapUSD,
		})
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		var idleMin, hardMin int
		_ = a.cfg.DB.QueryRow(r.Context(), `SELECT idle_timeout_min, hard_lifetime_min FROM devbox_proposals WHERE id = $1`, id).
			Scan(&idleMin, &hardMin)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(approveDevboxProposalResponse{
			ProposalID:         id,
			DevboxID:           inst.ID,
			HostName:           inst.HostName,
			Provider:           inst.Provider,
			ProviderInstanceID: inst.ProviderInstanceID,
			State:              inst.State,
			HourlyUSD:          inst.HourlyUSD,
			IdleTimeoutMin:     idleMin,
			HardLifetimeMin:    hardMin,
			SpendCapUSD:        inst.SpendCapUSD,
		})
	}
}

func (a *app) devboxProposalDeny(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxDet == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req struct{}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.devboxDet.DenyProposal(r.Context(), v.acct.ID, r.PathValue("id"), v.acct.Username); err != nil {
			devboxHTTPError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func devboxHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devbox.ErrProposalNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, devbox.ErrInvalidCaps):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, devbox.ErrProposalNotPending),
		errors.Is(err, devbox.ErrProposalPending),
		errors.Is(err, devbox.ErrProposalExpired),
		errors.Is(err, devbox.ErrMaxActiveBoxes),
		errors.Is(err, devbox.ErrMonthlyBudgetExceeded),
		errors.Is(err, devbox.ErrBoxSpendCapExceeded):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// grimmSendDevboxProposals reads the account's pending and recent burst devbox proposals through
// the viewer's read-only pool and pushes a `devbox_proposals` SSE event when anything changed.
func grimmSendDevboxProposals(ctx context.Context, p *pgxpool.Pool, w http.ResponseWriter, flusher http.Flusher, eventID string, last *string) error {
	items, err := grimmJSON(ctx, p, `SELECT to_jsonb(p) FROM devbox_proposal_status p
		WHERE p.effective_status = 'pending' OR p.created_at > now() - interval '24 hours'
		ORDER BY p.created_at DESC LIMIT 20`)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(grimmStreamDevboxProposalsEvent{Items: items})
	if string(b) == *last {
		return nil
	}
	*last = string(b)
	return writeSSE(w, flusher, "devbox_proposals", eventID, json.RawMessage(b))
}
