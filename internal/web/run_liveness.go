package web

import (
	"errors"
	"log"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// cpuBusyRate is the CPU rate (CPUs) at or above which a run container is working: 2% of one
// core. The container watchdog reads the last time a sample reached it (run_liveness_at).
const cpuBusyRate = 0.02

var errUsageContainer = errors.New("the sample is not from the run's current container: report its phase first")

// reportRunContainerUsage is POST /api/v2/runs/{id}/container/usage {"container_id", "generation",
// "running", "cpu_usage_usec"}: the host's minute sample of the run container's cgroup CPU time.
// The run must be a container run placed on the calling host, and the sample from the container
// and generation its newest phase report named (409 otherwise). It answers {"run_id",
// "cpu_rate", "busy"}: the rate in CPUs since the previous sample of the same container (null for
// the first, after a restart, or while it is not running) and whether it reached 2% of a core. With "daemon_restarts"
// (and "daemon_gone") higher than before, the agents in the container ended: Engine.ContainerAgentsRestarted.
func (a *app) reportRunContainerUsage(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID  string `json:"container_id"`
			Generation   int    `json:"generation"`
			Running      bool   `json:"running"`
			CPUUsageUsec int64  `json:"cpu_usage_usec"`

			DaemonRestarts int  `json:"daemon_restarts"`
			DaemonGone     bool `json:"daemon_gone"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !validContainerID(in.ContainerID) || in.Generation < 0 || in.CPUUsageUsec < 0 || in.DaemonRestarts < 0 || in.DaemonRestarts > 1000 {
			workflowMessage(w, http.StatusBadRequest, "want a container_id, a generation and a cpu_usage_usec of at least 0")
			return
		}
		runID := r.PathValue("id")
		now := a.now()
		var rate *float64
		busy, restarted := false, false
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			var gen int
			var id, container string
			var prev *int64
			var prevAt *time.Time
			var restarts int
			var gone bool
			err := tx.QueryRow(r.Context(), `SELECT id::text, generation, container_id, (state ->> 'cpu_usage_usec')::bigint, cpu_sampled_at,
					coalesce((state ->> 'daemon_restarts')::int, 0), coalesce((state ->> 'daemon_gone')::boolean, false)
				FROM containers WHERE run_id = $1 AND current AND removed_at IS NULL FOR UPDATE`, runID).Scan(&id, &gen, &container, &prev, &prevAt, &restarts, &gone)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return errUsageContainer
			case err != nil:
				return err
			case in.Generation < gen:
				return runcreds.ErrStaleGeneration
			case in.Generation != gen || in.ContainerID != container:
				return errUsageContainer
			}
			var usage *int64
			if in.Running {
				usage = &in.CPUUsageUsec
				if prev != nil && prevAt != nil && in.CPUUsageUsec >= *prev && now.After(*prevAt) {
					v := float64(in.CPUUsageUsec-*prev) / 1e6 / now.Sub(*prevAt).Seconds()
					v = math.Round(v*1e6) / 1e6
					rate, busy = &v, v >= cpuBusyRate
				}
			}
			restarted = in.DaemonRestarts > restarts || in.DaemonGone && !gone
			_, err = tx.Exec(r.Context(), `UPDATE containers SET cpu_sampled_at = $3, cpu_rate = $4, running = $5, cpu_busy_at = CASE WHEN $6 THEN $3 ELSE cpu_busy_at END,
				state = jsonb_strip_nulls(state || jsonb_build_object('cpu_usage_usec', $2::bigint, 'daemon_restarts', nullif($7::int, 0), 'daemon_gone', nullif($8::boolean, false)))
				WHERE id = $1::uuid`,
				id, usage, now, rate, in.Running, busy, max(in.DaemonRestarts, restarts), in.DaemonGone || gone)
			return err
		})
		if errors.Is(err, errUsageContainer) {
			workflowMessage(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if restarted { // after the sample, which locks the container and not the run
			if err := a.wf.ContainerAgentsRestarted(r.Context(), acct.ID, runID, in.DaemonRestarts, in.DaemonGone); err != nil {
				log.Printf("run %s: recording that its agent service was started again: %v", runID, err)
			}
		}
		writeJSON(w, map[string]any{"run_id": runID, "cpu_rate": rate, "busy": busy})
	}
}
