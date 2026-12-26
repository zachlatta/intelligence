package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/needshistory"
	"github.com/zachlatta/intelligence/internal/webpush"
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
// (wakeIn: a turn settling), and, with Changes, when a host its turns run on reports its agents or a
// post closes with its request, until ctx ends.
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
	if e.Changes != nil {
		defer e.kickOn(ctx, fleet.BotPostsTopic())()
	}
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
		follows[h] = e.kickOn(ctx, fleet.AgentsTopic(h))
	}
	for h, stop := range follows {
		if !want[h] {
			stop()
			delete(follows, h)
		}
	}
	return nil
}

// kickOn wakes Run on each change to topic, until stop or ctx ends.
func (e *Engine) kickOn(ctx context.Context, topic string) (stop func()) {
	wake, unsubscribe := e.Changes.Subscribe(topic)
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
	return func() { close(done); unsubscribe() }
}

// Pass is one round of the engine: fire due routines (gating those with a gate command),
// follow missed or expired commands, promote and schedule autonomous goals, queue the
// reflections that are due, start queued turns, reconcile running ones, settle finished
// ones, put right the answers that were posted cut off (cut_answer.go), wake bots for
// the runs they own (run_wakes.go) and alert the owner of what has been unable to start
// for long. With OwnerMain it also carries what one side of a bot is to know of the
// other (main_words.go, owner_posts.go, returns.go). Last, it has the sessions that only
// ended turns used archived (onetime_sessions.go).
func (e *Engine) Pass(ctx context.Context) error {
	e.resetWake()
	var errs []error
	if _, err := e.Store.FireDue(ctx); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs,
		e.sweep(ctx),
		e.advanceGoals(ctx),
		e.tellRunOutcomes(ctx),
		e.wakeForRuns(ctx),
		e.tellSilentEnds(ctx),
		e.tellTurnsOut(ctx),
		e.tendFollowups(ctx),
		e.queueReflections(ctx),
		e.stopElsewhere(ctx),
		e.dispatch(ctx),
		e.tellRunning(ctx),
		e.tellJoined(ctx),
		e.postHeld(ctx),
		e.reconcile(ctx),
		e.settleFinished(ctx),
		e.mendCut(ctx),
		e.tendPosts(ctx),
		e.endClosedQuestions(ctx),
		e.tellQuestionJoins(ctx),
		e.alertDelayed(ctx),
		e.alertAway(ctx),
		e.tellStalled(ctx),
		e.alertPendingFailures(ctx),
		webpush.CloseCards(ctx, e.Store.DB, e.Store.Push),
		needshistory.Reconcile(ctx, e.Store.DB),
		e.archiveOneTimeSessions(ctx),
	)
	return errors.Join(errs...)
}

// gate queues routine r's gate command (Store.Gate), on the host of the routine's warm agent if it
// can, or of its bot's (gateHost): the bot's directory is there.
func (e *Engine) gate(ctx context.Context, tx pgx.Tx, account int64, r Routine, now time.Time) (string, error) {
	b, err := loadBot(ctx, tx, account, r.BotID, false)
	if err != nil {
		return "", err
	}
	prefer, err := gateHost(ctx, tx, b.ID, r.ID)
	if err != nil {
		return "", err
	}
	args, err := e.gateArgs(ctx, tx, b, r.ID, r.GateCommand, now)
	if err != nil {
		return "", err
	}
	away, err := awayHost(ctx, tx, b, Turn{RoutineID: &r.ID})
	if err != nil {
		return "", err
	}
	if err := checkRoutineHost(ctx, tx, b, away); err != nil {
		return "", err
	}
	b.Host = cmp.Or(away, b.Host)
	var d Dispatch
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var err error
		d, err = e.launcher(b.Runtime).RunGate(ctx, sp, GateSpec{Account: account, Bot: b, Now: now, PreferHost: prefer, Args: args, Before: r.deadline()})
		return err
	})
	return d.CommandID, err
}

// gateHost is the host a gate of the bot's routine prefers: the one the routine's own last succeeded turn ran on, as the
// turn follows its gate and its agent is warm there, else (or with no routine) the one the bot's last one did, where its
// directory is (empty when none). One that a routine alone runs on (bot_turns.away) is not the bot's.
func gateHost(ctx context.Context, tx pgx.Tx, botID, routine string) (string, error) {
	var host string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT host FROM bot_turns WHERE bot_id = $1 AND host <> '' AND NOT away AND status = 'succeeded'
		ORDER BY routine_id IS NOT DISTINCT FROM nullif($2, '')::uuid AND $2 <> '' DESC, finished_at DESC LIMIT 1), '')`, botID, routine).Scan(&host)
	return host, err
}

// gateOutcome is what the engine makes of a finished bot_gate_run, failing closed: wake the agent
// only for a valid verdict that says so (exit 0, the last stdout line a JSON object with a boolean
// wakeAgent); a quiet one skips; anything else (a failed or expired command, a nonzero exit, no
// verdict, a verdict the host could not vouch for) fails with a diagnostic reason.
func gateOutcome(c commandRow) (wake bool, failure string) {
	g := c.result.Gate
	switch {
	case c.status != hostclient.CommandSucceeded:
		return false, cmp.Or(c.errText, "the gate command "+c.status)
	case g == nil:
		return false, cmp.Or(c.errText, "the gate returned no verdict")
	case g.Error != "":
		return false, gateDiagnostic(g.Error, g)
	case g.ExitCode != 0:
		return false, gateDiagnostic(fmt.Sprintf("gate exited %d", g.ExitCode), g)
	case !g.WakeAgent:
		// a quiet verdict at exit 0 (a host before validJson sent false only for one) never wakes
		return false, ""
	case !g.ValidJSON:
		return false, gateDiagnostic("the host reported no valid verdict (update its intelligence binary)", g)
	}
	return true, ""
}

// gateDiagnostic is why a gate failed, with its exit code and the tails of what it printed.
func gateDiagnostic(why string, g *hostclient.BotGateResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (exit %d)", why, g.ExitCode)
	if s := excerpt(g.Stderr, 500); s != "" {
		b.WriteString("; stderr: " + s)
	}
	if s := excerpt(g.Stdout, 500); s != "" {
		b.WriteString("; stdout: " + s)
	}
	return b.String()
}

// excerpt is the last n characters of s, trimmed.
func excerpt(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return "…" + string(r[len(r)-n:])
}

// gateErrorAlertAfter is how many consecutive gate errors (nonzero exit, timeout or invalid output)
// trigger an owner alert when the routine has not auto-paused itself.
const gateErrorAlertAfter = 3

// gated follows a finished bot_gate_run (gateOutcome): a waking verdict queues the routine's turn
// with what the gate said; a quiet one records gate_skipped (no model cost); a gate that failed is
// gate_failed with why and counts toward the routine's pause (and alerts after repeated errors),
// unless it never ran (gateRetryTx). A one-time routine past its TooLateAfter by then expires instead, unless
// its gate was quiet: then there was nothing to do.
func (e *Engine) gated(ctx context.Context, commandID string, c commandRow) error {
	return e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		var firing int64
		var account int64
		var routineID, botID string
		err := tx.QueryRow(ctx, `SELECT id, account_id, routine_id::text, bot_id::text FROM bot_routine_firings
			WHERE gate_command_id = $1 AND status = 'gating' FOR UPDATE`, commandID).Scan(&firing, &account, &routineID, &botID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // not a routine's slot: a test of a gate (Engine.TestGate), or settled already
		}
		if err != nil {
			return nil, err
		}
		if c.result.Gate != nil {
			if err := gateRanTx(ctx, tx, routineID, botID, now); err != nil {
				return nil, err
			}
		}
		wake, failure := gateOutcome(c)
		if failure != "" {
			if c.result.Gate == nil {
				off, err := routineHostOff(ctx, tx, routineID, now)
				if err != nil {
					return nil, err
				}
				if off != "" {
					failure += "; " + off
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'gate_failed', reason = $2 WHERE id = $1`, firing, clipText(failure, 2000)); err != nil {
				return nil, err
			}
			// A gate that never ran, or whose host never said what it found, is no failure of the routine's.
			if c.result.Gate == nil {
				p, x, err := gateRetryTx(ctx, tx, account, routineID, now)
				if err != nil {
					return nil, err
				}
				if x != nil {
					return nil, wakeForExpiredTx(ctx, tx, account, botID, []expired{*x}, now)
				}
				return addPending(nil, p), publish(ctx, tx, account, botID)
			}
			r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, routineID))
			if err != nil {
				return nil, err
			}
			if r.tooLateAt(now) { // while its gate ran: its bot decides, with no word to the owner of the gate
				x, err := expireRoutineTx(ctx, tx, account, r, "", now)
				if err != nil {
					return nil, err
				}
				return nil, wakeForExpiredTx(ctx, tx, account, botID, []expired{x}, now)
			}
			var gateErrors int
			var alertedAt *time.Time
			var rName string
			if err := tx.QueryRow(ctx, `UPDATE bot_routines SET consecutive_gate_errors = consecutive_gate_errors + 1, updated_at = $2
				WHERE id = $1 RETURNING consecutive_gate_errors, gate_error_alerted_at, name`, routineID, now).
				Scan(&gateErrors, &alertedAt, &rName); err != nil {
				return nil, err
			}
			_, p, err := routineFailedTx(ctx, tx, routineID, "", now)
			if err != nil {
				return nil, err
			}
			var rStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM bot_routines WHERE id = $1`, routineID).Scan(&rStatus); err != nil {
				return nil, err
			}
			if p == nil && rStatus == RoutineActive && gateErrors >= gateErrorAlertAfter && alertedAt == nil {
				p, err = tryGateErrorAlertTx(ctx, tx, account, routineID, botID, rName, gateErrors, failure, UrgencyNormal, now)
				if err != nil {
					return nil, err
				}
			}
			return addPending(nil, p), publish(ctx, tx, account, botID)
		}
		g := c.result.Gate
		summary := clipText(g.Summary, 2000)
		if !wake {
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'gate_skipped', reason = $2, gate_summary = $2 WHERE id = $1`,
				firing, summary); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routines SET consecutive_failures = 0, consecutive_gate_errors = 0, gate_error_alerted_at = NULL WHERE id = $1`, routineID); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, botID)
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_routines SET consecutive_gate_errors = 0, gate_error_alerted_at = NULL WHERE id = $1`, routineID); err != nil {
			return nil, err
		}
		r, err := scanRoutine(tx.QueryRow(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE id = $1 FOR UPDATE`, routineID))
		if err != nil {
			return nil, err
		}
		if r.tooLateAt(now) { // while its gate ran
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET gate_summary = $2 WHERE id = $1`, firing, summary); err != nil {
				return nil, err
			}
			x, err := expireRoutineTx(ctx, tx, account, r, "", now)
			if err != nil {
				return nil, err
			}
			return nil, wakeForExpiredTx(ctx, tx, account, botID, []expired{x}, now)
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
