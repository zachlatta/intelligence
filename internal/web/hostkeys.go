package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// maxEnrollmentWait bounds ?wait= on a host collecting its key.
const maxEnrollmentWait = time.Minute

// enroll is POST /api/host-enrollments {"host"}: a host asks to join an account. It gets a
// code to show its person, and a secret to collect its key with once the code is entered.
func (a *app) enroll(w http.ResponseWriter, r *http.Request) {
	var req struct{ Host string }
	if !decode(w, r, &req) {
		return
	}
	e, err := a.store.Enroll(r.Context(), req.Host)
	if err != nil {
		accountError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(e)
}

// collectKey is POST /api/host-enrollments/{id}/key?wait=30s, with the enrollment's secret as
// the bearer token: 200 {"key", "host"} once a signed-in account has entered the host's code, 202
// while none has (after waiting up to ?wait for one to), 404 once it expired.
func (a *app) collectKey(w http.ResponseWriter, r *http.Request) {
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 || d > maxEnrollmentWait {
			http.Error(w, fmt.Sprintf("bad wait %q: want a duration up to %s", v, maxEnrollmentWait), http.StatusBadRequest)
			return
		}
		wait = d
	}
	secret, _ := bearerOf(r)
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	claimed, stop := a.changes.Subscribe(fleet.EnrollmentTopic(id)) // before trying: no claim is missed
	defer stop()
	reqCtx := audit.WithActor(r.Context(), anonymousCaller(r))
	for {
		key, host, err := a.store.Collect(reqCtx, id, secret)
		switch {
		case err == nil:
			writeJSON(w, map[string]string{"key": key, "host": host})
			return
		case !errors.Is(err, accounts.ErrNotClaimed):
			accountError(w, err)
			return
		case ctx.Err() != nil:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "waiting for its code to be entered"})
			return
		}
		select {
		case <-ctx.Done():
		case <-claimed:
		}
	}
}

// claimHost is POST /api/host-enrollments/claim {"code"}: the host showing code joins the account.
func (a *app) claimHost(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Code string }
		if !decode(w, r, &req) {
			return
		}
		host, err := a.store.Claim(r.Context(), v.acct, req.Code)
		if err != nil {
			if errors.Is(err, accounts.ErrNoSuchCode) || errors.Is(err, accounts.ErrHostTaken) {
				a.recordRefusal(r, audit.AccountID(v.acct.ID), "host.claim", "host", "", refusalReason(err))
			}
			accountError(w, err)
			return
		}
		a.refreshReleaseHost(r.Context(), host)
		writeJSON(w, map[string]string{"host": host})
	}
}

// removeHost is DELETE /api/hosts/{host}: the host leaves the account, with all it reported.
func (a *app) removeHost(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		if err := a.store.RemoveHost(r.Context(), v.acct.ID, host); err != nil {
			if errors.Is(err, accounts.ErrNoSuchHost) {
				a.recordRefusal(r, audit.AccountID(v.acct.ID), "host.remove", "host", host, "not_found")
			}
			accountError(w, err)
			return
		}
		a.refreshReleaseHost(r.Context(), host)
		w.WriteHeader(http.StatusNoContent)
	}
}

// setIntermittentRoute is POST /api/hosts/{host}/intermittent {"intermittent": true|false}:
// whether the host comes and goes (a laptop). An intermittent host is shown, offered and given new
// work only while it is available (host_status.available); it comes back by itself when it
// reports. Who may set it: hostFlagRoute.
func (a *app) setIntermittentRoute() http.HandlerFunc {
	return a.hostFlagRoute("intermittent", func(ctx context.Context, host string, on bool) error {
		if err := a.reg.SetIntermittent(ctx, host, on); err != nil {
			return err
		}
		a.refreshReleaseHost(ctx, host)
		a.kickQueue(ctx) // unmarked, an ordinary host may start what waited for it
		return nil
	})
}

// setBotTurnsRoute is POST /api/hosts/{host}/bot-turns {"allowed": true|false}: whether bots' turns, which carry their
// private files and chats, may run on the host (fleet.Registry.SetBotTurnsAllowed). The owner's signed-in browser and an agent
// approval token that may edit bots switch it on and off. A host key, any of the account's, only switches it off: with one alone,
// whoever has a computer could have the bots' files sent there.
func (a *app) setBotTurnsRoute() http.HandlerFunc {
	set := func(account int64, change func(ctx context.Context, host string, on bool) error) http.HandlerFunc {
		return a.setHostFlag(account, "allowed", func(ctx context.Context, host string, on bool) error {
			if err := change(ctx, host, on); err != nil {
				return err
			}
			a.botEngine.Kick() // a turn may wait for it
			return nil
		})
	}
	withHostKey := a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc {
		return set(acct.ID, func(ctx context.Context, host string, on bool) error {
			if on {
				return &bot.Error{Status: http.StatusForbidden, Msg: "only the owner's signed-in browser, or an agent approval token that may edit bots (bot_edit), turns bot turns on for a host: a host key may only turn them off"}
			}
			return a.reg.SetBotTurnsAllowed(ctx, host, on)
		})
	})
	asOwner := a.botCaller(bot.ActionBotHostTurns, func(account int64, actor bot.Actor) http.HandlerFunc {
		return set(account, func(ctx context.Context, host string, on bool) error {
			return a.bots.SetHostBotTurns(ctx, account, actor, host, on)
		})
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if raw, ok := bearerOf(r); ok && !strings.HasPrefix(raw, workflow.AgentTokenPrefix) {
			withHostKey(w, r)
			return
		}
		asOwner(w, r)
	}
}

// hostFlagRoute sets a yes or no of a host, given as {"<field>": true|false}. A signed-in browser session sets it (the account page), and
// so does any of the account's host keys as a bearer (`intelligence hosts`, for unattended agents): a
// key reaches only its own account's hosts.
func (a *app) hostFlagRoute(field string, set func(ctx context.Context, host string, on bool) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := bearerOf(r); ok {
			a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.setHostFlag(acct.ID, field, set) })(w, r)
			return
		}
		a.write(func(v viewer) http.HandlerFunc { return a.setHostFlag(v.acct.ID, field, set) })(w, r)
	}
}

func (a *app) setHostFlag(account int64, field string, set func(ctx context.Context, host string, on bool) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		owns, err := a.store.Owns(r.Context(), account, host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !owns {
			http.Error(w, "no such host in this account", http.StatusNotFound)
			return
		}
		var req map[string]*bool
		if !decode(w, r, &req) {
			return
		}
		on := req[field]
		if on == nil || len(req) != 1 {
			http.Error(w, fmt.Sprintf(`bad request: want {"%s": true} or {"%s": false}`, field, field), http.StatusBadRequest)
			return
		}
		err = set(r.Context(), host, *on)
		if errors.Is(err, fleet.ErrUnknownHost) {
			http.Error(w, host+" has not reported yet", http.StatusNotFound)
			return
		}
		if refused := (*bot.Error)(nil); errors.As(err, &refused) {
			botAnswer(w, err)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// setArchivedRoute is POST /api/hosts/{host}/archived {"archived": true|false}: archives an old
// host, or brings it back (fleet.Registry.SetArchived). An archived host keeps its key and history
// but is left out of Host monitoring, the machines page and the host pickers, and takes no new
// work. It answers 204; 404 for a host outside the account; 409 for a host with active runs. A
// signed-in browser session sets it (Host monitoring, the account page), and so does any of the
// account's host keys as a bearer (`intelligence hosts archive|unarchive`, for unattended agents).
func (a *app) setArchivedRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.setArchived(acct.ID) })(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc { return a.setArchived(v.acct.ID) })(w, r)
}

func (a *app) setArchived(account int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		owns, err := a.store.Owns(r.Context(), account, host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !owns {
			http.Error(w, "no such host in this account", http.StatusNotFound)
			return
		}
		var req struct {
			Archived *bool `json:"archived"`
		}
		if !decode(w, r, &req) {
			return
		}
		if req.Archived == nil {
			http.Error(w, `bad request: want {"archived": true} or {"archived": false}`, http.StatusBadRequest)
			return
		}
		err = a.reg.SetArchived(r.Context(), host, *req.Archived, a.cfg.Now())
		var busy *fleet.ActiveRunsError
		switch {
		case errors.Is(err, fleet.ErrUnknownHost):
			http.Error(w, host+" has not reported yet", http.StatusNotFound)
			return
		case errors.As(err, &busy):
			a.recordRefusal(r, audit.AccountID(account), "host.archive", "host", host, "active_runs")
			http.Error(w, busy.Error(), http.StatusConflict)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.refreshReleaseHost(r.Context(), host)
		if !*req.Archived {
			a.kickQueue(r.Context()) // back, it may start what waited for it
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// setRuntimeRoute is POST /api/hosts/{host}/runtime {"runtime": "paseo"|"container"|"both"}:
// sets which workflow/bot runtimes a host accepts (owner session only).
func (a *app) setRuntimeRoute(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		owns, err := a.store.Owns(r.Context(), v.acct.ID, host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !owns {
			http.Error(w, "no such host in this account", http.StatusNotFound)
			return
		}
		var req struct {
			Runtime string `json:"runtime"`
		}
		if !decode(w, r, &req) {
			return
		}
		switch req.Runtime {
		case "paseo", "container", "both":
		default:
			http.Error(w, `bad request: want {"runtime": "paseo"|"container"|"both"}`, http.StatusBadRequest)
			return
		}
		err = a.reg.SetRuntime(r.Context(), host, req.Runtime)
		switch {
		case errors.Is(err, fleet.ErrUnknownHost):
			http.Error(w, host+" has not reported yet", http.StatusNotFound)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.refreshReleaseHost(r.Context(), host)
		a.kickQueue(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}
}

// setAdmissionOverrideRoute is PUT /api/hosts/{host}/admission: sets optional per-host workflow
// queue admission overrides without a redeploy. Accepts a signed-in browser session or any of the
// account's host keys as a bearer token.
func (a *app) setAdmissionOverrideRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.setAdmissionOverride(acct.ID) })(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc { return a.setAdmissionOverride(v.acct.ID) })(w, r)
}

// clearAdmissionOverrideRoute is DELETE /api/hosts/{host}/admission: removes any per-host admission
// overrides so the host inherits global defaults again.
func (a *app) clearAdmissionOverrideRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(func(acct accounts.Account, _ string) http.HandlerFunc { return a.clearAdmissionOverride(acct.ID) })(w, r)
		return
	}
	a.write(func(v viewer) http.HandlerFunc { return a.clearAdmissionOverride(v.acct.ID) })(w, r)
}

func (a *app) setAdmissionOverride(account int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		owns, err := a.store.Owns(r.Context(), account, host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !owns {
			http.Error(w, "no such host in this account", http.StatusNotFound)
			return
		}
		var req struct {
			MaxConcurrentRuns   *int     `json:"maxConcurrentRuns"`
			CPUPct              *float64 `json:"cpuPct"`
			MemPct              *float64 `json:"memPct"`
			MemPeakPct          *float64 `json:"memPeakPct"`
			LoadPerCPU          *float64 `json:"loadPerCpu"`
			ReservedMemoryBytes *int64   `json:"reservedMemoryBytes"`
			ReservedCPUs        *float64 `json:"reservedCpus"`
			MinDiskFreeBytes    *int64   `json:"minDiskFreeBytes"`
			Note                string   `json:"note"`
		}
		if !decode(w, r, &req) {
			return
		}
		if req.MaxConcurrentRuns != nil && *req.MaxConcurrentRuns < 0 {
			http.Error(w, "bad request: maxConcurrentRuns must be 0 or greater", http.StatusBadRequest)
			return
		}
		for _, pct := range []struct {
			name string
			v    *float64
		}{
			{"cpuPct", req.CPUPct},
			{"memPct", req.MemPct},
			{"memPeakPct", req.MemPeakPct},
		} {
			if pct.v != nil && (math.IsNaN(*pct.v) || math.IsInf(*pct.v, 0) || *pct.v < 0 || *pct.v > 100) {
				http.Error(w, fmt.Sprintf("bad request: %s must be between 0 and 100", pct.name), http.StatusBadRequest)
				return
			}
		}
		for _, nonNeg := range []struct {
			name string
			v    *float64
		}{
			{"loadPerCpu", req.LoadPerCPU},
			{"reservedCpus", req.ReservedCPUs},
		} {
			if nonNeg.v != nil && (math.IsNaN(*nonNeg.v) || math.IsInf(*nonNeg.v, 0) || *nonNeg.v < 0) {
				http.Error(w, fmt.Sprintf("bad request: %s must be 0 or greater", nonNeg.name), http.StatusBadRequest)
				return
			}
		}
		if req.ReservedMemoryBytes != nil && *req.ReservedMemoryBytes < 0 {
			http.Error(w, "bad request: reservedMemoryBytes must be 0 or greater", http.StatusBadRequest)
			return
		}
		if req.MinDiskFreeBytes != nil && *req.MinDiskFreeBytes < 0 {
			http.Error(w, "bad request: minDiskFreeBytes must be 0 or greater", http.StatusBadRequest)
			return
		}
		note := strings.TrimSpace(req.Note)
		if len(note) > 200 {
			http.Error(w, "bad request: note must be at most 200 bytes", http.StatusBadRequest)
			return
		}
		ov := fleet.AdmissionOverride{
			MaxConcurrentRuns:   req.MaxConcurrentRuns,
			CPUPct:              req.CPUPct,
			MemPct:              req.MemPct,
			MemPeakPct:          req.MemPeakPct,
			LoadPerCPU:          req.LoadPerCPU,
			ReservedMemoryBytes: req.ReservedMemoryBytes,
			ReservedCPUs:        req.ReservedCPUs,
			MinDiskFreeBytes:    req.MinDiskFreeBytes,
			Note:                note,
		}
		err = a.reg.SetAdmissionOverride(r.Context(), host, ov)
		if errors.Is(err, fleet.ErrUnknownHost) {
			http.Error(w, host+" has not reported yet", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.kickQueue(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *app) clearAdmissionOverride(account int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.PathValue("host")
		owns, err := a.store.Owns(r.Context(), account, host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !owns {
			http.Error(w, "no such host in this account", http.StatusNotFound)
			return
		}
		if err := a.reg.ClearAdmissionOverride(r.Context(), host); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.kickQueue(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}
}

// owned answers the request itself (404) unless host is v's.
func (a *app) owned(v viewer, w http.ResponseWriter, r *http.Request, host string) bool {
	ok, err := a.store.Owns(r.Context(), v.acct.ID, host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if !ok {
		http.Error(w, "no such host in this account", http.StatusNotFound)
	}
	return ok
}
