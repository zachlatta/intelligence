package web

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type standingInputView struct {
	ID              string
	Text            string
	WorkflowID      string
	WorkflowName    string
	Repo            string
	ScopeLabel      string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	CreatedBy       string
	Approved        bool
	EffectiveStatus string
	Active          bool
}

func formatStandingScope(workflowName, workflowID, repo string) string {
	var parts []string
	if workflowName != "" {
		parts = append(parts, workflowName)
	} else if workflowID != "" {
		short := workflowID
		if len(short) > 8 {
			short = short[:8]
		}
		parts = append(parts, "workflow "+short)
	}
	if repo != "" {
		parts = append(parts, path.Base(strings.TrimRight(repo, "/")))
	}
	if len(parts) == 0 {
		return "All runs"
	}
	return strings.Join(parts, " · ")
}

func scanStandingInputView(row pgx.CollectableRow) (standingInputView, error) {
	var s standingInputView
	err := row.Scan(&s.ID, &s.Text, &s.WorkflowID, &s.WorkflowName, &s.Repo, &s.CreatedAt, &s.ExpiresAt, &s.CreatedBy, &s.Approved, &s.EffectiveStatus, &s.Active)
	if err == nil {
		s.ScopeLabel = formatStandingScope(s.WorkflowName, s.WorkflowID, s.Repo)
	}
	return s, err
}

// readStandingInputs reads pending and active standing inputs through the account's read-only role.
func readStandingInputs(ctx context.Context, p *pgxpool.Pool) (pending, active []standingInputView, err error) {
	rows, err := p.Query(ctx, `SELECT id::text, text, coalesce(workflow_id::text, ''), workflow_name, repo,
		created_at, expires_at, created_by, approved, effective_status, active
		FROM workflow_standing_input_status
		WHERE effective_status IN ('pending', 'active')
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, nil, err
	}
	all, err := pgx.CollectRows(rows, scanStandingInputView)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range all {
		if s.EffectiveStatus == "pending" {
			pending = append(pending, s)
		} else if s.Active {
			active = append(active, s)
		}
	}
	return pending, active, nil
}

// readRunStandingInputs reads active standing inputs whose scope matches (workflowID, repo).
func readRunStandingInputs(ctx context.Context, p *pgxpool.Pool, workflowID, repo string) ([]standingInputView, error) {
	rows, err := p.Query(ctx, `SELECT id::text, text, coalesce(workflow_id::text, ''), workflow_name, repo,
		created_at, expires_at, created_by, approved, effective_status, active
		FROM workflow_standing_input_status
		WHERE active
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, scanStandingInputView)
	if err != nil {
		return nil, err
	}
	var matched []standingInputView
	for _, s := range all {
		if workflow.StandingScopeMatches(s.WorkflowID, s.Repo, workflowID, repo) {
			matched = append(matched, s)
		}
	}
	return matched, nil
}

type createStandingInputBody struct {
	Text       string `json:"text"`
	Expires    string `json:"expires"`
	WorkflowID string `json:"workflowId"`
	Repo       string `json:"repo"`
}

func (b createStandingInputBody) toRequest() workflow.StandingInputRequest {
	return workflow.StandingInputRequest{
		Text:       b.Text,
		Expires:    strings.TrimSpace(b.Expires),
		WorkflowID: b.WorkflowID,
		Repo:       b.Repo,
	}
}

// createStandingInput: POST /api/workflow-standing-inputs.
// A signed-in browser creates an active (approved) standing input directly; a host key proposes
// one that stays pending until the owner approves it in the browser.
func (a *app) createStandingInput(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(a.hostCreateStandingInput)(w, r)
		return
	}
	a.write(a.browserCreateStandingInput)(w, r)
}

func (a *app) browserCreateStandingInput(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body createStandingInputBody
		if !decodeJSON(w, r, &body) {
			return
		}
		si, err := a.wf.CreateStandingInput(r.Context(), v.acct.ID, body.toRequest(), "account:"+v.acct.Username, true)
		if err != nil {
			workflowError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(si)
	}
}

func (a *app) hostCreateStandingInput(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var body createStandingInputBody
		if !decodeWorkflowJSON(w, r, &body) {
			return
		}
		createdBy := "host:" + host
		if agent := strings.TrimSpace(r.Header.Get(workflow.AgentHeader)); agent != "" {
			createdBy += ":" + agent
		}
		si, err := a.wf.CreateStandingInput(r.Context(), acct.ID, body.toRequest(), createdBy, false)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		approvalURL := requestOrigin(a.cfg, r) + "/workflows#standing-inputs"
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          si.ID,
			"approved":    si.Approved,
			"expiresAt":   si.ExpiresAt,
			"scope":       si.Scope,
			"approvalURL": approvalURL,
			"message":     "Proposed standing input " + si.ID + " (pending browser approval): " + approvalURL,
		})
	}
}

// approveStandingInput: POST /api/workflow-standing-inputs/{id}/approve {} (browser session only).
func (a *app) approveStandingInput(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct{}
		if !decodeJSON(w, r, &body) {
			return
		}
		si, err := a.wf.ApproveStandingInput(r.Context(), v.acct.ID, r.PathValue("id"), "account:"+v.acct.Username)
		if err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, si)
	}
}

// withdrawStandingInput: POST /api/workflow-standing-inputs/{id}/withdraw {"reason"} (browser session only).
func (a *app) withdrawStandingInput(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		id := r.PathValue("id")
		if err := a.wf.WithdrawStandingInput(r.Context(), v.acct.ID, id, "account:"+v.acct.Username, body.Reason); err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "withdrawn": true})
	}
}
