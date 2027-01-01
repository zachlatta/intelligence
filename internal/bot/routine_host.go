package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A routine on another computer than its bot (README, Bots: Lanes; bot_routines.host). Its turns are away
// (bot_turns.away): the bot's other turns do not count them and they count none of those, so that a
// turn stuck on a computer that died holds back nothing that runs elsewhere. One is away at a time, in
// its lane's own folder there, and it never moves to another host by itself.

// awayTurn is the condition that turn t is away: as it was started, or, while it is queued, as it would be.
func awayTurn(t string) string {
	return `(` + t + `.away OR ` + t + `.status = 'queued' AND EXISTS (SELECT 1 FROM bot_routines ar JOIN bots ab ON ab.id = ar.bot_id
			WHERE ar.id = ` + t + `.routine_id AND ar.host <> ab.host))`
}

// awayHost is the host that turn t of b, not started yet, goes to apart from b's others, or "".
func awayHost(ctx context.Context, tx pgx.Tx, b Bot, t Turn) (string, error) {
	if t.RoutineID == nil {
		return "", nil
	}
	var host string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT host FROM bot_routines WHERE id = $1 AND host <> $2), '')`, *t.RoutineID, b.Host).Scan(&host)
	return host, err
}

// checkRoutineHost refuses host as the one a routine of b runs on, unless it is b's own: it must be there
// whenever the routine is due, and give each lane a folder of its own.
func checkRoutineHost(ctx context.Context, tx pgx.Tx, b Bot, host string) error {
	if host == "" {
		return nil
	}
	if _, err := oneLine("host", host, maxHostLen, true); err != nil {
		return err
	}
	var archived, ephemeral, intermittent, lanes, allowed bool
	err := tx.QueryRow(ctx, `SELECT h.archived_at IS NOT NULL, h.ephemeral, h.intermittent, 'bot_lanes' = ANY (h.features), h.bot_turns_allowed FROM hosts h JOIN host_keys k ON k.host = h.name
		WHERE h.name = $1 AND k.account_id = $2`, host, b.Account).Scan(&archived, &ephemeral, &intermittent, &lanes, &allowed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return bad("a routine cannot run on %s: it is not an enrolled host of this account", host)
	case err != nil:
		return err
	case archived:
		return bad("a routine cannot run on %s: that host is archived", host)
	case host == b.Host:
		return nil
	case !allowed:
		return bad("a routine cannot run on %s: that host is not allowed to run bot turns (allow it on the account page, or with `intelligence hosts bot-turns %s on`)", host, host)
	case b.Runtime != RuntimePaseo:
		return bad("a routine cannot run on a computer of its own (%s) while its bot runs in containers", host)
	case b.sharesCheckout():
		return bad("a routine cannot run on a computer of its own (%s) while its bot has a repository attached: that checkout is on the bot's", host)
	case ephemeral:
		return bad("a routine cannot run on %s: that host is a temporary one", host)
	case intermittent:
		return bad("a routine cannot run on %s: that host comes and goes, so it may be away when the routine is due", host)
	case !lanes:
		return bad("a routine cannot run on %s yet: update Intelligence there, so that it gives a routine a folder of its own", host)
	}
	return nil
}

// checkRoutineHostsTx refuses settings of b under which one of its routines could not go on on its own host.
func checkRoutineHostsTx(ctx context.Context, tx pgx.Tx, b Bot) error {
	if b.Runtime == RuntimePaseo && !b.sharesCheckout() {
		return nil
	}
	var name, host string
	err := tx.QueryRow(ctx, `SELECT name, host FROM bot_routines WHERE bot_id = $1 AND host <> $2 AND status <> 'ended' ORDER BY created_at LIMIT 1`, b.ID, b.Host).Scan(&name, &host)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return conflict("the routine %q runs on a computer of its own (%s), which needs a bot on paseo with no repository attached: clear the routine's host first", name, host)
}

// hostOff is why nothing runs on host now, in words with since when; "" while it is connected.
func hostOff(ctx context.Context, q querier, host string, now time.Time) (off string, err error) {
	err = q.QueryRow(ctx, `SELECT host_off($1, $2)`, host, now).Scan(&off)
	return off, err
}

// routineHostOff is hostOff of the host that routine id has apart from its bot's; "" when it has none.
func routineHostOff(ctx context.Context, q querier, id string, now time.Time) (off string, err error) {
	err = q.QueryRow(ctx, `SELECT coalesce((SELECT host_off(r.host, $2) FROM bot_routines r JOIN bots b ON b.id = r.bot_id WHERE r.id = $1 AND r.host <> b.host), '')`, id, now).Scan(&off)
	return off, err
}

// waitsForHostTx notes that turn t waits in the queue for its routine's own host, and why (off), on the turn,
// on the firing that queued it and on a one-time routine. It holds no place meanwhile, and starts
// as soon as the host is back.
func waitsForHostTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, off string, now time.Time) error {
	why := couldNotStart + off
	tag, err := tx.Exec(ctx, `UPDATE bot_turns SET start_delayed_since = coalesce(start_delayed_since, $2), agent_wait_since = NULL, error = $3
		WHERE id = $1 AND (start_delayed_since IS NULL OR error <> $3)`, t.ID, now, why)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET reason = $2 WHERE turn_id = $1 AND status = 'fired'`, t.ID, "its run waited, as "+off); err != nil {
		return err
	}
	if err := oneTimeWaitsTx(ctx, tx, t.RoutineID, why+"; it starts once that is back", false, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, t.BotID)
}

// diedAwayTx is why turn id could not start or go on, with, for an away one, that its host is not connected and since
// when. The firing that queued it says the same.
func diedAwayTx(ctx context.Context, tx pgx.Tx, id, why string, now time.Time) (string, error) {
	var off string
	err := tx.QueryRow(ctx, `SELECT host_off(host, $2) FROM bot_turns WHERE id = $1 AND away`, id, now).Scan(&off)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && off == "" {
		return why, nil
	}
	if err != nil {
		return "", err
	}
	why += "; " + off
	_, err = tx.Exec(ctx, `UPDATE bot_routine_firings SET reason = $2 WHERE turn_id = $1 AND status = 'fired'`, id, why)
	return why, err
}

// toldHostDiedTx: the owner knows all there is to know of turn t, an away one, being stopped. Its host was not
// connected when they were told of it (alertAway) and is not yet, and its routine runs again, as they were told. One
// that does not (a one-time routine, which ended as this turn started, or a paused one) lost this run: they hear so.
func toldHostDiedTx(ctx context.Context, tx pgx.Tx, t Turn, now time.Time) (known bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns t JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.id = $1 AND t.away AND r.host_alerted_at IS NOT NULL
		  AND r.status = 'active' AND r.next_at IS NOT NULL AND host_off(t.host, $2) <> '')`, t.ID, now).Scan(&known)
	return known, err
}

// checkNewRoutineHostTx checks the new host against the bot's settings and holds them until the edit commits.
func checkNewRoutineHostTx(ctx context.Context, tx pgx.Tx, r Routine) error {
	var account int64 // the lock holds until the routine is saved: its bot takes no repository meanwhile
	if err := tx.QueryRow(ctx, `SELECT account_id FROM bots WHERE id = $1 FOR SHARE`, r.BotID).Scan(&account); err != nil {
		return err
	}
	b, err := loadBotAny(ctx, tx, account, r.BotID)
	if err != nil {
		return err
	}
	return checkRoutineHost(ctx, tx, b, r.Host)
}

// ranAwayTx: a host ran the turn or gate of routine id, so it can run there again.
func ranAwayTx(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE bot_routines SET host_alerted_at = NULL WHERE id = $1 AND host_alerted_at IS NOT NULL`, id)
	return err
}

// retryOnNewHostTx has what waits of routine id tried at once: its host was changed.
func retryOnNewHostTx(ctx context.Context, tx pgx.Tx, id string) error {
	if err := ranAwayTx(ctx, tx, id); err != nil {
		return err
	}
	// Where its gate passed until now is not where it belongs.
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET gate_good_host = '' WHERE id = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET start_retry_at = NULL, start_delayed_since = NULL, agent_wait_since = NULL WHERE routine_id = $1 AND status = 'queued'
		AND (start_retry_at IS NOT NULL OR start_delayed_since IS NOT NULL)`, id)
	return err
}

// awayDelayedSQL is the routines that have been unable to run on a host of their own since before $1 (as of
// $2), and whose owner does not know: a run that cannot start, a gate no host ran, or a run whose host died under it.
const awayDelayedSQL = `SELECT r.account_id, r.bot_id::text AS bot_id, r.id::text AS id, r.name, r.host, host_off(r.host, $2) AS off
	FROM bot_routines r JOIN bots b ON b.id = r.bot_id AND b.status = 'active' AND b.deleted_at IS NULL
	WHERE r.host <> b.host AND r.host_alerted_at IS NULL AND (
		EXISTS (SELECT 1 FROM bot_turns t WHERE t.routine_id = r.id AND ` + delayedTurn + `)
		OR EXISTS (SELECT 1 FROM bot_turns t JOIN hosts h ON h.name = t.host WHERE t.routine_id = r.id AND t.away AND t.status = 'running' AND h.last_seen <= $1)
		OR r.status IN ('active', 'ended') AND r.gate_failing_since <= $1
		   AND (r.next_at IS NULL OR r.next_at <= $2::timestamptz + interval '20 minutes'
		     OR EXISTS (SELECT 1 FROM bot_routine_firings f WHERE f.routine_id = r.id AND f.status = 'gating')))`

// alertAway tells the owner, urgently and once until it runs there again, of each host on which routines have been
// unable to run (awayDelayedSQL). It is apart from the alert of the bot's own outage (alertDelayed): either
// may go on while the other begins, and the routine may be there for just that.
func (e *Engine) alertAway(ctx context.Context) error {
	now := e.Store.now()
	type away struct {
		Account                  int64
		Bot, ID, Name, Host, Off string
	}
	read := func(q interface {
		Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	}, more string, args ...any) ([]away, error) {
		rows, err := q.Query(ctx, awayDelayedSQL+more, append([]any{now.Add(-alertAfter), now}, args...)...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToStructByPos[away])
	}
	list, err := read(e.Store.DB, ` ORDER BY r.bot_id, r.host, r.created_at, r.id`)
	if err != nil {
		return err
	}
	var errs []error
	told := map[string]bool{}
	for _, x := range list {
		if told[x.Bot+x.Host] {
			continue
		}
		told[x.Bot+x.Host] = true
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, x.Account, x.Bot, true) // a second server waits here, and then finds them told
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			same, err := read(tx, ` AND r.bot_id = $3::uuid AND r.host = $4 ORDER BY r.created_at, r.id`, x.Bot, x.Host)
			if err != nil || len(same) == 0 {
				return nil, err
			}
			var ids, names []string
			for _, r := range same {
				ids, names = append(ids, r.ID), append(names, fmt.Sprintf("%q", r.Name))
			}
			why := strings.TrimPrefix(same[0].Off, "its computer ")
			if why == "" {
				why = same[0].Host + " is connected, but the routine could not start there: open the bot's Routines to see why"
			}
			p, err := noticeTx(ctx, tx, b, "", "bot_alert", b.Name+": routine cannot run",
				fmt.Sprintf("%s has been unable to run for over 10 minutes: %s. It runs again by itself once it can, and does not move to another computer.", strings.Join(names, ", "), why), UrgencyUrgent, now)
			if err != nil || p == nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routines SET host_alerted_at = $2 WHERE id = ANY($1::uuid[])`, ids, now); err != nil {
				return nil, err
			}
			return addPending(nil, p), nil
		}))
	}
	return errors.Join(errs...)
}
