package web

import (
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// Proxy secrets (README "Secret broker", Proxy secrets from the account page): the owner's path
// for a static Vaultwarden proxy secret. The page reads everything through /api/sql
// (proxy_secret_policy, proxy_secret_workflow_access, proxy_secret_repo_access,
// repository_secret_requests) and changes it through the JSON routes below, each a signed-in browser
// session's only (a.write): a host key, an API key, a signed link, an agent or a delegate cannot
// reach them. They never take or answer a value, a note, a login or a free-form header, never ask
// Vaultwarden anything, and leave /api/secret-catalog and /api/secret-grants exactly as API clients
// use them.

//go:embed proxy_secrets.html
var proxySecretsHTML string

//go:embed dist/proxy_secrets.js
var proxySecretsJS []byte

var (
	proxySecretsTmpl   = template.Must(template.New("proxy-secrets").Funcs(localFuncs).Funcs(template.FuncMap{"short": short}).Parse(proxySecretsHTML + layoutHTML))
	proxySecretsScript = asset("proxy_secrets.js", "text/javascript; charset=utf-8", proxySecretsJS)
)

func (a *app) proxySecretRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /proxy-secrets", a.page(func(v viewer) http.HandlerFunc { return a.proxySecretsPage(v) }))
	mux.HandleFunc("GET /proxy_secrets.js", proxySecretsScript)
	mux.HandleFunc("POST /api/proxy-secrets", a.write(a.registerProxySecret))
	mux.HandleFunc("POST /api/proxy-secrets/{id}/grants", a.write(a.grantProxySecret))
	mux.HandleFunc("DELETE /api/proxy-secrets/{id}/grants/{grant}", a.write(a.revokeProxySecretGrant))
	mux.HandleFunc("POST /api/proxy-secrets/{id}/repo-grants", a.write(a.grantRepoProxySecret))
	mux.HandleFunc("DELETE /api/proxy-secrets/{id}/repo-grants/{grant}", a.write(a.revokeRepoProxySecretGrant))
}

// proxySecretsPage is the page's shell: what it shows loads through /api/sql. BrokerConfigured
// says whether this server sends a V2 run's secret requests to a broker at all (BROKER_SOCKET).
func (a *app) proxySecretsPage(_ viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := proxySecretsTmpl.ExecuteTemplate(w, "proxy-secrets", map[string]any{
			"Version":          a.cfg.Version,
			"BrokerConfigured": a.cfg.SecretRequests != nil,
			"MaxGrantDays":     int(secretbroker.MaxProxySecretGrant.Hours() / 24),
		}); err != nil {
			log.Printf("proxy secrets page: %v", err)
		}
	}
}

// proxySecretError answers a refusal as JSON {"error"}: never with what was sent, a value or an
// item's metadata.
func proxySecretError(w http.ResponseWriter, err error) {
	var bad *secretbroker.InputError
	switch {
	case errors.Is(err, secretbroker.ErrStaleReview), errors.Is(err, secretbroker.ErrBroaderProxyGrant),
		errors.Is(err, secretbroker.ErrBroaderRepoGrant):
		apiError(w, http.StatusConflict, err.Error())
	case errors.Is(err, secretbroker.ErrConflict):
		apiError(w, http.StatusConflict, "a secret with this name is in the catalog already: choose another name")
	case errors.As(err, &bad), errors.Is(err, secretbroker.ErrBadRequest):
		apiError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, secretbroker.ErrNotFound):
		apiError(w, http.StatusNotFound, "no such secret, workflow, repository or live grant on this account")
	default:
		log.Printf("proxy secrets: %v", err)
		apiError(w, http.StatusInternalServerError, "internal error")
	}
}

// decodeProxySecret reads a JSON body of up to 16 KiB, refusing unknown fields (a value, notes or a
// header among them), and answers a bad one without repeating it.
func decodeProxySecret(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		apiError(w, http.StatusBadRequest, "bad request: only the fields this page sends, as JSON")
		return false
	}
	return true
}

// registerProxySecret is POST /api/proxy-secrets: a secretbroker.ProxySecretSpec → 201 with its
// proxy_secret_policy row.
func (a *app) registerProxySecret(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var s secretbroker.ProxySecretSpec
		if !decodeProxySecret(w, r, &s) {
			return
		}
		p, err := a.secretAdmin.RegisterProxySecret(r.Context(), v.acct.ID, v.acct.Username, s)
		if err != nil {
			proxySecretError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, p)
	}
}

// grantProxySecret is POST /api/proxy-secrets/{id}/grants {"workflow_id", "expires_at",
// "approval", "review_digest"} → 200 with the workflow's proxy_secret_workflow_access row; 409
// when what was reviewed changed.
func (a *app) grantProxySecret(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g secretbroker.ProxySecretGrant
		if !decodeProxySecret(w, r, &g) {
			return
		}
		out, err := a.secretAdmin.GrantProxySecret(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), g)
		if err != nil {
			proxySecretError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// revokeProxySecretGrant is DELETE /api/proxy-secrets/{id}/grants/{grant}: ends exactly that live
// or expired workflow grant → 200 with the workflow's proxy_secret_workflow_access row; 404 for
// one already ended or replaced, a broader grant, or another account's.
func (a *app) revokeProxySecretGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := a.secretAdmin.RevokeProxySecretGrant(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), r.PathValue("grant"))
		if err != nil {
			proxySecretError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// grantRepoProxySecret is POST /api/proxy-secrets/{id}/repo-grants {"repo", "expires_at",
// "approval", "review_digest"} → 200 with the repository's proxy_secret_repo_access row; 409 when
// what was reviewed changed, or a broader grant of the repository is in the way.
func (a *app) grantRepoProxySecret(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g secretbroker.RepoProxySecretGrant
		if !decodeProxySecret(w, r, &g) {
			return
		}
		out, err := a.secretAdmin.GrantProxySecretRepo(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), g)
		if err != nil {
			proxySecretError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// revokeRepoProxySecretGrant is DELETE /api/proxy-secrets/{id}/repo-grants/{grant}: ends exactly
// that repository grant → 200 with the repository's proxy_secret_repo_access row; 404 for one
// already ended or replaced, another kind of grant, or another account's.
func (a *app) revokeRepoProxySecretGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := a.secretAdmin.RevokeProxySecretRepoGrant(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), r.PathValue("grant"))
		if err != nil {
			proxySecretError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}
