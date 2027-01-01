package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zachlatta/intelligence/internal/capacity"
)

// RecordCapacity stores a host's capacity frame on its row, its GPUs (replaced whole) too. An
// enrolling host is ready once it arrives. It changes nothing V1's queue reads.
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
	gpus, err := json.Marshal(nonNil(rep.GPUs))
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
	tag, err := r.p.Exec(ctx, `UPDATE hosts SET arch = $2, cpus = $3, mem_total = $4, disk_of = $5, disk_total = $6,
		disk_free = $7, docker_version = $8, runtimes = $9, gpu_error = $10, pool = $11, labels = $12, run_slots = $13,
		system_reserved = $14, capacity_at = $15, gpus = $17,
		runtime = CASE
			WHEN $16::boolean IS TRUE AND runtime = 'paseo' THEN 'both'
			WHEN $16::boolean IS FALSE AND runtime = 'both' THEN 'paseo'
			ELSE runtime
		END,
		lifecycle = CASE WHEN lifecycle = 'enrolling' THEN 'ready' ELSE lifecycle END
		WHERE name = $1`,
		host, rep.Arch, rep.CPUs, int64(rep.MemTotal), rep.DiskOf, int64(rep.DiskTotal), int64(rep.DiskFree),
		rep.DockerVersion, runtimes, rep.GPUError, pool, labels, slots, reserved, at, rep.Runner, gpus)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("capacity for unknown host %q", host)
	}
	return nil
}

func nonNilLabels(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
