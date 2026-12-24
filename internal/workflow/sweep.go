package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The periodic jobs over V1 runs lock each run's row before they act on it, but not FOR UPDATE:
// a host's report holds every unfinished run of the host FOR KEY SHARE while it is stored
// (fleet.CaptureWorkflowAgents), so on a busy host a job that asked for more would find most runs
// locked most of the time. FOR NO KEY UPDATE passes the report and still excludes every move,
// reply, cancellation and other sweep. It is only for changes that leave a run unfinished: what
// sets finished_at must hold the row FOR UPDATE.

// sweepLock is the row lock of a job that leaves a locked run r for its next pass: whoever holds it
// is changing the run, so there is nothing to catch up on.
const sweepLock = `FOR NO KEY UPDATE OF r SKIP LOCKED`

// sweepLockWait is SweepLockWait's default.
const sweepLockWait = 10 * time.Second

// errRunLocked is a sweep's failure to lock a run that another transaction holds.
var errRunLocked = errors.New("another transaction holds the run's row")

// lockSweptRun is the run that where selects, locked for a change that leaves it unfinished,
// ErrNotFound if none matches. If another transaction holds the row, it waits up to wait (not at
// all when that is zero or less), then fails with errRunLocked.
func lockSweptRun(ctx context.Context, tx pgx.Tx, wait time.Duration, where string, args ...any) (run, error) {
	lock := " FOR NO KEY UPDATE OF r NOWAIT"
	waits := wait >= time.Millisecond // lock_timeout's unit; its 0 is no limit
	if waits {
		lock = " FOR NO KEY UPDATE OF r"
		if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", fmt.Sprint(wait.Milliseconds())); err != nil {
			return run{}, err
		}
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+where+lock, args...))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" { // lock_not_available
		return run{}, errRunLocked
	}
	if err == nil && waits { // the rest of the transaction waits for its locks as usual
		_, err = tx.Exec(ctx, "SET LOCAL lock_timeout TO DEFAULT")
	}
	return r, err
}

// sweepRuns calls one for each run of ids and returns all their failures, each named what. The runs
// that are locked (errRunLocked) get a second call once the rest are done, which may wait for the
// row: up to SweepLockWait in all for this sweep, so runs that stay locked cannot use up the pass.
func (e *Engine) sweepRuns(what string, ids []string, one func(id string, wait time.Duration) error) error {
	var failures []error
	failed := func(id string, err error) {
		if err != nil {
			failures = append(failures, fmt.Errorf("%s %s: %w", what, id, err))
		}
	}
	var locked []string
	for _, id := range ids {
		if err := one(id, 0); errors.Is(err, errRunLocked) {
			locked = append(locked, id)
		} else {
			failed(id, err)
		}
	}
	wait := e.SweepLockWait
	if wait == 0 {
		wait = sweepLockWait
	}
	until := time.Now().Add(wait)
	for _, id := range locked {
		failed(id, one(id, time.Until(until)))
	}
	return errors.Join(failures...)
}
