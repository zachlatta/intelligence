package devbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// MaxReasonLen is the longest reason, in characters, a person may give for a box.
const MaxReasonLen = 140

var (
	// ErrInvalidReason is returned for a typed reason over MaxReasonLen.
	ErrInvalidReason = fmt.Errorf("the reason is too long: use at most %d characters", MaxReasonLen)
	// ErrReasonRequired is returned for a proposal by hand with no reason, while nothing waits for a box
	// and no machine is known to be full.
	ErrReasonRequired = errors.New("nothing is waiting that a box could take and no machine is known to be full: " +
		"add a short reason, such as a test or big work planned")
)

// normalizeReason makes a typed reason, which is untrusted, safe to quote inside one sentence: one
// line, no control or invisible characters, no double quote that could end the quotation, no full
// stop at the end. A reason of nothing else is none. Pages still escape it.
func normalizeReason(s string) (string, error) {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '"':
			return '\''
		case r == utf8.RuneError, unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(strings.Join(strings.Fields(s), " "), " .")
	if utf8.RuneCountInString(s) > MaxReasonLen {
		return "", ErrInvalidReason
	}
	return s, nil
}

// requestReason is the proposal's trigger_reason, one sentence: who asked and why (by hand), what
// waits for a box, and how full each of the account's machines is. It is ErrReasonRequired for a
// request by hand that has none of the three.
func (d *Detector) requestReason(ctx context.Context, q queryRunner, accountID int64, queued []queuedCandidate, now time.Time, hand *byHand) (string, error) {
	machines, full, err := d.machinesNow(ctx, q, accountID, now)
	if err != nil {
		return "", err
	}
	why := cmp.Or(formatTriggerReason(queued, now), "nothing waiting that a box could take")
	if hand != nil {
		if hand.reason == "" && len(queued) == 0 && !full {
			return "", ErrReasonRequired
		}
		by := "Proposed by " + cmp.Or(hand.by, "hand")
		if hand.reason != "" {
			by += ` for "` + hand.reason + `"`
		}
		why = by + " with " + why
	}
	if len(machines) > 0 {
		why += ", while " + sentenceList(machines)
	}
	return why + ".", nil
}

// machinesNow says how full each of the account's own machines was in its newest complete minute
// (fleet.CompleteMinute: a failed reading is no reading) and how old that is, and whether any is
// full: at a CPU, memory or load limit at which the workflow queue holds runs back. A reading older
// than the queue's Fresh, or none, is unknown, never full.
func (d *Detector) machinesNow(ctx context.Context, q queryRunner, accountID int64, now time.Time) (machines []string, anyFull bool, err error) {
	l := workflow.DefaultLimits()
	if d.QueueLimits != nil {
		l = *d.QueueLimits
	}
	rows, err := q.Query(ctx, `SELECT k.host, m.minute, m.cpu_avg_pct,
			100 * (1 - m.mem_available_min::double precision / nullif(m.mem_total, 0)), m.load1::double precision / nullif(m.cpus, 0),
			coalesce((h.limits->>'cpuPct')::float8, $2), coalesce((h.limits->>'memPct')::float8, $3), coalesce((h.limits->>'loadPerCpu')::float8, $4),
			m.minute IS NULL AND EXISTS (SELECT 1 FROM host_minutes WHERE host = k.host)
		FROM host_keys k
		LEFT JOIN hosts h ON h.name = k.host
		LEFT JOIN LATERAL (SELECT * FROM host_minutes WHERE host = k.host AND `+fleet.CompleteMinute+` ORDER BY minute DESC LIMIT 1) m ON true
		WHERE k.account_id = $1 AND NOT coalesce(h.ephemeral, false) AND h.archived_at IS NULL
		ORDER BY k.host`, accountID, l.CPUPct, l.MemPct, l.LoadPerCPU)
	if err != nil {
		return nil, false, err
	}
	machines, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var host string
		var minute *time.Time
		var cpu, mem, load *float64
		var cpuMax, memMax, loadMax float64
		var incomplete bool
		if err := row.Scan(&host, &minute, &cpu, &mem, &load, &cpuMax, &memMax, &loadMax, &incomplete); err != nil {
			return "", err
		}
		if incomplete {
			return host + " was unknown (no complete reading)", nil
		}
		if minute == nil {
			return host + " was unknown (no reading)", nil
		}
		age := now.Sub(*minute)
		if age > l.Fresh {
			return fmt.Sprintf("%s was unknown (last read %s earlier)", host, ageText(age)), nil
		}
		at := func(v *float64, limit float64) bool { return v != nil && limit > 0 && *v >= limit }
		var parts []string
		if mem != nil {
			parts = append(parts, fmt.Sprintf("%.0f%% memory", *mem))
		}
		if cpu != nil {
			parts = append(parts, fmt.Sprintf("%.0f%% CPU", *cpu))
		}
		if at(load, loadMax) {
			parts = append(parts, fmt.Sprintf("load %.1f per CPU", *load))
		}
		state := "at"
		if at(mem, memMax) || at(cpu, cpuMax) || at(load, loadMax) {
			state, anyFull = "full at", true
		}
		return fmt.Sprintf("%s was %s %s (read %s earlier)", host, state, sentenceList(parts), ageText(age)), nil
	})
	return machines, anyFull, err
}

// ageText is a reading's age in its largest whole unit: 3m, 5h, 2d.
func ageText(age time.Duration) string {
	switch {
	case age < time.Minute:
		return "under 1m"
	case age < time.Hour:
		return fmt.Sprintf("%dm", int(age.Minutes()))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh", int(age.Hours()))
	}
	return fmt.Sprintf("%dd", int(age.Hours()/24))
}

func sentenceList(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	last := len(items) - 1
	return strings.Join(items[:last], ", ") + " and " + items[last]
}
