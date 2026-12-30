package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
)

const (
	maxStandingInputBytes = 20000
	maxStandingInputTTL   = 30 * 24 * time.Hour
	maxStandingRepoLen    = 500
	maxStandingReasonLen  = 500
)

// StandingInput is an account-level standing instruction that applies to matching runs created
// while it is approved, unwithdrawn, and unexpired.
type StandingInput struct {
	ID             string          `json:"id"`
	Text           string          `json:"text"`
	WorkflowID     string          `json:"workflowId,omitempty"`
	Repo           string          `json:"repo,omitempty"`
	Scope          json.RawMessage `json:"scope"`
	CreatedAt      time.Time       `json:"createdAt"`
	ExpiresAt      time.Time       `json:"expiresAt"`
	CreatedBy      string          `json:"createdBy"`
	Approved       bool            `json:"approved"`
	ApprovedAt     *time.Time      `json:"approvedAt,omitempty"`
	ApprovedBy     string          `json:"approvedBy,omitempty"`
	WithdrawnAt    *time.Time      `json:"withdrawnAt,omitempty"`
	WithdrawnBy    string          `json:"withdrawnBy,omitempty"`
	WithdrawReason string          `json:"withdrawReason,omitempty"`
}

// StandingInputRequest is the payload for creating or proposing a standing input.
type StandingInputRequest struct {
	Text       string
	Expires    string
	WorkflowID string
	Repo       string
}

var dayDurationRe = regexp.MustCompile(`^([0-9]+)d(?:(.+))?$`)

// ParseStandingExpiry parses an RFC 3339 timestamp or a positive duration (such as 24h, 2h30m, 7d)
// relative to now, enforcing that it is in the future and at most 30 days ahead.
func ParseStandingExpiry(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, bad("expires is required (RFC 3339 timestamp or duration such as 24h or 7d)")
	}
	var exp time.Time
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		exp = t.UTC()
	} else if m := dayDurationRe.FindStringSubmatch(raw); m != nil {
		days, err := strconv.Atoi(m[1])
		if err != nil || days <= 0 {
			return time.Time{}, bad("expires must be a positive duration or future RFC 3339 timestamp")
		}
		d := time.Duration(days) * 24 * time.Hour
		if m[2] != "" {
			extra, err := time.ParseDuration(m[2])
			if err != nil || extra < 0 {
				return time.Time{}, bad("invalid expires duration %q", raw)
			}
			d += extra
		}
		exp = now.UTC().Add(d)
	} else if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return time.Time{}, bad("expires duration must be positive")
		}
		exp = now.UTC().Add(d)
	} else {
		return time.Time{}, bad("expires must be an RFC 3339 timestamp or duration (such as 24h or 7d)")
	}
	if !exp.After(now) {
		return time.Time{}, bad("expires must be in the future")
	}
	if exp.After(now.Add(maxStandingInputTTL)) {
		return time.Time{}, bad("expires must be within 30 days")
	}
	return exp, nil
}

func standingScopeJSON(workflowID, repo string) []byte {
	m := map[string]string{}
	if workflowID != "" {
		m["workflow_id"] = workflowID
	}
	if repo != "" {
		m["repo"] = repo
	}
	b, _ := json.Marshal(m)
	return b
}

// StandingScopeMatches reports whether a standing input's optional workflow/repo scope applies to
// a run with runWorkflowID and runRepo.
func StandingScopeMatches(scopeWorkflowID, scopeRepo, runWorkflowID, runRepo string) bool {
	if scopeWorkflowID != "" && scopeWorkflowID != runWorkflowID {
		return false
	}
	if scopeRepo == "" {
		return true
	}
	runRepo = strings.TrimRight(strings.TrimSpace(runRepo), "/")
	if runRepo == "" {
		return false
	}
	scopeRepo = strings.TrimRight(strings.TrimSpace(scopeRepo), "/")
	if strings.HasPrefix(strings.ToLower(scopeRepo), "http://") || strings.HasPrefix(strings.ToLower(scopeRepo), "https://") {
		return strings.EqualFold(scopeRepo, runRepo)
	}
	if scopeRepo == runRepo {
		return true
	}
	if !strings.Contains(scopeRepo, "/") {
		return path.Base(runRepo) == scopeRepo
	}
	return false
}

// CreateStandingInput records a standing input for account. Browser-created ones start approved;
// agent-proposed ones start unapproved until approved in the browser.
func (e *Engine) CreateStandingInput(ctx context.Context, account int64, req StandingInputRequest, createdBy string, approved bool) (StandingInput, error) {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return StandingInput{}, bad("text is required")
	}
	if len(text) > maxStandingInputBytes {
		return StandingInput{}, bad("text must be at most %d bytes", maxStandingInputBytes)
	}
	if err := agenttext.Validate(text); err != nil {
		return StandingInput{}, bad("%s", err)
	}
	if strings.ContainsRune(text, 0) {
		return StandingInput{}, bad("text cannot contain a NUL character")
	}
	now := e.Now().UTC()
	expiresAt, err := ParseStandingExpiry(req.Expires, now)
	if err != nil {
		return StandingInput{}, err
	}
	workflowID := strings.TrimSpace(req.WorkflowID)
	if workflowID != "" && !uuidRe.MatchString(workflowID) {
		return StandingInput{}, bad("workflowId must be a UUID")
	}
	repo := strings.TrimSpace(req.Repo)
	if strings.ContainsAny(repo, "\r\n\x00") || len(repo) > maxStandingRepoLen {
		return StandingInput{}, bad("repo must be a single line of at most %d characters", maxStandingRepoLen)
	}

	var out StandingInput
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if workflowID != "" {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id=$1 AND account_id=$2 AND deleted_at IS NULL)`, workflowID, account).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return bad("workflow %s not found", workflowID)
			}
		}
		var approvedAt *time.Time
		approvedBy := ""
		if approved {
			approvedAt = &now
			approvedBy = createdBy
		}
		scope := standingScopeJSON(workflowID, repo)
		var wfNull *string
		if workflowID != "" {
			wfNull = &workflowID
		}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_standing_inputs
			(account_id, text, workflow_id, repo, scope, created_at, expires_at, created_by, approved, approved_at, approved_by)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11)
			RETURNING id::text`,
			account, text, wfNull, repo, string(scope), now, expiresAt, createdBy, approved, approvedAt, approvedBy).Scan(&out.ID); err != nil {
			return err
		}
		out.Text = text
		out.WorkflowID = workflowID
		out.Repo = repo
		out.Scope = scope
		out.CreatedAt = now
		out.ExpiresAt = expiresAt
		out.CreatedBy = createdBy
		out.Approved = approved
		out.ApprovedAt = approvedAt
		out.ApprovedBy = approvedBy
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "standing_input.create",
			ObjectType: "workflow_standing_input",
			ObjectID:   out.ID,
			Summary:    map[string]any{"workflow_id": workflowID, "repo": repo, "approved": approved, "expires_at": expiresAt},
		})
	})
	return out, err
}

// ApproveStandingInput approves a pending, unexpired, unwithdrawn standing input for account.
func (e *Engine) ApproveStandingInput(ctx context.Context, account int64, id, approvedBy string) (StandingInput, error) {
	return e.ApproveShownStandingInput(ctx, account, id, approvedBy, "")
}

func (e *Engine) ApproveShownStandingInput(ctx context.Context, account int64, id, approvedBy, version string) (StandingInput, error) {
	if !uuidRe.MatchString(id) {
		return StandingInput{}, ErrNotFound
	}
	var out StandingInput
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var approved bool
		var expiresAt time.Time
		var withdrawnAt *time.Time
		var wfID *string
		err := tx.QueryRow(ctx, `SELECT text, workflow_id::text, repo, scope, created_at, expires_at, created_by, approved, withdrawn_at
			FROM workflow_standing_inputs WHERE id=$1 AND account_id=$2 AND ($3='' OR xmin::text=$3) FOR UPDATE`, id, account, version).Scan(
			&out.Text, &wfID, &out.Repo, &out.Scope, &out.CreatedAt, &expiresAt, &out.CreatedBy, &approved, &withdrawnAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if withdrawnAt != nil {
			return conflict("standing input has already been withdrawn")
		}
		now := e.Now().UTC()
		if !expiresAt.After(now) {
			return conflict("standing input has expired")
		}
		if approved {
			return conflict("standing input is already approved")
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_standing_inputs SET approved=true, approved_at=$3, approved_by=$4 WHERE id=$1 AND account_id=$2`,
			id, account, now, approvedBy); err != nil {
			return err
		}
		out.ID = id
		if wfID != nil {
			out.WorkflowID = *wfID
		}
		out.ExpiresAt = expiresAt
		out.Approved = true
		out.ApprovedAt = &now
		out.ApprovedBy = approvedBy
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "standing_input.approve",
			ObjectType: "workflow_standing_input",
			ObjectID:   id,
			Summary:    map[string]any{"workflow_id": out.WorkflowID, "repo": out.Repo},
		})
	})
	return out, err
}

// WithdrawStandingInput marks a standing input withdrawn so it stops applying to future runs.
// Nothing is deleted.
func (e *Engine) WithdrawStandingInput(ctx context.Context, account int64, id, withdrawnBy, reason string) error {
	return e.WithdrawShownStandingInput(ctx, account, id, withdrawnBy, reason, "")
}

func (e *Engine) WithdrawShownStandingInput(ctx context.Context, account int64, id, withdrawnBy, reason, version string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > maxStandingReasonLen {
		return bad("reason must be at most %d characters", maxStandingReasonLen)
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var withdrawnAt *time.Time
		var approved bool
		var expires time.Time
		err := tx.QueryRow(ctx, `SELECT withdrawn_at,approved,expires_at FROM workflow_standing_inputs WHERE id=$1 AND account_id=$2 AND ($3='' OR xmin::text=$3) FOR UPDATE`, id, account, version).Scan(&withdrawnAt, &approved, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if withdrawnAt != nil {
			return conflict("standing input is already withdrawn")
		}
		now := e.Now().UTC()
		waiting := !approved && now.Before(expires)
		if version != "" && !waiting {
			return conflict("standing input is no longer waiting")
		}
		if _, err = tx.Exec(ctx, `UPDATE workflow_standing_inputs SET withdrawn_at=$3, withdrawn_by=$4, withdraw_reason=$5 WHERE id=$1 AND account_id=$2`,
			id, account, now, withdrawnBy, reason); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now,
			AccountID: audit.AccountID(account),
			Action:    "standing_input.withdraw", Summary: map[string]any{"waiting": waiting},
			ObjectType: "workflow_standing_input",
			ObjectID:   id,
		})
	})
}

// applyStandingInputsTx records each active, in-scope standing input of r.Account as an input
// event on r (skipping any already recorded on r). Because these are recorded as queued input
// events with step=NULL, deliverQueuedInputs sends them to the orchestrator when it starts and
// preApproved reads them at ask time.
func (e *Engine) applyStandingInputsTx(ctx context.Context, tx pgx.Tx, r run) error {
	now := e.Now().UTC()
	rows, err := tx.Query(ctx, `SELECT si.id::text, si.text, coalesce(si.workflow_id::text, ''), si.repo
		FROM workflow_standing_inputs si
		WHERE si.account_id = $1
		  AND si.approved = true
		  AND si.withdrawn_at IS NULL
		  AND si.expires_at > $2
		  AND NOT EXISTS (
		    SELECT 1 FROM workflow_run_events ev
		    WHERE ev.run_id = $3 AND ev.standing_input_id = si.id
		  )
		ORDER BY si.created_at ASC, si.id ASC`, r.Account, now, r.ID)
	if err != nil {
		return err
	}
	type candidate struct {
		id, text, wfID, repo string
	}
	cands, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (candidate, error) {
		var c candidate
		err := row.Scan(&c.id, &c.text, &c.wfID, &c.repo)
		return c, err
	})
	if err != nil {
		return err
	}
	for _, c := range cands {
		if !StandingScopeMatches(c.wfID, c.repo, r.WorkflowID, r.Repo) {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text, standing_input_id)
			VALUES ($1, $2, $3, 'input', NULL, $4, $5)`,
			r.ID, r.Account, now, c.text, c.id); err != nil {
			return fmt.Errorf("apply standing input %s: %w", c.id, err)
		}
	}
	return nil
}
