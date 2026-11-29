package web

import (
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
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
// dedicated sign-in, as the account's broker login. 201 with the login, never its tokens.
func (a *app) enrollBrokerLogin(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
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
// live lease of that host with its credential file (access token, no refresh token).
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
	writeJSON(w, map[string]any{"leases": ls})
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
