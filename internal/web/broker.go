package web

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// The subscription broker's routes (internal/subbroker). Its state is read with SQL
// (broker_provider_logins, broker_refreshes, devbox_credential_leases); these are its writes, and
// the one read a devbox needs that SQL cannot give: its access-token-only credential files.

// brokerError answers a broker error: 503 without INTELLIGENCE_SECRETS_KEY, 404 for a host not in
// the account, 400 for a bad request, else 500 (logged). Errors never carry a token.
func brokerError(w http.ResponseWriter, err error) {
	var bad *subbroker.InvalidError
	switch {
	case errors.Is(err, subbroker.ErrNotConfigured):
		workflowMessage(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, subbroker.ErrNotYours):
		workflowMessage(w, http.StatusNotFound, err.Error())
	case errors.As(err, &bad):
		workflowMessage(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("broker: %v", err)
		workflowMessage(w, http.StatusInternalServerError, "the broker could not do that; see the server's log")
	}
}

// enrollBrokerLogin: POST /api/broker/logins {"provider", "login", "file"}, with a host's key
// (`intelligence broker enroll`): seals file, the provider's credential file from a fresh
// dedicated sign-in, as the account's broker login. 201 with the login, never its tokens. Only a
// permanent host may: a burst devbox leases logins and enrolls none (403).
func (a *app) enrollBrokerLogin(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ephemeral, err := hostIsEphemeral(r.Context(), a.cfg.DB, host)
		if err != nil {
			log.Printf("broker: enroll from %s: %v", host, err)
			workflowMessage(w, http.StatusInternalServerError, "could not check this host, so nothing was enrolled; try again")
			return
		}
		if ephemeral {
			workflowMessage(w, http.StatusForbidden, host+" is a burst devbox, which may not enroll a broker login: enroll it on a permanent host")
			return
		}
		var req struct {
			Provider string `json:"provider"`
			Login    string `json:"login"`
			File     string `json:"file"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		l, err := a.broker.Enroll(r.Context(), acct.ID, host, req.Provider, req.Login, []byte(req.File))
		if err != nil {
			brokerError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, l)
	}
}

// syncBrokerLeases: POST /api/broker/leases/sync {}, with a host's key: {"leases": [...]}, each
// live lease of that host with its credential file (access token, no refresh token); "git", an
// active devbox's GitHub credentials; "pdwIngest", the upload-only PDW key of an active devbox's
// agent-sessions uploader; and "pdw", its key to the read-only PDW route (host_pdw.go) when the
// broker gives it PDW access (internal/pdwtokens). A PDW failure is logged and leaves "pdw" out, never failing the sync: the
// host keeps the key it holds until that ends. A devbox may say how its uploader is doing:
// {"sessionUploader": {"running", "lastPassAt"}}, and how many agent session files it has:
// {"sessionFiles"}, kept on its devbox_instances row.
func (a *app) syncBrokerLeases(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	ls, err := a.broker.Sync(r.Context(), acct.ID, host)
	if err != nil {
		brokerError(w, err)
		return
	}
	if ls == nil {
		ls = []subbroker.Lease{}
	}
	resp := map[string]any{"leases": ls}
	a.keepSessionStatus(w, r, acct.ID, host)
	if a.cfg.DevboxGitToken != "" || a.cfg.DevboxPDWIngest != nil {
		var isActiveDevbox bool
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT EXISTS(
			SELECT 1 FROM devbox_instances d
			JOIN hosts h ON h.name = d.host_name
			WHERE d.account_id = $1 AND d.host_name = $2
			  AND h.ephemeral
			  AND d.state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')
		)`, acct.ID, host).Scan(&isActiveDevbox); err != nil {
			isActiveDevbox = false
		}
		if isActiveDevbox && a.cfg.DevboxPDWIngest != nil {
			resp["pdwIngest"] = a.cfg.DevboxPDWIngest
		}
		if isActiveDevbox && a.cfg.DevboxGitToken != "" {
			resp["git"] = devboxsecrets.GitCredentials{
				Token:     a.cfg.DevboxGitToken,
				Host:      "github.com",
				Username:  "x-access-token",
				UserName:  a.cfg.DevboxGitUserName,
				UserEmail: a.cfg.DevboxGitUserEmail,
			}
		}
	}
	if a.pdwTokens != nil {
		if d, err := a.pdwTokens.Deliver(r.Context(), acct.ID, host); err != nil {
			log.Printf("pdw tokens: %s: %v", host, err)
		} else if d != nil {
			resp["pdw"] = d
		}
	}
	writeJSON(w, resp)
}

// keepSessionStatus records what a devbox's lease sync says of its session files and, where boxes are
// given an upload key, of its session uploader, for the devbox reconciler. A sync that says nothing,
// or nothing readable, changes nothing.
func (a *app) keepSessionStatus(w http.ResponseWriter, r *http.Request, account int64, host string) {
	var req struct {
		SessionUploader *hostclient.SessionUploaderStatus `json:"sessionUploader"`
		SessionFiles    *int32                            `json:"sessionFiles"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req) != nil {
		return
	}
	if req.SessionFiles != nil && *req.SessionFiles >= 0 {
		if _, err := a.cfg.DB.Exec(r.Context(), `UPDATE devbox_instances SET session_files = $3, session_files_at = $4
			WHERE account_id = $1 AND host_name = $2 AND state NOT IN ('wiping', 'deleting', 'deleted', 'failed')`,
			account, host, *req.SessionFiles, a.cfg.Now()); err != nil {
			log.Printf("devbox session files: %s: %v", host, err)
		}
	}
	if req.SessionUploader == nil || a.cfg.DevboxPDWIngest == nil {
		return
	}
	var last *time.Time
	if at := req.SessionUploader.LastPassAt; !at.IsZero() {
		if now := a.cfg.Now(); at.After(now) { // the box's clock is ahead
			at = now
		}
		last = &at
	}
	if _, err := a.cfg.DB.Exec(r.Context(), `UPDATE devbox_instances
		SET pdw_upload_running = $3, pdw_upload_last_pass_at = greatest(pdw_upload_last_pass_at, $4)
		WHERE account_id = $1 AND host_name = $2 AND state NOT IN ('wiping', 'deleting', 'deleted', 'failed')`,
		account, host, req.SessionUploader.Running, last); err != nil {
		log.Printf("devbox session uploads: %s: %v", host, err)
	}
}

// issueBrokerLeases: POST /api/broker/leases {"host", "hours"} (default 8, at most 24), signed in:
// leases every usable broker login of the account to host, or extends its live leases. A host
// cannot lease itself credentials. Answers {"leases": [...]} without files.
func (a *app) issueBrokerLeases(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host  string  `json:"host"`
			Hours float64 `json:"hours"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Hours == 0 {
			req.Hours = 8
		}
		if req.Hours < 0 || req.Hours > 24 {
			workflowMessage(w, http.StatusBadRequest, "hours: want more than 0 and at most 24")
			return
		}
		until := a.cfg.Now().Add(time.Duration(req.Hours * float64(time.Hour)))
		ls, err := a.broker.Issue(r.Context(), v.acct.ID, req.Host, until)
		if err != nil {
			brokerError(w, err)
			return
		}
		if ls == nil {
			ls = []subbroker.Lease{}
		}
		writeJSON(w, map[string]any{"leases": ls})
	}
}

// revokeBrokerLeases: POST /api/broker/leases/revoke {"host", "reason"} (teardown or manual,
// default manual), signed in: ends every live lease of host. Its next sync wipes its files.
func (a *app) revokeBrokerLeases(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host   string `json:"host"`
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Reason == "" {
			req.Reason = "manual"
		}
		n, err := a.broker.Revoke(r.Context(), v.acct.ID, req.Host, req.Reason)
		if err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, map[string]int{"revoked": n})
	}
}

// The Plans page's writes (signed in). Its reads are SQL: broker_login_health,
// devbox_credential_leases and broker_lease_hosts. No answer carries a token.

// brokerLoginAnswer answers a broker login: 200, or the error.
func brokerLoginAnswer(w http.ResponseWriter, l subbroker.Login, err error) {
	if errors.Is(err, subbroker.ErrNoLogin) {
		workflowMessage(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		brokerError(w, err)
		return
	}
	writeJSON(w, l)
}

// Only mark broker-generated enrollment failures as safe for the page.
// Decoder errors and other HTTP responses can contain submitted data.
func enrollmentError(w http.ResponseWriter, err error) {
	w.Header().Set("X-Enrollment-Error", "1")
	if errors.Is(err, subbroker.ErrTokenEndpointUnreachable) {
		workflowMessage(w, http.StatusInternalServerError, err.Error())
		return
	}
	brokerError(w, err)
}

// enrollBrokerFile: POST /api/broker/enroll/file {"provider", "login", "file"}: seals a credential
// file from a fresh, dedicated sign-in (pasted on the page) as a broker login. 201 with it.
func (a *app) enrollBrokerFile(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			Provider string `json:"provider"`
			Login    string `json:"login"`
			File     string `json:"file"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		l, err := a.broker.Enroll(r.Context(), v.acct.ID, "web", req.Provider, req.Login, []byte(req.File))
		if err != nil {
			enrollmentError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, l)
	}
}

// startBrokerEnroll: POST /api/broker/enroll/start {"provider", "login"}: a browser sign-in of a
// Claude or Codex login: {"authorizeUrl", "ticket", "paste"}. Open the URL, sign in as the login,
// and finish with what the provider shows.
func (a *app) startBrokerEnroll(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			Provider string `json:"provider"`
			Login    string `json:"login"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		s, err := subbroker.StartEnroll(a.broker.Box, a.broker.Endpoints, v.acct.ID, req.Provider, req.Login, a.cfg.Now())
		if err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, s)
	}
}

// finishBrokerEnroll: POST /api/broker/enroll/finish {"ticket", "code"}: exchanges what the
// provider showed for the sign-in's grant and enrolls it. 201 with the login.
func (a *app) finishBrokerEnroll(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			Ticket string `json:"ticket"`
			Code   string `json:"code"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		res, err := subbroker.FinishEnroll(r.Context(), a.broker.HTTP, a.broker.Box, a.broker.Endpoints, v.acct.ID, req.Ticket, req.Code, a.cfg.Now())
		if err != nil {
			enrollmentError(w, err)
			return
		}
		l, err := a.broker.Enroll(r.Context(), v.acct.ID, "web", res.Provider, res.Login, res.File)
		if err != nil {
			enrollmentError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, l)
	}
}

// refreshBrokerLogin: POST /api/broker/logins/{id}/refresh: refreshes the login now (under the
// broker's lock). 200 with it, or why the provider refused.
func (a *app) refreshBrokerLogin(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l, err := a.broker.RefreshNow(r.Context(), v.acct.ID, r.PathValue("id"))
		brokerLoginAnswer(w, l, err)
	}
}

// setBrokerLoginEnabled: POST /api/broker/logins/{id}/enabled {"enabled"}: off, the login is
// leased to no host (its leases end now) but keeps refreshing.
func (a *app) setBrokerLoginEnabled(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Enabled == nil {
			workflowMessage(w, http.StatusBadRequest, `send {"enabled": true} or {"enabled": false}`)
			return
		}
		l, err := a.broker.SetEnabled(r.Context(), v.acct.ID, r.PathValue("id"), *req.Enabled)
		brokerLoginAnswer(w, l, err)
	}
}

// removeBrokerLogin: DELETE /api/broker/logins/{id}: deletes the login and its leases. Sign it
// out at the provider too.
func (a *app) removeBrokerLogin(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := a.broker.Remove(r.Context(), v.acct.ID, r.PathValue("id"))
		if errors.Is(err, subbroker.ErrNoLogin) {
			workflowMessage(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"removed": true})
	}
}

// revokeBrokerLease: POST /api/broker/leases/{id}/revoke: ends one lease. If its host is leased
// to on its own, the broker leases that login to it again within a minute: turn the host or the
// login off to keep it off.
func (a *app) revokeBrokerLease(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := a.broker.RevokeLease(r.Context(), v.acct.ID, r.PathValue("id"))
		if errors.Is(err, subbroker.ErrNoLease) {
			workflowMessage(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, map[string]int{"revoked": 1})
	}
}

// setBrokerLeaseHost: POST /api/broker/hosts {"host", "providers", "leaseHours", "pdw"}: the
// broker leases host those providers' logins on its own, renewing each lease (default Claude and
// Codex, 24 hours), and with "pdw" read-only PDW access (default off). On a host already there,
// omitted "providers" or "pdw" keep what it has. Answers the host's lease settings.
func (a *app) setBrokerLeaseHost(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req subbroker.LeaseHost
		if !decodeJSON(w, r, &req) {
			return
		}
		req.Kind = subbroker.KindHost
		if strings.TrimSpace(req.Host) == "" {
			workflowMessage(w, http.StatusBadRequest, "name the host")
			return
		}
		h, err := a.broker.SetLeaseHost(r.Context(), v.acct.ID, req)
		if err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, h)
	}
}

// removeBrokerLeaseHost: DELETE /api/broker/hosts/{host}: stops leasing to host and ends its
// leases; its next sync wipes its files.
func (a *app) removeBrokerLeaseHost(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.broker.RemoveLeaseHost(r.Context(), v.acct.ID, r.PathValue("host")); err != nil {
			brokerError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"removed": true})
	}
}
