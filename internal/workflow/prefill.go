package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// PrefillError is a prefill request refused with an HTTP status (400, 403, 404 or 409). Msg is
// meant for whoever asked, an MCP client or the human.
type PrefillError struct {
	Status int
	Msg    string
}

func (e *PrefillError) Error() string { return e.Msg }

func prefillRefuse(status int, format string, a ...any) error {
	return &PrefillError{Status: status, Msg: fmt.Sprintf(format, a...)}
}

func prefillBad(format string, a ...any) error { return prefillRefuse(400, format, a...) }

func prefillConflict(format string, a ...any) error { return prefillRefuse(409, format, a...) }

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

// RunProposalEdit holds the fields the human can edit on a pending run proposal before approving
// it. Repo is a pointer so callers can distinguish omitting repo (nil: preserve existing) from
// explicitly clearing it (pointer to "": clear both stored repo and any leading "Repo:" line).
type RunProposalEdit struct {
	Input   string  `json:"input"`
	Summary string  `json:"summary"`
	Repo    *string `json:"repo"`
	Host    string  `json:"host"`
	// Post edits a channel_post proposal instead: with it, only Summary can be given too.
	Post *PostEdit `json:"post,omitempty"`
}

// normalizePrefill trims and validates the fields every prefill takes.
func normalizePrefill(r PrefillRequest) (PrefillRequest, error) {
	f := PrefillRequest{
		Target:    strings.TrimSpace(r.Target),
		Summary:   strings.TrimSpace(r.Summary),
		Input:     strings.TrimSpace(r.Input),
		Repo:      strings.TrimSpace(r.Repo),
		Host:      strings.TrimSpace(r.Host),
		Recommend: strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(strings.TrimSpace(r.Recommend), "-", " ")), "_")),
		Note:      strings.TrimSpace(r.Note),
	}
	switch {
	case f.Target == "":
		return f, prefillBad("prefill needs a target: a proposal or run id")
	case len(f.Summary) > 2000:
		return f, prefillBad("prefill summary is longer than 2000 bytes")
	case len(f.Note) > 2000:
		return f, prefillBad("prefill note is longer than 2000 bytes")
	case len(f.Input) > MaxAPITextBytes:
		return f, prefillBad("prefill text is longer than 1 MiB")
	case strings.ContainsRune(f.Target+f.Summary+f.Repo+f.Host+f.Note+f.Recommend+f.Input, 0):
		return f, prefillBad("prefill cannot contain NUL characters")
	}
	return f, nil
}

// PrefillForAccount records a prefill from an MCP client, attributed to createdBy, on a pending
// proposal or waiting ask in account. It shows on the proposal's review page or the run page;
// only the signed-in human can apply, approve, answer or dismiss it. A new prefill supersedes
// every pending one on the same target. It never edits a proposal or answers an ask.
func (e *Engine) PrefillForAccount(ctx context.Context, account int64, createdBy string, req PrefillRequest) (PrefillResult, error) {
	createdBy = strings.TrimSpace(createdBy)
	if createdBy == "" {
		return PrefillResult{}, prefillBad("an account prefill needs its author")
	}
	f, err := normalizePrefill(req)
	if err != nil {
		return PrefillResult{}, err
	}
	var res PrefillResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		res, err = e.recordPrefill(ctx, tx, account, createdBy, f)
		return err
	})
	return res, err
}

func (e *Engine) recordPrefill(ctx context.Context, tx pgx.Tx, account int64, createdBy string, f PrefillRequest) (PrefillResult, error) {
	m, err := resolveAccountWorkflowItem(ctx, tx, account, f.Target)
	if err != nil {
		return PrefillResult{}, err
	}

	// A pending proposal.
	if m.runID == "" && m.pStatus == "pending" {
		if f.Summary == "" && f.Input == "" && f.Repo == "" && f.Host == "" && f.Note == "" && f.Recommend == "" {
			return PrefillResult{}, prefillBad("prefill needs at least one of summary, repo, host, note, recommend, or brief text")
		}
		if m.propOp != "run" && (f.Summary != "" || f.Input != "" || f.Repo != "" || f.Host != "") {
			return PrefillResult{}, prefillBad("can only prefill summary/repo/host/brief edits on a pending workflow run proposal (use recommend and note for workflow definition proposals)")
		}
		if f.Recommend != "" && f.Recommend != "approve" && f.Recommend != "deny" && f.Recommend != "not_now" && f.Recommend != "look_first" {
			return PrefillResult{}, prefillBad("for a pending proposal, recommend must be approve, deny, not_now or look_first")
		}
		d, v2 := Definition{}, false
		if m.propOp == "run" {
			if d, v2, err = proposalV2Definition(ctx, tx, m.propID); err != nil {
				return PrefillResult{}, err
			}
		}
		if v2 {
			// As a V2 run proposal is checked when proposed: the repo resolved and kept as its URL.
			host, repo, err := v2ProposalHostRepo(ctx, tx, account, d, f.Host, f.Repo)
			if err != nil {
				return PrefillResult{}, asPrefillRefusal(err)
			}
			if f.Host != "" && host == "" {
				host = f.Host // the workflow's own host, suggested as such
			}
			f.Host, f.Repo = host, repo
		} else if f.Host != "" {
			if _, err := chooseProposalHost(ctx, tx, account, m.wfName, m.defHost, f.Host, f.Repo); err != nil {
				return PrefillResult{}, err
			}
		}
		// Supersede ONLY prior non-primary prefills; never erase primary-bot advice (bot_id IS NOT NULL).
		if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries
			SET status = 'superseded', updated_at = $3
			WHERE account_id = $1 AND proposal_id = $2 AND target_kind = 'proposal' AND status = 'pending' AND bot_id IS NULL`,
			account, m.propID, e.Now()); err != nil {
			return PrefillResult{}, err
		}
		res := PrefillResult{Target: "proposal", ProposalID: m.propID}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_prefill_entries
			(account_id, proposal_id, run_id, target_kind, ask_event_id, summary, input, repo, host, recommendation, note, created_by)
			VALUES ($1, $2, NULL, 'proposal', 0, $3, $4, $5, $6, $7, $8, $9) RETURNING id::text`,
			account, m.propID, f.Summary, f.Input, f.Repo, f.Host, f.Recommend, f.Note, createdBy).Scan(&res.ID); err != nil {
			return PrefillResult{}, err
		}
		res.Message = fmt.Sprintf("prefilled suggestion for proposal %s (%s); the human can review, edit, and approve or deny it on its review page", shortRef(m.propID), m.wfName)
		return res, nil
	}

	// A waiting ask.
	if m.runID != "" && askingHuman(m.rStatus) {
		if f.Summary != "" || f.Repo != "" || f.Host != "" {
			return PrefillResult{}, prefillBad("summary, repo and host edits apply only to a pending run proposal; a waiting ask takes drafted text, recommend and note")
		}
		if f.Input == "" && f.Recommend == "" && f.Note == "" {
			return PrefillResult{}, prefillBad("prefill for a waiting ask needs drafted text, recommend, or note")
		}
		switch f.Recommend {
		case "", "approve", "send_back", "answer", "deny":
		default:
			return PrefillResult{}, prefillBad("for a waiting ask, recommend must be approve, send_back, answer, or deny")
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries
			SET status = 'superseded', updated_at = $4
			WHERE account_id = $1 AND run_id = $2 AND target_kind = 'ask' AND ask_event_id = $3 AND status = 'pending'`,
			account, m.runID, m.askEventID, e.Now()); err != nil {
			return PrefillResult{}, err
		}
		var propArg any
		if m.propID != "" {
			propArg = m.propID
		}
		res := PrefillResult{Target: "ask", ProposalID: m.propID, RunID: m.runID}
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_prefill_entries
			(account_id, proposal_id, run_id, target_kind, ask_event_id, reply_text, recommendation, note, created_by)
			VALUES ($1, $2, $3, 'ask', $4, $5, $6, $7, $8) RETURNING id::text`,
			account, propArg, m.runID, m.askEventID, f.Input, f.Recommend, f.Note, createdBy).Scan(&res.ID); err != nil {
			return PrefillResult{}, err
		}
		res.Message = fmt.Sprintf("prefilled suggestion for %s (run %s); the human can review, edit, and send it on the run page", m.wfName, shortRef(m.runID))
		return res, nil
	}

	return PrefillResult{}, prefillConflict("can only prefill a pending proposal or a waiting workflow ask")
}

// DismissAccountPrefill lets the signed-in human dismiss any pending prefill in the account from
// the proposal review page or the run page.
func (e *Engine) DismissAccountPrefill(ctx context.Context, account int64, prefillID string) error {
	if !uuidRe.MatchString(prefillID) {
		return prefillRefuse(404, "no pending prefill with id %s", prefillID)
	}
	tag, err := e.p.Exec(ctx, `UPDATE workflow_prefill_entries
		SET status = 'dismissed', updated_at = $3
		WHERE id = $1 AND account_id = $2 AND status = 'pending'`, prefillID, account, e.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return prefillRefuse(404, "no pending prefill with id %s", prefillID)
	}
	return nil
}

// EditRunProposal lets the signed-in human edit any pending, unexpired run proposal in the
// account (the proposal review page), for example to apply an MCP client's prefill. It accepts
// the proposal's pending prefills; it never approves the proposal. The edit is a new revision by
// actorUsername (workflow_proposal_revisions), so a decision on what was shown before it is refused.
func (e *Engine) EditRunProposal(ctx context.Context, account int64, actorUsername, proposalID string, edit RunProposalEdit) error {
	if !uuidRe.MatchString(proposalID) {
		return prefillRefuse(404, "no such workflow proposal")
	}
	if edit.Post != nil {
		return e.editPostProposal(ctx, account, actorUsername, proposalID, edit)
	}
	input := strings.TrimSpace(edit.Input)
	summary := strings.TrimSpace(edit.Summary)
	repoVal := ""
	if edit.Repo != nil {
		repoVal = strings.TrimSpace(*edit.Repo)
	}
	hostFlag := strings.TrimSpace(edit.Host)
	if input == "" || len(input) > MaxAPITextBytes {
		return prefillBad("run input must contain 1 to 1048576 bytes")
	}
	if len(summary) > 2000 {
		return prefillBad("summary is longer than 2000 bytes")
	}
	if strings.ContainsRune(input+summary+repoVal+hostFlag, 0) {
		return prefillBad("request fields cannot contain NUL characters")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var status, op, curSummary, curHost, curRepo, wfName, defHost string
		var expired bool
		err := tx.QueryRow(ctx, `SELECT p.status, p.operation, p.expires_at <= $3,
			p.summary, p.host, coalesce(p.repo, ''),
			coalesce(p.before_state->>'name', ''),
			coalesce(p.before_state->'definition'->>'host', '')
			FROM workflow_proposals p
			WHERE p.id = $1 AND p.account_id = $2
			FOR UPDATE OF p`, proposalID, account, e.Now()).Scan(
			&status, &op, &expired, &curSummary, &curHost, &curRepo, &wfName, &defHost,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return prefillRefuse(404, "no such workflow proposal")
		}
		if err != nil {
			return err
		}
		if op != "run" {
			return prefillBad("only workflow run requests, and messages for Channels (post), can be edited")
		}
		if status != "pending" || expired {
			return prefillConflict("cannot edit input: request is no longer pending")
		}

		nextSummary := curSummary
		if summary != "" {
			nextSummary = summary
		}
		d, v2, err := proposalV2Definition(ctx, tx, proposalID)
		if err != nil {
			return err
		}
		v2Host := "" // a V2 proposal's checked host ("" for the workflow's own)
		if v2 {
			// As a V2 run proposal is checked when proposed: the repo resolved and kept as its URL,
			// and the host any of the account's (or auto), with no V1 directory check.
			if edit.Repo == nil {
				repoVal = ""
			}
			host, repo, err := v2ProposalHostRepo(ctx, tx, account, d, hostFlag, repoVal)
			if err != nil {
				return asPrefillRefusal(err)
			}
			repoVal, v2Host = repo, host
		}
		nextRepo := curRepo
		finalInput := input
		if edit.Repo != nil {
			nextRepo = repoVal
			body := stripRepoPrefix(input)
			if body == "" {
				return prefillBad("run input must contain 1 to 1048576 bytes")
			}
			if nextRepo != "" {
				finalInput = "Repo: " + nextRepo + "\n\n" + body
			} else {
				finalInput = body
			}
		} else if nextRepo == "" && !v2 {
			target := curHost
			if target == "" {
				target = defHost
			}
			if nextRepo, err = reportedRepoPrefix(ctx, tx, account, target, finalInput); err != nil {
				return err
			}
		}
		if len(finalInput) > MaxAPITextBytes {
			return prefillBad("run input must contain 1 to 1048576 bytes")
		}
		nextHost := curHost
		if v2 && hostFlag != "" {
			nextHost = v2Host
		} else if hostFlag != "" {
			wfHost, err := chooseProposalHost(ctx, tx, account, wfName, defHost, hostFlag, nextRepo)
			if err != nil {
				return err
			}
			nextHost = wfHost
		}

		if err := keepFirstRevisionTx(ctx, tx, proposalID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET input = $2, summary = $3, host = $4, repo = $5, revision = revision + 1 WHERE id = $1`,
			proposalID, finalInput, nextSummary, nextHost, nextRepo); err != nil {
			return err
		}
		if err := e.recordOwnerEditTx(ctx, tx, proposalID, actorUsername); err != nil {
			return err
		}
		return e.routeProposalTx(ctx, tx, account, proposalID, "")
	})
}

// recordOwnerEditTx records the row of proposal id, just edited by its owner, as its newest revision, and accepts
// the suggestions they had before them.
func (e *Engine) recordOwnerEditTx(ctx context.Context, tx pgx.Tx, proposalID, actorUsername string) error {
	now, actor := e.Now(), "account:"+actorUsername
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_revisions
		(proposal_id, account_id, revision, summary, input, repo, proposed_state, actor, at)
		SELECT id, account_id, revision, summary, input, repo, proposed_state, $2, $3
		FROM workflow_proposals WHERE id = $1`, proposalID, actor, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, revision, on_behalf_of, at, caller)
		SELECT id, account_id, 'edited', $2, revision, false, $3, $4::jsonb FROM workflow_proposals WHERE id = $1`, proposalID, actor, now, audit.Caller(ctx)); err != nil {
		return err
	}
	if err := retireProposalPostsTx(ctx, tx, proposalID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries SET status = 'accepted', updated_at = $2
		WHERE proposal_id = $1 AND target_kind = 'proposal' AND status = 'pending'`, proposalID, now)
	return err
}

// askingHuman says a run with status is waiting on the human's answer to its ask: waiting, or a
// V2 run parked for sign-off (parked_signoff).
func askingHuman(status string) bool {
	return status == Waiting || status == "parked_signoff"
}

func shortRef(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// extractRepoPrefix returns the repository path from a leading "Repo: <path>" line, or "".
func extractRepoPrefix(input string) string {
	lines := strings.Split(strings.TrimSpace(input), "\n")
	if len(lines) == 0 {
		return ""
	}
	first := strings.TrimSpace(lines[0])
	if len(first) >= 5 && strings.EqualFold(first[:5], "repo:") {
		return strings.TrimSpace(first[5:])
	}
	return ""
}

// reportedRepoPrefix is input's leading "Repo: <path>" line's path when host (or, for host auto,
// one of account's hosts) reports that repository, else "": the line may be prose, which must not
// become the run's explicit repository and fail it.
func reportedRepoPrefix(ctx context.Context, tx pgx.Tx, account int64, host, input string) (string, error) {
	prefix := extractRepoPrefix(input)
	if prefix == "" || host == "" {
		return "", nil
	}
	ok, err := RepoReportedFor(ctx, tx, account, host, prefix)
	if err != nil || !ok {
		return "", err
	}
	return prefix, nil
}

// stripRepoPrefix removes a leading "Repo: <path>" line from input so re-applying or clearing
// a repo stays consistent with the stored repo field.
func stripRepoPrefix(input string) string {
	lines := strings.Split(strings.TrimSpace(input), "\n")
	if len(lines) > 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(lines[0])), "repo:") {
		return strings.TrimSpace(strings.Join(lines[1:], "\n"))
	}
	return strings.TrimSpace(input)
}

// chooseProposalHost is the host a proposed run starts on: hostFlag, one of account's hosts, or
// (empty) defHost, the workflow's. A repo named for the run must be one the chosen host reports.
func chooseProposalHost(ctx context.Context, tx pgx.Tx, account int64, wfName, defHost, hostFlag, repo string) (string, error) {
	hostFlag = strings.TrimSpace(hostFlag)
	if hostFlag == "" || hostFlag == defHost {
		return defHost, nil
	}
	repo = strings.TrimSpace(repo)
	if hostFlag == HostAuto {
		// Placed when approved, on a connected, available host with the repository and room.
		if repo != "" {
			has, err := RepoReportedFor(ctx, tx, account, HostAuto, repo)
			if err != nil {
				return "", err
			}
			if !has {
				return "", prefillBad("host auto: no host of this account's has reported the repository %s (host_repositories lists them)", repo)
			}
		}
		return HostAuto, nil
	}
	if !hostclient.ValidName(hostFlag) {
		return "", prefillBad("host %q is not a host's name", hostFlag)
	}
	rows, err := tx.Query(ctx, `SELECT host FROM host_keys WHERE account_id = $1 ORDER BY host`, account)
	if err != nil {
		return "", err
	}
	known, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	if !slices.Contains(known, hostFlag) {
		return "", prefillBad("unknown host %s: workflow %q can run on one of this account's hosts (%s)", hostFlag, wfName, strings.Join(known, ", "))
	}
	var devState, devErr string
	if err := tx.QueryRow(ctx, `SELECT state, last_error FROM devbox_instances WHERE account_id = $1 AND host_name = $2`, account, hostFlag).
		Scan(&devState, &devErr); err == nil {
		switch devState {
		case "provisioning", "bootstrapping", "verifying":
			why := ""
			if strings.TrimSpace(devErr) != "" {
				why = ": " + strings.TrimSpace(devErr)
			}
			return "", prefillBad("host %s is not ready yet (%s%s)", hostFlag, devState, why)
		case "failed", "deleted", "wiping", "deleting":
			return "", prefillBad("host %s is no longer available (%s)", hostFlag, devState)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if repo != "" {
		has, err := RepoReportedFor(ctx, tx, account, hostFlag, repo)
		if err != nil {
			return "", err
		}
		if !has {
			hint, err := ReportedReposHint(ctx, tx, hostFlag, repo)
			if err != nil {
				return "", err
			}
			return "", prefillBad("host %s has not reported the repository %s%s: pass a repository path on %s", hostFlag, repo, hint, hostFlag)
		}
	}
	return hostFlag, nil
}

// accountWorkflowItem describes a workflow proposal or workflow run belonging to an account.
type accountWorkflowItem struct {
	propID     string
	propOp     string
	wfName     string
	defHost    string
	pStatus    string
	runID      string
	rStatus    string
	askEventID int64
}

// resolveAccountWorkflowItem finds a workflow proposal or workflow run belonging to account by
// full UUID or prefix. Account-scoped only; never returns items from another account.
func resolveAccountWorkflowItem(ctx context.Context, tx pgx.Tx, account int64, ref string) (accountWorkflowItem, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return accountWorkflowItem{}, prefillBad("proposal or run id is required")
	}
	rows, err := tx.Query(ctx, `
		WITH candidates AS (
			SELECT p.id::text AS proposal_id,
			       p.operation AS proposal_operation,
			       coalesce(w.name, p.before_state->>'name', p.proposed_state->>'name', '') AS workflow_name,
			       coalesce(r.host, nullif(p.host, ''), p.before_state->'definition'->>'host', p.proposed_state->'definition'->>'host', '') AS def_host,
			       p.effective_status AS proposal_status,
			       coalesce(r.id::text, '') AS run_id,
			       coalesce(r.status, '') AS run_status,
			       CASE
			           WHEN r.id IS NULL THEN 0::bigint
			           ELSE coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint)
			       END AS ask_event_id,
			       coalesce(r.created_at, p.created_at) AS sort_at
			FROM workflow_proposal_status p
			LEFT JOIN workflow_runs r ON r.id = p.started_run_id
			LEFT JOIN workflows w ON w.id = coalesce(r.workflow_id, p.workflow_id)
			WHERE p.account_id = $1
			  AND (p.id::text = $2 OR p.id::text LIKE $2 || '%')

			UNION

			SELECT coalesce(p.id::text, '') AS proposal_id,
			       coalesce(p.operation, '') AS proposal_operation,
			       coalesce(w.name, '') AS workflow_name,
			       r.host AS def_host,
			       coalesce(p.effective_status, '') AS proposal_status,
			       r.id::text AS run_id,
			       r.status AS run_status,
			       coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint) AS ask_event_id,
			       r.created_at AS sort_at
			FROM workflow_runs r
			LEFT JOIN workflow_proposal_status p ON p.started_run_id = r.id AND p.account_id = r.account_id
			LEFT JOIN workflows w ON w.id = r.workflow_id
			WHERE r.account_id = $1
			  AND (r.id::text = $2 OR r.id::text LIKE $2 || '%')
		)
		SELECT proposal_id, proposal_operation, workflow_name, def_host, proposal_status,
		       run_id, run_status, ask_event_id
		FROM candidates
		ORDER BY (proposal_id = $2 OR run_id = $2) DESC, sort_at DESC
		LIMIT 2`, account, ref)
	if err != nil {
		return accountWorkflowItem{}, err
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (accountWorkflowItem, error) {
		var m accountWorkflowItem
		err := row.Scan(&m.propID, &m.propOp, &m.wfName, &m.defHost, &m.pStatus, &m.runID, &m.rStatus, &m.askEventID)
		return m, err
	})
	if err != nil {
		return accountWorkflowItem{}, err
	}
	if len(matches) == 0 {
		return accountWorkflowItem{}, prefillRefuse(404, "no workflow proposal or run matching %q in this account", ref)
	}
	if len(matches) > 1 && matches[0].propID != ref && matches[0].runID != ref {
		return accountWorkflowItem{}, prefillConflict("id %q matches multiple workflow items; use a longer prefix", ref)
	}
	return matches[0], nil
}
