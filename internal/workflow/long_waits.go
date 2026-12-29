package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// LongQueueWait is how long a run that had begun waits in its host's queue before its bot is told and
// the Workflows page says so.
const LongQueueWait = 30 * time.Minute

// tellLongWaitsMost bounds one pass; the next one takes the rest.
const tellLongWaitsMost = 50

// longWaitsUntold are the runs whose bot is not told yet that they wait long: $1 is LongQueueWait ago.
const longWaitsUntold = ` FROM workflow_run_queue_waits w JOIN workflow_runs r ON r.id = w.run_id
	JOIN bots b ON b.id = r.owner_bot_id AND b.deleted_at IS NULL
	WHERE w.began AND w.waiting_since <= $1 AND (w.told_at IS NULL OR w.told_at < w.waiting_since)`

// TellLongWaits tells the bot that owns a run which had begun, and has waited LongQueueWait in its
// host's queue to go on, why it waits and what the bot can do: once for each wait, however many servers
// look and restart. A run without a bot is only shown (the Workflows page). RunStallWatchdog calls it
// each minute.
func (e *Engine) TellLongWaits(ctx context.Context) error {
	if e.BotProposals == nil {
		return nil // a server without bots leaves it to one that has them
	}
	rows, err := e.p.Query(ctx, `SELECT r.id::text AS run, b.id::text AS bot`+longWaitsUntold+` ORDER BY w.waiting_since, r.id LIMIT $2`, e.Now().Add(-LongQueueWait), tellLongWaitsMost)
	if err != nil {
		return err
	}
	waits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Run, Bot string }])
	if err != nil {
		return err
	}
	var failures []error
	for _, w := range waits {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.tellLongWaitTx(ctx, tx, w.Run, w.Bot) }); err != nil {
			failures = append(failures, fmt.Errorf("tell the bot of run %s that it waits long: %w", w.Run, err))
		}
	}
	return errors.Join(failures...)
}

// tellLongWaitTx tells bot of run id's wait. It locks the bot before the run, as what archives a bot or
// acts on a run for one does, and never waits for the run's row, so that none of them wait for each other.
func (e *Engine) tellLongWaitTx(ctx context.Context, tx pgx.Tx, id, bot string) error {
	var live bool
	err := tx.QueryRow(ctx, `SELECT deleted_at IS NULL FROM bots WHERE id = $1 FOR NO KEY UPDATE`, bot).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !live {
		return nil // archived meanwhile
	}
	if err != nil {
		return err
	}
	// Each lock is a statement of its own: the last one then sees what a pass that held them told, or
	// that the run has left the queue or has another bot.
	r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id = $1 `+sweepLock, id))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	now := e.Now()
	var reason string
	var since time.Time
	err = tx.QueryRow(ctx, `SELECT r.queue_reason, w.waiting_since`+longWaitsUntold+` AND r.id = $2 AND b.id = $3`, now.Add(-LongQueueWait), id, bot).
		Scan(&reason, &since)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// As advice, which answers no goal of the bot's that waits for its owner.
	saved, err := savedWorkNote(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if err := e.BotProposals.TellAdviceTx(ctx, tx, r.Account, bot, "", longWaitText(r, reason, saved, now.Sub(since))); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET queue_wait_told_at = $2 WHERE id = $1`, id, now)
	return err
}

// longWaitText says why r waits. saved is where its work from a burst devbox is (savedWorkNote).
func longWaitText(r run, reason, saved string, waited time.Duration) string {
	if reason == "" {
		reason = "its host has not been checked for room yet"
	}
	work := "; commits that were not pushed stay on " + r.Host + "."
	if saved != "" {
		work = ". " + saved + "."
	}
	return fmt.Sprintf(`Your run %q (%s) had begun, and has now waited %.0f minutes in the queue of %s to go on. Why: %s.

It keeps its place and goes on by itself once there is room. You can let it wait. If the work cannot wait, launch a new run, which may start on another host, then cancel this one with `+
		"`intelligence bot runs cancel --run %s --replaced-by <new run UUID>`"+`%s Only Zach can start it now whatever the load, with Start now on its page.

You are told this once for this wait. This message is from Intelligence: tell Zach only if they have something to decide.`,
		clipRunes(oneLine(r.Title), 200), r.ID, waited.Minutes(), r.Host, reason, r.ID, work)
}
