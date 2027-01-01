package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Merging pushed branches (docs/workflows.md). A V2 run pushes its reviewed commit as merge/<target>/<run> to the Git
// proxy (internal/gitproxy) and is over. This file decides which pushes get in line, and holds the switch and what the
// owner can do with a branch. merge_run.go merges what is in line, and merge_after.go follows it to its deploy.

// States of a pushed branch (merge_branches.state).
const (
	mergeWaiting  = "waiting"
	mergeMerging  = "merging"
	mergeAgent    = "agent"
	mergeMerged   = "merged"
	mergeLive     = "live"
	mergeStuck    = "stuck"
	mergeReplaced = "replaced"
	mergeRemoved  = "removed"
)

// mergeCommand is the one push that a run's work goes in line by.
func mergeCommand(target, run string) string {
	return "git push origin HEAD:merge/" + target + "/" + run
}

// MergeGate needs only the engine's database, clock and SecretBox: the gateway makes one, and runs nothing else of it.
type MergeGate struct{ E *Engine }

func pushRefusal(err error) error {
	var no *Refusal
	if errors.As(err, &no) {
		return gitproxy.Refused(no.Msg)
	}
	if errors.Is(err, ErrNotFound) {
		return gitproxy.Refused("Not pushed: this is not a run that may push.")
	}
	return err
}

// Target is the branch that the run's work merges into, which was set as the run started.
func (g MergeGate) Target(ctx context.Context, account int64, runID, repo string) (string, error) {
	var target string
	err := pgx.BeginFunc(ctx, g.E.p, func(tx pgx.Tx) error {
		r, err := g.E.lockRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		target, err = mergeTarget(r, repo)
		return err
	})
	return target, pushRefusal(err)
}

func mergeTarget(r run, repo string) (string, error) {
	if key, err := landRepoKey(r.Repo); r.Runtime != RuntimeContainer || err != nil || key != repo {
		return "", conflict("Not pushed: a run pushes only to its own repository.")
	}
	target := r.MergeTarget
	if !runner.ValidBranch(target) {
		return "", conflict("Not pushed: this run started before branches were merged this way. Land it with intelligence workflow land --run %s.", r.ID)
	}
	return target, nil
}

// Check refuses p unless it is the run's reviewed commit, pushed as its own branch.
func (g MergeGate) Check(ctx context.Context, p gitproxy.Push) error {
	return pushRefusal(pgx.BeginFunc(ctx, g.E.p, func(tx pgx.Tx) error {
		_, _, err := g.E.mayPush(ctx, tx, p)
		return err
	}))
}

// mayPush holds the run's row, so nothing it goes by changes before the transaction ends.
func (e *Engine) mayPush(ctx context.Context, tx pgx.Tx, p gitproxy.Push) (r run, target string, err error) {
	if r, err = e.lockRun(ctx, tx, p.Account, p.Run); err != nil {
		return r, "", err
	}
	if target, err = mergeTarget(r, p.Repo); err != nil {
		return r, "", err
	}
	if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
		return r, "", conflict("Not pushed: this run is over.")
	}
	land := r.Def.Index(LandStepID)
	when := ""
	if land >= 0 && !onLandStep(r) {
		when = fmt.Sprintf(" at step %d (%s), once every step before it is done", land+1, r.Def.Steps[land].Title)
	}
	if p.RefsCount != 1 || p.Deletes || p.Ref != "refs/heads/merge/"+target+"/"+r.ID {
		return r, "", conflict("Not pushed. Push this run's own branch instead%s: %s\nNothing here moves %s or deletes a branch. Intelligence merges the pushed branch, so there is nothing to rebase and nothing to wait for.",
			when, mergeCommand(target, r.ID), target)
	}
	if land < 0 {
		return r, "", conflict("Not pushed: this workflow has no land step, so nobody reviewed a commit to merge.")
	}
	if !onLandStep(r) {
		return r, "", conflict("Not pushed yet. Push%s: %s", when, mergeCommand(target, r.ID))
	}
	if q, err := latestLandRequest(ctx, tx, r.ID); err != nil {
		return r, "", err
	} else if q != nil && (q.open() || q.Status == landUncertain) {
		return r, "", conflict("Not pushed: this run already asked the land service to land it. Ask it where that stands: intelligence workflow land --run %s", r.ID)
	}
	var state, sha string
	err = tx.QueryRow(ctx, `SELECT state, sha FROM merge_branches WHERE run_id = $1 AND state IN ('waiting', 'merging', 'agent', 'stuck') FOR UPDATE`, r.ID).Scan(&state, &sha)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return r, "", err
	}
	if (state == mergeMerging || state == mergeAgent) && sha != p.SHA {
		return r, "", conflict("Not pushed: %s of this run is being merged now, so it cannot be replaced. Push the next commit once that is done.", shortSha(sha))
	}
	if err := checkSignoffStands(ctx, tx, r.ID); err != nil {
		return r, "", err
	}
	_, err = landAttested(ctx, tx, r, p.SHA)
	return r, target, err
}

// Accept puts p in line. The same commit pushed again changes nothing, but for one that was stuck: it is tried again.
func (g MergeGate) Accept(ctx context.Context, p gitproxy.Push, c gitproxy.Commits) error {
	e := g.E
	if e.SecretBox == nil {
		return errors.New("no key to seal the pushed commits with")
	}
	ownChecks := false
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, target, err := e.mayPush(ctx, tx, p)
		if err != nil {
			return err
		}
		for _, f := range c.Files {
			if f == runner.EnvironmentFile || runner.IsWorkflowFile(f) {
				ownChecks = true
				return conflict("Not pushed: a change of %s is not merged this way, because it has checks of its own. Land it with intelligence workflow land --run %s", f, r.ID)
			}
		}
		now := e.Now()
		tag, err := tx.Exec(ctx, `UPDATE merge_branches SET state = CASE WHEN state = 'stuck' THEN 'waiting' ELSE state END, tries = CASE WHEN state = 'stuck' THEN 0 ELSE tries END,
				detail = CASE WHEN state = 'stuck' THEN '' ELSE detail END, next_try = NULL, moves = CASE WHEN state = 'stuck' THEN 0 ELSE moves END, asked_at = CASE WHEN state = 'stuck' THEN $3 ELSE asked_at END, told = CASE WHEN state = 'stuck' THEN '' ELSE told END, updated_at = $3
			WHERE run_id = $1 AND sha = $2 AND state IN ('waiting', 'merging', 'agent', 'stuck')`, r.ID, p.SHA, now)
		if err != nil || tag.RowsAffected() > 0 {
			return err
		}
		if err := dropBranches(ctx, tx, now, mergeReplaced, "Its run pushed a newer commit.", "run_id = $4 AND state IN ('waiting', 'stuck')", r.ID); err != nil {
			return err
		}
		title := strings.TrimSpace(r.TaskSummary)
		if title == "" {
			title = r.Title
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO merge_branches (account_id, run_id, repo, target, sha, title, decisions, reviews, pushed_at, asked_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, (SELECT coalesce(max(id), 0) FROM signoff_reviews WHERE run_id = $2),
				(SELECT coalesce(max(id), 0) FROM gate_attestations WHERE run_id = $2 AND kind = 'review'), $7, $7, $7) RETURNING id`,
			r.Account, r.ID, p.Repo, target, p.SHA, oneLine(title), now).Scan(&id); err != nil {
			return err
		}
		sealed, err := e.SecretBox.Seal(c.Bundle, bundleAAD(id))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(c.Bundle)
		if _, err := tx.Exec(ctx, `INSERT INTO merge_bundles (branch_id, account_id, sha256, bytes, sealed) VALUES ($1, $2, $3, $4, $5)`,
			id, r.Account, hex.EncodeToString(sum[:]), len(c.Bundle), sealed); err != nil {
			return err
		}
		// If this run is a merge agent woken for waiting/conflicting branches, link them (and re-link
		// any branches carried by an earlier carrier this agent just replaced) so their merge/live
		// timestamps and notifications follow this combined branch.
		var maxAgentTries int
		if err := tx.QueryRow(ctx, `WITH linked AS (
				UPDATE merge_branches
				SET state = 'agent',
				    carried_by = $2,
				    detail = 'Combined by a merge agent; waiting in line with its result.',
				    updated_at = $3
				WHERE agent_run_id = $1 AND state = 'agent'
				  AND (carried_by IS NULL OR carried_by IN (SELECT id FROM merge_branches WHERE run_id = $1 AND state = 'replaced'))
				RETURNING agent_tries
			) SELECT coalesce(max(agent_tries), 0) FROM linked`, r.ID, id, now).Scan(&maxAgentTries); err != nil {
			return err
		}
		if maxAgentTries > 0 {
			if _, err := tx.Exec(ctx, `UPDATE merge_branches SET agent_tries = $2 WHERE id = $1`, id, maxAgentTries); err != nil {
				return err
			}
		}
		// From here on every commit on the target is matched with a merge record.
		if _, err := tx.Exec(ctx, `INSERT INTO merge_targets (account_id, repo, branch, head_sha, read_at, next_read) VALUES ($1, $2, $3, $4, $5, $5) ON CONFLICT DO NOTHING`,
			r.Account, p.Repo, target, c.TargetHead, now); err != nil {
			return err
		}
		return e.event(ctx, tx, r, "merge_pushed", ptr(r.Step), nil, "Pushed "+shortSha(p.SHA)+" to be merged into "+target+". The run's work is done.")
	})
	if ownChecks {
		// The one commit that this run may land with the land service: Git read what it changes, not the run.
		if _, uerr := e.p.Exec(ctx, "UPDATE workflow_runs SET land_service_sha = $2 WHERE id = $1", p.Run, p.SHA); uerr != nil {
			return uerr
		}
	}
	return pushRefusal(err)
}

// mustPush refuses the land service to a run that pushes its work, but for the commit that the queue does not take.
func mustPush(ctx context.Context, tx pgx.Tx, r run, head string) error {
	if r.MergeTarget == "" {
		return nil
	}
	var allowed string
	if err := tx.QueryRow(ctx, "SELECT land_service_sha FROM workflow_runs WHERE id = $1", r.ID).Scan(&allowed); err != nil {
		return err
	}
	if head != "" && head == allowed {
		return nil
	}
	return conflict("Not landed: this run does not land its work, it pushes it. Run %s, and it is over. Only a change of %s or .github/workflows/ lands here, and the push says so.",
		mergeCommand(r.MergeTarget, r.ID), runner.EnvironmentFile)
}

func bundleAAD(branch int64) string { return fmt.Sprintf("merge_bundles:%d", branch) }

// dropBranches takes the branches that where names (its arguments from $4 on) out of line, and deletes their commits.
func dropBranches(ctx context.Context, tx pgx.Tx, now time.Time, state, why, where string, args ...any) error {
	_, err := tx.Exec(ctx, `WITH gone AS (UPDATE merge_branches SET state = $1, train_id = NULL, detail = $2, updated_at = $3 WHERE `+where+` RETURNING id)
		DELETE FROM merge_bundles WHERE branch_id IN (SELECT id FROM gone)`, append([]any{state, why, now}, args...)...)
	return err
}

// branchFell matches the branches b that wait but may not be merged any more: the run was canceled or failed, went back
// to work, or a later review or sign-off speaks against the commit.
const branchFell = `(EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = b.run_id AND r.status IN ('failed', 'canceled'))
	OR EXISTS (SELECT 1 FROM workflow_run_events v WHERE v.run_id = b.run_id AND v.kind IN ('back', 'denied') AND v.at >= b.pushed_at)
	OR EXISTS (SELECT 1 FROM signoff_reviews s WHERE s.run_id = b.run_id AND s.id > b.decisions AND s.decision NOT IN ('auto', 'human'))
	OR EXISTS (SELECT 1 FROM gate_attestations a WHERE a.run_id = b.run_id AND a.kind = 'review' AND a.id > b.reviews AND a.sha = b.sha AND a.result <> 'pass'))`

const fellWhy = "Its run was canceled or went back to work, or its approval was taken back."

// landDeliveredByPush says whether runID pushed head to be merged: its part is done then, whatever the queue still has to do.
func landDeliveredByPush(ctx context.Context, tx pgx.Tx, runID, head string) (pushed bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_branches WHERE run_id = $1 AND sha = $2 AND state NOT IN ('replaced', 'removed'))`, runID, head).Scan(&pushed)
	return pushed, err
}

// pushedStanding says where the branch that r pushed stands, "" when it pushed none that is not live.
func pushedStanding(ctx context.Context, tx pgx.Tx, runID string) (string, error) {
	var state, sha, target, detail string
	err := tx.QueryRow(ctx, `SELECT state, sha, target, detail FROM merge_branches WHERE run_id = $1 AND state NOT IN ('replaced', 'removed', 'live') ORDER BY id DESC LIMIT 1`, runID).Scan(&state, &sha, &target, &detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	said := map[string]string{mergeWaiting: "waits in line to be merged into ", mergeMerging: "is being merged into ", mergeAgent: "is with an agent that merges it into ",
		mergeMerged: "is merged into ", mergeStuck: "is stuck on its way into "}[state] + target
	if state == mergeStuck {
		said += ": " + strings.TrimSuffix(detail, ".")
	}
	return fmt.Sprintf("%s %s. This run's part is done: do not land it again and do not wait. Finish with intelligence workflow next --run %s.", shortSha(sha), said, runID), nil
}

// SwitchMerging is the one switch: off, nothing merges and pushed branches wait in line. A push to GitHub that was
// already sent cannot be called back.
func (e *Engine) SwitchMerging(ctx context.Context, a QueueActor, on bool, why string) error {
	if a.BotID != "" || a.SessionID == "" {
		return forbidden("Only the owner may switch merging on or off, signed in in a browser.")
	}
	why, err := queueWhy(why)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO merge_switch (account_id, stopped, why, by_name, at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (account_id) DO UPDATE SET stopped = excluded.stopped, why = excluded.why, by_name = excluded.by_name, at = excluded.at`,
			a.Account, !on, why, a.Username, e.Now()); err != nil {
			return err
		}
		return e.auditMerge(ctx, tx, a.Account, "merges.switch", "all", map[string]any{"on": on, "why": why})
	})
}

func (e *Engine) auditMerge(ctx context.Context, tx pgx.Tx, account int64, action, object string, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: e.Now(), AccountID: audit.AccountID(account), Actor: audit.ActorFrom(ctx),
		Action: action, ObjectType: "merge", ObjectID: object, Result: audit.ResultDone, Summary: summary})
}

func mergingStopped(ctx context.Context, q rowQuerier, account int64) (stopped bool, err error) {
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_switch WHERE account_id = $1 AND stopped)`, account).Scan(&stopped)
	return stopped, err
}

const switchedOff = "Merging is switched off."

// LandingHeld says whether the run in container on host lands with the land service while merging is switched off.
func (e *Engine) LandingHeld(ctx context.Context, host, container string) (held bool, err error) {
	err = e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM containers c JOIN repo_land_requests q ON q.run_id = c.run_id AND c.current AND q.status = 'landing' AND q.handover IS NULL
		JOIN merge_switch w ON w.account_id = c.account_id AND w.stopped WHERE c.host = $1 AND c.container_id = $2)`, host, container).Scan(&held)
	return held, err
}

// RetryMerge puts a stuck branch back in line, and RemoveMerge takes a waiting or stuck one out for good.
func (e *Engine) RetryMerge(ctx context.Context, a QueueActor, id int64) error {
	return e.ownerMerge(ctx, a, id, "merges.retry", []string{mergeStuck}, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'waiting', tries = 0, agent_run_id = NULL, agent_tries = 0, agent_reason = '', detail = '', files = '{}', told = '', next_try = NULL, moves = 0, asked_at = $2, updated_at = $2 WHERE id = $1`, id, e.Now())
		return err
	})
}

func (e *Engine) RemoveMerge(ctx context.Context, a QueueActor, id int64, why string) error {
	why, err := queueWhy(why)
	if err != nil {
		return err
	}
	return e.ownerMerge(ctx, a, id, "merges.remove", []string{mergeStuck, mergeWaiting}, why, func(tx pgx.Tx) error {
		now := e.Now()
		detail := strings.TrimSuffix("Taken out by the owner: "+why, ": ")
		if err := dropBranches(ctx, tx, now, mergeRemoved, detail, "id = $4", id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE merge_branches SET state = 'stuck', carried_by = NULL, detail = $2, updated_at = $3 WHERE carried_by = $1`, id, detail, now)
		return err
	})
}

func (e *Engine) ownerMerge(ctx context.Context, a QueueActor, id int64, action string, in []string, why string, act func(pgx.Tx) error) error {
	if a.BotID != "" || a.SessionID == "" {
		return forbidden("Only the owner may do this, signed in in a browser.")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var state string
		var carried bool
		err := tx.QueryRow(ctx, `SELECT state, carried_by IS NOT NULL FROM merge_branches WHERE id = $1 AND account_id = $2 FOR UPDATE`, id, a.Account).Scan(&state, &carried)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if carried || !slices.Contains(in, state) {
			return conflict("This branch is %s now, so this cannot be done. Reload the page.", state)
		}
		if err := act(tx); err != nil {
			return err
		}
		return e.auditMerge(ctx, tx, a.Account, action, fmt.Sprint(id), map[string]any{"why": why})
	})
}
