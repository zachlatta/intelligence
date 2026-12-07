package grimm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// PrefillRequest suggests edits to a pending workflow proposal, or drafts a reply to a waiting
// workflow ask. Target is a proposal or run id (or unique prefix) in the account. Input is the
// suggested run brief for a proposal, or the drafted reply for an ask.
type PrefillRequest struct {
	Target    string `json:"target"`
	Summary   string `json:"summary,omitempty"`
	Input     string `json:"input,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Host      string `json:"host,omitempty"`
	Recommend string `json:"recommend,omitempty"`
	Note      string `json:"note,omitempty"`
}

// PrefillResult names the prefill a request recorded; Message is the line a caller shows its agent.
type PrefillResult struct {
	ID         string `json:"id"`
	Target     string `json:"target"` // proposal or ask
	ProposalID string `json:"proposalId,omitempty"`
	RunID      string `json:"runId,omitempty"`
	Message    string `json:"message"`
}

// normalizePrefill trims and validates the fields every prefill takes, whoever makes it.
func normalizePrefill(r PrefillRequest) (PrefillRequest, error) {
	f := PrefillRequest{
		Target:    strings.TrimSpace(r.Target),
		Summary:   strings.TrimSpace(r.Summary),
		Input:     strings.TrimSpace(r.Input),
		Repo:      strings.TrimSpace(r.Repo),
		Host:      strings.TrimSpace(r.Host),
		Recommend: strings.ToLower(strings.TrimSpace(r.Recommend)),
		Note:      strings.TrimSpace(r.Note),
	}
	switch {
	case f.Target == "":
		return f, badRequest("prefill needs a target: a proposal or run id")
	case len(f.Summary) > 2000:
		return f, badRequest("prefill summary is longer than 2000 bytes")
	case len(f.Note) > 2000:
		return f, badRequest("prefill note is longer than 2000 bytes")
	case len(f.Input) > workflow.MaxAPITextBytes:
		return f, badRequest("prefill text is longer than 1 MiB")
	case strings.ContainsRune(f.Target+f.Summary+f.Repo+f.Host+f.Note+f.Recommend+f.Input, 0):
		return f, badRequest("prefill cannot contain NUL characters")
	}
	return f, nil
}

// recordPrefill records f on its target in account. sess is the Grimm session whose manager made
// it, or nil for an account prefill (an MCP client's), which createdBy names. A new prefill
// supersedes the same maker's pending one on the same target: the session's own, or, for account
// prefills, every pending account prefill. It never edits a proposal or answers an ask.
func (s *Service) recordPrefill(ctx context.Context, tx pgx.Tx, account int64, sess *Session, createdBy string, f PrefillRequest) (PrefillResult, error) {
	m, err := resolveAccountWorkflowItem(ctx, tx, account, f.Target)
	if err != nil {
		return PrefillResult{}, err
	}
	var sessArg any
	if sess != nil {
		sessArg = sess.ID
	}

	// Case 1: pending proposal prefill
	if m.runID == "" && m.pStatus == "pending" {
		if f.Summary == "" && f.Input == "" && f.Repo == "" && f.Host == "" && f.Note == "" && f.Recommend == "" {
			return PrefillResult{}, badRequest("prefill needs at least one of --summary, --repo, --host, --note, --recommend, or brief text")
		}
		if m.propOp != "run" && (f.Summary != "" || f.Input != "" || f.Repo != "" || f.Host != "") {
			return PrefillResult{}, badRequest("can only prefill summary/repo/host/brief edits on a pending workflow run proposal (use --recommend and --note for workflow definition proposals)")
		}
		if f.Recommend != "" && f.Recommend != "approve" && f.Recommend != "deny" {
			return PrefillResult{}, badRequest("for a pending proposal, --recommend must be approve or deny")
		}
		if f.Host != "" {
			if _, err := chooseRunHost(ctx, tx, account, m.wfName, m.defHost, f.Host, f.Repo); err != nil {
				return PrefillResult{}, err
			}
		}
		if sess != nil {
			if err := ensureSessionAttachment(ctx, tx, *sess, createdBy, m.propID, ""); err != nil {
				return PrefillResult{}, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills
			SET status = 'superseded', updated_at = $4
			WHERE account_id = $1 AND session_id IS NOT DISTINCT FROM $2::uuid AND proposal_id = $3 AND target_kind = 'proposal' AND status = 'pending'`,
			account, sessArg, m.propID, s.now()); err != nil {
			return PrefillResult{}, err
		}
		res := PrefillResult{Target: "proposal", ProposalID: m.propID}
		if err := tx.QueryRow(ctx, `INSERT INTO grimm_workflow_prefills
			(session_id, account_id, proposal_id, run_id, target_kind, ask_event_id, summary, input, repo, host, recommendation, note, created_by)
			VALUES ($1, $2, $3, NULL, 'proposal', 0, $4, $5, $6, $7, $8, $9, $10) RETURNING id::text`,
			sessArg, account, m.propID, f.Summary, f.Input, f.Repo, f.Host, f.Recommend, f.Note, createdBy).Scan(&res.ID); err != nil {
			return PrefillResult{}, err
		}
		if sess == nil {
			res.Message = fmt.Sprintf("prefilled suggestion for proposal %s (%s); the human can review, edit, and approve or deny it on its review page", shortID(m.propID), m.wfName)
			return res, nil
		}
		res.Message = fmt.Sprintf("prefilled suggestion for proposal %s (%s); the human can review, edit, and approve or deny it in the chat", shortID(m.propID), m.wfName)
		if err := event(ctx, tx, *sess, ManagerName, "workflow_prefilled", "info",
			fmt.Sprintf("Prefilled suggestion for proposal %s (%s)", shortID(m.propID), m.wfName),
			map[string]string{"proposalId": m.propID, "target": "proposal"}); err != nil {
			return PrefillResult{}, err
		}
		return res, notify(ctx, tx, sess.ID)
	}

	// Case 2: waiting ask prefill
	if m.runID != "" && askingZach(m.rStatus) {
		if f.Summary != "" || f.Repo != "" || f.Host != "" {
			return PrefillResult{}, badRequest("summary, repo and host edits apply only to a pending run proposal; a waiting ask takes drafted text, --recommend and --note")
		}
		if f.Input == "" && f.Recommend == "" && f.Note == "" {
			return PrefillResult{}, badRequest("prefill for a waiting ask needs drafted text, --recommend, or --note")
		}
		switch f.Recommend {
		case "", "approve", "send_back", "answer", "deny":
		default:
			return PrefillResult{}, badRequest("for a waiting ask, --recommend must be approve, send_back, answer, or deny")
		}
		if sess != nil {
			if err := ensureSessionAttachment(ctx, tx, *sess, createdBy, m.propID, m.runID); err != nil {
				return PrefillResult{}, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills
			SET status = 'superseded', updated_at = $5
			WHERE account_id = $1 AND session_id IS NOT DISTINCT FROM $2::uuid AND run_id = $3 AND target_kind = 'ask' AND ask_event_id = $4 AND status = 'pending'`,
			account, sessArg, m.runID, m.askEventID, s.now()); err != nil {
			return PrefillResult{}, err
		}
		var propArg any
		if m.propID != "" {
			propArg = m.propID
		}
		res := PrefillResult{Target: "ask", ProposalID: m.propID, RunID: m.runID}
		if err := tx.QueryRow(ctx, `INSERT INTO grimm_workflow_prefills
			(session_id, account_id, proposal_id, run_id, target_kind, ask_event_id, reply_text, recommendation, note, created_by)
			VALUES ($1, $2, $3, $4, 'ask', $5, $6, $7, $8, $9) RETURNING id::text`,
			sessArg, account, propArg, m.runID, m.askEventID, f.Input, f.Recommend, f.Note, createdBy).Scan(&res.ID); err != nil {
			return PrefillResult{}, err
		}
		if sess == nil {
			res.Message = fmt.Sprintf("prefilled suggestion for %s (run %s); the human can review, edit, and send it on the run page", m.wfName, shortID(m.runID))
			return res, nil
		}
		res.Message = fmt.Sprintf("prefilled suggestion for %s (run %s); the human can review, edit, and send it in the chat", m.wfName, shortID(m.runID))
		evData := map[string]string{"runId": m.runID, "target": "ask"}
		if m.propID != "" {
			evData["proposalId"] = m.propID
		}
		if err := event(ctx, tx, *sess, ManagerName, "workflow_prefilled", "info",
			fmt.Sprintf("Drafted suggestion for %s ask on %s (%s)", m.askKind, m.wfName, shortID(m.runID)),
			evData); err != nil {
			return PrefillResult{}, err
		}
		return res, notify(ctx, tx, sess.ID)
	}

	return PrefillResult{}, conflict("can only prefill a pending proposal or a waiting workflow ask")
}

// PrefillForAccount records a prefill from outside Grimm (an MCP client), attributed to
// createdBy, on a pending proposal or waiting ask in account. It shows on the proposal's review
// page or the run page; only the signed-in human can apply, approve, answer or dismiss it.
func (s *Service) PrefillForAccount(ctx context.Context, account int64, createdBy string, req PrefillRequest) (PrefillResult, error) {
	createdBy = strings.TrimSpace(createdBy)
	if createdBy == "" {
		return PrefillResult{}, badRequest("an account prefill needs its author")
	}
	f, err := normalizePrefill(req)
	if err != nil {
		return PrefillResult{}, err
	}
	var res PrefillResult
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		res, err = s.recordPrefill(ctx, tx, account, nil, createdBy, f)
		return err
	})
	return res, err
}

// DismissAccountPrefill lets the signed-in human dismiss any pending prefill in the account from
// the proposal review page or the run page, Grimm's or an MCP client's. A Grimm session's chat is
// told, so its card goes too.
func (s *Service) DismissAccountPrefill(ctx context.Context, account int64, prefillID string) error {
	if !ValidID(prefillID) {
		return refuse(404, "no pending prefill with id %s", prefillID)
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var session *string
		err := tx.QueryRow(ctx, `UPDATE grimm_workflow_prefills
			SET status = 'dismissed', updated_at = $3
			WHERE id = $1 AND account_id = $2 AND status = 'pending'
			RETURNING session_id::text`, prefillID, account, s.now()).Scan(&session)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(404, "no pending prefill with id %s", prefillID)
		}
		if err != nil || session == nil {
			return err
		}
		return notify(ctx, tx, *session)
	})
}
