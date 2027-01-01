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
	mux.HandleFunc("POST /api/devbox/quote-defaults", a.write(a.devboxQuoteDefaultsSave))
	mux.HandleFunc("PUT /api/devbox/spend-limits/{limit}", a.browserWrite(a.devboxSpendLimitSave))
	mux.HandleFunc("PUT /api/devbox/max-active", a.browserWrite(a.devboxMaxActiveSave))
	mux.HandleFunc("POST /api/devbox/allowed-work", a.write(a.devboxAllowWork))
	mux.HandleFunc("DELETE /api/devbox/allowed-work/{workflow}/{owner}/{name}", a.write(a.devboxDisallowWork))
	mux.HandleFunc("GET /api/devboxes", a.read(a.devboxesGet))
	mux.HandleFunc("GET /api/devboxes/stream", a.read(a.devboxesStream))
	mux.HandleFunc("POST /api/devboxes/{id}/repos", a.devboxAddRepoRoute)
	mux.HandleFunc("POST /api/devboxes/{id}/verify", a.devboxVerifyRoute)
	mux.HandleFunc("POST /api/devboxes/{id}/end", a.browserWrite(a.devboxEnd))
	mux.HandleFunc("POST /api/devbox-images", a.hostWrite(a.devboxImageRegister))
	mux.HandleFunc("POST /api/devbox-images/{version}/activate", a.hostWrite(a.devboxImageActivate))
}

// hostIsEphemeral reports whether host is a burst devbox. One always has its hosts row (Provision makes
// it); a host that has not reported yet has none and is not ephemeral.
func hostIsEphemeral(ctx context.Context, db *pgxpool.Pool, host string) (ephemeral bool, err error) {
	err = db.QueryRow(ctx, `SELECT coalesce((SELECT ephemeral FROM hosts WHERE name = $1), false)`, host).Scan(&ephemeral)
	return ephemeral, err
}

// devboxImagePublisher is the image catalog if host may publish to it; otherwise it has answered.
// Only a permanent host named in DEVBOXES_IMAGE_PUBLISHERS may: a devbox never picks its image.
func (a *app) devboxImagePublisher(w http.ResponseWriter, r *http.Request, host string) *devbox.Images {
	if a.devboxRec == nil || a.devboxRec.Images == nil {
		http.Error(w, "devbox images are not configured on this server", http.StatusServiceUnavailable)
		return nil
	}
	imgs := a.devboxRec.Images
	ephemeral, err := hostIsEphemeral(r.Context(), a.devboxRec.DB, host)
	if err != nil {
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
func (a *app) devboxImageRegister(acct accounts.Account, host string) http.HandlerFunc {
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
		up, err := imgs.Register(r.Context(), raw, acct.ID, host)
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
// back to a retired one). Old images are pruned once it has answered.
func (a *app) devboxImageActivate(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		imgs := a.devboxImagePublisher(w, r, host)
		if imgs == nil {
			return
		}
		res, err := imgs.Activate(r.Context(), r.PathValue("version"), acct.ID, host)
		if err != nil {
			devboxImageHTTPError(w, err)
			return
		}
		writeJSON(w, res)
		a.background(imgs.PruneInBackground)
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
// queue threshold. With nothing waiting and no machine full it needs a reason (422 without one).
// The pending proposal shows as a card to approve or deny like any other.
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
		opts := devbox.ProposeOpts{Repos: req.Repos, Reason: req.Reason}
		if req.Quote != nil {
			opts.Quote = *req.Quote
		}
		p, err := a.devboxDet.ProposeWithOpts(r.Context(), v.acct.ID, v.acct.Username, opts)
		w.Header().Set("Content-Type", "application/json")
		if nl := (*devbox.NoListingError)(nil); errors.As(err, &nl) {
			// Nothing meets the specs right now: an answer, not a failure.
			closest := nl.Closest
			if closest == nil {
				closest = []devbox.Spec{}
			}
			_ = json.NewEncoder(w).Encode(proposeDevboxResponse{
				Limits: nl.Request, Matches: []devbox.Spec{}, Closest: closest,
				Note: "No auction listing matches these specs right now",
			})
			return
		}
		if err != nil {
			w.Header().Del("Content-Type")
			devboxHTTPError(w, err)
			return
		}
		var limits devbox.QuoteRequest
		if p.Spec.Limits != nil {
			limits = *p.Spec.Limits
		}
		_ = json.NewEncoder(w).Encode(proposeDevboxResponse{
			Limits:          limits,
			Matches:         []devbox.Spec{p.Spec},
			Closest:         []devbox.Spec{},
			ProposalID:      p.ID,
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

// devboxEnd ends a burst devbox for its owner: its runs move to the account's own hosts, then it is wiped and
// returned (devbox.Reconciler.RequestEnd). It answers as soon as that is recorded.
func (a *app) devboxEnd(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxRec == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		inst, err := a.devboxRec.RequestEnd(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"))
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		writeJSON(w, endDevboxResponse{DevboxID: inst.ID, HostName: inst.HostName, State: inst.State})
	}
}

// devboxQuoteDefaultsSave saves the account's quote defaults (settings.DevboxQuoteDefaults): each set
// field replaces the server's default for its later proposals; an empty body clears them. It
// answers with the propose form's defaults as they now are.
func (a *app) devboxQuoteDefaultsSave(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.devboxDet == nil {
			http.Error(w, "devbox autoscaling is not configured on this server", http.StatusServiceUnavailable)
			return
		}
		var req devbox.QuoteOverrides
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.devboxDet.SaveQuoteDefaults(r.Context(), v.acct.ID, v.acct.Username, req); err != nil {
			devboxHTTPError(w, err)
			return
		}
		d, err := a.devboxDet.ProposeDefaults(r.Context(), v.acct.ID)
		if err != nil {
			devboxHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(proposeDefaultsView(d))
	}
}

func proposeDefaultsView(d devbox.ProposeDefaults) *devboxProposeDefaults {
	return &devboxProposeDefaults{Defaults: d.Defaults, Saved: d.Saved, SavedFields: d.SavedFields, MaxHourlyLimitUSD: d.MaxHourlyLimitUSD,
		Locations: d.Locations, HardLifetimeMin: d.HardLifetimeMin}
}

func devboxHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devbox.ErrAuctionUnreachable):
		http.Error(w, err.Error()+"; try again in a minute", http.StatusBadGateway)
	case errors.Is(err, devbox.ErrReasonRequired):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, devbox.ErrInvalidQuote), errors.Is(err, devbox.ErrInvalidLimit), errors.Is(err, devbox.ErrInvalidReason):
		http.Error(w, err.Error(), http.StatusBadRequest)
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
		errors.Is(err, devbox.ErrSoldOut),
		errors.Is(err, devbox.ErrDevboxNotActive):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
