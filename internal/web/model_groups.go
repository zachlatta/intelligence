package web

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func modelGroupError(w http.ResponseWriter, err error) {
	var refusal *workflow.Refusal
	if errors.As(err, &refusal) || errors.Is(err, workflow.ErrNotFound) {
		workflowError(w, err)
		return
	}
	log.Printf("model group request: %v", err)
	http.Error(w, "Could not complete the model group request. Please try again.", http.StatusInternalServerError)
}

func (a *app) saveModelGroup(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var g workflow.ModelGroup
		if !decodeJSON(w, r, &g) {
			return
		}
		saved, err := a.wf.SaveModelGroup(r.Context(), v.acct.ID, r.PathValue("id"), g)
		if err != nil {
			modelGroupError(w, err)
			return
		}
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
		}
		writeJSON(w, saved)
	}
}

func (a *app) deleteModelGroup(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.wf.DeleteModelGroup(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			modelGroupError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// suggestGroupModel answers POST /api/model-suggestions: a model from a group for an agent outside
// any run. A host key asks for its own host unless it names another of its account's; a signed-in
// browser may name a host or leave the choice of host to the ranking.
func (a *app) suggestGroupModel(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); !ok {
		a.write(func(v viewer) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { a.writeGroupSuggestion(w, r, v.acct.ID, "", "session") }
		})(w, r)
		return
	}
	a.hostWrite(func(acct accounts.Account, host string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a.writeGroupSuggestion(w, r, acct.ID, host, "host:"+host)
		}
	})(w, r)
}

func (a *app) writeGroupSuggestion(w http.ResponseWriter, r *http.Request, account int64, defaultHost, requestedBy string) {
	var req workflow.ModelRequest
	if !decodeWorkflowJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Host) == "" {
		req.Host = defaultHost
	}
	choice, err := a.wf.SuggestGroupModel(r.Context(), account, requestedBy, req)
	if err != nil {
		workflowResult(w, "", err)
		return
	}
	writeJSON(w, choice)
}

func (a *app) suggestModel(w http.ResponseWriter, r *http.Request) {
	_, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		Token   string   `json:"token"`
		Exclude []string `json:"exclude"`
	}
	if !decodeWorkflowJSON(w, r, &req) {
		return
	}
	msg, err := a.wf.SuggestModel(r.Context(), host, r.PathValue("id"), req.Token, req.Exclude)
	workflowResult(w, msg, err)
}
