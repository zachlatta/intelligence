package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// TryRoom is what an environment try of container run runID takes on the run's host: a container
// of the tried commit's size, with services memory beside it. noRoom is why the host cannot take both
// now, "" when it can. The caller books the try in the same transaction, which holds the pool's lock
// from here on, with its containers row (loadHosts counts the running ones).
func TryRoom(ctx context.Context, tx pgx.Tx, runID string, size Request, services int64, at time.Time) (cpus float64, own int64, noRoom string, err error) {
	if services < 0 || size.Mem <= 0 || size.CPUs <= 0 {
		return 0, 0, "", ErrBadRequest
	}
	var account int64
	var pool, name string
	cpus, own = size.CPUs, size.Mem
	err = tx.QueryRow(ctx, `SELECT account_id, pool, coalesce(host, '') FROM run_placements WHERE run_id = $1`, runID).
		Scan(&account, &pool, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return cpus, own, "", nil // a run no scheduler placed: nothing is booked for it
	}
	if err != nil {
		return 0, 0, "", err
	}
	if err := lockPool(ctx, tx, account, pool); err != nil {
		return 0, 0, "", err
	}
	hosts, err := loadHosts(ctx, tx, account, pool, at)
	if err != nil {
		return 0, 0, "", err
	}
	for _, h := range hosts {
		if h.name != name {
			continue
		}
		need := own + services
		if need > h.freeMem() {
			return cpus, own, fmt.Sprintf("a try needs %s memory, and this run's host only has %s free", gibs(need), gibs(h.freeMem())), nil
		}
		if err := h.claim(ctx, tx, need, at); err != nil {
			return 0, 0, "", err
		}
	}
	return cpus, own, "", nil
}

// endTries ends the environment tries nobody will report on: past their time, or of a run that
// ended or whose container is no longer the one that asked. It frees what they booked.
func (s *Scheduler) endTries(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `UPDATE containers t SET status = 'interrupted', finished_at = $1, updated_at = $1,
			detail = CASE WHEN t.expires_at <= $1 THEN 'its host did not say how it ended in time' ELSE 'the run ended, or its container was replaced, first' END
		FROM workflow_runs r LEFT JOIN containers c ON c.run_id = r.id AND c.current
		WHERE r.id = t.run_id AND t.kind IN ('try', 'gate', 'land') AND t.finished_at IS NULL
		  AND (t.expires_at <= $1 OR r.status IN ('failed', 'canceled', 'succeeded') OR r.host <> t.host
		       OR c.container_id <> t.container_id OR c.removed_at IS NOT NULL)`, s.now())
	return err
}
