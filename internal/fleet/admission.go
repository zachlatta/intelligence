package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// AdmissionOverride holds optional per-host workflow queue admission overrides stored in
// host_admission_overrides. Nil fields inherit the server's global default; explicit zero turns
// that limit off for the host.
type AdmissionOverride struct {
	MaxConcurrentRuns   *int      `json:"maxConcurrentRuns,omitempty"`
	CPUPct              *float64  `json:"cpuPct,omitempty"`
	MemPct              *float64  `json:"memPct,omitempty"`
	MemPeakPct          *float64  `json:"memPeakPct,omitempty"`
	LoadPerCPU          *float64  `json:"loadPerCpu,omitempty"`
	ReservedMemoryBytes *int64    `json:"reservedMemoryBytes,omitempty"`
	ReservedCPUs        *float64  `json:"reservedCpus,omitempty"`
	MinDiskFreeBytes    *int64    `json:"minDiskFreeBytes,omitempty"`
	Note                string    `json:"note,omitempty"`
	UpdatedAt           time.Time `json:"updatedAt,omitempty"`
}

// IsEmpty reports whether no override fields or note are set.
func (o AdmissionOverride) IsEmpty() bool {
	return o.MaxConcurrentRuns == nil &&
		o.CPUPct == nil &&
		o.MemPct == nil &&
		o.MemPeakPct == nil &&
		o.LoadPerCPU == nil &&
		o.ReservedMemoryBytes == nil &&
		o.ReservedCPUs == nil &&
		o.MinDiskFreeBytes == nil &&
		strings.TrimSpace(o.Note) == ""
}

// Summary returns a compact single-line description of the active overrides for display and logs.
func (o AdmissionOverride) Summary() string {
	var parts []string
	if o.MaxConcurrentRuns != nil {
		if *o.MaxConcurrentRuns == 0 {
			parts = append(parts, "max runs off")
		} else {
			parts = append(parts, fmt.Sprintf("max %d runs", *o.MaxConcurrentRuns))
		}
	}
	if o.CPUPct != nil {
		if *o.CPUPct == 0 {
			parts = append(parts, "CPU off")
		} else {
			parts = append(parts, fmt.Sprintf("CPU %.0f%%", *o.CPUPct))
		}
	}
	if o.MemPct != nil {
		if *o.MemPct == 0 {
			parts = append(parts, "mem off")
		} else {
			parts = append(parts, fmt.Sprintf("mem %.0f%%", *o.MemPct))
		}
	}
	if o.MemPeakPct != nil {
		if *o.MemPeakPct == 0 {
			parts = append(parts, "peak mem off")
		} else {
			parts = append(parts, fmt.Sprintf("peak mem %.0f%%", *o.MemPeakPct))
		}
	}
	if o.LoadPerCPU != nil {
		if *o.LoadPerCPU == 0 {
			parts = append(parts, "load off")
		} else {
			parts = append(parts, fmt.Sprintf("load %.2f/CPU", *o.LoadPerCPU))
		}
	}
	if o.ReservedMemoryBytes != nil && *o.ReservedMemoryBytes > 0 {
		parts = append(parts, fmt.Sprintf("reserve %.1f GiB RAM", float64(*o.ReservedMemoryBytes)/(1<<30)))
	}
	if o.ReservedCPUs != nil && *o.ReservedCPUs > 0 {
		parts = append(parts, fmt.Sprintf("reserve %.1f CPUs", *o.ReservedCPUs))
	}
	if o.MinDiskFreeBytes != nil {
		if *o.MinDiskFreeBytes == 0 {
			parts = append(parts, "min disk off")
		} else {
			parts = append(parts, "min disk "+strings.TrimSuffix(fmt.Sprintf("%.1f", float64(*o.MinDiskFreeBytes)/(1<<30)), ".0")+" GiB")
		}
	}
	return strings.Join(parts, " · ")
}

// LogSummary returns a key=value summary for structured admission logs.
func (o AdmissionOverride) LogSummary() string {
	var parts []string
	if o.MaxConcurrentRuns != nil {
		parts = append(parts, fmt.Sprintf("max_runs=%d", *o.MaxConcurrentRuns))
	}
	if o.CPUPct != nil {
		parts = append(parts, fmt.Sprintf("cpu=%.0f%%", *o.CPUPct))
	}
	if o.MemPct != nil {
		parts = append(parts, fmt.Sprintf("mem=%.0f%%", *o.MemPct))
	}
	if o.MemPeakPct != nil {
		parts = append(parts, fmt.Sprintf("mem_peak=%.0f%%", *o.MemPeakPct))
	}
	if o.LoadPerCPU != nil {
		parts = append(parts, fmt.Sprintf("load=%.2f", *o.LoadPerCPU))
	}
	if o.ReservedMemoryBytes != nil {
		parts = append(parts, fmt.Sprintf("reserve_mem=%.1fGiB", float64(*o.ReservedMemoryBytes)/(1<<30)))
	}
	if o.ReservedCPUs != nil {
		parts = append(parts, fmt.Sprintf("reserve_cpus=%.1f", *o.ReservedCPUs))
	}
	if o.MinDiskFreeBytes != nil {
		parts = append(parts, fmt.Sprintf("min_disk=%sGiB", strings.TrimSuffix(fmt.Sprintf("%.1f", float64(*o.MinDiskFreeBytes)/(1<<30)), ".0")))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

// SetAdmissionOverride upserts (or deletes when empty) host's admission override row.
func (r *Registry) SetAdmissionOverride(ctx context.Context, host string, ov AdmissionOverride) error {
	ov.Note = strings.TrimSpace(ov.Note)
	if ov.IsEmpty() {
		return r.ClearAdmissionOverride(ctx, host)
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		before, err := lockAdmissionOverride(ctx, tx, host)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO host_admission_overrides (
				host, max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu,
				reserved_memory_bytes, reserved_cpus, min_disk_free_bytes, note, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
			ON CONFLICT (host) DO UPDATE SET
				max_concurrent_runs = EXCLUDED.max_concurrent_runs,
				cpu_pct = EXCLUDED.cpu_pct,
				mem_pct = EXCLUDED.mem_pct,
				mem_peak_pct = EXCLUDED.mem_peak_pct,
				load_per_cpu = EXCLUDED.load_per_cpu,
				reserved_memory_bytes = EXCLUDED.reserved_memory_bytes,
				reserved_cpus = EXCLUDED.reserved_cpus,
				min_disk_free_bytes = EXCLUDED.min_disk_free_bytes,
				note = EXCLUDED.note,
				updated_at = now()`,
			host, ov.MaxConcurrentRuns, ov.CPUPct, ov.MemPct, ov.MemPeakPct, ov.LoadPerCPU,
			ov.ReservedMemoryBytes, ov.ReservedCPUs, ov.MinDiskFreeBytes, ov.Note); err != nil {
			return err
		}
		acctID, err := hostAccountIDTx(ctx, tx, host)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			AccountID:  acctID,
			Action:     "host.admission_update",
			ObjectType: "host",
			ObjectID:   host,
			Summary:    admissionChange(host, before, ov),
		})
	})
}

// ClearAdmissionOverride removes any admission override row for host.
func (r *Registry) ClearAdmissionOverride(ctx context.Context, host string) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		before, err := lockAdmissionOverride(ctx, tx, host)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM host_admission_overrides WHERE host = $1", host)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		acctID, err := hostAccountIDTx(ctx, tx, host)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			AccountID:     acctID,
			Action:        "host.admission_clear",
			ObjectType:    "host",
			ObjectID:      host,
			Summary:       admissionChange(host, before, AdmissionOverride{}),
			DeletedCounts: map[string]int64{"host_admission_overrides": tag.RowsAffected()},
		})
	})
}

// lockAdmissionOverride is host's admission override row, locked, or an empty one with none.
func lockAdmissionOverride(ctx context.Context, tx pgx.Tx, host string) (AdmissionOverride, error) {
	var o AdmissionOverride
	err := tx.QueryRow(ctx, `SELECT max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu, reserved_memory_bytes, reserved_cpus,
			min_disk_free_bytes, note FROM host_admission_overrides WHERE host = $1 FOR UPDATE`, host).
		Scan(&o.MaxConcurrentRuns, &o.CPUPct, &o.MemPct, &o.MemPeakPct, &o.LoadPerCPU, &o.ReservedMemoryBytes, &o.ReservedCPUs, &o.MinDiskFreeBytes, &o.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdmissionOverride{}, nil
	}
	return o, err
}

// admissionChange is the audit summary of host's work limits going from before to after; the note
// is only ever named.
func admissionChange(host string, before, after AdmissionOverride) map[string]any {
	limits := func(o AdmissionOverride) map[string]any {
		return map[string]any{
			"max_concurrent_runs": o.MaxConcurrentRuns, "cpu_pct": o.CPUPct, "mem_pct": o.MemPct, "mem_peak_pct": o.MemPeakPct, "load_per_cpu": o.LoadPerCPU,
			"reserved_memory_bytes": o.ReservedMemoryBytes, "reserved_cpus": o.ReservedCPUs, "min_disk_free_bytes": o.MinDiskFreeBytes,
		}
	}
	return map[string]any{"host": host, "before": limits(before), "after": limits(after), "changed_fields": audit.ChangedFields(before, after, "updatedAt")}
}
