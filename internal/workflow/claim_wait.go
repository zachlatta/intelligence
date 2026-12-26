package workflow

// Asks about a claim another run holds while it waits on Zach (README, Workflows, Ask). On
// 2026-12-12, 13 Factory Task runs on one repository asked Zach between 21:08 and 22:36 UTC; in 11
// of them the ask's own "Blocked by" line said the repository's deploy claim was held by one other
// run, itself waiting on Zach. He saw 13 asks for one decision. When the holder landed, the land
// notice ("Another run landed on this repository's main") resumed the waiting runs by itself, and
// three whose asks he never answered finished fine. So an ask whose note or --why names such a
// claim, or the run holding it (its id or the id's first 8 characters), is refused: the asking run
// waits on that run instead. A different question for Zach still goes through, under a
// --blocked-by and a note and --why that do not name the claim.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

// claimWaitStatuses are the statuses of a run waiting on Zach: an ask, or a V2 sign-off.
const claimWaitStatuses = "('" + Waiting + "','" + ParkedSignoff + "')"

// ClaimHolderAskRule is appended to every step (StepMessage), so saved workflows get it too.
const ClaimHolderAskRule = "If what blocks this run is a claim (such as a repository's deploy claim) held by another live run that is itself waiting on Zach, do not ask Zach about it: " +
	"he already has that run's question. Wait on that run (intelligence workflow status --run {{run}} --now '<what you wait for>' --waiting-on <its run id>) and end your turn; " +
	"when it lands or ends, Intelligence's notice resumes this run. Intelligence refuses an ask whose note or --why names that claim or that run."

// claimHolderWait refuses r's ask when its note or --why names a claim held by another live run of
// r's account and repository that is waiting on Zach, or that run's id (in full or its first 8
// characters). A sign-off step's ask is Zach's decision on this run and is never refused here.
func claimHolderWait(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	if strings.TrimSpace(r.Repo) == "" || (r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff) {
		return nil
	}
	text := strings.ToLower(m.Note + "\n" + m.Why)
	var origin string
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`,
		r.Host, r.Repo).Scan(&origin); err != nil {
		return err
	}
	own, _ := repoIdentity(r.Repo, r.Host, origin)
	rows, err := tx.Query(ctx, `SELECT h.id::text, coalesce(nullif(h.task_summary, ''), h.title), h.repo, h.host,
		coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = h.host AND o.directory = h.repo), ''),
		c.deliverable
		FROM workflow_run_claims c JOIN workflow_runs h ON h.id = c.run_id
		WHERE c.account_id = $1 AND c.run_id::text <> $2 AND h.repo <> '' AND h.status IN `+claimWaitStatuses+`
		AND NOT EXISTS (SELECT 1 FROM signoff_changes s WHERE s.run_id = h.id AND s.hold_state = 'waiting') -- approved, held for another run: not waiting on Zach
		ORDER BY c.claimed_at, c.deliverable LIMIT 500`, r.Account, r.ID)
	if err != nil {
		return err
	}
	type held struct{ id, summary, repo, host, origin, deliverable string }
	claims, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var c held
		return c, row.Scan(&c.id, &c.summary, &c.repo, &c.host, &c.origin, &c.deliverable)
	})
	if err != nil {
		return err
	}
	for _, c := range claims {
		if k, _ := repoIdentity(c.repo, c.host, c.origin); k != own {
			continue
		}
		if !namesWord(text, strings.ToLower(c.id[:min(8, len(c.id))])) && !namesWord(text, strings.ToLower(c.deliverable)) {
			continue
		}
		return bad("Not asked: run %s (%s) holds the claim on %s and is itself waiting on Zach, so this ask would only repeat its question to him. "+
			"Wait on that run instead: intelligence workflow status --run %s --now 'Waiting for another run that holds the claim' --waiting-on %s, then end your turn. "+
			"When it lands or ends, Intelligence wakes this run with a notice (when it ends, its claim ends with it). "+
			"If you have a different question for Zach, ask it with --blocked-by %s (other with a --why) and a note and --why that do not name that claim or that run.",
			c.id, oneLine(c.summary), c.deliverable, r.ID, c.id, strings.Join(BlockedByReasons, "|"))
	}
	return nil
}

// namesWord reports whether text contains word with no letter or digit right before or after it.
func namesWord(text, word string) bool {
	if word == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(text[from:], word)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(word)
		if (start == 0 || !alnum(text[start-1])) && (end == len(text) || !alnum(text[end])) {
			return true
		}
		from = start + 1
	}
}

func alnum(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' }

func runLabel(r run) string {
	if s := strings.TrimSpace(r.TaskSummary); s != "" {
		return s
	}
	return r.Title
}

type endedRun struct {
	account int64
	id      string
	title   string
	status  string
}

type endedRunCollector struct {
	items []endedRun
}

type endedRunCollectorKey struct{}

// collectEndedRuns attaches a transaction-scoped collector to ctx and returns a flush function to
// call only after the enclosing transaction commits. Any run that reaches succeeded, failed, or
// canceled inside the transaction records itself via noteEndedRun; flush wakes live runs waiting
// on each ended run after commit.
func (e *Engine) collectEndedRuns(ctx context.Context) (context.Context, func()) {
	c := &endedRunCollector{}
	childCtx := context.WithValue(ctx, endedRunCollectorKey{}, c)
	if outer, ok := ctx.Value(endedRunCollectorKey{}).(*endedRunCollector); ok {
		return childCtx, func() {
			outer.items = append(outer.items, c.items...)
		}
	}
	return childCtx, func() {
		for _, item := range c.items {
			e.wakeWaitersBestEffort(ctx, item.account, item.id, item.title, item.status)
		}
	}
}

func noteEndedRun(ctx context.Context, r run, status string) {
	if status != Succeeded && status != Failed && status != Canceled {
		return
	}
	if c, ok := ctx.Value(endedRunCollectorKey{}).(*endedRunCollector); ok {
		c.items = append(c.items, endedRun{
			account: r.Account,
			id:      r.ID,
			title:   runLabel(r),
			status:  status,
		})
	}
}

// wakeWaiters finds live runs of account whose activity_waiting_on names endedRunID, clears that
// wait on each, and sends each a notice through the same message path as sibling lands so an idle
// orchestrator resumes. Each waiter runs in its own transaction so row locks cannot deadlock with
// the ended run or other concurrent moves.
func (e *Engine) wakeWaiters(ctx context.Context, account int64, endedRunID, title, status string) (int, error) {
	ctx = withServiceMove(ctx)
	target := strings.ToLower(strings.TrimSpace(endedRunID))
	if target == "" {
		return 0, nil
	}
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r
		WHERE r.account_id = $1 AND r.id::text <> $2 AND r.orchestrator_id <> ''
		AND r.status IN `+liveNoticeStatuses+`
		AND lower(btrim(r.activity_waiting_on)) = $2
		ORDER BY r.created_at LIMIT 500`, account, target)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	what, text := runEndedNotice(endedRunID, title, status)
	var woken []string
	var errs []error
	for _, id := range ids {
		var wokeOne bool
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			r, err := e.lockQueueAndRun(ctx, tx, account, id)
			if err != nil {
				return err
			}
			// Clear only if the waiter is still waiting on this run; if it moved on or was already
			// woken (for example, by a land notice), skip without sending a duplicate notice.
			tag, err := tx.Exec(ctx, `UPDATE workflow_runs SET activity_waiting_on = ''
				WHERE id::text = $1 AND account_id = $2 AND lower(btrim(activity_waiting_on)) = $3`, id, account, target)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return nil
			}
			if err := e.wakeRun(ctx, tx, r, what, text); err != nil {
				return err
			}
			wokeOne = true
			return nil
		})
		var ref *Refusal
		switch {
		case err == nil:
			if wokeOne {
				woken = append(woken, id)
			}
		case errors.As(err, &ref), errors.Is(err, ErrNotFound):
			// it ended or moved meanwhile: nothing to tell
		default:
			errs = append(errs, err)
		}
	}
	if len(woken) > 0 {
		note := fmt.Sprintf("Woke %d waiting %s after this run ended (%s): %s.",
			len(woken), plural(len(woken), "run", "runs"), status, strings.Join(woken, ", "))
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			return e.event(ctx, tx, run{ID: endedRunID, Account: account}, "wait_notice", nil, nil, note)
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return len(woken), errors.Join(errs...)
}

// wakeRun tells r, which waited on another run (status --waiting-on), what ended its wait. While it
// waited it kept no room for its peak (runWaitsSQL), and many may wait on one run, so it takes room
// again as an answered run does: with room it goes on now, and otherwise it goes back in its host's
// queue, with what to tell it, and goes on from there. A run at work is only told, as is one whose
// host does not show it idle: the queue refuses a queued run's moves, and must not stop work going
// on. So is one a schedule started: scheduled work never waits here. The caller holds the host's
// queue lock and r's row (lockQueueAndRun).
func (e *Engine) wakeRun(ctx context.Context, tx pgx.Tx, r run, what, text string) error {
	idle, err := e.idleWaiter(ctx, tx, r)
	if err != nil {
		return err
	}
	if !idle || r.Scheduled {
		return e.MessageTx(ctx, tx, r.Account, r.ID, what, text)
	}
	if err := agenttext.Validate(what + "\n" + text); err != nil {
		return bad("%s", err)
	}
	rk, err := resumeQueueRank(ctx, tx, r, false)
	if err != nil {
		return err
	}
	why, admitReason, err := e.roomToResume(ctx, tx, r, rk.Tier)
	if err != nil {
		return err
	}
	now := e.Now()
	if why == "" {
		if err := e.recordAdmission(ctx, tx, r.ID, r.Host, "wake", admitReason, rk.Reason); err != nil {
			return err
		}
		// Its peak counts again, and no minute shows it yet: it is starting, as a run from the queue is.
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET dequeued_at = $2 WHERE id = $1", r.ID, now); err != nil {
			return err
		}
		return e.MessageTx(ctx, tx, r.Account, r.ID, what, text)
	}
	told, err := e.eventID(ctx, tx, r, "message", ptr(r.Step), nil, what)
	if err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "queued", nil, nil, why); err != nil {
		return err
	}
	prompt := fmt.Sprintf("%s:\n\n%s\n\nDecide what it means for the run, and carry on.", what, text)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, queue_reason = $3, queue_priority_reason = $4,
		resume_queued_at = $5, resume_prompt = $6, resume_event_id = $7, updated_at = $5 WHERE id = $1`,
		r.ID, Queued, why, rk.Reason, now, prompt, told); err != nil {
		return err
	}
	r.Status, r.ResumeQueuedAt = Queued, &now
	return e.refreshActivity(ctx, tx, r)
}

// idleWaiter says whether r has nothing going on: a running run the queue may hold, whose host
// reports its orchestrator idle, no other agent of it at work and nothing on its way to it, and
// none of whose commands waits for the host's full-suite lock.
func (e *Engine) idleWaiter(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	if r.Status != Running || r.Runtime == RuntimeContainer || r.Orchestrator == "" || r.skipsQueue() {
		return false, nil
	}
	var fresh, blocked, pending bool
	var status, observation string
	if err := tx.QueryRow(ctx, idleSnapshot, r.Host, r.Orchestrator, e.Now(), r.WorkspaceID).Scan(&fresh, &status, &blocked, &pending, &observation); err != nil {
		return false, err
	}
	if !fresh || status != "idle" || blocked || pending {
		return false, nil
	}
	var inTestLine bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_minutes m
		WHERE m.host = $1 AND m.waits_for_tests AND m.minute = (SELECT max(minute) FROM host_minutes WHERE host = $1)
		AND m.agent_id IN (SELECT agent_id FROM workflow_run_agents WHERE run_id = $2 UNION SELECT $3))`,
		r.Host, r.ID, r.Orchestrator).Scan(&inTestLine)
	return !inTestLine, err
}

func (e *Engine) wakeWaitersBestEffort(ctx context.Context, account int64, endedRunID, title, status string) {
	if _, err := e.wakeWaiters(ctx, account, endedRunID, title, status); err != nil && ctx.Err() == nil {
		log.Printf("workflow wait notices (run %s): %v", endedRunID, err)
	}
}

func runEndedNotice(endedRunID, title, status string) (what, text string) {
	what = fmt.Sprintf("Run %s ended (%s)", endedRunID, status)
	label := oneLine(title)
	if label != "" {
		text = fmt.Sprintf("Run %s (“%s”), which this run was waiting on, ended with status %s. Any claims it held ended with it. Continue with the current step.",
			endedRunID, label, status)
	} else {
		text = fmt.Sprintf("Run %s, which this run was waiting on, ended with status %s. Any claims it held ended with it. Continue with the current step.",
			endedRunID, status)
	}
	return what, text
}
