package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// AdmissionOverride holds optional per-host workflow queue admission overrides, as hosts.limits
// keeps them ({}: none). Nil fields inherit the server's global default; explicit zero turns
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

// SetAdmissionOverride sets host's admission override, or clears it when ov is empty. ErrUnknownHost: the host has never connected.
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
		limits, err := json.Marshal(ov)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE hosts SET limits = $2::jsonb || jsonb_build_object('updatedAt', now()) WHERE name = $1`, host, limits)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrUnknownHost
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

// ClearAdmissionOverride clears host's admission override, if it has one.
func (r *Registry) ClearAdmissionOverride(ctx context.Context, host string) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		before, err := lockAdmissionOverride(ctx, tx, host)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE hosts SET limits = '{}' WHERE name = $1 AND limits <> '{}'", host)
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
			DeletedCounts: map[string]int64{"host_admission_overrides": tag.RowsAffected()}, // the name that every record of a clearing has
		})
	})
}

// lockAdmissionOverride is host's admission override, its row locked, or an empty one with none.
func lockAdmissionOverride(ctx context.Context, tx pgx.Tx, host string) (AdmissionOverride, error) {
	var o AdmissionOverride
	err := tx.QueryRow(ctx, `SELECT limits FROM hosts WHERE name = $1 FOR NO KEY UPDATE`, host).Scan(&o)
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
