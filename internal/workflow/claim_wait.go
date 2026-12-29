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
	"github.com/zachlatta/intelligence/internal/hostclient"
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
		AND `+noticeReachesSQL+`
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
			r.Waits = true // the other run has already ended
			if err := e.messageLocked(ctx, tx, r, what, text); err != nil {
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

const chatRunSQL = `WHERE r.host=$1
		AND ($2=r.orchestrator_id OR $2 IN (` + runMembersSQL + ` SELECT id FROM members))
		AND r.runtime='paseo' AND r.finished_at IS NULL
		AND r.account_id=(SELECT account_id FROM host_keys WHERE host=$1)
		ORDER BY (r.orchestrator_id=$2) DESC,r.created_at DESC LIMIT 1`

// AdmitChat runs before the transcript command is inserted, so the command
// cannot make its own target look busy. Return the run to hold it for, if any.
func (e *Engine) AdmitChat(ctx context.Context, tx pgx.Tx, host, agent string) (string, error) {
	if err := lockQueue(ctx, tx, host); err != nil {
		return "", err
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+chatRunSQL+" FOR UPDATE OF r", host, agent))
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return e.admitChatLocked(ctx, tx, r)
}

func (e *Engine) admitChatLocked(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	if r.quotaHeld() {
		return "", conflict("Orchestrator quota recovery is pending. Send input to the run instead.")
	}
	if r.ResumeQueuedAt != nil {
		return r.ID, nil
	}
	if r.ID == "" {
		return "", nil
	}
	if leaving, err := goingHome(ctx, tx, r); err != nil || leaving {
		return r.ID, err // for the agent at home (carryMessages)
	}
	if !r.Waits {
		return "", nil
	}
	queued, err := e.wakeRun(ctx, tx, r, "", "", hostclient.AgentArgs{})
	if err != nil {
		return "", err
	}
	if queued {
		return r.ID, nil
	}
	if err := e.unstall(ctx, tx, r, "Resumed by a transcript message."); err != nil {
		return "", err
	}
	return "", goesOn(ctx, tx, r.ID)
}

// admitWake takes back an idle run's place or returns its rank and why it must wait.
// The caller holds the host queue lock and the run row.
func (e *Engine) admitWake(ctx context.Context, tx pgx.Tx, r run) (queueRank, string, error) {
	admit, err := e.needsWakeAdmission(ctx, tx, r)
	if err != nil || !admit {
		return queueRank{}, "", err
	}
	rk, err := resumeQueueRank(ctx, tx, r, false)
	if err != nil {
		return rk, "", err
	}
	why, admitReason, yieldSetup, err := e.roomToResume(ctx, tx, r, rk.Tier)
	if err != nil || why != "" {
		return rk, why, err
	}
	if err := e.recordAdmission(ctx, tx, r.ID, r.Host, "wake", admitReason, rk.Reason); err != nil {
		return rk, "", err
	}
	r.yieldSetup = yieldSetup
	if err := e.claimSetupMemory(ctx, tx, r); err != nil {
		return rk, "", err
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET dequeued_at=$2 WHERE id=$1", r.ID, e.Now())
	return rk, "", err
}

// wakeRun returns true when the queue owns delivery from here.
// Keep the prompt separate from delivery options: later messages append to
// it and resumeAnswered adds failed inputs at send time.
func (e *Engine) wakeRun(ctx context.Context, tx pgx.Tx, r run, kind, text string, msg hostclient.AgentArgs) (bool, error) {
	rk, why, err := e.admitWake(ctx, tx, r)
	if err != nil || why == "" {
		return false, err
	}
	now := e.Now()
	var event *int64
	if kind != "" {
		id, err := e.eventID(ctx, tx, r, kind, ptr(r.Step), nil, text)
		if err != nil {
			return false, err
		}
		event = &id
	}
	if err := e.event(ctx, tx, r, "queued", nil, nil, why); err != nil {
		return false, err
	}
	prompt := msg.Text
	msg.Text = ""
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2, queue_reason=$3, queue_priority_reason=$4,
 resume_queued_at=$5, resume_prompt=$6, resume_event_id=$7, resume_options=nullif($8::jsonb - 'agentId', '{}'::jsonb),
 updated_at=$5, error='' WHERE id=$1`, r.ID, Queued, why, rk.Reason, now, prompt, event, msg); err != nil {
		return false, err
	}
	r.Status, r.ResumeQueuedAt = Queued, &now
	return true, e.refreshActivity(ctx, tx, r)
}

// Missing or old evidence counts against capacity, but cannot prove that
// this run kept its place. Only tell a waiter directly when a fresh report
// shows work. Use the wait locked before an end notice or unstall cleared it.
func (e *Engine) needsWakeAdmission(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	if !r.Waits || r.Status != Running && r.Status != Stalled || r.Runtime != RuntimePaseo || r.skipsQueue() || r.Scheduled {
		return false, nil
	}
	if leaving, err := goingHome(ctx, tx, r); err != nil || leaving {
		return false, err // nothing wakes it on the box it leaves
	}
	var busy bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (`+freshOrchestratorSQL+`
 AND o.status IN ('idle','closed','error','running','initializing')
 AND (r.pending_command IS NOT NULL OR r.start_retry_at IS NOT NULL OR r.start_retry_queued OR `+knownWorkSQL+`))
 FROM workflow_runs r CROSS JOIN (SELECT $2::timestamptz AS at) clock WHERE r.id=$1`, r.ID, e.Now()).Scan(&busy)
	return !busy, err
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
