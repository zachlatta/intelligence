package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// V2 Grimm sessions on containers (grimm_sessions.runtime 'container'). A session's manager and
// workers share one container, which waits in the session's pool and is placed like a container
// run, ahead of the runs (a person is waiting on it). It holds its room while the session is
// active. A session whose host is lost is placed again on another host of the pool, on the next
// container generation, however many hosts it loses: it does not fail. V1 (paseo) sessions are
// never touched.

// sessionHoldsRoom is the SQL condition for a session (s) whose placement holds its host's room.
const sessionHoldsRoom = `s.status = 'active' AND s.runtime = 'container'`

// SessionPlacement is a container session the scheduler just put on a host, as LaunchSession sees
// it: start the session's container at Generation there.
type SessionPlacement struct {
	SessionID  string
	AccountID  int64
	Pool       string
	Host       string
	CPUs       float64
	Mem, Disk  int64
	GPUs       []string // host_gpus.uuid
	Generation int
	// LostHost is the host the session was on before it was lost; "" for a first placement.
	LostHost string
}

// EnqueueSession asks the scheduler to place container session sessionID, which waits in req's
// pool from at until a pass finds it a host. It refuses a session no host of the pool could take
// however idle (ErrNoEligibleHost) and one not on the container runtime (ErrNotContainer).
func EnqueueSession(ctx context.Context, tx pgx.Tx, sessionID string, req Request, at time.Time) error {
	req, err := req.withDefaults()
	if err != nil {
		return err
	}
	var account int64
	var runtime string
	err = tx.QueryRow(ctx, `SELECT account_id, runtime FROM grimm_sessions WHERE id = $1 FOR UPDATE`, sessionID).Scan(&account, &runtime)
	if err != nil {
		return err
	}
	if runtime != "container" {
		return ErrNotContainer
	}
	if err := checkEligible(ctx, tx, account, req, at); err != nil {
		return err
	}
	labels, err := json.Marshal(req.Labels)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO grimm_session_placements (session_id, account_id, pool, affinity, req_cpus, req_mem, req_disk,
		gpus, gpu_min_vram, gpu_model, labels, arch, oci_runtime, queued_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (session_id) DO UPDATE SET pool = $3, affinity = $4, req_cpus = $5, req_mem = $6, req_disk = $7, gpus = $8,
			gpu_min_vram = $9, gpu_model = $10, labels = $11, arch = $12, oci_runtime = $13, queued_at = $14,
			host = NULL, gpu_uuids = '{}', queue_reason = ''`,
		sessionID, account, req.Pool, req.Host, req.CPUs, req.Mem, req.Disk, req.GPUs, req.GPUMinVRAM, req.GPUModel, labels,
		req.Arch, req.OCIRuntime, at); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE grimm_sessions SET host = '', pool = $2 WHERE id = $1`, sessionID, req.Pool)
	return err
}

// waitingSessions are account's container sessions of pool waiting for a host, oldest first.
func waitingSessions(ctx context.Context, tx pgx.Tx, account int64, pool string) ([]waiting, error) {
	rows, err := tx.Query(ctx, `SELECT p.session_id::text, s.title, p.affinity, p.req_cpus, p.req_mem, p.req_disk,
			p.gpus, p.gpu_min_vram, p.gpu_model, p.labels, p.arch, p.oci_runtime, p.lost_host, p.placed_at IS NOT NULL, p.queue_reason
		FROM grimm_session_placements p JOIN grimm_sessions s ON s.id = p.session_id
		WHERE p.account_id = $1 AND p.pool = $2 AND p.host IS NULL AND `+sessionHoldsRoom+`
		ORDER BY (p.lost_host <> '') DESC, p.queued_at, p.session_id
		FOR UPDATE OF p, s`, account, pool)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (waiting, error) {
		w := waiting{session: true}
		var labels []byte
		err := row.Scan(&w.id, &w.title, &w.req.Host, &w.req.CPUs, &w.req.Mem, &w.req.Disk, &w.req.GPUs,
			&w.req.GPUMinVRAM, &w.req.GPUModel, &labels, &w.req.Arch, &w.req.OCIRuntime, &w.lostHost, &w.rescheduled, &w.reason)
		if err == nil {
			err = json.Unmarshal(labels, &w.req.Labels)
		}
		w.req.Pool = pool
		return w, err
	})
}

// placeSession puts a waiting session on its host, on the next container generation, and launches it.
func (s *Scheduler) placeSession(ctx context.Context, tx pgx.Tx, now time.Time, p SessionPlacement, cands []Candidate, w Weights) error {
	gpus := p.GPUs
	if gpus == nil {
		gpus = []string{}
	}
	if err := tx.QueryRow(ctx, `UPDATE grimm_session_placements SET host = $2, gpu_uuids = $3, queue_reason = '',
			generation = CASE WHEN placed_at IS NULL THEN 0 ELSE generation + 1 END, placed_at = $4
		WHERE session_id = $1 RETURNING generation`, p.SessionID, p.Host, gpus, now).Scan(&p.Generation); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET host = $2, pool = $3 WHERE id = $1`, p.SessionID, p.Host, p.Pool); err != nil {
		return err
	}
	reason := fmt.Sprintf("best of %d eligible hosts", eligibleCount(cands))
	if p.LostHost != "" {
		reason = fmt.Sprintf("placed again after %s was lost; %s", p.LostHost, reason)
	}
	if err := decide(ctx, tx, now, p.AccountID, subject{session: p.SessionID}, p.Pool, "placed", p.Host, reason, cands, w); err != nil {
		return err
	}
	if s.LaunchSession != nil {
		if err := s.LaunchSession(ctx, tx, p); err != nil {
			return &launchError{run: "session " + p.SessionID, err: err}
		}
	}
	return nil
}

// reapLostSessions takes back every active container session placed on a host that is gone (as
// reapLost judges it) and has it wait in its pool again, ahead of the others.
func (s *Scheduler) reapLostSessions(ctx context.Context, tx pgx.Tx, now, cutoff time.Time) error {
	rows, err := tx.Query(ctx, `SELECT p.session_id::text, p.account_id, p.pool, p.host
		FROM grimm_session_placements p
		JOIN grimm_sessions s ON s.id = p.session_id
		LEFT JOIN hosts h ON h.name = p.host
		WHERE p.host IS NOT NULL AND `+sessionHoldsRoom+` AND `+hostGone+`
		ORDER BY p.session_id
		FOR UPDATE OF p, s`, cutoff)
	if err != nil {
		return err
	}
	type gone struct {
		id, pool, host string
		account        int64
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (gone, error) {
		var g gone
		return g, row.Scan(&g.id, &g.account, &g.pool, &g.host)
	})
	if err != nil {
		return err
	}
	for _, g := range list {
		if _, err := tx.Exec(ctx, `UPDATE run_credentials SET revoked_at = $2, revoke_reason = 'host_lost'
			WHERE grimm_session_id = $1 AND revoked_at IS NULL`, g.id, now); err != nil {
			return err
		}
		why := fmt.Sprintf("host %s was lost (no stream for %s): placing the session again on another host of pool %q", g.host, s.lostAfter(), g.pool)
		if _, err := tx.Exec(ctx, `UPDATE grimm_session_placements SET host = NULL, gpu_uuids = '{}', losses = losses + 1, lost_host = $2,
			queued_at = $3, queue_reason = '' WHERE session_id = $1`, g.id, g.host, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET host = '' WHERE id = $1`, g.id); err != nil {
			return err
		}
		if err := decide(ctx, tx, now, g.account, subject{session: g.id}, g.pool, "lost", g.host, why, nil, s.weights()); err != nil {
			return err
		}
		s.logf("scheduler: session %s: %s", g.id, why)
	}
	return nil
}
