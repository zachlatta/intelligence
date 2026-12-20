package web

import (
	"net/http"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// SSH access for V2 runs (README, SSH access (V2)): the account's targets and the grants that let
// one run reach one target until a time. Every route is a signed-in browser session's (a.write):
// a host key, an API key, the broker and the run's own agents cannot reach them, so an agent can
// ask for SSH access (intelligence workflow ask) but never grant it. All of it reads through
// /api/sql (ssh_targets, ssh_grants, ssh_grant_status, ssh_sessions).
func (a *app) sshAccessRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/ssh-targets", a.write(a.createSSHTarget))
	mux.HandleFunc("DELETE /api/ssh-targets/{id}", a.write(a.disableSSHTarget))
	mux.HandleFunc("POST /api/ssh-grants", a.write(a.createSSHGrant))
	mux.HandleFunc("POST /api/ssh-grants/{id}/revoke", a.write(a.revokeSSHGrant))
}

// createSSHTarget is POST /api/ssh-targets: a secretbroker.SSHTarget (no private key: an
// unknown field is 400) → 201 {"id"}.
func (a *app) createSSHTarget(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var t secretbroker.SSHTarget
		if !decodeSecretBroker(w, r, &t) {
			return
		}
		id, err := a.secretAdmin.CreateSSHTarget(r.Context(), v.acct.ID, v.acct.Username, t)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"id": id})
	}
}

// disableSSHTarget is DELETE /api/ssh-targets/{id} → 204: the target is removed (the row stays,
// disabled), its live grants are revoked and their sessions end.
func (a *app) disableSSHTarget(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.secretAdmin.DisableSSHTarget(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			secretBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// createSSHGrant is POST /api/ssh-grants: a secretbroker.SSHGrantSpec → 201 {"id"}.
func (a *app) createSSHGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g secretbroker.SSHGrantSpec
		if !decodeSecretBroker(w, r, &g) {
			return
		}
		id, err := a.secretAdmin.GrantSSH(r.Context(), v.acct.ID, v.acct.Username, g)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"id": id})
	}
}

// revokeSSHGrant is POST /api/ssh-grants/{id}/revoke {} → 204: the gateway ends the grant's open
// sessions, and their commands on the target, at once.
func (a *app) revokeSSHGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if !decodeSecretBroker(w, r, &in) {
			return
		}
		if err := a.secretAdmin.RevokeSSHGrant(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id")); err != nil {
			secretBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
