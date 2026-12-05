package grimm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// MaxGrimmInputsPerRun bounds how many mid-run `ctl workflow input` messages Grimm
// may send to a single workflow run before the human posts a new message in the Grimm thread.
const MaxGrimmInputsPerRun = 5

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func isUUIDPrefix(s string) bool {
	if len(s) < 6 || len(s) > 36 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') || r == '-') {
			return false
		}
	}
	return true
}

// resolveWorkflow finds an active (non-deleted) workflow for account by full UUID, unambiguous
// UUID prefix (>=6 hex/hyphen chars), or exact case-insensitive name, and returns its configured host.
func resolveWorkflow(ctx context.Context, tx pgx.Tx, account int64, ref string) (id, name, host string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", "", badRequest("workflow request needs --workflow <id|name>")
	}
	if ValidID(ref) {
		err = tx.QueryRow(ctx, `SELECT w.id::text, w.name, coalesce(v.definition->>'host', '')
			FROM workflows w
			JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
			WHERE w.account_id = $1 AND w.id = $2 AND w.deleted_at IS NULL`, account, ref).Scan(&id, &name, &host)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", refuse(404, "no active workflow with id %s", ref)
		}
		if err != nil {
			return "", "", "", err
		}
		return id, name, host, nil
	}
	type match struct{ id, name, host string }
	// lookup returns up to two active workflows matching cond, newest first.
	lookup := func(cond string) ([]match, error) {
		rows, err := tx.Query(ctx, `SELECT w.id::text, w.name, coalesce(v.definition->>'host', '')
			FROM workflows w
			JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
			WHERE w.account_id = $1 AND `+cond+` AND w.deleted_at IS NULL
			ORDER BY w.updated_at DESC LIMIT 2`, account, ref)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (match, error) {
			var m match
			return m, r.Scan(&m.id, &m.name, &m.host)
		})
	}
	if isUUIDPrefix(ref) {
		ms, err := lookup(`w.id::text LIKE lower($2) || '%'`)
		if err != nil {
			return "", "", "", err
		}
		switch len(ms) {
		case 1:
			return ms[0].id, ms[0].name, ms[0].host, nil
		case 0:
			// Fall back to exact case-insensitive name match.
		default:
			return "", "", "", conflict("multiple workflows match id prefix %q; pass a longer id or full UUID", ref)
		}
	}
	ms, err := lookup(`lower(w.name) = lower($2)`)
	if err != nil {
		return "", "", "", err
	}
	switch len(ms) {
	case 0:
		return "", "", "", refuse(404, "no active workflow named %q", ref)
	case 1:
		return ms[0].id, ms[0].name, ms[0].host, nil
	default:
		return "", "", "", conflict("multiple workflows are named %q; pass the workflow UUID instead", ref)
	}
}

// chooseRunHost is the host a requested run starts on: hostFlag, one of account's hosts, or
// (empty) defHost, the workflow's. A repo named for the run must be one the chosen host reports.
func chooseRunHost(ctx context.Context, tx pgx.Tx, account int64, wfName, defHost, hostFlag, repo string) (string, error) {
	return chooseRunHostFor(ctx, tx, account, wfName, defHost, hostFlag, repo, false)
}

// chooseRunHostFor is chooseRunHost, skipping the premature host_repositories check when hasDeps
// is true (the upstream dependency may be what sets up the repository on the host).
func chooseRunHostFor(ctx context.Context, tx pgx.Tx, account int64, wfName, defHost, hostFlag, repo string, hasDeps bool) (string, error) {
	hostFlag = strings.TrimSpace(hostFlag)
	if hostFlag == "" || hostFlag == defHost {
		return defHost, nil
	}
	if hostFlag == workflow.HostAuto {
		// Placed when approved, on a connected, available host with the repository and room.
		if repo = strings.TrimSpace(repo); repo != "" && !hasDeps {
			has, err := workflow.RepoReportedFor(ctx, tx, account, workflow.HostAuto, repo)
			if err != nil {
				return "", err
			}
			if !has {
				return "", badRequest("--host auto: no host of this account's has reported the repository %s (host_repositories lists them)", repo)
			}
		}
		return workflow.HostAuto, nil
	}
	if !hostclient.ValidName(hostFlag) {
		return "", badRequest("--host %q is not a host's name", hostFlag)
	}
	var known []string
	rows, err := tx.Query(ctx, `SELECT host FROM host_keys WHERE account_id = $1 ORDER BY host`, account)
	if err != nil {
		return "", err
	}
	known, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	if !slices.Contains(known, hostFlag) {
		return "", badRequest("unknown host %s: workflow %q can run on one of this account's hosts (%s)", hostFlag, wfName, strings.Join(known, ", "))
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
			return "", badRequest("host %s is not ready yet (%s%s)", hostFlag, devState, why)
		case "failed", "deleted", "wiping", "deleting":
			return "", badRequest("host %s is no longer available (%s)", hostFlag, devState)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if repo = strings.TrimSpace(repo); repo != "" && !hasDeps {
		has, err := workflow.RepoReportedFor(ctx, tx, account, hostFlag, repo)
		if err != nil {
			return "", err
		}
		if !has {
			hint, err := workflow.ReportedReposHint(ctx, tx, hostFlag, repo)
			if err != nil {
				return "", err
			}
			return "", badRequest("host %s has not reported the repository %s%s: pass --repo with that repository's path on %s", hostFlag, repo, hint, hostFlag)
		}
	}
	return hostFlag, nil
}

// resolveDependencyRef resolves a full UUID or unique prefix to an account's run or run-proposal UUID.
func resolveDependencyRef(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", badRequest("--after needs a run or proposal id")
	}
	if ValidID(ref) {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM workflow_runs WHERE account_id = $1 AND id = $2
			UNION ALL
			SELECT 1 FROM workflow_proposals WHERE account_id = $1 AND id = $2 AND operation = 'run'
		)`, account, ref).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return "", refuse(404, "no workflow run or run proposal matching %q", ref)
		}
		return ref, nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM (
			SELECT id, created_at FROM workflow_runs WHERE account_id = $1 AND id::text LIKE $2 || '%'
			UNION ALL
			SELECT id, created_at FROM workflow_proposals WHERE account_id = $1 AND operation = 'run' AND id::text LIKE $2 || '%'
		) matches ORDER BY created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return "", err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", refuse(404, "no workflow run or run proposal matching %q", ref)
	case 1:
		return ids[0], nil
	default:
		return "", conflict("multiple runs or proposals match prefix %q; pass a longer id or full UUID", ref)
	}
}

// resolveLinkedProposal finds a workflow proposal linked to sessionID by full UUID or prefix.
func resolveLinkedProposal(ctx context.Context, tx pgx.Tx, sessionID, ref string) (proposalID, wfName string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", badRequest("proposal id is required")
	}
	err = tx.QueryRow(ctx, `SELECT proposal_id::text, workflow_name
		FROM grimm_workflow_run_status
		WHERE session_id = $1 AND proposal_id IS NOT NULL AND (proposal_id::text = $2 OR proposal_id::text LIKE $2 || '%')
		ORDER BY created_at DESC LIMIT 1`, sessionID, ref).Scan(&proposalID, &wfName)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", refuse(404, "no workflow proposal matching %q linked to this session", ref)
	}
	return proposalID, wfName, err
}

// resolveSessionRun finds a started workflow run the session can read (its own request's, or one
// it tracks or asked to steer, until released) by run UUID/prefix or proposal UUID/prefix.
func resolveSessionRun(ctx context.Context, tx pgx.Tx, sessionID, ref string) (runLink, error) {
	ref = strings.TrimSpace(ref)
	var l runLink
	if ref == "" {
		return l, badRequest("workflow run id is required")
	}
	err := tx.QueryRow(ctx, `SELECT link_id, coalesce(proposal_id::text, ''), coalesce(run_id::text, ''), workflow_name, host,
		mode, link_status, can_steer, run_status,
		coalesce(steer_holder_session_id::text, ''), steer_holder_title, coalesce(steer_holder_mode, '')
		FROM grimm_workflow_run_status
		WHERE session_id = $1 AND `+linkReadable+` AND (
			run_id::text = $2 OR run_id::text LIKE $2 || '%'
			OR proposal_id::text = $2 OR proposal_id::text LIKE $2 || '%'
		)
		ORDER BY created_at DESC LIMIT 1`, sessionID, ref).Scan(
		&l.ID, &l.ProposalID, &l.RunID, &l.WfName, &l.Host, &l.Mode, &l.Status, &l.CanSteer, &l.RunStatus,
		&l.HolderID, &l.HolderName, &l.HolderMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, refuse(404, "no workflow run matching %q linked to this session (`%s workflow track <run>` links one it did not request)", ref, ctlCmd)
	}
	if err != nil {
		return l, err
	}
	if l.RunID == "" {
		return l, conflict("workflow proposal %s has not started a run yet", shortID(l.ProposalID))
	}
	return l, nil
}

// resolveLinkedRun is resolveSessionRun's run, proposal (empty for a tracked run), workflow and host.
func resolveLinkedRun(ctx context.Context, tx pgx.Tx, sessionID, ref string) (runID, proposalID, wfName, host string, err error) {
	l, err := resolveSessionRun(ctx, tx, sessionID, ref)
	return l.RunID, l.ProposalID, l.WfName, l.Host, err
}

// steerRefusal is why a session that does not steer run l may not send it input or cancel it.
func steerRefusal(l runLink, action string) error {
	run := shortID(l.RunID)
	switch {
	case l.Mode == "steer" && l.Status == "pending":
		return refuse(403, "cannot %s run %s yet: this session's steer request is pending the human's approval in the chat", action, run)
	case l.HolderID != "":
		return refuse(403, "cannot %s run %s: this session tracks it read-only and another session (%s) steers it; `%s workflow steer %s --reason \"<why>\"` asks the human to hand it over", action, run, holderLabel(l), ctlCmd, run)
	default:
		return refuse(403, "cannot %s run %s: this session tracks it read-only; `%s workflow steer %s --reason \"<why>\"` asks the human to let it steer", action, run, ctlCmd, run)
	}
}

func defaultWorkflowSummary(wfName, input string) string {
	first := strings.TrimSpace(strings.Split(strings.TrimSpace(input), "\n")[0])
	if first == "" {
		return "Run " + wfName
	}
	return cut("Run "+wfName+": "+first, 180)
}

// maxCrispBriefChars is the brief length past which `ctl workflow request` warns Grimm (without
// refusing) that the brief should be crisp, with report files linked rather than pasted.
const maxCrispBriefChars = 1500

// briefLengthWarning is the non-blocking warning for a workflow request brief longer than
// maxCrispBriefChars characters, or "" when the brief is short enough.
func briefLengthWarning(input string) string {
	n := utf8.RuneCountInString(input)
	if n <= maxCrispBriefChars {
		return ""
	}
	return fmt.Sprintf("warning: this brief is %d characters, over the 1,500 a crisp brief needs. Keep the next one to the human's goal in their words, `Repo:` and the constraints they gave (300–1,000 characters), and link report files (for example a desk report path) instead of pasting specs or checklists. The request was filed anyway.", n)
}

// chosenHost is host when it is not the workflow's own host, defHost; otherwise empty.
func chosenHost(host, defHost string) string {
	if host == defHost {
		return ""
	}
	return host
}

// requestWorkflow creates a pending workflow run proposal for the session (never starting a run),
// records the grimm_workflow_runs link and thread card item, and notifies the session stream.
func (s *Service) requestWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if s.Workflows == nil {
		return "", refuse(503, "workflow engine is not configured")
	}
	input := strings.TrimSpace(c.Text)
	if input == "" {
		return "", badRequest("workflow request needs task input")
	}
	if repo := strings.TrimSpace(c.Repo); repo != "" {
		if !strings.HasPrefix(strings.ToLower(input), "repo:") {
			input = "Repo: " + repo + "\n\n" + input
		}
	}
	if len(input) > workflow.MaxAPITextBytes {
		return "", badRequest("workflow request input is longer than 1 MiB")
	}
	var who Caller
	var sess Session
	var wfID, wfName, wfHost, defHost, replacesID string
	var afterIDs []string
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		who, err = whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can request workflow runs; post to grimm on the bus instead")
		}
		sess, err = activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		wfID, wfName, defHost, err = resolveWorkflow(ctx, tx, sess.Account, c.Workflow)
		if err != nil {
			return err
		}
		wfHost, err = chooseRunHostFor(ctx, tx, sess.Account, wfName, defHost, c.Host, c.Repo, len(c.After) > 0)
		if err != nil {
			return err
		}
		if strings.TrimSpace(c.Replaces) != "" {
			replacesID, _, err = resolveLinkedProposal(ctx, tx, sess.ID, c.Replaces)
			if err != nil {
				return err
			}
		}
		for _, ref := range c.After {
			resolved, rerr := resolveDependencyRef(ctx, tx, sess.Account, ref)
			if rerr != nil {
				return rerr
			}
			if !slices.Contains(afterIDs, resolved) {
				afterIDs = append(afterIDs, resolved)
			}
		}
		return nil
	}); err != nil {
		return "", err
	}

	summary := strings.TrimSpace(c.Summary)
	if summary == "" {
		summary = defaultWorkflowSummary(wfName, input)
	}
	propID, err := s.Workflows.Propose(ctx, sess.Account, "host:"+sess.Host, workflow.ProposalRequest{
		Operation:           "run",
		WorkflowID:          wfID,
		Input:               input,
		Summary:             summary,
		ReplacesID:          replacesID,
		ProposedBy:          "grimm:" + sess.ID + ":" + agent,
		Host:                chosenHost(wfHost, defHost),
		Repo:                strings.TrimSpace(c.Repo),
		DependsOn:           afterIDs,
		DependencyCondition: strings.TrimSpace(c.AfterCondition),
		SecretSlots:         c.SecretSlots,
	})
	if err != nil {
		return "", mapWorkflowError(err)
	}

	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		locked, err := activeSession(ctx, tx, 0, sess.ID)
		if err != nil {
			return err
		}
		cardData := map[string]any{
			"proposalId":   propID,
			"workflowId":   wfID,
			"workflowName": wfName,
			"host":         wfHost,
		}
		storedRepo := strings.TrimSpace(c.Repo)
		if storedRepo == "" {
			storedRepo, err = reportedRepoPrefix(ctx, tx, locked.Account, wfHost, input)
			if err != nil {
				return err
			}
		}
		if storedRepo != "" {
			cardData["repo"] = storedRepo
		}
		if replacesID != "" {
			cardData["replacesId"] = replacesID
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET last_proposal_status = 'withdrawn' WHERE proposal_id = $1 AND session_id = $2`, replacesID, locked.ID); err != nil {
				return err
			}
		}
		if len(afterIDs) > 0 {
			cardData["dependsOn"] = afterIDs
			if cond := strings.TrimSpace(c.AfterCondition); cond != "" {
				cardData["dependencyCondition"] = cond
			} else {
				cardData["dependencyCondition"] = workflow.DependencyOnSuccess
			}
		}
		if len(c.SecretSlots) > 0 {
			cardData["secretSlots"] = c.SecretSlots
		}
		msgID, err := threadRow(ctx, tx, locked, "workflow_request", ManagerName, summary, cardData)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_workflow_runs (proposal_id, session_id, account_id, requested_by, message_id, repo)
			VALUES ($1, $2, $3, $4, $5, $6)`, propID, locked.ID, locked.Account, agent, msgID, storedRepo); err != nil {
			return err
		}
		if err := event(ctx, tx, locked, ManagerName, "workflow_requested", "info",
			fmt.Sprintf("Requested workflow %s (pending approval)", wfName),
			map[string]string{"proposalId": propID, "workflowId": wfID}); err != nil {
			return err
		}
		pushTitle := s.sessionPushTitle(locked)
		pushBody := StripMarkdownForPush(fmt.Sprintf("Approve %s: %s", wfName, summary), maxPushBodyRunes)
		pushURL := fmt.Sprintf("/grimm/%s#item-m%d", locked.ID, msgID)
		if err := s.emitNotificationEvent(ctx, tx, locked, "proposal", pushTitle, pushBody, pushURL); err != nil {
			return err
		}
		if err := s.queuePhonePush(ctx, tx, locked, "proposal", pushTitle, pushBody, pushURL); err != nil {
			return err
		}
		return notify(ctx, tx, locked.ID)
	}); err != nil {
		return "", err
	}
	afterNote := ""
	if len(afterIDs) > 0 {
		shorts := make([]string, len(afterIDs))
		for i, id := range afterIDs {
			shorts[i] = shortID(id)
		}
		cond := strings.TrimSpace(c.AfterCondition)
		if cond == "" {
			cond = workflow.DependencyOnSuccess
		}
		afterNote = fmt.Sprintf("; waits on %s (%s) after approval", strings.Join(shorts, ", "), cond)
	}
	var out string
	if replacesID != "" {
		out = fmt.Sprintf("requested workflow %s (%s): proposal %s is pending approval in the web UI (replaced %s%s; no run started yet)", wfName, wfHost, propID, shortID(replacesID), afterNote)
	} else {
		out = fmt.Sprintf("requested workflow %s (%s): proposal %s is pending approval in the web UI (no run started yet%s)", wfName, wfHost, propID, afterNote)
	}
	if w := briefLengthWarning(strings.TrimSpace(c.Text)); w != "" {
		out += "\n" + w
	}
	return out, nil
}

// withdrawWorkflow withdraws a pending workflow proposal created by this session.
func (s *Service) withdrawWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if s.Workflows == nil {
		return "", refuse(503, "workflow engine is not configured")
	}
	if len(c.Args) < 2 {
		return "", badRequest("workflow withdraw <proposal-id> --reason <why>")
	}
	reason := strings.TrimSpace(c.Reason)
	if reason == "" {
		return "", badRequest("workflow withdraw needs --reason <why>")
	}
	var sess Session
	var propID, wfName string
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can withdraw workflow proposals; post to grimm on the bus instead")
		}
		sess, err = activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		propID, wfName, err = resolveLinkedProposal(ctx, tx, sess.ID, c.Args[1])
		return err
	}); err != nil {
		return "", err
	}
	if err := s.Workflows.Withdraw(ctx, sess.Account, "host:"+sess.Host, propID, reason); err != nil {
		return "", mapWorkflowError(err)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		locked, err := activeSession(ctx, tx, 0, sess.ID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET last_proposal_status = 'withdrawn' WHERE proposal_id = $1 AND session_id = $2`, propID, locked.ID); err != nil {
			return err
		}
		if err := event(ctx, tx, locked, ManagerName, "workflow_withdrawn", "info",
			fmt.Sprintf("Withdrew workflow proposal %s (%s): %s", shortID(propID), wfName, cut(reason, 200)),
			map[string]string{"proposalId": propID}); err != nil {
			return err
		}
		return notifyProposalSessions(ctx, tx, propID, locked.ID)
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("withdrew proposal %s (%s): %s", shortID(propID), wfName, reason), nil
}

// inputWorkflow sends guidance from the Grimm manager to a linked queued, starting, running or stalled run,
// subject to a per-run rate limit that resets whenever the human posts in the Grimm thread.
func (s *Service) inputWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if s.Workflows == nil {
		return "", refuse(503, "workflow engine is not configured")
	}
	if len(c.Args) < 2 {
		return "", badRequest("workflow input <run> <text>|-")
	}
	text := strings.TrimSpace(c.Text)
	if text == "" {
		return "", badRequest("workflow input needs text")
	}
	if len(text) > workflow.MaxAPITextBytes {
		return "", badRequest("workflow input is longer than 1 MiB")
	}
	var sess Session
	var runID, propID, wfName string
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can send input to workflow runs; post to grimm on the bus instead")
		}
		sess, err = activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		l, err := resolveSessionRun(ctx, tx, sess.ID, c.Args[1])
		if err != nil {
			return err
		}
		if !l.CanSteer {
			return steerRefusal(l, "send input to")
		}
		runID, propID, wfName = l.RunID, l.ProposalID, l.WfName
		var sent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events
			WHERE run_id = $1 AND grimm_session_id = $2 AND kind = 'input'
			  AND at > coalesce((SELECT max(created_at) FROM grimm_messages WHERE session_id = $2 AND kind = 'human'), 'epoch'::timestamptz)`,
			runID, sess.ID).Scan(&sent); err != nil {
			return err
		}
		if sent >= MaxGrimmInputsPerRun {
			return refuse(429, "rate limit reached: already sent %d inputs to run %s since the human's last message; wait for the human or run progress", sent, shortID(runID))
		}
		return nil
	}); err != nil {
		return "", err
	}
	actCtx := workflow.WithGrimmActor(ctx, workflow.GrimmActor{SessionID: sess.ID, AgentID: agent})
	if err := s.Workflows.AddInput(actCtx, sess.Account, runID, text); err != nil {
		return "", mapWorkflowError(err)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		locked, err := activeSession(ctx, tx, 0, sess.ID)
		if err != nil {
			return err
		}
		if err := event(ctx, tx, locked, ManagerName, "workflow_input", "info",
			fmt.Sprintf("Sent guidance to %s (%s): %s", wfName, shortID(runID), cut(oneLine(text), 200)),
			map[string]string{"proposalId": propID, "runId": runID}); err != nil {
			return err
		}
		return notify(ctx, tx, locked.ID)
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("sent input to %s (run %s)", wfName, shortID(runID)), nil
}

// refuseGrimmWorkflowAction enforces that Grimm agents can never approve, reject/deny,
// sign off, or directly answer workflow asks. Those actions are strictly human-only in the browser.
func (s *Service) refuseGrimmWorkflowAction(ctx context.Context, account int64, host, agent, action string) (string, error) {
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		_, err := whoIs(ctx, tx, account, host, agent)
		return err
	}); err != nil {
		return "", err
	}
	return "", refuse(403, "Grimm cannot %s workflow proposals, asks or steer requests directly; only the human can act in the browser (use `%s workflow prefill` to suggest edits or draft an answer)", action, ctlCmd)
}

// accountWorkflowItem describes a workflow proposal or workflow run belonging to an account,
// regardless of whether it was created by a Grimm session, another session, or directly.
type accountWorkflowItem struct {
	propID     string
	propOp     string
	wfName     string
	defHost    string
	pStatus    string
	runID      string
	rStatus    string
	stepTitle  string
	askKind    string
	askEventID int64
}

func (m accountWorkflowItem) itemKey() string {
	if m.propID != "" {
		return m.propID
	}
	return m.runID
}

// resolveAccountWorkflowItem finds a workflow proposal or workflow run belonging to account
// by full UUID or prefix. Account-scoped only; never returns items from another account.
func resolveAccountWorkflowItem(ctx context.Context, tx pgx.Tx, account int64, ref string) (accountWorkflowItem, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return accountWorkflowItem{}, badRequest("proposal or run id is required")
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
			       coalesce(v.definition->'steps'->r.step->>'title', '') AS step_title,
			       CASE
			           WHEN r.id IS NULL OR r.status NOT IN ('waiting', 'parked_signoff') THEN ''
			           WHEN coalesce(v.definition->'steps'->r.step->>'kind', '') = 'signoff'
			                OR coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) THEN 'signoff'
			           WHEN EXISTS (
			               SELECT 1 FROM workflow_run_secrets sec
			               WHERE sec.run_id = r.id AND sec.status = 'pending'
			                 AND sec.ask_event_id = (SELECT coalesce(max(e.id), 0) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask')
			           ) THEN 'secret'
			           ELSE 'clarification'
			       END AS ask_kind,
			       CASE
			           WHEN r.id IS NULL THEN 0::bigint
			           ELSE coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint)
			       END AS ask_event_id,
			       coalesce(r.created_at, p.created_at) AS sort_at
			FROM workflow_proposal_status p
			LEFT JOIN workflow_runs r ON r.id = p.started_run_id
			LEFT JOIN workflows w ON w.id = coalesce(r.workflow_id, p.workflow_id)
			LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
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
			       coalesce(v.definition->'steps'->r.step->>'title', '') AS step_title,
			       CASE
			           WHEN r.status NOT IN ('waiting', 'parked_signoff') THEN ''
			           WHEN coalesce(v.definition->'steps'->r.step->>'kind', '') = 'signoff'
			                OR coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) THEN 'signoff'
			           WHEN EXISTS (
			               SELECT 1 FROM workflow_run_secrets sec
			               WHERE sec.run_id = r.id AND sec.status = 'pending'
			                 AND sec.ask_event_id = (SELECT coalesce(max(e.id), 0) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask')
			           ) THEN 'secret'
			           ELSE 'clarification'
			       END AS ask_kind,
			       coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint) AS ask_event_id,
			       r.created_at AS sort_at
			FROM workflow_runs r
			LEFT JOIN workflow_proposal_status p ON p.started_run_id = r.id AND p.account_id = r.account_id
			LEFT JOIN workflows w ON w.id = r.workflow_id
			LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
			WHERE r.account_id = $1
			  AND (r.id::text = $2 OR r.id::text LIKE $2 || '%')
		)
		SELECT proposal_id, proposal_operation, workflow_name, def_host, proposal_status,
		       run_id, run_status, step_title, ask_kind, ask_event_id
		FROM candidates
		ORDER BY (proposal_id = $2 OR run_id = $2) DESC, sort_at DESC
		LIMIT 2`, account, ref)
	if err != nil {
		return accountWorkflowItem{}, err
	}
	var matches []accountWorkflowItem
	for rows.Next() {
		var m accountWorkflowItem
		if err := rows.Scan(&m.propID, &m.propOp, &m.wfName, &m.defHost, &m.pStatus,
			&m.runID, &m.rStatus, &m.stepTitle, &m.askKind, &m.askEventID); err != nil {
			rows.Close()
			return accountWorkflowItem{}, err
		}
		matches = append(matches, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return accountWorkflowItem{}, err
	}
	if len(matches) == 0 {
		return accountWorkflowItem{}, refuse(404, "no workflow proposal or run matching %q in this account", ref)
	}
	if len(matches) > 1 && matches[0].propID != ref && matches[0].runID != ref {
		return accountWorkflowItem{}, conflict("id %q matches multiple workflow items; use a longer prefix", ref)
	}
	return matches[0], nil
}

// ensureSessionAttachment records a grimm_workflow_attachments row when an external item
// (not already in grimm_workflow_runs for sess.ID) is attached or prefilled in sess. A run the
// session requested, tracks or steers is its own item already, so it gets no attachment.
func ensureSessionAttachment(ctx context.Context, tx pgx.Tx, sess Session, agent, propID, runID string) error {
	if runID != "" {
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_workflow_runs g
			LEFT JOIN workflow_proposals p ON p.id = g.proposal_id
			WHERE g.session_id = $1 AND coalesce(g.run_id, p.started_run_id) = $2
			  AND (g.mode = 'requested' OR g.link_status <> 'released'))`, sess.ID, runID).Scan(&linked); err != nil {
			return err
		}
		if linked {
			return nil
		}
	}
	if propID != "" {
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id = $2)`, sess.ID, propID).Scan(&owned); err != nil {
			return err
		}
		if owned {
			return nil
		}
		var runArg any
		if runID != "" {
			runArg = runID
		}
		_, err := tx.Exec(ctx, `INSERT INTO grimm_workflow_attachments (session_id, account_id, proposal_id, run_id, attached_by)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (session_id, proposal_id) WHERE proposal_id IS NOT NULL DO NOTHING`,
			sess.ID, sess.Account, propID, runArg, agent)
		return err
	}
	if runID == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO grimm_workflow_attachments (session_id, account_id, proposal_id, run_id, attached_by)
		VALUES ($1, $2, NULL, $3, $4)
		ON CONFLICT (session_id, run_id) WHERE run_id IS NOT NULL DO NOTHING`,
		sess.ID, sess.Account, runID, agent)
	return err
}

// notifyProposalSessions notifies every Grimm session that requested or attached proposalID,
// plus extraSessionID if non-empty.
func notifyProposalSessions(ctx context.Context, tx pgx.Tx, proposalID, extraSessionID string) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT session_id::text FROM (
		SELECT session_id FROM grimm_workflow_runs WHERE proposal_id = $1
		UNION
		SELECT session_id FROM grimm_workflow_attachments WHERE proposal_id = $1
	) s`, proposalID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, sid := range ids {
		seen[sid] = true
		if err := notify(ctx, tx, sid); err != nil {
			return err
		}
	}
	if extraSessionID != "" && !seen[extraSessionID] {
		return notify(ctx, tx, extraSessionID)
	}
	return nil
}

// prefillWorkflow records a Grimm-suggested edit on any account pending proposal OR a drafted
// answer / recommendation on any account waiting workflow ask. It never mutates the proposal
// or answers/approves the ask.
func (s *Service) prefillWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if len(c.Args) < 2 {
		return "", badRequest("workflow prefill <proposal-or-run-id> [--summary S] [--repo R] [--host H] [--recommend R] [--note why] [<text>|-]")
	}
	target := strings.TrimSpace(c.Args[1])
	if target == "" {
		return "", badRequest("workflow prefill needs a proposal or run id")
	}
	summary := strings.TrimSpace(c.Summary)
	repo := strings.TrimSpace(c.Repo)
	hostFlag := strings.TrimSpace(c.Host)
	note := strings.TrimSpace(c.Note)
	recommend := strings.ToLower(strings.TrimSpace(c.Recommend))
	text := strings.TrimSpace(c.Text)

	if len(summary) > 2000 {
		return "", badRequest("prefill summary is longer than 2000 bytes")
	}
	if len(note) > 2000 {
		return "", badRequest("prefill note is longer than 2000 bytes")
	}
	if len(text) > workflow.MaxAPITextBytes {
		return "", badRequest("prefill text is longer than 1 MiB")
	}
	if strings.ContainsRune(summary+repo+hostFlag+note+recommend+text, 0) {
		return "", badRequest("prefill cannot contain NUL characters")
	}

	var out string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can prefill workflow proposals or asks; post to grimm on the bus instead")
		}
		sess, err := activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		m, err := resolveAccountWorkflowItem(ctx, tx, sess.Account, target)
		if err != nil {
			return err
		}

		// Case 1: pending proposal prefill
		if m.runID == "" && m.pStatus == "pending" {
			if summary == "" && text == "" && repo == "" && hostFlag == "" && note == "" && recommend == "" {
				return badRequest("prefill needs at least one of --summary, --repo, --host, --note, --recommend, or brief text")
			}
			if m.propOp != "run" && (summary != "" || text != "" || repo != "" || hostFlag != "") {
				return badRequest("can only prefill summary/repo/host/brief edits on a pending workflow run proposal (use --recommend and --note for workflow definition proposals)")
			}
			if recommend != "" && recommend != "approve" && recommend != "deny" {
				return badRequest("for a pending proposal, --recommend must be approve or deny")
			}
			if hostFlag != "" {
				if _, err := chooseRunHost(ctx, tx, sess.Account, m.wfName, m.defHost, hostFlag, repo); err != nil {
					return err
				}
			}
			if err := ensureSessionAttachment(ctx, tx, sess, agent, m.propID, ""); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills
				SET status = 'superseded', updated_at = $3
				WHERE session_id = $1 AND proposal_id = $2 AND target_kind = 'proposal' AND status = 'pending'`, sess.ID, m.propID, s.now()); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO grimm_workflow_prefills
				(session_id, account_id, proposal_id, run_id, target_kind, ask_event_id, summary, input, repo, host, recommendation, note, created_by)
				VALUES ($1, $2, $3, NULL, 'proposal', 0, $4, $5, $6, $7, $8, $9, $10)`,
				sess.ID, sess.Account, m.propID, summary, text, repo, hostFlag, recommend, note, agent); err != nil {
				return err
			}
			if err := event(ctx, tx, sess, ManagerName, "workflow_prefilled", "info",
				fmt.Sprintf("Prefilled suggestion for proposal %s (%s)", shortID(m.propID), m.wfName),
				map[string]string{"proposalId": m.propID, "target": "proposal"}); err != nil {
				return err
			}
			out = fmt.Sprintf("prefilled suggestion for proposal %s (%s); the human can review, edit, and approve or deny it in the chat", shortID(m.propID), m.wfName)
			return notify(ctx, tx, sess.ID)
		}

		// Case 2: waiting ask prefill
		if m.runID != "" && askingZach(m.rStatus) {
			if text == "" && recommend == "" && note == "" {
				return badRequest("prefill for a waiting ask needs drafted text, --recommend, or --note")
			}
			if recommend != "" && recommend != "approve" && recommend != "send_back" && recommend != "answer" {
				return badRequest("for a waiting ask, --recommend must be approve, send_back, or answer")
			}
			if err := ensureSessionAttachment(ctx, tx, sess, agent, m.propID, m.runID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills
				SET status = 'superseded', updated_at = $4
				WHERE session_id = $1 AND run_id = $2 AND target_kind = 'ask' AND ask_event_id = $3 AND status = 'pending'`, sess.ID, m.runID, m.askEventID, s.now()); err != nil {
				return err
			}
			var propArg any
			if m.propID != "" {
				propArg = m.propID
			}
			if _, err := tx.Exec(ctx, `INSERT INTO grimm_workflow_prefills
				(session_id, account_id, proposal_id, run_id, target_kind, ask_event_id, reply_text, recommendation, note, created_by)
				VALUES ($1, $2, $3, $4, 'ask', $5, $6, $7, $8, $9)`,
				sess.ID, sess.Account, propArg, m.runID, m.askEventID, text, recommend, note, agent); err != nil {
				return err
			}
			evData := map[string]string{"runId": m.runID, "target": "ask"}
			if m.propID != "" {
				evData["proposalId"] = m.propID
			}
			if err := event(ctx, tx, sess, ManagerName, "workflow_prefilled", "info",
				fmt.Sprintf("Drafted suggestion for %s ask on %s (%s)", m.askKind, m.wfName, shortID(m.runID)),
				evData); err != nil {
				return err
			}
			out = fmt.Sprintf("prefilled suggestion for %s (run %s); the human can review, edit, and send it in the chat", m.wfName, shortID(m.runID))
			return notify(ctx, tx, sess.ID)
		}

		return conflict("can only prefill a pending proposal or a waiting workflow ask")
	})
	return out, err
}

// attachWorkflow posts structured inline action cards in the Grimm thread for one or more
// pending proposals or waiting workflow asks belonging to the same account (whatever session
// or workflow created them). Strictly manager-only; never mutates proposals or runs (all
// approvals/replies/sign-offs/secrets stay human-only). In a batch, ids that no longer need the
// human (approved, running, finished) are skipped and reported; the call fails with 409 only when
// none of its ids is actionable.
func (s *Service) attachWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if len(c.Args) == 0 {
		return "", badRequest("attach needs at least one proposal, run or steer link id")
	}
	if len(c.Args) > 10 {
		return "", badRequest("attach accepts at most 10 ids at once")
	}
	note := strings.TrimSpace(c.Note)
	if len(note) > 2000 {
		return "", badRequest("note must be at most 2000 bytes")
	}
	if strings.ContainsRune(note, 0) {
		return "", badRequest("note cannot contain NUL characters")
	}

	var lines []string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		lines = nil
		var skipped []string
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can attach workflow items; post to grimm on the bus instead")
		}
		sess, err := activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}

		seenKey := map[string]bool{}
		for _, rawRef := range c.Args {
			ref := strings.TrimSpace(rawRef)
			if ref == "" {
				continue
			}
			// This session's pending steer request (by link id or run id) re-posts its Approve/Deny card.
			l, reason, ok, err := pendingSteerLink(ctx, tx, sess.ID, ref)
			if err != nil {
				return err
			}
			if ok {
				key := l.ProposalID
				if key == "" {
					key = l.RunID
				}
				if seenKey["steer:"+key] {
					continue
				}
				seenKey["steer:"+key] = true
				payload := map[string]any{
					"itemKey":      key,
					"linkId":       l.ID,
					"runId":        l.RunID,
					"workflowName": l.WfName,
					"targetKind":   "steer",
					"reason":       reason,
				}
				if l.ProposalID != "" {
					payload["proposalId"] = l.ProposalID
				}
				if l.HolderID != "" {
					payload["holderSessionId"] = l.HolderID
					payload["holderTitle"] = l.HolderName
				}
				if _, err := threadRow(ctx, tx, sess, "workflow_attach", ManagerName, note, payload); err != nil {
					return err
				}
				lines = append(lines, fmt.Sprintf("attached inline action for pending steer request %d for run %s (%s)", l.ID, shortID(l.RunID), l.WfName))
				continue
			}
			m, err := resolveAccountWorkflowItem(ctx, tx, sess.Account, ref)
			if err != nil {
				return err
			}
			key := m.itemKey()
			if seenKey[key] {
				continue
			}
			seenKey[key] = true

			var targetKind, desc string
			switch {
			case m.runID == "" && m.pStatus == "pending":
				targetKind = "proposal"
				desc = fmt.Sprintf("pending proposal %s (%s)", shortID(m.propID), m.wfName)
			case m.runID != "" && askingZach(m.rStatus):
				targetKind = "ask"
				kindLabel := m.askKind
				if kindLabel == "" {
					kindLabel = "clarification"
				}
				desc = fmt.Sprintf("waiting %s on run %s (%s)", kindLabel, shortID(m.runID), m.wfName)
			default:
				skipped = append(skipped, fmt.Sprintf("%s (%s) does not currently need human action (proposal=%s, run=%s)", shortID(key), m.wfName, m.pStatus, m.rStatus))
				continue
			}

			if err := ensureSessionAttachment(ctx, tx, sess, agent, m.propID, m.runID); err != nil {
				return err
			}

			payload := map[string]any{
				"itemKey":      key,
				"workflowName": m.wfName,
				"targetKind":   targetKind,
			}
			if m.propID != "" {
				payload["proposalId"] = m.propID
			}
			if m.runID != "" {
				payload["runId"] = m.runID
			}
			if m.stepTitle != "" {
				payload["stepTitle"] = m.stepTitle
			}
			if m.askKind != "" {
				payload["askKind"] = m.askKind
			}
			if m.askEventID > 0 {
				payload["askEventId"] = m.askEventID
			}
			if _, err := threadRow(ctx, tx, sess, "workflow_attach", ManagerName, note, payload); err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("attached inline action for %s", desc))
		}
		if len(lines) == 0 && len(skipped) > 0 {
			return conflict("workflow %s", strings.Join(skipped, "; "))
		}
		if len(lines) == 0 {
			return badRequest("attach needs at least one proposal or run id")
		}
		for _, sk := range skipped {
			lines = append(lines, "skipped: "+sk)
		}
		return notify(ctx, tx, sess.ID)
	})
	if err != nil {
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

// cancelWorkflow cancels a linked workflow run with a required reason (only when the human instructed cancellation).
func (s *Service) cancelWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if s.Workflows == nil {
		return "", refuse(503, "workflow engine is not configured")
	}
	if len(c.Args) < 2 {
		return "", badRequest("workflow cancel <run> --why <reason>")
	}
	reason := strings.TrimSpace(c.Reason)
	if reason == "" {
		return "", badRequest("workflow cancel needs --why <reason>")
	}
	var sess Session
	var runID, propID, wfName string
	var linkID int64
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can cancel workflow runs; post to grimm on the bus instead")
		}
		sess, err = activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		l, err := resolveSessionRun(ctx, tx, sess.ID, c.Args[1])
		if err != nil {
			return err
		}
		if !l.CanSteer {
			return steerRefusal(l, "cancel")
		}
		runID, propID, wfName, linkID = l.RunID, l.ProposalID, l.WfName, l.ID
		return nil
	}); err != nil {
		return "", err
	}
	actCtx := workflow.WithGrimmActor(ctx, workflow.GrimmActor{SessionID: sess.ID, AgentID: agent})
	if err := s.Workflows.CancelWithReason(actCtx, sess.Account, runID, reason); err != nil {
		return "", mapWorkflowError(err)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		locked, err := activeSession(ctx, tx, 0, sess.ID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET last_run_status = 'canceled' WHERE id = $1 AND session_id = $2`, linkID, locked.ID); err != nil {
			return err
		}
		if err := event(ctx, tx, locked, ManagerName, "workflow_canceled", "info",
			fmt.Sprintf("Canceled %s (%s): %s", wfName, shortID(runID), cut(reason, 200)),
			map[string]string{"proposalId": propID, "runId": runID}); err != nil {
			return err
		}
		return notify(ctx, tx, locked.ID)
	}); err != nil {
		return "", err
	}
	return fmt.Sprintf("canceled %s (run %s): %s", wfName, shortID(runID), reason), nil
}

// moveWorkflow moves a queued run this session steers to another host, or to auto, in place
// (`ctl workflow move <run> --host H|auto`): the same run and approval, never a second proposal.
func (s *Service) moveWorkflow(ctx context.Context, account int64, host, agent string, c Call) (string, error) {
	if s.Workflows == nil {
		return "", refuse(503, "workflow engine is not configured")
	}
	if len(c.Args) < 2 || strings.TrimSpace(c.Host) == "" {
		return "", badRequest("workflow move <run> --host <H|auto>")
	}
	var sess Session
	var runID, propID, wfName string
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		who, err := whoIs(ctx, tx, account, host, agent)
		if err != nil {
			return err
		}
		if who.Role != "manager" {
			return refuse(403, "only the Grimm manager can move workflow runs; post to grimm on the bus instead")
		}
		sess, err = activeSession(ctx, tx, 0, who.Session)
		if err != nil {
			return err
		}
		l, err := resolveSessionRun(ctx, tx, sess.ID, c.Args[1])
		if err != nil {
			return err
		}
		if !l.CanSteer {
			return steerRefusal(l, "move")
		}
		runID, propID, wfName = l.RunID, l.ProposalID, l.WfName
		return nil
	}); err != nil {
		return "", err
	}
	actCtx := workflow.WithGrimmActor(ctx, workflow.GrimmActor{SessionID: sess.ID, AgentID: agent})
	msg, err := s.Workflows.MoveRunHost(actCtx, sess.Account, runID, strings.TrimSpace(c.Host))
	if err != nil {
		return "", mapWorkflowError(err)
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		locked, err := activeSession(ctx, tx, 0, sess.ID)
		if err != nil {
			return err
		}
		if err := event(ctx, tx, locked, ManagerName, "workflow_moved", "info",
			fmt.Sprintf("%s (%s): %s", wfName, shortID(runID), msg),
			map[string]string{"proposalId": propID, "runId": runID}); err != nil {
			return err
		}
		return notify(ctx, tx, locked.ID)
	}); err != nil {
		return "", err
	}
	if s.Workflows != nil {
		_ = s.Workflows.StartQueued(ctx) // best effort: the queue's ticker picks up what this misses
	}
	return fmt.Sprintf("%s (run %s): %s", wfName, shortID(runID), msg), nil
}

func mapWorkflowError(err error) error {
	var wr *workflow.Refusal
	if errors.As(err, &wr) {
		status := 400
		if wr.Forbidden {
			status = 403
		} else if wr.Conflict {
			status = 409
		}
		return &Error{Status: status, Msg: wr.Msg}
	}
	if errors.Is(err, workflow.ErrNotFound) {
		return refuse(404, "workflow not found")
	}
	return err
}

// WorkflowRequestEdit holds the fields Zach can edit inline on a pending Grimm workflow proposal.
// Repo is a pointer so callers can distinguish omitting repo (nil: preserve existing) from
// explicitly clearing it (pointer to "": clear both stored repo and any leading "Repo:" line).
type WorkflowRequestEdit struct {
	Input   string  `json:"input"`
	Summary string  `json:"summary"`
	Repo    *string `json:"repo"`
	Host    string  `json:"host"`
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
	ok, err := workflow.RepoReportedFor(ctx, tx, account, host, prefix)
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
		rest := strings.TrimSpace(strings.Join(lines[1:], "\n"))
		return rest
	}
	return strings.TrimSpace(input)
}

// UpdateWorkflowRequestInput lets the signed-in human edit a pending, unexpired Grimm workflow
// run proposal's input before approving it.
func (s *Service) UpdateWorkflowRequestInput(ctx context.Context, account int64, sessionID, proposalID, input string) error {
	return s.UpdateWorkflowRequest(ctx, account, sessionID, proposalID, WorkflowRequestEdit{Input: input})
}

// UpdateWorkflowRequest lets the signed-in human edit a pending, unexpired Grimm workflow run
// proposal's brief/input, summary, repo, and host before approving it.
func (s *Service) UpdateWorkflowRequest(ctx context.Context, account int64, sessionID, proposalID string, edit WorkflowRequestEdit) error {
	if !ValidID(sessionID) || !ValidID(proposalID) {
		return ErrNotFound
	}
	input := strings.TrimSpace(edit.Input)
	summary := strings.TrimSpace(edit.Summary)
	repoVal := ""
	if edit.Repo != nil {
		repoVal = strings.TrimSpace(*edit.Repo)
	}
	hostFlag := strings.TrimSpace(edit.Host)
	if input == "" || len(input) > workflow.MaxAPITextBytes {
		return badRequest("run input must contain 1 to 1048576 bytes")
	}
	if len(summary) > 2000 {
		return badRequest("summary is longer than 2000 bytes")
	}
	if strings.ContainsRune(input+summary+repoVal+hostFlag, 0) {
		return badRequest("request fields cannot contain NUL characters")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, sessionID)
		if err != nil {
			return err
		}
		var status, op, curSummary, curHost, curRepo, wfName, defHost string
		var expired bool
		err = tx.QueryRow(ctx, `SELECT p.status, p.operation, p.expires_at <= $3,
			p.summary, p.host, coalesce(nullif(g.repo, ''), p.repo, ''),
			coalesce(p.before_state->>'name', ''),
			coalesce(p.before_state->'definition'->>'host', '')
			FROM workflow_proposals p
			LEFT JOIN grimm_workflow_runs g ON g.proposal_id = p.id
			WHERE p.id = $1 AND p.account_id = $2
			  AND (
			      EXISTS (SELECT 1 FROM grimm_workflow_runs gr WHERE gr.session_id = $4 AND gr.proposal_id = p.id)
			      OR EXISTS (SELECT 1 FROM grimm_workflow_attachments ga WHERE ga.session_id = $4 AND ga.proposal_id = p.id)
			  )
			FOR UPDATE OF p`, proposalID, account, s.now(), sess.ID).Scan(
			&status, &op, &expired, &curSummary, &curHost, &curRepo, &wfName, &defHost,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(404, "no such workflow request in this session")
		}
		if err != nil {
			return err
		}
		if op != "run" {
			return badRequest("only workflow run requests can be edited")
		}
		if status != "pending" || expired {
			return conflict("cannot edit input: request is no longer pending")
		}

		nextSummary := curSummary
		if summary != "" {
			nextSummary = summary
		}
		nextRepo := curRepo
		finalInput := input
		if edit.Repo != nil {
			nextRepo = repoVal
			body := stripRepoPrefix(input)
			if body == "" {
				return badRequest("run input must contain 1 to 1048576 bytes")
			}
			if nextRepo != "" {
				finalInput = "Repo: " + nextRepo + "\n\n" + body
			} else {
				finalInput = body
			}
		} else if nextRepo == "" {
			target := curHost
			if target == "" {
				target = defHost
			}
			if nextRepo, err = reportedRepoPrefix(ctx, tx, sess.Account, target, finalInput); err != nil {
				return err
			}
		}
		if len(finalInput) > workflow.MaxAPITextBytes {
			return badRequest("run input must contain 1 to 1048576 bytes")
		}
		nextHost := curHost
		if hostFlag != "" {
			wfHost, err := chooseRunHost(ctx, tx, sess.Account, wfName, defHost, hostFlag, nextRepo)
			if err != nil {
				return err
			}
			nextHost = chosenHost(wfHost, defHost)
		}

		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET input = $2, summary = $3, host = $4, repo = $5 WHERE id = $1`,
			proposalID, finalInput, nextSummary, nextHost, nextRepo); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET repo = $2 WHERE proposal_id = $1`, proposalID, nextRepo); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills SET status = 'accepted', updated_at = $2
			WHERE proposal_id = $1 AND target_kind = 'proposal' AND status = 'pending'`, proposalID, s.now()); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, "human", "workflow_input_edited", "info",
			"Edited pending workflow request "+shortID(proposalID),
			map[string]string{"proposalId": proposalID}); err != nil {
			return err
		}
		return notifyProposalSessions(ctx, tx, proposalID, sess.ID)
	})
}

// DismissWorkflowPrefill lets the signed-in human dismiss a pending Grimm prefill suggestion.
func (s *Service) DismissWorkflowPrefill(ctx context.Context, account int64, sessionID, prefillID string) error {
	if !ValidID(sessionID) || !ValidID(prefillID) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, sessionID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE grimm_workflow_prefills
			SET status = 'dismissed', updated_at = $4
			WHERE id = $1 AND session_id = $2 AND account_id = $3 AND status = 'pending'`,
			prefillID, sess.ID, account, s.now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse(404, "no pending prefill with id %s", prefillID)
		}
		return notify(ctx, tx, sess.ID)
	})
}

type wfStepSummary struct {
	Index   int    `json:"index"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Kind    string `json:"kind"`
	Outcome string `json:"outcome"`
}

// workflowCatalogText lists all active saved workflows for account (name, trigger, host, steps, description).
func workflowCatalogText(ctx context.Context, tx pgx.Tx, account int64) (string, error) {
	rows, err := tx.Query(ctx, `SELECT w.id::text, w.name, w.description,
		coalesce(v.definition->>'trigger', ''), coalesce(v.definition->>'host', ''),
		coalesce(v.definition->'steps', '[]'::jsonb)
		FROM workflows w
		JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.account_id = $1 AND w.deleted_at IS NULL
		ORDER BY w.is_default DESC, lower(w.name)`, account)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	count := 0
	for rows.Next() {
		var id, name, desc, trigger, host string
		var stepsRaw []byte
		if err := rows.Scan(&id, &name, &desc, &trigger, &host, &stepsRaw); err != nil {
			return "", err
		}
		count++
		var steps []struct {
			Title string `json:"title"`
			Kind  string `json:"kind"`
		}
		_ = json.Unmarshal(stepsRaw, &steps)
		var stepNames []string
		for _, st := range steps {
			label := st.Title
			if st.Kind == workflow.KindGate || st.Kind == workflow.KindSignoff {
				label += " [" + st.Kind + "]"
			}
			stepNames = append(stepNames, label)
		}
		fmt.Fprintf(&b, "%s  %s  trigger=%s host=%s\n", shortID(id), name, trigger, host)
		if len(stepNames) > 0 {
			fmt.Fprintf(&b, "  steps: %s\n", strings.Join(stepNames, " -> "))
		}
		if d := strings.TrimSpace(desc); d != "" {
			fmt.Fprintf(&b, "  desc:  %s\n", cut(oneLine(d), 200))
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "(no saved workflows)", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func workflowListText(ctx context.Context, tx pgx.Tx, sessionID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT coalesce(proposal_id::text, ''), workflow_name, host, proposal_status,
		coalesce(run_id::text, ''), run_status, run_step, step_count, step_title, mode, link_status
		FROM grimm_workflow_run_status WHERE session_id = $1 AND `+linkReadable+` ORDER BY created_at`, sessionID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var pid, wfName, host, pStatus, runID, rStatus, stepTitle, mode, linkStatus string
		var step, stepCount int
		if err := rows.Scan(&pid, &wfName, &host, &pStatus, &runID, &rStatus, &step, &stepCount, &stepTitle, &mode, &linkStatus); err != nil {
			return "", err
		}
		var line string
		if pid != "" {
			line = fmt.Sprintf("%s  %s (%s)  proposal=%s", shortID(pid), wfName, host, pStatus)
		} else {
			line = fmt.Sprintf("%s  %s (%s)", shortID(runID), wfName, host)
		}
		if runID != "" {
			line += fmt.Sprintf("  run=%s status=%s", shortID(runID), rStatus)
			if step >= 0 && stepCount > 0 {
				line += fmt.Sprintf(" step=%d/%d", step+1, stepCount)
				if stepTitle != "" {
					line += " (" + stepTitle + ")"
				}
			}
		}
		if mode != "requested" || linkStatus != "active" {
			line += fmt.Sprintf("  link=%s/%s", mode, linkStatus)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "(no workflow requests in this session)", nil
	}
	return strings.Join(lines, "\n"), nil
}

// workflowNeedsYouText lists every pending proposal and waiting workflow run (clarification,
// sign-off, or secret) belonging to account across all sessions and workflows.
func workflowNeedsYouText(ctx context.Context, tx pgx.Tx, account int64, sessionID string) (string, error) {
	rows, err := tx.Query(ctx, `
		WITH items AS (
			SELECT p.id::text AS id,
			       'proposal'::text AS kind,
			       p.operation AS detail_kind,
			       coalesce(w.name, p.before_state->>'name', p.proposed_state->>'name', '') AS workflow_name,
			       coalesce(nullif(p.host, ''), p.before_state->'definition'->>'host', p.proposed_state->'definition'->>'host', '') AS host,
			       p.summary AS note,
			       CASE
			           WHEN g.session_id = $2 THEN 'this session'
			           WHEN g.session_id IS NOT NULL THEN 'session ' || left(g.session_id::text, 8)
			           ELSE 'external'
			       END AS origin,
			       p.created_at AS sort_at
			FROM workflow_proposal_status p
			LEFT JOIN workflows w ON w.id = p.workflow_id
			LEFT JOIN grimm_workflow_runs g ON g.proposal_id = p.id
			WHERE p.account_id = $1
			  AND p.effective_status = 'pending'

			UNION ALL

			SELECT r.id::text AS id,
			       CASE
			           WHEN coalesce(v.definition->'steps'->r.step->>'kind', '') = 'signoff'
			                OR coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) THEN 'signoff'
			           WHEN EXISTS (
			               SELECT 1 FROM workflow_run_secrets sec
			               WHERE sec.run_id = r.id AND sec.status = 'pending'
			                 AND sec.ask_event_id = (SELECT coalesce(max(e.id), 0) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask')
			           ) THEN 'secret'
			           ELSE 'clarification'
			       END AS kind,
			       coalesce(v.definition->'steps'->r.step->>'title', '') AS detail_kind,
			       coalesce(w.name, '') AS workflow_name,
			       r.host AS host,
			       coalesce(nullif(r.note, ''), r.title, '') AS note,
			       CASE
			           WHEN g.session_id = $2 THEN 'this session'
			           WHEN g.session_id IS NOT NULL THEN 'session ' || left(g.session_id::text, 8)
			           ELSE 'external'
			       END AS origin,
			       r.updated_at AS sort_at
			FROM workflow_runs r
			LEFT JOIN workflows w ON w.id = r.workflow_id
			LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
			LEFT JOIN workflow_proposals p ON p.started_run_id = r.id AND p.account_id = r.account_id
			LEFT JOIN grimm_workflow_runs g ON g.proposal_id = p.id
			WHERE r.account_id = $1
			  AND r.status IN ('waiting', 'parked_signoff')
		)
		SELECT id, kind, detail_kind, workflow_name, host, note, origin
		FROM items
		ORDER BY CASE kind WHEN 'signoff' THEN 0 WHEN 'secret' THEN 1 WHEN 'clarification' THEN 2 ELSE 3 END, sort_at DESC
		LIMIT 100`, account, sessionID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, kind, detailKind, wfName, host, note, origin string
		if err := rows.Scan(&id, &kind, &detailKind, &wfName, &host, &note, &origin); err != nil {
			return "", err
		}
		tag := kind
		if kind == "proposal" && detailKind != "" && detailKind != "run" {
			tag = "proposal:" + detailKind
		}
		line := fmt.Sprintf("%s  [%s]  %s", shortID(id), tag, wfName)
		if host != "" {
			line += " (" + host + ")"
		}
		if kind != "proposal" && detailKind != "" {
			line += "  step=" + detailKind
		}
		line += "  [" + origin + "]"
		if n := cut(oneLine(note), 120); n != "" {
			line += "  " + n
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "(nothing waiting on the human in this account)", nil
	}
	return strings.Join(lines, "\n"), nil
}

func workflowStatusText(ctx context.Context, tx pgx.Tx, sessionID, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", badRequest("workflow status needs a proposal or run id")
	}
	var pid, wfName, host, summary, input, pStatus, runID, rStatus, stepTitle, stepKind, note, rErr, waitingOn, queueReason, askKind, doneSummary string
	var mode, linkStatus, holderID, holderTitle string
	var step, stepCount int
	var stepsRaw, delivRaw []byte
	err := tx.QueryRow(ctx, `SELECT coalesce(proposal_id::text, ''), workflow_name, host, summary, input, proposal_status,
		coalesce(run_id::text, ''), run_status, run_step, step_count, step_title, step_kind,
		run_note, run_error, waiting_on, steps, queue_reason, ask_kind, done_summary, deliverables,
		mode, link_status, coalesce(steer_holder_session_id::text, ''), steer_holder_title
		FROM grimm_workflow_run_status
		WHERE session_id = $1 AND `+linkReadable+` AND (
			proposal_id::text = $2 OR proposal_id::text LIKE $2 || '%'
			OR run_id::text = $2 OR run_id::text LIKE $2 || '%'
		)
		ORDER BY created_at DESC LIMIT 1`, sessionID, target).Scan(
		&pid, &wfName, &host, &summary, &input, &pStatus,
		&runID, &rStatus, &step, &stepCount, &stepTitle, &stepKind,
		&note, &rErr, &waitingOn, &stepsRaw, &queueReason, &askKind, &doneSummary, &delivRaw,
		&mode, &linkStatus, &holderID, &holderTitle,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(404, "no workflow request or run matching %q in this session", target)
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Workflow: %s (%s)\n", wfName, host)
	if pid != "" {
		fmt.Fprintf(&b, "Proposal: %s (%s)\n", pid, pStatus)
	}
	fmt.Fprintf(&b, "Link:     %s", linkLabel(mode, linkStatus))
	if holderID != "" {
		fmt.Fprintf(&b, "; steered by %s", holderLabel(runLink{HolderID: holderID, HolderName: holderTitle}))
	}
	b.WriteByte('\n')
	if summary != "" {
		fmt.Fprintf(&b, "Summary:  %s\n", summary)
	}
	if runID != "" {
		fmt.Fprintf(&b, "Run:      %s (%s)\n", runID, rStatus)
		if queueReason != "" && rStatus == "queued" {
			fmt.Fprintf(&b, "Queue:    %s\n", queueReason)
		}
		if step >= 0 && stepCount > 0 {
			fmt.Fprintf(&b, "Step:     %d/%d %s", step+1, stepCount, stepTitle)
			if stepKind != "" && stepKind != "step" {
				fmt.Fprintf(&b, " [%s]", stepKind)
			}
			b.WriteByte('\n')
		}
		var steps []wfStepSummary
		if json.Unmarshal(stepsRaw, &steps) == nil && len(steps) > 0 {
			var gates []string
			for _, st := range steps {
				if st.Kind == workflow.KindGate || st.Kind == workflow.KindSignoff {
					gates = append(gates, fmt.Sprintf("%s=%s", st.Title, st.Outcome))
				}
			}
			if len(gates) > 0 {
				fmt.Fprintf(&b, "Gates:    %s\n", strings.Join(gates, ", "))
			}
		}
		if waitingOn != "" {
			fmt.Fprintf(&b, "Waiting:  %s\n", waitingOn)
		}
		if askKind != "" && askingZach(rStatus) {
			fmt.Fprintf(&b, "AskKind:  %s\n", askKind)
		}
		if note != "" && askingZach(rStatus) {
			fmt.Fprintf(&b, "Question: %s\n", note)
		}
		if doneSummary != "" && rStatus == "succeeded" {
			fmt.Fprintf(&b, "Outcome:  %s\n", doneSummary)
		}
		var deliverables []string
		if json.Unmarshal(delivRaw, &deliverables) == nil && len(deliverables) > 0 {
			fmt.Fprintf(&b, "Claims:   %s\n", strings.Join(deliverables, ", "))
		}
		if rErr != "" {
			fmt.Fprintf(&b, "Error:    %s\n", cut(rErr, 500))
		}
	}
	fmt.Fprintf(&b, "Input:\n%s", cut(input, 1000))
	return b.String(), nil
}

// workflowEventsText reads workflow_run_events chronologically for a linked run.
func workflowEventsText(ctx context.Context, tx pgx.Tx, sessionID, ref string, since int64, limit int) (string, error) {
	runID, _, _, _, err := resolveLinkedRun(ctx, tx, sessionID, ref)
	if err != nil {
		return "", err
	}
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	rows, err := tx.Query(ctx, `SELECT id, at, kind, step, to_step, text, coalesce(grimm_session_id::text, '')
		FROM workflow_run_events
		WHERE run_id = $1 AND id > $2
		ORDER BY id ASC LIMIT $3`, runID, since, limit)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id int64
		var at time.Time
		var kind, text, grimmSess string
		var step, toStep *int
		if err := rows.Scan(&id, &at, &kind, &step, &toStep, &text, &grimmSess); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "#%d %s %s", id, at.UTC().Format(time.RFC3339), kind)
		if step != nil {
			fmt.Fprintf(&b, " step=%d", *step+1)
		}
		if toStep != nil {
			fmt.Fprintf(&b, "->%d", *toStep+1)
		}
		if grimmSess != "" {
			fmt.Fprintf(&b, " [grimm:%s]", shortID(grimmSess))
		}
		if t := strings.TrimSpace(text); t != "" {
			fmt.Fprintf(&b, ": %s", cut(oneLine(t), 400))
		}
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return "(no matching events)", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// workflowPeekText tails recent transcript entries of a linked run's orchestrator or worker agent.
func workflowPeekText(ctx context.Context, tx pgx.Tx, sessionID, ref, agentFlag string, lines int) (string, error) {
	runID, _, _, _, err := resolveLinkedRun(ctx, tx, sessionID, ref)
	if err != nil {
		return "", err
	}
	var host, orchAgent, projAgent string
	if err := tx.QueryRow(ctx, `SELECT host, orchestrator_id, project_agent_id FROM workflow_runs WHERE id = $1`, runID).
		Scan(&host, &orchAgent, &projAgent); err != nil {
		return "", err
	}
	target := strings.TrimSpace(agentFlag)
	if target == "" || target == "orchestrator" {
		target = orchAgent
		if target == "" {
			return "(orchestrator has not started yet)", nil
		}
	} else if target != orchAgent && target != projAgent {
		var belongs bool
		if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM agents WHERE host = $1 AND id = $2 AND labels->>'intelligence.run' = $3)
			OR EXISTS (SELECT 1 FROM workflow_run_agents WHERE run_id = $3 AND agent_id = $2)`,
			host, target, runID).Scan(&belongs); err != nil {
			return "", err
		}
		if !belongs {
			return "", refuse(404, "agent %q does not belong to workflow run %s", target, shortID(runID))
		}
	}
	if lines <= 0 {
		lines = 40
	}
	lines = max(1, min(lines, 400))
	rows, err := tx.Query(ctx, `SELECT * FROM (SELECT seq_start, kind, tool, status, text, item FROM transcript_entries
		WHERE host = $1 AND agent_id = $2 ORDER BY seq_start DESC LIMIT $3) x ORDER BY seq_start`, host, target, lines)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var seq int
		var kind, tool, status, text string
		var item json.RawMessage
		if err := rows.Scan(&seq, &kind, &tool, &status, &text, &item); err != nil {
			return "", err
		}
		b.WriteString(EntryLine(kind, tool, status, text, item))
		b.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return "(no transcript activity yet)", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// QueueRenotifyAfter is how long a linked workflow run may stay queued in the same reason
// category before Grimm sends another manager wakeup about the wait.
const QueueRenotifyAfter = 2 * time.Hour

// queueReasonCategory classifies a workflow run's queue_reason into a stable category so
// numeric fluctuations (for example memory 47% -> 50%) do not trigger repeated wakeups while
// genuine changes (for example memory -> queue_ahead or host_away) still do.
func queueReasonCategory(reason string) string {
	r := strings.TrimSpace(reason)
	if r == "" {
		return ""
	}
	lower := strings.ToLower(r)
	switch {
	case strings.Contains(lower, "comes and goes and is away"):
		return "host_away"
	case strings.Contains(lower, "comes and goes and has just come back"):
		return "host_returning"
	case strings.Contains(lower, "waiting for a fresh measurement") || strings.Contains(lower, "to report again"):
		return "measurement"
	case strings.Contains(lower, "queued on ") && strings.Contains(lower, "ahead of it"):
		return "queue_ahead"
	}
	var dims []string
	if strings.Contains(lower, "near capacity:") {
		after := lower[strings.Index(lower, "near capacity:")+len("near capacity:"):]
		for _, part := range strings.Split(after, ";") {
			p := strings.TrimSpace(part)
			switch {
			case strings.HasPrefix(p, "cpu "):
				if !slices.Contains(dims, "cpu") {
					dims = append(dims, "cpu")
				}
			case strings.HasPrefix(p, "memory "):
				if !slices.Contains(dims, "memory") {
					dims = append(dims, "memory")
				}
			case strings.HasPrefix(p, "load "):
				if !slices.Contains(dims, "load") {
					dims = append(dims, "load")
				}
			case strings.HasPrefix(p, "concurrency "):
				if !slices.Contains(dims, "concurrency") {
					dims = append(dims, "concurrency")
				}
			}
		}
	} else {
		if strings.Contains(lower, "memory") {
			dims = append(dims, "memory")
		}
		if strings.Contains(lower, "cpu") {
			dims = append(dims, "cpu")
		}
		if strings.Contains(lower, "load") {
			dims = append(dims, "load")
		}
	}
	if len(dims) > 0 {
		slices.Sort(dims)
		return strings.Join(dims, "+")
	}
	return "other"
}

func queueCategoryLabel(cat string) string {
	switch cat {
	case "":
		return "capacity"
	case "memory":
		return "memory"
	case "cpu":
		return "CPU"
	case "load":
		return "load"
	case "concurrency":
		return "concurrency"
	case "queue_ahead":
		return "runs ahead in queue"
	case "host_away":
		return "host away"
	case "host_returning":
		return "host returning"
	case "measurement":
		return "fresh host measurement"
	case "other":
		return "capacity"
	default:
		if !strings.Contains(cat, "+") {
			return cat
		}
		parts := strings.Split(cat, "+")
		for i, p := range parts {
			parts[i] = queueCategoryLabel(p)
		}
		return strings.Join(parts, " and ")
	}
}

func formatWaitDuration(d time.Duration) string {
	if d < time.Minute {
		return "<1m"
	}
	d = d.Round(time.Minute)
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	if h > 0 && m > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dm", m)
}

// backWakeThreshold is the number of send-back events on a run at or above which
// Grimm wakes the manager (possible stuck review loop). Normal 1st/2nd send-backs fold.
const backWakeThreshold = 3

func isRoutineStartStatus(status string) bool {
	switch status {
	case "starting", "running", "queued", "finding_project", "waiting_dependency":
		return true
	default:
		return false
	}
}

// reconcileWorkflowRuns checks every workflow request in sess for proposal decisions and run
// milestones, updating grimm_workflow_runs and queueing debounced "[Grimm update]" wakeups for
// actionable events while folding routine transitions into the next real wakeup.
func (s *Service) reconcileWorkflowRuns(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT g.id, g.run_id IS NULL, coalesce(g.proposal_id::text, ''), g.last_proposal_status, g.last_run_status, g.last_run_step, g.last_run_note,
		g.last_queue_reason, g.last_queue_category, g.queued_since, g.last_queue_notified_at, g.last_back_event_id, g.last_ask_event_id,
		g.moved_at, g.stall_notified_at,
		s.workflow_name, s.proposal_status, s.reject_reason, coalesce(s.run_id::text, ''), s.run_status, s.run_step, s.step_count, s.step_title,
		s.run_note, s.run_error, s.waiting_on,
		s.queue_reason, s.ask_kind, s.ask_event_id, s.last_back_event_id, s.last_back_reason, s.last_back_step, s.last_back_to_step,
		s.done_summary, s.deliverables
		FROM grimm_workflow_runs g
		JOIN grimm_workflow_run_status s ON s.link_id = g.id
		WHERE g.session_id = $1 AND g.link_status <> 'released'
		ORDER BY g.created_at, g.id`, sess.ID)
	if err != nil {
		return false, err
	}
	type row struct {
		linkID                              int64
		noRunID                             bool
		propID, lastProp, lastRun, lastNote string
		lastStep                            int
		lastQueueReason                     string
		lastQueueCategory                   string
		queuedSince                         *time.Time
		lastQueueNotifiedAt                 *time.Time
		lastBackEventID                     int64
		lastAskEventID                      int64
		movedAt, stallNotifiedAt            *time.Time
		wfName, propStatus, rejectReason    string
		runID                               string
		runStatus                           string
		runStep, stepCount                  int
		stepTitle                           string
		runNote, runError, waitingOn        string
		queueReason, askKind                string
		askEventID                          int64
		backEventID                         int64
		backReason                          string
		backStep, backToStep                int
		doneSummary                         string
		deliverablesRaw                     []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.linkID, &x.noRunID, &x.propID, &x.lastProp, &x.lastRun, &x.lastStep, &x.lastNote,
			&x.lastQueueReason, &x.lastQueueCategory, &x.queuedSince, &x.lastQueueNotifiedAt, &x.lastBackEventID, &x.lastAskEventID,
			&x.movedAt, &x.stallNotifiedAt,
			&x.wfName, &x.propStatus, &x.rejectReason, &x.runID, &x.runStatus, &x.runStep, &x.stepCount, &x.stepTitle,
			&x.runNote, &x.runError, &x.waitingOn,
			&x.queueReason, &x.askKind, &x.askEventID, &x.backEventID, &x.backReason, &x.backStep, &x.backToStep,
			&x.doneSummary, &x.deliverablesRaw)
	})
	if err != nil {
		return false, err
	}
	changed := false
	now := s.now()
	var finishedNow []string // linked runs that reached a terminal state in this pass
	woke := map[int64]bool{} // links whose run woke the manager in this pass
	for i := range list {
		x := &list[i]
		// Movement is a change of status or step; it restarts the stall clock.
		if x.runID != "" && (x.movedAt == nil || x.runStatus != x.lastRun || x.runStep != x.lastStep) {
			t := now
			x.movedAt, x.stallNotifiedAt = &t, nil
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET moved_at = $2, stall_notified_at = NULL WHERE id = $1`, x.linkID, now); err != nil {
				return false, err
			}
		}
		if x.runID != "" && terminalRunStatus(x.runStatus) && x.lastRun != "" && !terminalRunStatus(x.lastRun) {
			finishedNow = append(finishedNow, x.runID)
		}
	}
	for _, x := range list {
		if x.noRunID && x.runID != "" {
			// The session's own request started a run: record it on the link, so the run's one
			// steerer is enforced by the database (unless the human handed the run to another session).
			if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs g SET run_id = $2
				WHERE g.id = $1 AND g.run_id IS NULL AND NOT EXISTS (
					SELECT 1 FROM grimm_workflow_runs o
					WHERE o.run_id = $2 AND o.id <> g.id AND (o.session_id = g.session_id
						OR (o.link_status = 'active' AND o.mode IN ('requested', 'steer')
							AND g.link_status = 'active' AND g.mode IN ('requested', 'steer'))))`, x.linkID, x.runID); err != nil {
				return false, err
			}
		}
		propChanged := x.propStatus != x.lastProp
		backChanged := x.runID != "" && x.backEventID > x.lastBackEventID
		queueReasonChanged := x.runID != "" && x.runStatus == "queued" && x.queueReason != x.lastQueueReason
		queueRenotifyDue := x.runID != "" && x.runStatus == "queued" && x.lastQueueNotifiedAt != nil && now.Sub(*x.lastQueueNotifiedAt) >= QueueRenotifyAfter
		dequeued := x.runID != "" && x.lastRun == "queued" && x.runStatus != "queued" && x.runStatus != ""
		newAsk := x.runID != "" && askingZach(x.runStatus) && x.askEventID > 0 && x.askEventID > x.lastAskEventID
		runChanged := x.runID != "" && (x.runStatus != x.lastRun || x.runStep != x.lastStep || (askingZach(x.runStatus) && (x.runNote != x.lastNote || newAsk)) || backChanged || queueReasonChanged || queueRenotifyDue)
		if !propChanged && !runChanged {
			continue
		}
		changed = true
		nextAskID := x.lastAskEventID
		if newAsk {
			nextAskID = x.askEventID
		}

		// Compute updated queue-tracking columns for grimm_workflow_runs.
		nextQueueCat := ""
		var nextQueuedSince, nextQueueNotified *time.Time
		queueCategoryChanged := false
		if x.runID != "" && x.runStatus == "queued" {
			nextQueueCat = queueReasonCategory(x.queueReason)
			if x.lastRun == "queued" && x.queuedSince != nil {
				nextQueuedSince = x.queuedSince
			} else {
				t := now
				nextQueuedSince = &t
			}
			nextQueueNotified = x.lastQueueNotifiedAt
			queueCategoryChanged = x.lastRun == "queued" && x.lastQueueNotifiedAt != nil && nextQueueCat != x.lastQueueCategory
			if (propChanged && x.propStatus == "applied") || x.lastRun != "queued" || x.lastQueueNotifiedAt == nil || queueCategoryChanged || queueRenotifyDue {
				t := now
				nextQueueNotified = &t
			}
		}

		if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs
			SET last_proposal_status = $2, last_run_status = $3, last_run_step = $4, last_run_note = $5,
			    last_queue_reason = $6, last_queue_category = $7, queued_since = $8, last_queue_notified_at = $9,
			    last_back_event_id = $10, last_ask_event_id = $11
			WHERE id = $1`, x.linkID, x.propStatus, x.runStatus, x.runStep, x.runNote,
			x.queueReason, nextQueueCat, nextQueuedSince, nextQueueNotified, x.backEventID, nextAskID); err != nil {
			return false, err
		}

		// Post an inline workflow_ask card in the Grimm thread whenever a linked run hits a new ask.
		if newAsk {
			ak := x.askKind
			if ak == "" {
				ak = "clarification"
			}
			itemKey := x.propID
			if itemKey == "" {
				itemKey = x.runID
			}
			askData := map[string]any{
				"itemKey":      itemKey,
				"proposalId":   x.propID,
				"linkId":       x.linkID,
				"runId":        x.runID,
				"askEventId":   x.askEventID,
				"askKind":      ak,
				"workflowName": x.wfName,
				"stepTitle":    x.stepTitle,
			}
			askMsgID, err := threadRow(ctx, tx, sess, "workflow_ask", "intelligence", x.runNote, askData)
			if err != nil {
				return false, err
			}
			prefix := "Needs clarification"
			switch ak {
			case "signoff":
				prefix = "Sign-off needed"
			case "secret":
				prefix = "Secret needed"
			}
			askText := fmt.Sprintf("%s (%s)", prefix, x.wfName)
			if note := strings.TrimSpace(x.runNote); note != "" {
				askText += ": " + note
			}
			askTitle := s.sessionPushTitle(sess)
			askBody := StripMarkdownForPush(askText, maxPushBodyRunes)
			askURL := fmt.Sprintf("/grimm/%s#item-m%d", sess.ID, askMsgID)
			if err := s.emitNotificationEvent(ctx, tx, sess, "ask", askTitle, askBody, askURL); err != nil {
				return false, err
			}
			if err := s.queuePhonePush(ctx, tx, sess, "ask", askTitle, askBody, askURL); err != nil {
				return false, err
			}
		}

		// Proposal decision wakeup (when rejected/expired/stale/withdrawn, or approved without run update below).
		if propChanged && x.propStatus != "pending" && x.runID == "" {
			sum := fmt.Sprintf("workflow %s %s", x.wfName, x.propStatus)
			detail := fmt.Sprintf("Workflow request **%s** (proposal `%s`) was **%s**.", x.wfName, shortID(x.propID), x.propStatus)
			if x.propStatus == "rejected" && strings.TrimSpace(x.rejectReason) != "" {
				detail += " Reason: " + strings.TrimSpace(x.rejectReason)
			}
			if err := s.wake(ctx, tx, sess, "", sum, detail); err != nil {
				return false, err
			}
			if err := event(ctx, tx, sess, "intelligence", "workflow_"+x.propStatus, "info", sum, map[string]string{"proposalId": x.propID}); err != nil {
				return false, err
			}
			continue
		}

		if x.runID == "" {
			continue
		}
		shortRun := shortID(x.runID)
		stepLabel := ""
		if x.runStep >= 0 && x.stepCount > 0 {
			stepLabel = fmt.Sprintf("step %d/%d", x.runStep+1, x.stepCount)
			if x.stepTitle != "" {
				stepLabel += " (" + x.stepTitle + ")"
			}
		}

		var sum, detail, foldLine, evKind, evLevel string
		evLevel = "info"
		wakes := true
		switch {
		case propChanged && x.propStatus == "applied" && isRoutineStartStatus(x.runStatus):
			evKind = "workflow_started"
			sum = fmt.Sprintf("workflow %s approved & started (%s)", x.wfName, x.runStatus)
			wakes = false
			foldLine = fmt.Sprintf("`%s` (%s) approved & started (`%s`", shortRun, x.wfName, x.runStatus)
			if stepLabel != "" {
				foldLine += ", " + stepLabel
			}
			if x.runStatus == "queued" && x.queueReason != "" {
				foldLine += ", queue reason: " + x.queueReason
			}
			foldLine += ")"
		case x.runStatus == "queued":
			evKind = "workflow_queued"
			sum = fmt.Sprintf("workflow %s queued", x.wfName)
			firstQueued := x.lastRun != "queued" || x.lastQueueNotifiedAt == nil
			queuedSince := now // set above for every queued run; a run with no id has none
			if nextQueuedSince != nil {
				queuedSince = *nextQueuedSince
			}
			switch {
			case firstQueued || queueCategoryChanged:
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) is **queued**", x.wfName, shortRun)
				if x.queueReason != "" {
					detail += ": " + x.queueReason
				} else {
					detail += "."
				}
			case queueRenotifyDue:
				waited := formatWaitDuration(now.Sub(queuedSince))
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) is still **queued** (waiting %s for %s)", x.wfName, shortRun, waited, queueCategoryLabel(nextQueueCat))
				if x.queueReason != "" {
					detail += ": " + x.queueReason
				} else {
					detail += "."
				}
			default:
				wakes = false
				sinceStr := queuedSince.UTC().Format(time.RFC3339)
				foldLine = fmt.Sprintf("`%s` (%s) still queued for %s since %s", shortRun, x.wfName, queueCategoryLabel(nextQueueCat), sinceStr)
			}
		case dequeued && !askingZach(x.runStatus) && x.runStatus != "succeeded" && x.runStatus != "failed" && x.runStatus != "canceled" && x.runStatus != "stalled":
			evKind = "workflow_dequeued"
			sum = fmt.Sprintf("workflow %s dequeued (%s)", x.wfName, x.runStatus)
			wakes = false
			foldLine = fmt.Sprintf("`%s` (%s) dequeued (`%s`", shortRun, x.wfName, x.runStatus)
			if stepLabel != "" {
				foldLine += ", " + stepLabel
			}
			foldLine += ")"
		case backChanged && !askingZach(x.runStatus) && x.runStatus != "failed" && x.runStatus != "canceled":
			var backCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'back'`, x.runID).Scan(&backCount); err != nil {
				return false, err
			}
			evKind = "workflow_back"
			evLevel = "warn"
			sum = fmt.Sprintf("workflow %s sent back to %s", x.wfName, stepLabel)
			if backCount >= backWakeThreshold {
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) was **sent back** to **%s** (%d send-backs — possible stuck loop)", x.wfName, shortRun, stepLabel, backCount)
				if x.backReason != "" {
					detail += ": " + x.backReason
				} else {
					detail += "."
				}
			} else {
				wakes = false
				foldLine = fmt.Sprintf("`%s` (%s) sent back to %s", shortRun, x.wfName, stepLabel)
				if x.backReason != "" {
					foldLine += ": " + x.backReason
				}
			}
		case askingZach(x.runStatus):
			evKind = "workflow_waiting"
			evLevel = "warn"
			askKind := x.askKind
			if askKind == "" {
				askKind = "clarification"
			}
			switch askKind {
			case "signoff":
				sum = fmt.Sprintf("workflow %s waiting for human sign-off", x.wfName)
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) is **waiting for human sign-off** (`ask_kind=signoff`)", x.wfName, shortRun)
			case "secret":
				sum = fmt.Sprintf("workflow %s waiting for secret", x.wfName)
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) is **waiting for a secret** (`ask_kind=secret`)", x.wfName, shortRun)
			default:
				sum = fmt.Sprintf("workflow %s waiting for clarification", x.wfName)
				detail = fmt.Sprintf("Workflow **%s** (run `%s`) is **waiting for clarification** (`ask_kind=clarification`)", x.wfName, shortRun)
			}
			if stepLabel != "" {
				detail += " at " + stepLabel
			}
			if x.runNote != "" {
				detail += ":\n\n> " + strings.ReplaceAll(x.runNote, "\n", "\n> ")
			} else if x.waitingOn != "" {
				detail += " (" + x.waitingOn + ")."
			} else {
				detail += "."
			}
			switch askKind {
			case "signoff":
				detail += fmt.Sprintf("\n\n(The human must review and sign off in the browser; Grimm cannot approve sign-off. You may prefill a recommendation/note with `%s workflow prefill %s --recommend approve|send_back --note \"<why>\"`.)", ctlCmd, shortRun)
			case "secret":
				detail += fmt.Sprintf("\n\n(The human must provide the secret in the browser; Grimm cannot supply secrets. You may prefill an optional non-secret note with `%s workflow prefill %s --note \"<why>\"`.)", ctlCmd, shortRun)
			default:
				detail += fmt.Sprintf("\n\n(Grimm cannot answer workflow asks directly. Draft a suggested answer for the human with `%s workflow prefill %s --recommend answer - <<'EOF'` so they can review, edit, and send it inline.)", ctlCmd, shortRun)
			}
		case x.runStatus == "succeeded":
			evKind = "workflow_succeeded"
			sum = fmt.Sprintf("workflow %s succeeded", x.wfName)
			detail = fmt.Sprintf("Workflow **%s** (run `%s`) **succeeded**.", x.wfName, shortRun)
			if s := strings.TrimSpace(x.doneSummary); s != "" {
				detail += "\n\nSummary: " + s
			}
			var deliverables []string
			if json.Unmarshal(x.deliverablesRaw, &deliverables) == nil && len(deliverables) > 0 {
				detail += "\n\nDeliverables: " + strings.Join(deliverables, ", ")
			}
		case x.runStatus == "failed":
			evKind = "workflow_failed"
			evLevel = "warn"
			sum = fmt.Sprintf("workflow %s failed", x.wfName)
			detail = fmt.Sprintf("Workflow **%s** (run `%s`) **failed**", x.wfName, shortRun)
			if x.runError != "" {
				detail += ": " + cut(x.runError, 600)
			} else {
				detail += "."
			}
			if x.lastRun != "failed" {
				failText := fmt.Sprintf("Run failed (%s)", x.wfName)
				if errStr := strings.TrimSpace(x.runError); errStr != "" {
					failText += ": " + errStr
				}
				failTitle := s.sessionPushTitle(sess)
				failBody := StripMarkdownForPush(failText, maxPushBodyRunes)
				failURL := "/grimm/" + sess.ID
				if err := s.emitNotificationEvent(ctx, tx, sess, "run_failed", failTitle, failBody, failURL); err != nil {
					return false, err
				}
				if err := s.queuePhonePush(ctx, tx, sess, "run_failed", failTitle, failBody, failURL); err != nil {
					return false, err
				}
			}
		case x.runStatus == "canceled":
			evKind = "workflow_canceled"
			sum = fmt.Sprintf("workflow %s canceled", x.wfName)
			detail = fmt.Sprintf("Workflow **%s** (run `%s`) was **canceled**.", x.wfName, shortRun)
		case x.runStatus == "stalled":
			evKind = "workflow_stalled"
			evLevel = "warn"
			sum = fmt.Sprintf("workflow %s stalled", x.wfName)
			detail = fmt.Sprintf("Workflow **%s** (run `%s`) **stalled**", x.wfName, shortRun)
			if stepLabel != "" {
				detail += " at " + stepLabel
			}
			if x.runError != "" {
				detail += ": " + cut(x.runError, 400)
			} else {
				detail += "."
			}
		case x.runStep != x.lastStep && x.runStep >= 0:
			evKind = "workflow_step"
			sum = fmt.Sprintf("workflow %s -> %s", x.wfName, stepLabel)
			wakes = false
			foldLine = fmt.Sprintf("`%s` (%s) moved to %s (`%s`)", shortRun, x.wfName, stepLabel, x.runStatus)
		case x.runStatus != x.lastRun:
			evKind = "workflow_status"
			sum = fmt.Sprintf("workflow %s is %s", x.wfName, x.runStatus)
			wakes = false
			if stepLabel != "" {
				foldLine = fmt.Sprintf("`%s` (%s) is `%s` at %s", shortRun, x.wfName, x.runStatus, stepLabel)
			} else {
				foldLine = fmt.Sprintf("`%s` (%s) is `%s`", shortRun, x.wfName, x.runStatus)
			}
		}
		if sum != "" {
			if wakes {
				if err := s.wakeForRun(ctx, tx, sess, x.runID, sum, detail); err != nil {
					return false, err
				}
				woke[x.linkID] = true
				if x.runStatus == "queued" {
					// The manager has heard about this wait: no stall wakeup for it on top.
					if _, err := tx.Exec(ctx, `UPDATE grimm_workflow_runs SET stall_notified_at = $2 WHERE id = $1`, x.linkID, now); err != nil {
						return false, err
					}
				}
			} else if foldLine != "" {
				if err := s.foldUpdate(ctx, tx, sess, "run:"+x.runID, sum, foldLine); err != nil {
					return false, err
				}
			}
			if err := event(ctx, tx, sess, "intelligence", evKind, evLevel, sum,
				map[string]any{"proposalId": x.propID, "runId": x.runID, "linkId": x.linkID}); err != nil {
				return false, err
			}
		}
	}
	for _, x := range list {
		if x.runID == "" || woke[x.linkID] || !stallEligibleStatus(x.runStatus) || x.movedAt == nil || x.stallNotifiedAt != nil || now.Sub(*x.movedAt) < StallAfter {
			continue
		}
		if err := s.wakeForStalledRun(ctx, tx, sess, x.linkID, x.runID, x.wfName, x.runStatus, x.runStep, x.stepCount, x.stepTitle,
			x.queueReason, now.Sub(*x.movedAt)); err != nil {
			return false, err
		}
		changed = true
	}
	if len(finishedNow) > 0 {
		if err := s.foldBatchRollup(ctx, tx, sess, finishedNow); err != nil {
			return false, err
		}
	}
	return changed, nil
}

// activeWorkflowRunIDs returns all non-terminal workflow run IDs linked to active Grimm sessions
// so the supervisor can subscribe to their live change topics.
func (s *Service) activeWorkflowRunIDs(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT r.id::text
		FROM grimm_workflow_runs g
		JOIN grimm_sessions s ON s.id = g.session_id
		LEFT JOIN workflow_proposals p ON p.id = g.proposal_id
		JOIN workflow_runs r ON r.id = coalesce(g.run_id, p.started_run_id)
		WHERE s.status = 'active' AND s.runtime = 'paseo' AND g.link_status <> 'released' AND r.status NOT IN ('succeeded', 'failed', 'canceled')`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// askingZach says a run with status is waiting on Zach's answer to its ask: waiting, or a V2 run
// parked for his sign-off (parked_signoff), which Grimm shows as a sign-off ask.
func askingZach(status string) bool {
	return status == "waiting" || status == "parked_signoff"
}
