package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Tick is how often the engine runs a pass on its own; Kick runs one at once.
const Tick = 15 * time.Second

// minPassGap keeps a burst of kicks to one pass a second.
const minPassGap = time.Second

// Kick asks Run for a pass now (a message was posted, a command finished). It never blocks.
func (e *Engine) Kick() {
	if e == nil || e.kick == nil {
		return
	}
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// Run runs a pass every interval (Tick when 0), on each Kick, as soon as a pass asked for
// (wakeIn: a turn settling), and, with Changes, when a host its turns run on reports its agents,
// until ctx ends.
func (e *Engine) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = Tick
	}
	if e.kick == nil {
		e.kick = make(chan struct{}, 1)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	follows := map[string]func(){}
	defer func() {
		for _, stop := range follows {
			stop()
		}
	}()
	for {
		if err := e.Pass(ctx); err != nil && ctx.Err() == nil {
			e.logf("bots: %v", err)
		}
		if err := e.followHosts(ctx, follows); err != nil && ctx.Err() == nil {
			e.logf("bots: following hosts: %v", err)
		}
		if !e.wait(ctx, t.C) {
			return
		}
	}
}

// wait waits for the next pass: the tick, a Kick (then minPassGap more, so a burst is one pass),
// or the soonest a pass asked for. false: ctx ended.
func (e *Engine) wait(ctx context.Context, tick <-chan time.Time) bool {
	var soon <-chan time.Time
	if d, ok := e.nextWake(); ok {
		timer := time.NewTimer(max(d, minPassGap))
		defer timer.Stop()
		soon = timer.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-tick:
	case <-soon:
	case <-e.kick:
		select {
		case <-ctx.Done():
			return false
		case <-time.After(minPassGap):
		}
	}
	return true
}

// followHosts keeps follows (host -> stop) to the agents topics of the hosts that run a starting
// or running turn, each change waking Run (Kick): an agent that goes idle ends its turn at once.
func (e *Engine) followHosts(ctx context.Context, follows map[string]func()) error {
	if e.Changes == nil {
		return nil
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT host FROM bot_turns WHERE status IN ('starting', 'running') AND host <> '' LIMIT 500`)
	if err != nil {
		return err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, h := range hosts {
		want[h] = true
		if follows[h] != nil {
			continue
		}
		wake, stop := e.Changes.Subscribe(fleet.AgentsTopic(h))
		done := make(chan struct{})
		go func() {
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-wake:
					e.Kick()
				}
			}
		}()
		follows[h] = func() { close(done); stop() }
	}
	for h, stop := range follows {
		if !want[h] {
			stop()
			delete(follows, h)
		}
	}
	return nil
}

// Pass is one round of the engine: fire due routines (gating those with a gate command), follow
// missed or expired commands, start queued turns, reconcile running ones and settle finished ones.
func (e *Engine) Pass(ctx context.Context) error {
	e.resetWake()
	var errs []error
	if _, err := e.Store.FireDue(ctx); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, e.sweep(ctx), e.dispatch(ctx), e.reconcile(ctx), e.settleFinished(ctx))
	return errors.Join(errs...)
}

// gate queues routine r's gate command (Store.Gate), on the host of its bot's warm agent if it
// can: the bot's directory is there.
func (e *Engine) gate(ctx context.Context, tx pgx.Tx, account int64, r Routine, now time.Time) (string, error) {
	b, err := loadBot(ctx, tx, account, r.BotID, false)
	if err != nil {
		return "", err
	}
	var prefer string
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT host FROM bot_turns WHERE bot_id = $1 AND host <> '' AND status = 'succeeded'
		ORDER BY finished_at DESC LIMIT 1), '')`, b.ID).Scan(&prefer); err != nil {
		return "", err
	}
	var d Dispatch
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var err error
		d, err = e.launcher(b.Runtime).RunGate(ctx, sp, GateSpec{Account: account, Bot: b, Now: now, PreferHost: prefer,
			Args: hostclient.BotGateRunArgs{BotID: b.ID, Command: r.GateCommand}})
		return err
	})
	return d.CommandID, err
}

// gated follows a finished bot_gate_run: wakeAgent true queues the routine's turn with what the
// gate said; false records gate_skipped (no model cost); a gate that could not run is
// gate_failed and counts toward the routine's pause.
func (e *Engine) gated(ctx context.Context, commandID string, c commandRow) error {
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		var firing int64
		var account int64
		var routineID, botID string
		err := tx.QueryRow(ctx, `SELECT id, account_id, routine_id::text, bot_id::text FROM bot_routine_firings
			WHERE gate_command_id = $1 AND status = 'gating' FOR UPDATE`, commandID).Scan(&firing, &account, &routineID, &botID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		g := c.result.Gate
		if c.status != hostclient.CommandSucceeded || g == nil {
			why := cmp.Or(c.errText, "the gate returned no verdict")
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'gate_failed', reason = $2 WHERE id = $1`, firing, clipText(why, 2000)); err != nil {
				return nil, err
			}
			p, err := routineFailedTx(ctx, tx, routineID, now)
			if err != nil {
				return nil, err
			}
			return addPending(nil, p), publish(ctx, tx, account, botID)
		}
		summary := clipText(g.Summary, 2000)
		if !g.WakeAgent {
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'gate_skipped', reason = $2, gate_summary = $2 WHERE id = $1`,
				firing, summary); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routines SET consecutive_failures = 0 WHERE id = $1`, routineID); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, botID)
		}
		r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, routineID))
		if err != nil {
			return nil, err
		}
		var data any
		if len(g.Data) > 0 && json.Valid(g.Data) {
			data = []byte(g.Data)
		}
		turn, reason, err := queueRoutineTurn(ctx, tx, account, r, "scheduler", now, summary, data)
		if err != nil {
			return nil, err
		}
		if turn == "" {
			_, err = tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'skipped', reason = $2, gate_summary = $3 WHERE id = $1`, firing, reason, summary)
		} else {
			_, err = tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'fired', turn_id = $2, gate_summary = $3 WHERE id = $1`, firing, turn, summary)
		}
		if err != nil {
			return nil, err
		}
		return nil, publish(ctx, tx, account, botID)
	})
}
