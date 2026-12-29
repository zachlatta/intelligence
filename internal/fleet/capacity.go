package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/capacity"
)

// RecordCapacity stores a host's capacity frame: on its row, and its GPUs (replaced whole) in
// host_gpus. An enrolling host is ready once it arrives. It changes nothing V1's queue reads.
func (r *Registry) RecordCapacity(ctx context.Context, host string, rep capacity.Report, at time.Time) error {
	if err := rep.Validate(); err != nil {
		return fmt.Errorf("capacity: %w", err)
	}
	pool := rep.Pool
	if pool == "" {
		pool = capacity.DefaultPool
	}
	labels, err := json.Marshal(nonNilLabels(rep.Labels))
	if err != nil {
		return err
	}
	reserved, err := json.Marshal(rep.SystemReserved)
	if err != nil {
		return err
	}
	var slots *int
	if rep.Slots > 0 {
		slots = &rep.Slots
	}
	runtimes := rep.Runtimes
	if runtimes == nil {
		runtimes = []string{}
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE hosts SET arch = $2, cpus = $3, mem_total = $4, disk_of = $5, disk_total = $6,
			disk_free = $7, docker_version = $8, runtimes = $9, gpu_error = $10, pool = $11, labels = $12, run_slots = $13,
			system_reserved = $14, capacity_at = $15,
			runtime = CASE
				WHEN $16::boolean IS TRUE AND runtime = 'paseo' THEN 'both'
				WHEN $16::boolean IS FALSE AND runtime = 'both' THEN 'paseo'
				ELSE runtime
			END,
			lifecycle = CASE WHEN lifecycle = 'enrolling' THEN 'ready' ELSE lifecycle END
			WHERE name = $1`,
			host, rep.Arch, rep.CPUs, int64(rep.MemTotal), rep.DiskOf, int64(rep.DiskTotal), int64(rep.DiskFree),
			rep.DockerVersion, runtimes, rep.GPUError, pool, labels, slots, reserved, at, rep.Runner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("capacity for unknown host %q", host)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM host_gpus WHERE host = $1`, host); err != nil {
			return err
		}
		for _, g := range rep.GPUs {
			if _, err := tx.Exec(ctx, `INSERT INTO host_gpus (host, uuid, idx, model, vram_bytes, mig, seen_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, host, g.UUID, g.Index, g.Model, int64(g.VRAMBytes), g.MIG, at); err != nil {
				return err
			}
		}
		return nil
	})
}

func nonNilLabels(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
