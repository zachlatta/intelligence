package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// DefaultDevboxMinLifetime is the floor for how much remaining lifetime (hard_expires_at
	// minus the wipe budget) an ephemeral devbox must have before the queue re-homes or starts
	// a run on it.
	DefaultDevboxMinLifetime = 2 * time.Hour

	// devboxDefaultWipeBudget and devboxRobotWipeBudget mirror devbox.DefaultWipeTimeout (120 s)
	// and devbox.DefaultRobotWipeTimeout (20 m) without creating a package cycle.
	devboxDefaultWipeBudget = 120 * time.Second
	devboxRobotWipeBudget   = 20 * time.Minute
)

// DevboxHardEndLessUploadSQL is a devbox_instances row's hard end, less the time its last session upload may
// need before the wipe: what DevboxTeardownAt counts back from.
const DevboxHardEndLessUploadSQL = `hard_expires_at - make_interval(mins => final_upload_lead_min)`

// DevboxWipeBudget returns the teardown wipe budget for a devbox provider.
func DevboxWipeBudget(provider string) time.Duration {
	if provider == "hetzner_auction" {
		return devboxRobotWipeBudget
	}
	return devboxDefaultWipeBudget
}

// DevboxTeardownAt returns when a devbox's hard-cap teardown begins: its provider's wipe budget before
// hardExpiresAt, which is hard_expires_at less final_upload_lead_min.
func DevboxTeardownAt(provider string, hardExpiresAt time.Time) time.Time {
	return hardExpiresAt.Add(-DevboxWipeBudget(provider))
}

// workflowTypicalDuration returns the required remaining devbox lifetime for workflowID: the p75
// duration of that workflow's succeeded runs over the last 30 days, floored at
// DefaultDevboxMinLifetime.
func workflowTypicalDuration(ctx context.Context, tx pgx.Tx, account int64, workflowID string, now time.Time) (time.Duration, error) {
	const minLife = DefaultDevboxMinLifetime
	if workflowID == "" {
		return minLife, nil
	}
	var p75Sec *float64
	err := tx.QueryRow(ctx, `SELECT percentile_cont(0.75) WITHIN GROUP (
			ORDER BY EXTRACT(EPOCH FROM (finished_at - coalesce(launched_at, created_at)))
		)
		FROM workflow_runs
		WHERE account_id = $1 AND workflow_id = $2
		  AND status = 'succeeded'
		  AND finished_at IS NOT NULL
		  AND finished_at >= coalesce(launched_at, created_at)
		  AND finished_at >= $3::timestamptz - interval '30 days'`,
		account, workflowID, now).Scan(&p75Sec)
	if err != nil {
		return 0, err
	}
	if p75Sec != nil && *p75Sec > 0 {
		p75 := time.Duration(math.Ceil(*p75Sec)) * time.Second
		if p75 > minLife {
			return p75, nil
		}
	}
	return minLife, nil
}

func formatDevboxDuration(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	mins := int(math.Round(d.Minutes()))
	if mins < 60 {
		return fmt.Sprintf("%dm", max(mins, 1))
	}
	h, m := mins/60, mins%60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// devboxLifetimeReason returns a non-empty reason if host is an ephemeral devbox whose remaining
// lifetime (hard_expires_at minus wipe budget) is shorter than the workflow's typical run duration.
// Non-devbox hosts always return "".
func (e *Engine) devboxLifetimeReason(ctx context.Context, tx pgx.Tx, host string, account int64, workflowID string, now time.Time) (string, error) {
	var provider string
	var hardExpiresAt time.Time
	err := tx.QueryRow(ctx, `SELECT provider, `+DevboxHardEndLessUploadSQL+`
		FROM devbox_instances
		WHERE host_name = $1 AND state NOT IN ('deleted', 'failed')
		ORDER BY created_at DESC LIMIT 1`, host).Scan(&provider, &hardExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	required, err := workflowTypicalDuration(ctx, tx, account, workflowID, now)
	if err != nil {
		return "", err
	}
	teardownAt := DevboxTeardownAt(provider, hardExpiresAt)
	remaining := teardownAt.Sub(now)
	if remaining < required {
		return fmt.Sprintf("devbox %s has %s left before teardown (needs at least %s for this workflow)",
			host, formatDevboxDuration(remaining), formatDevboxDuration(required)), nil
	}
	return "", nil
}

// filterDevboxLifetime removes any ephemeral devbox from hosts whose remaining lifetime is shorter
// than the workflow's typical run duration, and orders surviving devboxes by longest remaining
// lifetime first (preferring newer boxes) while keeping non-devbox hosts in their original order.
func (e *Engine) filterDevboxLifetime(ctx context.Context, tx pgx.Tx, hosts []string, account int64, workflowID string, now time.Time) ([]string, error) {
	if len(hosts) == 0 {
		return hosts, nil
	}
	rows, err := tx.Query(ctx, `SELECT host_name, provider, `+DevboxHardEndLessUploadSQL+`
		FROM devbox_instances
		WHERE host_name = ANY($1::text[]) AND state NOT IN ('deleted', 'failed')`, hosts)
	if err != nil {
		return nil, err
	}
	type devboxInfo struct {
		teardownAt time.Time
	}
	boxes := map[string]devboxInfo{}
	var name, provider string
	var hardExpiresAt time.Time
	if _, err := pgx.ForEachRow(rows, []any{&name, &provider, &hardExpiresAt}, func() error {
		td := DevboxTeardownAt(provider, hardExpiresAt)
		if prev, ok := boxes[name]; !ok || td.After(prev.teardownAt) {
			boxes[name] = devboxInfo{teardownAt: td}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(boxes) == 0 {
		return hosts, nil
	}
	required, err := workflowTypicalDuration(ctx, tx, account, workflowID, now)
	if err != nil {
		return nil, err
	}
	var primary []string
	type eligibleBox struct {
		host       string
		teardownAt time.Time
	}
	var devboxes []eligibleBox
	for _, h := range hosts {
		info, isDevbox := boxes[h]
		if !isDevbox {
			primary = append(primary, h)
			continue
		}
		if info.teardownAt.Sub(now) >= required {
			devboxes = append(devboxes, eligibleBox{host: h, teardownAt: info.teardownAt})
		}
	}
	slices.SortFunc(devboxes, func(a, b eligibleBox) int {
		if c := b.teardownAt.Compare(a.teardownAt); c != 0 {
			return c // newer / more remaining lifetime first
		}
		return cmp.Compare(a.host, b.host)
	})
	out := make([]string, 0, len(primary)+len(devboxes))
	out = append(out, primary...)
	for _, b := range devboxes {
		out = append(out, b.host)
	}
	return out, nil
}
