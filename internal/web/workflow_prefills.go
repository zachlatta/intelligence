package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/grimm"
)

// prefillView is the active prefill a proposal review page or a run's ask shows: a suggestion
// from Grimm or an MCP client that only the human can apply, send or dismiss.
type prefillView struct {
	ID, Summary, Input, Repo, Host, ReplyText, Recommendation, Note, CreatedBy, Source, SessionID string
	Created                                                                                       time.Time
	// The proposal's current fields, so the edit form starts from them where the prefill is silent.
	CurSummary, CurInput, CurRepo, CurHost string
}

// Author is "MCP token <id prefix>" or "Grimm session <id prefix>", as the cards credit it.
func (p prefillView) Author() string {
	switch {
	case p.Source == "mcp":
		return "MCP token " + prefillShortID(strings.TrimPrefix(p.CreatedBy, "mcp:"))
	case p.SessionID != "":
		return "Grimm session " + prefillShortID(p.SessionID)
	}
	return p.CreatedBy
}

// RecommendText is the recommendation as the badge reads it.
func (p prefillView) RecommendText() string {
	if p.Recommendation == "" {
		return ""
	}
	return "Recommends " + strings.ReplaceAll(p.Recommendation, "_", " ")
}

// HasEdits says whether the prefill suggests edits to a run proposal's fields.
func (p prefillView) HasEdits() bool {
	return p.Summary != "" || p.Input != "" || p.Repo != "" || p.Host != ""
}

func (p prefillView) FormSummary() string { return firstSet(p.Summary, p.CurSummary) }
func (p prefillView) FormInput() string   { return firstSet(p.Input, p.CurInput) }
func (p prefillView) FormRepo() string    { return firstSet(p.Repo, p.CurRepo) }
func (p prefillView) FormHost() string    { return firstSet(p.Host, p.CurHost) }

func firstSet(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func prefillShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// readActivePrefill reads the newest active prefill on a proposal (kind proposal) or on a run's
// current ask (kind ask), through the account's read-only pool. nil: there is none.
func readActivePrefill(ctx context.Context, pool *pgxpool.Pool, kind, id string) (*prefillView, error) {
	column := "proposal_id"
	if kind == "ask" {
		column = "run_id"
	}
	var p prefillView
	err := pool.QueryRow(ctx, `SELECT pf.id::text, pf.summary, pf.input, pf.repo, pf.host, pf.reply_text, pf.recommendation, pf.note,
		pf.created_by, pf.source, coalesce(pf.session_id::text, ''), pf.created_at,
		coalesce(p.summary, ''), coalesce(p.input, ''), coalesce(p.repo, ''), coalesce(p.host, '')
		FROM workflow_prefills pf LEFT JOIN workflow_proposals p ON p.id = pf.proposal_id AND pf.target_kind = 'proposal'
		WHERE pf.active AND pf.target_kind = $1 AND pf.`+column+` = $2::uuid
		ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1`, kind, id).Scan(
		&p.ID, &p.Summary, &p.Input, &p.Repo, &p.Host, &p.ReplyText, &p.Recommendation, &p.Note,
		&p.CreatedBy, &p.Source, &p.SessionID, &p.Created, &p.CurSummary, &p.CurInput, &p.CurRepo, &p.CurHost)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// prefillError writes a grimm refusal as plain text, as the run and proposal pages show errors.
func prefillError(w http.ResponseWriter, err error) {
	var e *grimm.Error
	if errors.As(err, &e) {
		http.Error(w, e.Msg, e.Status)
		return
	}
	log.Printf("workflow prefill: %v", err)
	http.Error(w, "could not save that; try again", http.StatusInternalServerError)
}

// editProposal is POST /api/workflow-proposals/{id}/edit {"summary","input","repo","host"}.
// Browser-session only (a.write): the human edits a pending run proposal, for example applying a
// prefill, before approving it. It accepts the proposal's pending prefills; it never approves.
func (a *app) editProposal(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req grimm.WorkflowRequestEdit
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, (1<<20)+8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.grimm.EditRunProposal(r.Context(), v.acct.ID, r.PathValue("id"), req); err != nil {
			prefillError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// dismissPrefill is POST /api/workflow-prefills/{id}/dismiss {}. Browser-session only (a.write):
// the human dismisses a pending prefill, Grimm's or an MCP client's, in the account.
func (a *app) dismissPrefill(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "send {}", http.StatusBadRequest)
			return
		}
		if err := a.grimm.DismissAccountPrefill(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			prefillError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
