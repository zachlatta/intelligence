package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The making of saved setups (README, Saved setups) takes room that no run waits for: it is booked, so
// that it starts only on a host that has it to spare, but every admission of a run, its services or its
// try sees the host as if it were not there (freeMem), and ends it when it takes that room (claim).

// A making's row is locked after the pool's lock, never before: a pass has that when it claims, and one that had
// the row and waited for the pool would hold up all placing until Postgres ends one of them. Who has no pool's
// lock takes rows in one statement of its own, or skips those that are taken (YieldBuild, endBuilds).

// LockRunPool takes the lock of the pool that run runID is placed in, for the rest of tx.
func LockRunPool(ctx context.Context, tx pgx.Tx, runID string) error {
	var account int64
	var pool string
	err := tx.QueryRow(ctx, `SELECT account_id, pool FROM run_placements WHERE run_id = $1`, runID).Scan(&account, &pool)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // nothing placed it, so nothing here is of a pool
	}
	if err != nil {
		return err
	}
	return lockPool(ctx, tx, account, pool)
}

// SetupBuildRoom is TryRoom for the making of a saved setup that run runID's start asked for: noRoom also
// while any run waits for the pool or the host.
func SetupBuildRoom(ctx context.Context, tx pgx.Tx, runID string, size Request, services int64, at time.Time) (r BuildRoom, noRoom string, err error) {
	if services < 0 || size.Mem <= 0 || size.CPUs <= 0 {
		return r, "", ErrBadRequest
	}
	var account int64
	var name string
	r.CPUs, r.Mem = size.CPUs, size.Mem
	err = tx.QueryRow(ctx, `SELECT account_id, pool, coalesce(host, '') FROM run_placements WHERE run_id = $1`, runID).
		Scan(&account, &r.Pool, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, "no scheduler placed its run, so nothing says what its host has", nil
	}
	if err != nil {
		return r, "", err
	}
	if err := lockPool(ctx, tx, account, r.Pool); err != nil {
		return r, "", err
	}
	var waiting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_placements p JOIN workflow_runs w ON w.id = p.run_id
			WHERE p.account_id = $1 AND p.pool = $2 AND p.host IS NULL AND w.status = 'queued' AND w.runtime = 'container')
		OR EXISTS (SELECT 1 FROM workflow_runs w WHERE w.host = $3 AND w.status = 'queued')`, account, r.Pool, name).Scan(&waiting); err != nil {
		return r, "", err
	}
	if waiting {
		return r, "a run waits for room", nil
	}
	hosts, err := loadHosts(ctx, tx, account, r.Pool, at)
	if err != nil {
		return r, "", err
	}
	for _, h := range hosts {
		if h.name != name {
			continue
		}
		if need := r.Mem + services; need > h.spareMem() {
			return r, fmt.Sprintf("it needs %s memory, and the host only has %s to spare", gibs(need), gibs(h.spareMem())), nil
		}
		return r, "", nil
	}
	return r, "its host is gone", nil
}

// BuildRoom is what the making of a saved setup takes: the default branch's setup container.
type BuildRoom struct {
	Pool string
	CPUs float64
	Mem  int64
}

// spareMem is freeMem less what the making of a saved setup has booked.
func (h *host) spareMem() int64 {
	free := h.allocMem - h.bookedMem
	if h.measured {
		free = min(free, h.measuredMem-h.startingMem-int64(safetyShare*float64(h.allocMem)))
	}
	return max(free-h.buildMem, 0)
}

// claim ends the making of a saved setup on h when a run takes need bytes that its room is part of. Its host
// hears of it within seconds. The caller holds the pool's lock.
func (h *host) claim(ctx context.Context, tx pgx.Tx, need int64, at time.Time) error {
	if h.buildMem == 0 || need <= h.spareMem() {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE saved_setup_builds SET result = 'yielded', finished_at = $2, error = 'a run needed the room'
		WHERE host = $1 AND finished_at IS NULL`, h.name, at); err != nil {
		return err
	}
	h.buildMem = 0 // measuredBuildMem stays: the minute was measured with it
	return nil
}

// BuildMemory is the memory that the making of saved setups had of what host measured in minute: what they
// used then, by their host's word, and never more than they booked. One that is over counts for as long as
// its container was there when the minute began. One not heard of in a minute used what it last said.
func BuildMemory(ctx context.Context, tx pgx.Tx, host string, minute time.Time) (mem int64, err error) {
	err = tx.QueryRow(ctx, `SELECT coalesce(sum(least(b.mem, u.mem)), 0)::bigint
		FROM saved_setup_builds b CROSS JOIN LATERAL (
			SELECT mem FROM saved_setup_build_minutes WHERE build_id = b.id AND minute <= $2 AND minute > $2::timestamptz - interval '5 minutes'
			ORDER BY minute DESC LIMIT 1) u
		WHERE b.host = $1 AND (b.removed_at IS NULL OR b.removed_at > $2)`, host, minute).Scan(&mem)
	return mem, err
}

// YieldBuild ends the making of a saved setup on host for a V1 run that asks for room there, which books none
// and may take any. One that another transaction has is left to it, or to the next pass (endBuilds): a
// caller holds the host's queue, and must not wait for who may be waiting for that.
func YieldBuild(ctx context.Context, tx pgx.Tx, host string, at time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE saved_setup_builds SET result = 'yielded', finished_at = $2, error = 'a run needed the room'
		WHERE id IN (SELECT id FROM saved_setup_builds WHERE host = $1 AND finished_at IS NULL FOR NO KEY UPDATE SKIP LOCKED)`, host, at)
	return err
}

// endBuilds ends the makings that nobody will report on, and those on a host where a V1 run waits, should
// YieldBuild have missed one.
func (s *Scheduler) endBuilds(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `UPDATE saved_setup_builds b SET finished_at = $1,
			result = CASE WHEN b.expires_at <= $1 THEN 'interrupted' ELSE 'yielded' END,
			error = CASE WHEN b.expires_at <= $1 THEN 'its host did not say how it ended in time' ELSE 'a run needed the room' END
		WHERE b.id IN (SELECT o.id FROM saved_setup_builds o WHERE o.finished_at IS NULL AND (o.expires_at <= $1
			OR EXISTS (SELECT 1 FROM workflow_runs r WHERE r.host = o.host AND r.status = 'queued')) FOR NO KEY UPDATE SKIP LOCKED)`, s.now())
	return err
}
