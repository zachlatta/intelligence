package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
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
// post closes with its request, until ctx ends. Beside them it cleans the old commands once
// (dropOldFiles).
func (e *Engine) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = Tick
	}
	if e.kick == nil {
		e.kick = make(chan struct{}, 1)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var walk sync.WaitGroup
	defer walk.Wait() // it ends with ctx, as Run does
	walk.Go(func() {
		if err := e.dropOldFiles(ctx, dropRest); err != nil && ctx.Err() == nil {
			e.logf("bots: dropping the files of finished commands: %v", err)
		}
	})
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
		started := time.Now()
		if err := e.Pass(ctx); err != nil && ctx.Err() == nil {
			e.logf("bots: %v", err)
		}
		if err := e.followHosts(ctx, follows); err != nil && ctx.Err() == nil {
			e.logf("bots: following hosts: %v", err)
		}
		if !e.wait(ctx, t.C, started) {
			return
		}
	}
}

// A kick after an idle spell runs immediately. During a burst, count the
// previous pass itself toward the gap. A tick can still wake us sooner.
func (e *Engine) wait(ctx context.Context, tick <-chan time.Time, started time.Time) bool {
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
		if remaining := minPassGap - time.Since(started); remaining > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-tick:
			case <-soon:
			case <-time.After(remaining):
			}
		}
	}
	// A kick that arrived while waiting is covered by the upcoming pass.
	select {
	case <-e.kick:
	default:
	}
	return ctx.Err() == nil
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
// ones, put right the answers that were posted cut off (cut_answer.go), archive the
// agents of sessions left for their size (rotate.go), wake bots for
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
		e.noteContexts(ctx),
		e.sweep(ctx),
		e.advanceGoals(ctx),
		e.tellRunOutcomes(ctx, nil),
		e.wakeForRuns(ctx, nil),
		e.tellTurnsOut(ctx),
		e.tendFollowups(ctx),
		e.queueReflections(ctx),
		e.stopElsewhere(ctx),
		e.dispatch(ctx),
		e.tellGiverNotices(ctx), // after a turn that is told them has started
		e.tellRunning(ctx),
		e.tellJoined(ctx),
		e.postHeld(ctx),
		e.reconcile(ctx),
		e.settleFinished(ctx),
		e.mendCut(ctx),
		e.archiveReplaced(ctx), // after what may fail the turn that left one
		e.dropSessions(ctx),
		e.closeSettledAsks(ctx),
		e.tendPosts(ctx),
		e.endClosedQuestions(ctx),
		e.tellQuestionJoins(ctx),
		e.alertDelayed(ctx),
		e.alertAway(ctx),
		e.tellStalled(ctx),
		e.alertPendingFailures(ctx),
		e.requestPass(ctx),
		e.tellSteps(ctx), // after what may close a request
		webpush.CloseCards(ctx, e.Store.DB, e.Store.Push),
		needshistory.Reconcile(ctx, e.Store.DB),
		e.archiveOneTimeSessions(ctx),
	)
	return errors.Join(errs...)
}

// gate queues routine r's gate command (Store.Gate), on its good host, else that of the
// routine's warm agent or of its bot's, where the bot's directory is (gatePlace).
func (e *Engine) gate(ctx context.Context, tx pgx.Tx, account int64, r Routine, now time.Time) (GateSent, error) {
	b, err := loadBot(ctx, tx, account, r.BotID, false)
	if err != nil {
		return GateSent{}, err
	}
	good, err := gateGoodHost(ctx, tx, r.ID)
	if err != nil {
		return GateSent{}, err
	}
	prefer := good
	if prefer == "" {
		if prefer, err = gateHost(ctx, tx, b.ID, r.ID); err != nil {
			return GateSent{}, err
		}
	}
	stay := good != "" && b.KeepHost
	args, err := e.gateArgs(ctx, tx, b, r.ID, r.GateCommand, now)
	if err != nil {
		return GateSent{}, err
	}
	away, err := awayHost(ctx, tx, b, Turn{RoutineID: &r.ID})
	if err != nil {
		return GateSent{}, err
	}
	if err := checkRoutineHost(ctx, tx, b, away); err != nil {
		return GateSent{}, err
	}
	over, err := gateMaySettle(ctx, tx, r, b.Host, good)
	if err != nil {
		return GateSent{}, err
	}
	b.Host = cmp.Or(away, b.Host)
	var d Dispatch
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var err error
		d, err = e.launcher(b.Runtime).RunGate(ctx, sp, GateSpec{Account: account, Bot: b, Now: now, PreferHost: prefer, Stay: stay, Args: args, Before: r.deadline()})
		return err
	})
	return GateSent{d.CommandID, over}, err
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

// gateGoodHost is routine's confirmed good host (bot_routines.gate_good_host), or "".
func gateGoodHost(ctx context.Context, tx pgx.Tx, routine string) (string, error) {
	if routine == "" {
		return "", nil
	}
	var host string
	err := tx.QueryRow(ctx, `SELECT gate_good_host FROM bot_routines WHERE id = $1`, routine).Scan(&host)
	return host, err
}

// gatePlace is the host that the gate of routine prefers: its good host (gatePassedTx) when it has
// one, else gateHost's. stay is false so a bot without keep_host spills when that host is short of
// room, while a bot with keep_host still stays (host_choice.go).
func gatePlace(ctx context.Context, tx pgx.Tx, botID, routine string) (host string, stay bool, err error) {
	if host, err = gateGoodHost(ctx, tx, routine); err != nil || host != "" {
		return host, false, err
	}
	host, err = gateHost(ctx, tx, botID, routine)
	return host, false, err
}

// gateMaySettle is the good host that a pass of routine r's gate, about to be sent, replaces ("" for none yet), or nil: then it changes
// nothing. It may when the gate has no good host, when its bot's host (pinned) was set by hand, or when the good one is archived or may no longer run bots.
// It may not on a stand-in, while the good host is only down: a gate that could not read what it watches (a tool is missing, SSH
// is refused) may answer quietly all the same, and nothing in a verdict tells the two apart. A routine with a host of its own needs no good one.
func gateMaySettle(ctx context.Context, tx pgx.Tx, r Routine, pinned, good string) (*string, error) {
	switch {
	case r.Host != "":
		return nil, nil
	case good == "" || pinned != "":
		return &good, nil
	}
	var stands bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND bot_turns_allowed AND archived_at IS NULL)`, good).Scan(&stands); err != nil || stands {
		return nil, err
	}
	return &good, nil
}

// gatePassedTx confirms, with the good verdict of firing's gate, what was settled when it was sent (gateMaySettle): its host is
// now the gate's good one. Not with anything on stderr, nor when another gate has settled since. One sent
// before the routine's own host or gate command was changed may not either (updateRoutineTx).
func gatePassedTx(ctx context.Context, tx pgx.Tx, firing int64, g *hostclient.BotGateResult) error {
	if g.Stderr != "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routines r SET gate_good_host = c.host FROM bot_routine_firings f JOIN commands c ON c.id = f.gate_command_id
		WHERE f.id = $1 AND r.id = f.routine_id AND r.gate_good_host = f.gate_settles_over`, firing)
	return err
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
		// The routine before its firing, as an edit of it (updateRoutineTx) and FireDue lock them: the other way round two could wait for each other.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bot_routines WHERE id = (SELECT routine_id FROM bot_routine_firings WHERE gate_command_id = $1 AND status = 'gating') FOR UPDATE`, commandID); err != nil {
			return nil, err
		}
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
			_, p, err := routineFailedTx(ctx, tx, routineID, "", firing, now)
			if err != nil {
				return nil, err
			}
			var rStatus string
			if err := tx.QueryRow(ctx, `SELECT status FROM bot_routines WHERE id = $1`, routineID).Scan(&rStatus); err != nil {
				return nil, err
			}
			if p == nil && rStatus == RoutineActive && gateErrors >= gateErrorAlertAfter && alertedAt == nil {
				if gateErrors == gateErrorAlertAfter {
					if err := routineNoticeSource(ctx, tx, routineID, "", firing); err != nil {
						return nil, err
					}
				}
				p, err = tryGateErrorAlertTx(ctx, tx, account, routineID, botID, rName, gateErrors, failure, UrgencyNormal, now)
				if err != nil {
					return nil, err
				}
			}
			return addPending(nil, p), publish(ctx, tx, account, botID)
		}
		g := c.result.Gate
		if err := gatePassedTx(ctx, tx, firing, g); err != nil {
			return nil, err
		}
		if err := resetGateFailures(ctx, tx, routineID, wake); err != nil {
			return nil, err
		}
		summary := clipText(g.Summary, 2000)
		if !wake {
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'gate_skipped', reason = $2, gate_summary = $2 WHERE id = $1`,
				firing, summary); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, account, botID)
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
