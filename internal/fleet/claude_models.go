package fleet

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
)

// PermanentClaudeModels are the Claude models the account's permanent hosts offered in the last
// day, for the Paseo of a new burst box or run container to offer too. A host's list can hold
// models added by hand to its Paseo config, which an image's Claude CLI does not list but runs all
// the same: a Claude model id passes straight through it. Without them the box or container would
// refuse the fleet's work.
func PermanentClaudeModels(ctx context.Context, q plans.Querier, account int64, now time.Time) ([]hostclient.Model, error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.label, p.description, p.thinking, p.default_thinking
		FROM provider_models p JOIN hosts h ON h.name = p.host JOIN host_keys k ON k.host = h.name
		WHERE k.account_id = $1 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.last_seen > $2 AND p.provider = 'claude'
		ORDER BY h.name, p.position`, account, now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostclient.Model, error) {
		var m hostclient.Model
		return m, row.Scan(&m.ID, &m.Label, &m.Description, &m.Thinking, &m.DefaultThinking)
	})
	if err != nil {
		return nil, err
	}
	out := make([]hostclient.Model, 0, len(all))
	at := map[string]int{}
	for _, m := range all {
		i, seen := at[m.ID]
		if !seen {
			at[m.ID] = len(out)
			out = append(out, m)
			continue
		}
		have := out[i]
		for _, th := range m.Thinking { // hosts that differ: every level one of them offers
			if !slices.Contains(have.Thinking, th) {
				have.Thinking = append(have.Thinking, th)
			}
		}
		out[i] = have
	}
	return out, nil
}

// ContainerClaudeModels are PermanentClaudeModels for a run container on host, or none unless
// host last reported version, the server's own: an older host client refuses a command with a
// field it does not know, and its container starts without them, as it always did.
func ContainerClaudeModels(ctx context.Context, q plans.Querier, account int64, host, version string, now time.Time) ([]hostclient.Model, error) {
	if version == "" {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT client_version FROM hosts WHERE name = $1`, host)
	if err != nil {
		return nil, err
	}
	if v, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(v) == 0 || v[0] != version {
		return nil, err
	}
	return PermanentClaudeModels(ctx, q, account, now)
}
