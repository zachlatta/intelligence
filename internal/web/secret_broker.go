package web

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// The secret broker's policy (V2, README "Secret broker"): its catalog, its grants and the
// approvals per_run and per_use grants wait on. Every route is a signed-in browser session's
// (a.write): a host key, an API key or the broker itself cannot reach them, so a repository or an
// agent can request a secret but never grant one. The broker reads these tables; it cannot write
// them.

func (a *app) secretBrokerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/secret-catalog", a.write(a.createSecretCatalog))
	mux.HandleFunc("PUT /api/secret-catalog/{id}", a.write(a.updateSecretCatalog))
	mux.HandleFunc("DELETE /api/secret-catalog/{id}", a.write(a.deleteSecretCatalog))
	mux.HandleFunc("POST /api/secret-grants", a.write(a.createSecretGrant))
	mux.HandleFunc("DELETE /api/secret-grants/{id}", a.write(a.revokeSecretGrant))
	mux.HandleFunc("PUT /api/workflows/{id}/pdw-access", a.write(a.grantWorkflowPDW))
	mux.HandleFunc("DELETE /api/workflows/{id}/pdw-access", a.write(a.revokeWorkflowPDW))
	mux.HandleFunc("POST /api/secret-approvals/{id}/approve", a.write(a.decideSecretApproval(true)))
	mux.HandleFunc("POST /api/secret-approvals/{id}/deny", a.write(a.decideSecretApproval(false)))
}

func secretBrokerError(w http.ResponseWriter, err error) {
	var bad *secretbroker.InputError
	switch {
	case errors.As(err, &bad):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, secretbroker.ErrBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, secretbroker.ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, secretbroker.ErrConflict), errors.Is(err, secretbroker.ErrRunEnded), errors.Is(err, secretbroker.ErrShellEnded):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		log.Printf("secret broker policy: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// decodeSecretBroker reads a JSON body of up to 16 KiB, refusing unknown fields (a "value" among
// them: the catalog never takes one).
func decodeSecretBroker(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// createSecretCatalog is POST /api/secret-catalog: a secretbroker.CatalogEntry → 201 {"id"}.
func (a *app) createSecretCatalog(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var e secretbroker.CatalogEntry
		if !decodeSecretBroker(w, r, &e) {
			return
		}
		id, err := a.secretAdmin.CreateCatalog(r.Context(), v.acct.ID, v.acct.Username, e)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"id": id})
	}
}

// updateSecretCatalog is PUT /api/secret-catalog/{id}: the whole entry → 204.
func (a *app) updateSecretCatalog(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var e secretbroker.CatalogEntry
		if !decodeSecretBroker(w, r, &e) {
			return
		}
		if err := a.secretAdmin.UpdateCatalog(r.Context(), v.acct.ID, r.PathValue("id"), e); err != nil {
			secretBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteSecretCatalog is DELETE /api/secret-catalog/{id} → 204, with its grants and approvals.
func (a *app) deleteSecretCatalog(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.secretAdmin.DeleteCatalog(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			secretBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// createSecretGrant is POST /api/secret-grants: a secretbroker.GrantSpec → 201 {"id"}.
func (a *app) createSecretGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g secretbroker.GrantSpec
		if !decodeSecretBroker(w, r, &g) {
			return
		}
		id, err := a.secretAdmin.Grant(r.Context(), v.acct.ID, v.acct.Username, g)
		if err != nil {
			secretBrokerError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"id": id})
	}
}

// revokeSecretGrant is DELETE /api/secret-grants/{id} → 204. The row stays, revoked.
func (a *app) revokeSecretGrant(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.secretAdmin.RevokeGrant(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id")); err != nil {
			secretBrokerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// decideSecretApproval is POST /api/secret-approvals/{id}/approve|deny {} → 204, for a pending
// approval of a run, or a shell session, that has not ended; 409 once it has (nothing is decided), 404 for
// one that is not the account's or already decided.
func (a *app) decideSecretApproval(approve bool) func(v viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in struct{}
			if !decodeSecretBroker(w, r, &in) {
				return
			}
			if err := a.secretAdmin.DecideApproval(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), approve); err != nil {
				secretBrokerError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// workflowPDWError answers a workflow PDW access refusal as JSON {"error"}, with
// "setup_needed": true when the account has no PDW catalog entry yet.
func workflowPDWError(w http.ResponseWriter, err error) {
	var bad *secretbroker.InputError
	switch {
	case errors.Is(err, secretbroker.ErrSetupNeeded):
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": err.Error(), "setup_needed": true})
	case errors.Is(err, secretbroker.ErrBroaderGrant):
		apiError(w, http.StatusConflict, err.Error())
	case errors.Is(err, secretbroker.ErrConflict):
		apiError(w, http.StatusConflict, "PDW access changed at the same moment: reload and try again")
	case errors.As(err, &bad), errors.Is(err, secretbroker.ErrBadRequest):
		apiError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, secretbroker.ErrNotFound):
		apiError(w, http.StatusNotFound, "no such workflow, or it has no PDW grant to revoke")
	default:
		log.Printf("workflow PDW access: %v", err)
		apiError(w, http.StatusInternalServerError, "internal error")
	}
}

// grantWorkflowPDW is PUT /api/workflows/{id}/pdw-access {"expires_at", "approval", "set_up"}:
// the owner gives the V2 workflow read-only PDW until expires_at (secretbroker
// GrantWorkflowPDWRead) → 200 with its workflow_pdw_access row.
func (a *app) grantWorkflowPDW(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g secretbroker.WorkflowPDWGrant
		if !decodeSecretBroker(w, r, &g) {
			return
		}
		out, err := a.secretAdmin.GrantWorkflowPDWRead(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), g)
		if err != nil {
			workflowPDWError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}

// revokeWorkflowPDW is DELETE /api/workflows/{id}/pdw-access: ends the workflow's own PDW grant,
// never a broader one → 200 with its workflow_pdw_access row.
func (a *app) revokeWorkflowPDW(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := a.secretAdmin.RevokeWorkflowPDW(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"))
		if err != nil {
			workflowPDWError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusOK, out)
	}
}
