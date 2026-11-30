package web

import (
	"encoding/json"
	"net/http"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (a *app) proposalURL(r *http.Request, id string) string {
	return requestOrigin(a.cfg, r) + "/workflow-proposals/" + id
}

func (a *app) proposeWorkflow(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.ProposalRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		id, err := a.wf.Propose(r.Context(), acct.ID, "host:"+host, req)
		if err != nil {
			workflowError(w, err)
			return
		}
		url := a.proposalURL(r, id)
		w.Header().Set("Location", url)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "approvalURL": url})
	}
}

func (a *app) withdrawProposal(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		if err := a.wf.Withdraw(r.Context(), acct.ID, "host:"+host, r.PathValue("id"), body.Reason); err != nil {
			workflowError(w, err)
			return
		}
		a.notifyGrimmProposal(r.Context(), r.PathValue("id"))
		writeJSON(w, map[string]string{"status": "withdrawn"})
	}
}

func (a *app) decideProposal(action string) func(viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			var body struct {
				Reason  string                            `json:"reason,omitempty"`
				Secrets []workflow.LaunchSecretSubmission `json:"secrets,omitempty"`
			}
			if !decodeJSON(w, r, &body) {
				return
			}
			var err error
			if action == "reopen" {
				if len(body.Secrets) > 0 {
					http.Error(w, "secrets can only be attached when approving a run proposal", http.StatusBadRequest)
					return
				}
				err = a.wf.Reopen(r.Context(), v.acct.ID, r.PathValue("id"))
			} else {
				err = a.wf.DecideWithSecrets(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), action, body.Reason, body.Secrets)
			}
			if err != nil {
				workflowError(w, err)
				return
			}
			a.notifyGrimmProposal(r.Context(), r.PathValue("id"))
			writeJSON(w, map[string]string{"decision": action})
		}
	}
}
