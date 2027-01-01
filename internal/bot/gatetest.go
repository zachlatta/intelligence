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
)

// Testing a gate (README, Bots: Routines): the owner, or an agent, runs a routine's gate command
// (or one being written) on the bot's host as a scheduled slot would, and reads what it said,
// before trusting it with a schedule. It costs no model: it never fires the routine, records no
// firing, queues no turn and leaves the routine's failure count alone. Only its bot_gate_run
// command (and, for an agent, its token's use) is written.

// DefaultGateTestWait is how long a gate test waits for the host's answer: the gate's own 30s
// limit, and a little for the command to reach the host and come back.
const DefaultGateTestWait = 35 * time.Second

// gateTestTTL is how long a gate test's command waits for a host to take it.
const gateTestTTL = time.Minute

// containerGateRoom is how much longer both are for a container bot's gate, whose container starts
// first and goes before the host answers.
const containerGateRoom = 45 * time.Second

// GateTest is a gate test's answer: whether its verdict is one a routine acts on (OK: exit 0, a
// valid JSON verdict, no error), what the verdict said, and what the gate printed.
type GateTest struct {
	OK         bool            `json:"ok"`
	ValidJSON  bool            `json:"validJson"`
	WakeAgent  bool            `json:"wakeAgent"`
	ExitCode   int             `json:"exitCode"`
	Summary    string          `json:"summary"`
	Data       json.RawMessage `json:"data"`
	Stdout     string          `json:"stdout"`
	Stderr     string          `json:"stderr"`
	Error      string          `json:"error"`
	DurationMs int64           `json:"durationMs"`
	Host       string          `json:"host"`
	CommandID  string          `json:"commandId"`
}

func (e *Engine) gateTestWait(runtime string) time.Duration {
	switch {
	case e.GateTestWait > 0:
		return e.GateTestWait
	case runtime == RuntimeContainer:
		return DefaultGateTestWait + containerGateRoom
	}
	return DefaultGateTestWait
}

// TestGate runs a gate on the account's bot ref's host and waits for what it said: routine id's
// saved gate command, or, with no routine, command (a gate being written). An agent's token needs
// launch or input for a saved gate (ActionBotGateTest) and create for a command of its own
// (ActionBotGateTestCommand), which also runs only where it may change the bot's routines.
func (e *Engine) TestGate(ctx context.Context, account int64, actor Actor, ref, routineID, command string) (GateTest, error) {
	var d Dispatch
	var runtime string
	err := e.Store.change(ctx, account, actor, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, false)
		if err != nil {
			return err
		}
		runtime = b.Runtime
		action := ActionBotGateTestCommand
		if routineID != "" {
			action = ActionBotGateTest
			if command, err = savedGate(ctx, tx, account, b.ID, routineID); err != nil {
				return err
			}
		}
		command = strings.TrimSpace(command)
		switch {
		case command == "":
			return bad("a gate test needs a gate command")
		case len(command) > maxGateBytes || !utf8Valid(command):
			return bad("gate command is longer than %d bytes", maxGateBytes)
		}
		actions, err := e.Store.checkToken(ctx, tx, account, actor, action, b.ID)
		if err != nil {
			return err
		}
		if err := e.Store.recordUse(ctx, tx, account, actor, action, b.ID); err != nil {
			return err
		}
		if routineID == "" {
			if err := tokenMayChange(actor, b, actions); err != nil {
				return err
			}
		}
		prefer, stay, err := gatePlace(ctx, tx, b.ID, strings.TrimSpace(routineID))
		if err != nil {
			return err
		}
		args, err := e.gateArgs(ctx, tx, b, strings.TrimSpace(routineID), command, e.Store.now())
		if err != nil {
			return err
		}
		if id := strings.TrimSpace(routineID); id != "" {
			away, err := awayHost(ctx, tx, b, Turn{RoutineID: &id})
			if err != nil {
				return err
			}
			if err := checkRoutineHost(ctx, tx, b, away); err != nil {
				return err
			}
			b.Host = cmp.Or(away, b.Host)
		}
		ttl := gateTestTTL
		if runtime == RuntimeContainer {
			ttl += containerGateRoom
		}
		d, err = e.launcher(b.Runtime).RunGate(ctx, tx, GateSpec{Account: account, Bot: b, Now: e.Store.now(), PreferHost: prefer, Stay: stay,
			TTL: ttl, Args: args})
		return err
	})
	if err != nil {
		return GateTest{}, err
	}
	return e.awaitGate(ctx, d, e.gateTestWait(runtime))
}

// savedGate is routine id's gate command (no lock: a test changes nothing of the routine's).
func savedGate(ctx context.Context, tx pgx.Tx, account int64, botID, id string) (string, error) {
	id = strings.TrimSpace(id)
	if !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	var gate string
	err := tx.QueryRow(ctx, `SELECT gate_command FROM bot_routines WHERE id = $1::uuid AND bot_id = $2 AND account_id = $3`,
		id, botID, account).Scan(&gate)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(gate) == "" {
		return "", bad("routine %s has no gate command to test", id)
	}
	return gate, nil
}

// awaitGate waits, up to limit, for d's bot_gate_run to finish, and reads its verdict.
func (e *Engine) awaitGate(ctx context.Context, d Dispatch, limit time.Duration) (GateTest, error) {
	out := GateTest{Host: d.Host, CommandID: d.CommandID}
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var changed <-chan struct{}
	if e.Changes != nil {
		var stop func()
		changed, stop = e.Changes.Subscribe(fleet.CommandTopic(d.CommandID)) // before reading: no change is missed
		defer stop()
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		var status, errText string
		var result []byte
		if err := e.Store.DB.QueryRow(ctx, `SELECT status, coalesce(result, 'null'::jsonb), error FROM commands WHERE id = $1`, d.CommandID).
			Scan(&status, &result, &errText); err != nil {
			return out, err
		}
		switch status {
		case hostclient.CommandSucceeded:
			var r hostclient.CommandResult
			if err := json.Unmarshal(result, &r); err != nil || r.Gate == nil {
				out.Error = "the host returned no verdict"
				return out, nil
			}
			return gateTestOf(out, *r.Gate), nil
		case hostclient.CommandFailed, hostclient.CommandExpired:
			out.Error = cmp.Or(errText, "the gate command "+status)
			return out, nil
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out.Error = fmt.Sprintf("host %s did not answer within %s: is it connected?", d.Host, limit)
			return out, nil
		case <-changed:
		case <-tick.C:
		}
	}
}

// gateTestOf fills out with the host's verdict g, failing closed as a scheduled slot does
// (gateOutcome): a verdict OK only when it would be acted on.
func gateTestOf(out GateTest, g hostclient.BotGateResult) GateTest {
	wake, failure := gateOutcome(commandRow{status: hostclient.CommandSucceeded, result: hostclient.CommandResult{Gate: &g}})
	out.ValidJSON, out.ExitCode, out.Summary, out.Data = g.ValidJSON, g.ExitCode, g.Summary, g.Data
	out.Stdout, out.Stderr, out.DurationMs = g.Stdout, g.Stderr, g.DurationMs
	out.OK = failure == "" && g.OK()
	out.WakeAgent = wake && out.OK
	out.Error = cmp.Or(g.Error, failure)
	if !out.OK && out.Error == "" {
		out.Error = "the host reported no valid verdict (update its intelligence binary)"
	}
	return out
}
