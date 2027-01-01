package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// After a merge (docs/workflows.md, Merging pushed branches): its deploy is looked at without the run, whoever asked is
// told that it is live or why not, and every commit on the target is matched with a merge record.

const (
	mergeDeployTries = 3
	mergeReadEvery   = 10 * time.Minute
	// matchReadWithin is how long one read of a target may take, some 3 s as a rule: every landing waits for this loop.
	matchReadWithin = 20 * time.Second
	// mergeWatchFor is how long after a merge its deploy still counts, once nobody waits for it any more.
	mergeWatchFor = 24 * time.Hour
	notLive       = "not_live"
	keepsMoving   = "moving"
)

// followMerged sees which merged branches are live. A project that names no deploy to look at is live as it is merged.
func (e *Engine) followMerged(ctx context.Context) error {
	now := e.Now()
	errs := []error{
		e.markLive(ctx, "b.deploy_url = ''", nil),
		// The server knows its own version: the merge's commit, or a later one of the same branch.
		e.markLive(ctx, `b.deploy_url = $2 AND $3 <> '' AND (b.merged_sha = $3
			OR EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.account_id = b.account_id AND q.repo = b.repo AND q.landed_sha = $3 AND q.status = 'landed' AND q.finished_at > b.merged_at)
			OR EXISTS (SELECT 1 FROM merge_strays x WHERE x.account_id = b.account_id AND x.repo = b.repo AND x.branch = b.target AND x.sha = $3 AND x.committed_at > b.merged_at))`,
			[]any{runner.SelfDeployURL, e.liveVersion()}),
	}
	if _, err := e.p.Exec(ctx, `UPDATE merge_branches SET detail = 'It is merged, and the server did not run it in time.', deploy_tries = $3, updated_at = $1
		WHERE state = 'merged' AND deploy_url = $2 AND deploy_until <= $1 AND deploy_tries < $3`, now, runner.SelfDeployURL, mergeDeployTries); err != nil {
		errs = append(errs, err)
	}
	rows, err := e.p.Query(ctx, `SELECT `+mergeBranchCols+` FROM merge_branches b WHERE b.state = 'merged' AND b.carried_by IS NULL AND b.deploy_url NOT IN ('', $1) AND b.deploy_tries < $2
		AND NOT EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.merge_branch_id = b.id AND t.state = 'merging') ORDER BY b.id LIMIT 20`, runner.SelfDeployURL, mergeDeployTries)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mergeBranch, error) { return readMergeBranch(row) })
	errs = append(errs, err)
	for _, b := range list {
		if !e.canStartContainerTrain() {
			break
		}
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			var sha, base string
			var seconds int
			err := tx.QueryRow(ctx, `SELECT merged_sha, base_sha, deploy_seconds FROM merge_branches b WHERE id = $1 AND state = 'merged' AND deploy_tries < $2
				AND NOT EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.merge_branch_id = b.id AND t.state = 'merging') FOR UPDATE`, b.ID, mergeDeployTries).Scan(&sha, &base, &seconds)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if stopped, err := mergingStopped(ctx, tx, b.Account); err != nil || stopped {
				return err // its container would get no login
			}
			_, err = e.startMergeContainer(ctx, tx, b, "watching", "", nil, runner.MergeSpec{BranchID: b.ID, Sha: sha, Base: base}, time.Duration(seconds)*time.Second+time.Hour+verifyMargin)
			return err
		})
		if !errors.Is(err, errContainerReleaseStopped) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) liveVersion() string {
	if commitRe.MatchString(e.Version) {
		return e.Version
	}
	return ""
}

// markLive marks the merged branches b that where matches (its arguments from $2 on) as live now, and those merged into
// the same target before them: what runs has them too.
func (e *Engine) markLive(ctx context.Context, where string, args []any) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return markLiveTx(ctx, tx, e.Now(), where, args) })
}

func markLiveTx(ctx context.Context, tx pgx.Tx, now time.Time, where string, args []any) error {
	// The verification rows are what a request's progress line and a run's live check go by.
	_, err := tx.Exec(ctx, `WITH seen AS (SELECT b.account_id, b.repo, b.target, max(b.merged_at) AS merged_at FROM merge_branches b WHERE b.state = 'merged' AND `+where+` GROUP BY 1, 2, 3),
		live AS (UPDATE merge_branches b SET state = 'live', live_at = CASE WHEN b.deploy_url = '' THEN b.merged_at ELSE $1 END, detail = '', updated_at = $1
			FROM seen s WHERE b.state = 'merged' AND b.account_id = s.account_id AND b.repo = s.repo AND b.target = s.target AND b.merged_at <= s.merged_at RETURNING b.*)
		INSERT INTO repo_deploy_verifications (account_id, run_id, land_request_id, repo, step, sha, base_sha, version_url, timeout_seconds, status, detail, started_at, finished_at)
		SELECT l.account_id, l.run_id, q.id, l.repo, q.step, l.merged_sha, l.base_sha, l.deploy_url, greatest(l.deploy_seconds, 1), 'verified',
			CASE WHEN l.deploy_url = '' THEN 'the repository names no deploy to look at' ELSE 'the deploy runs it' END, l.merged_at, l.live_at
		FROM live l JOIN LATERAL (SELECT q.id, q.step FROM repo_land_requests q WHERE q.run_id = l.run_id AND q.landed_sha = l.merged_sha AND q.status = 'landed' ORDER BY q.id DESC LIMIT 1) q ON true`,
		append([]any{now}, args...)...)
	return err
}

// deployLooked takes what a container saw of b's deploy.
func (e *Engine) deployLooked(ctx context.Context, tx pgx.Tx, b mergeBranch, t mergeTrain, tr *runner.ContainerTrainResult, failure string) error {
	now := e.Now()
	why := failure
	if tr != nil {
		why = tr.Detail
	}
	if err := t.over(ctx, tx, "merged", why, now); err != nil {
		return err
	}
	if tr != nil && tr.Outcome == runner.TrainOutcomeLive {
		return markLiveTx(ctx, tx, now, "b.id = $2", []any{b.ID})
	}
	tries := "deploy_tries + 1" // up to as many as are made
	if tr != nil && tr.Outcome == runner.TrainOutcomeNotLive {
		tries = "$4::integer" // that is an answer
		why = "It is merged, but not live: " + why + failingOutput(tr.Checks)
	} else {
		why = "It is merged, and its deploy could not be looked at: " + cmp.Or(why, "the computer that looked did not answer")
	}
	_, err := tx.Exec(ctx, `UPDATE merge_branches SET deploy_tries = least($4::integer, `+tries+`), detail = $2, updated_at = $3 WHERE id = $1 OR carried_by = $1`, b.ID, why, now, mergeDeployTries)
	return err
}

// tellMerges tells whoever asked for a run's work, once, that it is live, or why it is not: the bot that started the run,
// in the thread it asked in, else the owner. The owner hears of everything that needs somebody.
func (e *Engine) tellMerges(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT id FROM merge_branches m WHERE
		NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = m.id)
		AND (
			m.told <> CASE WHEN m.state = 'merged' THEN 'not_live' ELSE m.state END
				AND (m.state IN ('live', 'stuck') OR m.state = 'merged' AND m.deploy_tries >= $1) AND m.updated_at > $2
			OR m.told = '' AND m.state IN ('waiting', 'merging') AND m.moves >= $3
		) ORDER BY m.id LIMIT 50`, mergeDeployTries, e.Now().Add(-mergeWatchFor), mergeMoves)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		var push []pendingPush
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			var b mergeBranch
			var told, detail, live string
			var moves int
			err := tx.QueryRow(ctx, `SELECT `+mergeBranchCols+`, b.told, b.detail, b.deploy_url, b.moves FROM merge_branches b WHERE b.id = $1 FOR UPDATE`, id).
				Scan(&b.ID, &b.Account, &b.Run, &b.Repo, &b.Target, &b.SHA, &b.Title, &b.State, &b.Train, &b.Tries, &b.AgentTries, &b.AgentReason, &told, &detail, &live, &moves)
			if err != nil {
				return err
			}
			outcome := b.State
			switch {
			case outcome == mergeMerged:
				outcome = notLive
			case moves >= mergeMoves && (outcome == mergeWaiting || outcome == mergeMerging):
				outcome = keepsMoving
			}
			if told == outcome || !slices.Contains([]string{mergeLive, mergeStuck, notLive, keepsMoving}, outcome) {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE merge_branches SET told = $2 WHERE id = $1`, id, outcome); err != nil {
				return err
			}
			title := "“" + clipRunes(oneLine(b.Title), 120) + "”"
			var text string
			switch outcome {
			case mergeLive:
				if text = title + " is merged into " + b.Target + " and live."; live == "" {
					text = title + " is merged into " + b.Target + ". This project names no deploy to look at."
				}
			case notLive:
				text = title + ": " + detail
			case keepsMoving:
				text = fmt.Sprintf("%s is not merged yet: %s moved, or was busy, %d times just as it was ready. It is tried again each time. Something keeps pushing there without the queue; stop that for a while, or stop the merge on /queue.", title, b.Target, moves)
			default:
				text = title + " could not be merged into " + b.Target + ": " + detail
			}
			asked, err := e.tellRunsBot(ctx, tx, b, "Run "+b.Run+": "+text)
			if err != nil {
				return err
			}
			if outcome != mergeLive || !asked {
				push = append(push, pendingPush{accountID: b.Account, msg: webpush.Message{Title: map[string]string{mergeLive: "Live", mergeStuck: "Stuck: needs you", notLive: "Merged, not live", keepsMoving: "A merge keeps missing its turn"}[outcome],
					Body: clipRunes(oneLine(text), 200), URL: "/queue", Tag: fmt.Sprintf("merge-%d", b.ID)}})
			}
			return nil
		})
		if err == nil {
			e.pushBestEffort(ctx, push...)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// tellRunsBot tells the bot that started b's run, and says whether there is one.
func (e *Engine) tellRunsBot(ctx context.Context, tx pgx.Tx, b mergeBranch, text string) (bool, error) {
	if e.BotProposals == nil {
		return false, nil
	}
	var bot, turn string
	if err := tx.QueryRow(ctx, `SELECT coalesce(r.owner_bot_id::text, ''), coalesce((SELECT u.turn_id::text FROM audit u
			WHERE u.run_id = r.id AND u.action = 'grant.use' AND u.permission = $2 AND u.result = 'done' AND u.turn_id IS NOT NULL ORDER BY u.id LIMIT 1), '')
		FROM workflow_runs r WHERE r.id = $1`, b.Run, AgentTokenLaunch).Scan(&bot, &turn); err != nil || bot == "" {
		return false, err
	}
	return true, e.BotProposals.TellAdviceTx(ctx, tx, b.Account, bot, turn, text)
}

// matchTargets reads each target's new commits from GitHub and keeps those that nothing here merged. It stops nothing:
// to the queue such a push is a target that moved.
func (e *Engine) matchTargets(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT account_id, repo, branch FROM merge_targets WHERE next_read <= $1 ORDER BY next_read LIMIT 5`, e.Now())
	if err != nil {
		return err
	}
	type target struct {
		Account      int64
		Repo, Branch string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[target])
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range list {
		k := queueRepo{t.Account, t.Repo}
		rctx, cancel := context.WithTimeout(ctx, matchReadWithin)
		chk, rerr := e.readTarget(rctx, k, t.Branch)
		cancel()
		var push *pendingPush
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			now := e.Now()
			var head string
			var told *time.Time
			if err := tx.QueryRow(ctx, `SELECT head_sha, told_at FROM merge_targets WHERE account_id = $1 AND repo = $2 AND branch = $3 FOR UPDATE`, t.Account, t.Repo, t.Branch).Scan(&head, &told); err != nil {
				return err
			}
			next := func(at time.Time, problem string) error {
				_, err := tx.Exec(ctx, `UPDATE merge_targets SET next_read = $4, problem = $5 WHERE account_id = $1 AND repo = $2 AND branch = $3`, t.Account, t.Repo, t.Branch, at, problem)
				return err
			}
			if rerr != nil {
				return next(now.Add(mergeReadEvery), "GitHub could not be read: "+rerr.Error())
			}
			// What is being pushed right now has no record yet.
			var pushing bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state IN ('merging', 'releasing') AND release_phase IN ('reserved', 'pushing', 'uncertain'))
				OR EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.account_id = $1 AND q.repo = $2 AND q.status IN ('landing', 'uncertain') AND q.handover IS NULL AND q.command_id IS NOT NULL AND q.requested_at > $3)`,
				t.Account, t.Repo, now.Add(-landTTL)).Scan(&pushing); err != nil {
				return err
			}
			if pushing {
				return next(now.Add(time.Minute), "")
			}
			strays, whole, err := unrecorded(ctx, tx, k, t.Branch, head, chk.History)
			if err != nil {
				return err
			}
			for _, c := range strays {
				if _, err := tx.Exec(ctx, `INSERT INTO merge_strays (account_id, repo, branch, sha, title, committed_at, seen_at) VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
					t.Account, t.Repo, t.Branch, c.SHA, c.Title, c.CommittedAt, now); err != nil {
					return err
				}
			}
			problem := ""
			if !whole {
				problem = "More commits came at once than are read back, so older ones were not matched."
			}
			if _, err := tx.Exec(ctx, `UPDATE merge_targets SET head_sha = $4, read_at = $5, next_read = $6, problem = $7 WHERE account_id = $1 AND repo = $2 AND branch = $3`,
				t.Account, t.Repo, t.Branch, chk.BaseSHA, now, now.Add(mergeReadEvery), problem); err != nil {
				return err
			}
			if len(strays) == 0 || told != nil {
				return nil
			}
			if others, err := e.landsOtherwise(ctx, tx, k); err != nil || others {
				return err // V1 runs push there by themselves
			}
			push = &pendingPush{accountID: t.Account, msg: webpush.Message{Title: "A commit got round the queue", URL: "/queue", Tag: "merge-stray-" + t.Repo,
				Body: clipRunes(fmt.Sprintf("%s: %s (%s) is on %s, and Intelligence did not merge it.", t.Repo, oneLine(strays[0].Title), shortSha(strays[0].SHA), t.Branch), 200)}}
			_, err = tx.Exec(ctx, `UPDATE merge_targets SET told_at = $4 WHERE account_id = $1 AND repo = $2 AND branch = $3`, t.Account, t.Repo, t.Branch, now)
			return err
		})
		if err == nil && push != nil {
			e.pushBestEffort(ctx, *push)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// unrecorded walks the branch's own line (each commit's first parent) from its newest commit back to known, and returns
// the commits that no merge, release or landing of ours put there. What a merge brought in is behind its second parent.
// whole is false when the history ends before known.
func unrecorded(ctx context.Context, tx pgx.Tx, k queueRepo, branch, known string, history []secretbroker.GitHubCommit) (out []secretbroker.GitHubCommit, whole bool, err error) {
	by := map[string]secretbroker.GitHubCommit{}
	for _, c := range history {
		by[c.SHA] = c
	}
	until := "" // a landing of several commits covers those down to its base
	for at := history[0].SHA; at != known; {
		c, ok := by[at]
		if !ok {
			return out, false, nil
		}
		if at == until {
			until = ""
		}
		if until == "" {
			var base *string
			err := tx.QueryRow(ctx, `SELECT base FROM (
					SELECT ''::text AS base FROM merge_branches WHERE account_id = $1 AND repo = $2 AND target = $4 AND merged_sha = $3 AND base_sha <> ''
					UNION ALL SELECT base_sha FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND tip_sha = $3 AND release_phase IN ('closed', 'deploying', 'watching', 'stopped')
					UNION ALL SELECT q.base_sha FROM repo_land_requests q JOIN workflow_runs r ON r.id = q.run_id
						WHERE q.account_id = $1 AND q.repo = $2 AND q.landed_sha = $3 AND q.status = 'landed' AND q.pushed IS NOT FALSE AND (q.handover IS NOT NULL OR r.runtime = 'container')) x LIMIT 1`,
				k.account, k.repo, at, branch).Scan(&base)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				out = append(out, c)
			case err != nil:
				return nil, false, err
			case base != nil:
				until = *base
			}
		}
		if len(c.Parents) == 0 {
			return out, known == "", nil
		}
		at = c.Parents[0]
	}
	return out, true, nil
}

// landsOtherwise says whether V1 runs worked on k lately: they push by themselves.
func (e *Engine) landsOtherwise(ctx context.Context, tx pgx.Tx, k queueRepo) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT r.repo, r.host, coalesce((SELECT max(h.origin_url) FROM host_repositories h WHERE h.host = r.host AND h.directory = r.repo), '')
		FROM workflow_runs r WHERE r.account_id = $1 AND r.runtime = $2 AND r.repo <> '' AND r.created_at > $3`, k.account, RuntimePaseo, e.Now().Add(-30*24*time.Hour))
	if err != nil {
		return false, err
	}
	places, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Repo, Host, Origin string }])
	return slices.ContainsFunc(places, func(p struct{ Repo, Host, Origin string }) bool {
		key, _ := repoIdentity(p.Repo, p.Host, p.Origin)
		return strings.EqualFold(key, k.repo)
	}), err
}

// MergeTimesSQL is when each original run's branch merged, as which commit, and when that was live. A branch that only
// carries others is no run of its own.
const MergeTimesSQL = `SELECT b.run_id::text, b.repo, b.target, b.pushed_at, b.merged_at, b.merged_sha, b.live_at
FROM merge_branches b
WHERE b.merged_at IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = b.id)
ORDER BY b.merged_at, b.id`
