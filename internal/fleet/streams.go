package fleet

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// lastingFeatures is hosts.features without those that only the stream whose report said so has.
const lastingFeatures = `array_remove(array_remove(hosts.features, 'start_retry_keys'), 'scoped_remove')`

// Attach makes stream (a uuid) host's current stream, seen at at, and announces it, so the stream
// it had before ends on whichever server instance holds it. A host that has never reported gets
// its row here.
func (r *Registry) Attach(ctx context.Context, host, stream string, at time.Time) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		// online_since: kept across a stream that takes over a host still online (it redialed),
		// begun anew when the host had no live stream (as host_status.online).
		if _, err := tx.Exec(ctx, `INSERT INTO hosts (name, last_seen, stream_id, online_since) VALUES ($1, $2, $3, $2)
			ON CONFLICT (name) DO UPDATE SET last_seen = EXCLUDED.last_seen, stream_id = EXCLUDED.stream_id, features = `+lastingFeatures+`,
				online_since = CASE WHEN hosts.stream_id IS NOT NULL AND hosts.last_seen > EXCLUDED.last_seen - interval '1 minute'
					THEN coalesce(hosts.online_since, EXCLUDED.last_seen) ELSE EXCLUDED.last_seen END`,
			host, at, stream); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, notifySQL, StreamTopic(host))
		return err
	})
}

// Seen records that stream was heard from at at, and reports whether it is still host's stream
// (false: another stream has attached since, and this one should end).
func (r *Registry) Seen(ctx context.Context, host, stream string, at time.Time) (bool, error) {
	tag, err := r.p.Exec(ctx, "UPDATE hosts SET last_seen = $3 WHERE name = $1 AND stream_id = $2", host, stream, at)
	return tag.RowsAffected() > 0, err
}

// SetIntermittent marks host as one that comes and goes (a laptop), or not: an intermittent host
// takes new work only while host_status.available (see migration 20261128T2124).
// SetIntermittent records whether host comes and goes (hosts.intermittent), so runs and bots know
// not to depend on it staying online.
func (r *Registry) SetIntermittent(ctx context.Context, host string, intermittent bool) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error { return setHostFlagTx(ctx, tx, host, "intermittent", intermittent) })
}

// SetRuntime sets host's runtime mode (hosts.runtime: "paseo", "container", or "both") and audits
// the change.
func (r *Registry) SetRuntime(ctx context.Context, host, runtime string) error {
	switch runtime {
	case "paseo", "container", "both":
	default:
		return fmt.Errorf("invalid host runtime %q: want paseo, container or both", runtime)
	}
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		var before string
		err := tx.QueryRow(ctx, `SELECT runtime FROM hosts WHERE name = $1 FOR UPDATE`, host).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownHost
		}
		if err != nil || before == runtime {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hosts SET runtime = $2 WHERE name = $1`, host, runtime); err != nil {
			return err
		}
		acctID, err := hostAccountIDTx(ctx, tx, host)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			AccountID:  acctID,
			Action:     "host.update",
			ObjectType: "host",
			ObjectID:   host,
			Summary:    map[string]any{"host": host, "field": "runtime", "before": before, "after": runtime},
		})
	})
}

// SetBotTurnsAllowed says whether bots' turns and gates may run on host (hosts.bot_turns_allowed). Taken away, none
// starts there from now on, not even one queued for it (Claim); one already at work there goes on to its end.
func (r *Registry) SetBotTurnsAllowed(ctx context.Context, host string, allowed bool) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error { return SetBotTurnsAllowedTx(ctx, tx, host, allowed) })
}

func SetBotTurnsAllowedTx(ctx context.Context, tx pgx.Tx, host string, allowed bool) error {
	return setHostFlagTx(ctx, tx, host, "bot_turns_allowed", allowed)
}

// setHostFlagTx sets host's boolean column to v and audits the change, if it is one.
func setHostFlagTx(ctx context.Context, tx pgx.Tx, host, column string, v bool) error {
	name := pgx.Identifier{column}.Sanitize()
	var before bool
	err := tx.QueryRow(ctx, "SELECT "+name+" FROM hosts WHERE name = $1 FOR UPDATE", host).Scan(&before)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownHost
	}
	if err != nil || before == v {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE hosts SET "+name+" = $2 WHERE name = $1", host, v); err != nil {
		return err
	}
	acctID, err := hostAccountIDTx(ctx, tx, host)
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		AccountID:  acctID,
		Action:     "host.update",
		ObjectType: "host",
		ObjectID:   host,
		Summary:    map[string]any{"host": host, "field": column, "before": before, "after": v},
	})
}

// Detach records that stream ended: if it was still host's stream, the host is offline.
func (r *Registry) Detach(ctx context.Context, host, stream string) error {
	_, err := r.p.Exec(ctx, "UPDATE hosts SET stream_id = NULL, features = "+lastingFeatures+" WHERE name = $1 AND stream_id = $2", host, stream)
	return err
}

// Forget deletes everything host reported, in tx: it left its account.
func Forget(ctx context.Context, tx pgx.Tx, host string) error {
	for _, table := range []string{"hosts", "host_minutes", "agent_minutes", "oom_kills", "usage_active", "usage_sources"} {
		col := "host"
		if table == "hosts" { // its workspaces, agents, transcripts and commands go with it
			col = "name"
		}
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE "+col+" = $1", host); err != nil {
			return err
		}
	}
	return nil
}
