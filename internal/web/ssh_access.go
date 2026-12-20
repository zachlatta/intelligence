package web

import (
	"net/http"
	"slices"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// SSH access for V2 runs (README, SSH access (V2)): the account's targets and the grants that let
// one run reach one target until a time. Every route is a signed-in browser session's (a.write):
// a host key, an API key, the broker and the run's own agents cannot reach them, so an agent can
// ask for SSH access (intelligence workflow ask) but never grant it. All of it reads through
// /api/sql (ssh_targets, ssh_grants, ssh_grant_status, ssh_sessions).
func (a *app) sshAccessRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/ssh-targets/review", a.write(a.reviewSSHTarget))
	mux.HandleFunc("POST /api/ssh-targets", a.write(a.createSSHTarget))
	mux.HandleFunc("DELETE /api/ssh-targets/{id}", a.write(a.disableSSHTarget))
	mux.HandleFunc("POST /api/ssh-grants", a.write(a.createSSHGrant))
	mux.HandleFunc("POST /api/ssh-grants/{id}/revoke", a.write(a.revokeSSHGrant))
}

// sshTargetRequest is a target as the owner registers it: the target (never a private key: an
// unknown field is 400), their confirmation that they checked its host keys themselves, and the
// fingerprints and digest of the review they confirmed (POST /api/ssh-targets/review), which must
// be this target's exactly: every field and every key.
type sshTargetRequest struct {
	secretbroker.SSHTarget
	HostKeysVerified bool     `json:"host_keys_verified"`
	Fingerprints     []string `json:"fingerprints"`
	ReviewDigest     string   `json:"review_digest"`
}

// sshTargetReviewed is POST /api/ssh-targets/review's answer: the review and its digest, which
// registering it must send back.
type sshTargetReviewed struct {
	secretbroker.SSHTargetReview
	Digest string `json:"digest"`
}

// reviewSSHTarget is POST /api/ssh-targets/review: a secretbroker.SSHTarget → 200
// secretbroker.SSHTargetReview, what registering it would store, with each pinned host key's
// fingerprint. It stores nothing and looks nothing up: the keys are the owner's own.
func (a *app) reviewSSHTarget(_ viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var t secretbroker.SSHTarget
		if !decodeSecretBroker(w, r, &t) {
			return
		}
		review, err := secretbroker.ReviewSSHTarget(t)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusOK, sshTargetReviewed{review, review.Digest()})
	}
}

// createSSHTarget is POST /api/ssh-targets: an sshTargetRequest → 201 {"id"}. Without
// host_keys_verified, fingerprints or review_digest it is 400; when they are not this target's
// (a draft changed since its review) 409, as for a live target's name already taken.
func (a *app) createSSHTarget(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var t sshTargetRequest
		if !decodeSecretBroker(w, r, &t) {
			return
		}
		review, err := secretbroker.ReviewSSHTarget(t.SSHTarget)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		switch {
		case !t.HostKeysVerified:
			http.Error(w, "host_keys_verified: confirm you checked the pinned host keys' fingerprints against the target yourself", http.StatusBadRequest)
			return
		case len(t.Fingerprints) == 0:
			http.Error(w, "fingerprints: the host keys' fingerprints you reviewed (POST /api/ssh-targets/review)", http.StatusBadRequest)
			return
		case t.ReviewDigest == "":
			http.Error(w, "review_digest: the digest of the review you confirmed (POST /api/ssh-targets/review)", http.StatusBadRequest)
			return
		case !slices.Equal(t.Fingerprints, review.Fingerprints()) || t.ReviewDigest != review.Digest():
			http.Error(w, "the target is not the one you reviewed: review it again", http.StatusConflict)
			return
		}
		id, err := a.secretAdmin.CreateSSHTarget(r.Context(), v.acct.ID, v.acct.Username, t.SSHTarget)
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
