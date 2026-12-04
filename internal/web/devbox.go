package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/devbox"
)

func (a *app) devboxRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/devbox/proposals", a.write(a.devboxPropose))
	mux.HandleFunc("POST /api/devbox/proposals/{id}/approve", a.write(a.devboxProposalApprove))
	mux.HandleFunc("POST /api/devbox/proposals/{id}/deny", a.write(a.devboxProposalDeny))
	mux.HandleFunc("GET /api/devboxes", a.read(a.devboxesGet))
	mux.HandleFunc("GET /api/devboxes/stream", a.read(a.devboxesStream))
	mux.HandleFunc("POST /api/devboxes/{id}/repos", a.devboxAddRepoRoute)
	mux.HandleFunc("POST /api/devboxes/{id}/verify", a.devboxVerifyRoute)
	mux.HandleFunc("POST /api/devbox-images", a.hostWrite(a.devboxImageRegister))
	mux.HandleFunc("POST /api/devbox-images/{version}/activate", a.hostWrite(a.devboxImageActivate))
}

// devboxImagePublisher is the image catalog if host may publish to it; otherwise it has answered.
// Only a permanent host named in DEVBOXES_IMAGE_PUBLISHERS may: a devbox never picks its image.
func (a *app) devboxImagePublisher(w http.ResponseWriter, r *http.Request, host string) *devbox.Images {
	if a.devboxRec == nil || a.devboxRec.Images == nil {
		http.Error(w, "devbox images are not configured on this server", http.StatusServiceUnavailable)
		return nil
	}
	imgs := a.devboxRec.Images
	var ephemeral bool
	// A burst devbox always has its hosts row (Provision makes it); a host that has not reported
	// yet has none and is not ephemeral.
	if err := a.devboxRec.DB.QueryRow(r.Context(), `SELECT coalesce((SELECT ephemeral FROM hosts WHERE name = $1), false)`,
		host).Scan(&ephemeral); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil
	}
	if ephemeral || !imgs.MayPublish(host) {
		http.Error(w, host+" may not publish devbox images (DEVBOXES_IMAGE_PUBLISHERS)", http.StatusForbidden)
		return nil
	}
	return imgs
}

// devboxImageRegister records a build from its manifest.json (the body) and answers presigned PUT
// URLs for its tarball, manifest and .sha256.
func (a *app) devboxImageRegister(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		imgs := a.devboxImagePublisher(w, r, host)
		if imgs == nil {
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		up, err := imgs.Register(r.Context(), raw, host)
		if err != nil {
			devboxImageHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(up)
	}
}

// devboxImageActivate checks an uploaded build and makes it the image new boxes install (or rolls
// back to a retired one), then prunes old images.
func (a *app) devboxImageActivate(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		imgs := a.devboxImagePublisher(w, r, host)
		if imgs == nil {
			return
		}
		res, err := imgs.Activate(r.Context(), r.PathValue("version"), host)
		if err != nil {
			devboxImageHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}
}

func devboxImageHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devbox.ErrImageNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, devbox.ErrImageManifest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, devbox.ErrImageExists), errors.Is(err, devbox.ErrImagePruned), errors.Is(err, devbox.ErrImageNotUploaded):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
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
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		p, err := a.devboxDet.ProposeWithOpts(r.Context(), v.acct.ID, v.acct.Username, req.SessionID, devbox.ProposeOpts{
			Repos: req.Repos,
		})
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
			Repos:           p.Repos,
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
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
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
			Repos:           req.Repos,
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

func (a *app) devboxAddRepoRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.devboxAddRepo(acct.ID) })(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc { return a.devboxAddRepo(v.acct.ID) })(w, r)
}

func (a *app) devboxAddRepo(accountID int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxRec == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req addDevboxRepoRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		spec, err := devbox.ParseRepoSpecString(req.Repo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Directory != "" {
			spec.Directory = req.Directory
		}
		res, err := a.devboxRec.AddRepo(r.Context(), accountID, r.PathValue("id"), spec)
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		writeJSON(w, addDevboxRepoResponse{
			DevboxID:  res.DevboxID,
			HostName:  res.HostName,
			Repo:      res.Repo,
			Directory: res.Directory,
			Repos:     res.Repos,
			CommandID: res.CommandID,
		})
	}
}

func (a *app) devboxVerifyRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.devboxVerify(acct.ID) })(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc { return a.devboxVerify(v.acct.ID) })(w, r)
}

func (a *app) devboxVerify(accountID int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxRec == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		inst, err := a.devboxRec.RequestVerify(r.Context(), accountID, r.PathValue("id"))
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		writeJSON(w, verifyDevboxResponse{
			DevboxID: inst.ID,
			HostName: inst.HostName,
			State:    inst.State,
		})
	}
}

func devboxHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devbox.ErrProposalNotFound),
		errors.Is(err, devbox.ErrDevboxNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, devbox.ErrInvalidCaps),
		errors.Is(err, devbox.ErrInvalidRepo):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, devbox.ErrProposalNotPending),
		errors.Is(err, devbox.ErrProposalPending),
		errors.Is(err, devbox.ErrProposalExpired),
		errors.Is(err, devbox.ErrMaxActiveBoxes),
		errors.Is(err, devbox.ErrMonthlyBudgetExceeded),
		errors.Is(err, devbox.ErrBoxSpendCapExceeded),
		errors.Is(err, devbox.ErrDevboxNotActive):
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
