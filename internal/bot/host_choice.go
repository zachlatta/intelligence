package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Which host a bot's turn or gate goes to (README, Bots: Which host). First of all a host must be allowed to run bots
// (hosts.bot_turns_allowed), however the turn comes to it: a turn carries the bot's private files and chats.
// Only then does room count.

// HostRoom says which of hosts has the most room for a bot's turn, best first (workflow.Engine).
type HostRoom interface {
	BotRoomsTx(ctx context.Context, tx pgx.Tx, hosts []string) ([]workflow.BotRoom, error)
}

// notAllowed is why nothing of a bot's runs on host.
func notAllowed(host string) string {
	return "its computer " + host + " is not allowed to run bot turns (allow it on the account page, or with `intelligence hosts bot-turns " + host + " on`)"
}

// noHost is ErrNoHost, with why.
func noHost(why string) error {
	return &Error{Status: ErrNoHost.Status, Msg: ErrNoHost.Msg + ": " + why, noHost: true}
}

// Is makes every error of noHost an ErrNoHost.
func (e *Error) Is(target error) bool { return target == error(ErrNoHost) && e.noHost }

// mayRunBots reports whether bots' turns may run on host.
func mayRunBots(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT bot_turns_allowed FROM hosts WHERE name = $1), false)`, host).Scan(&ok)
	return ok, err
}

// alwaysOnHosts are the hosts a bot with none of its own may be sent to, prefer first, then by name: allowed to
// run bots, and not one that comes and goes (hosts.intermittent), which sleeps under its work. None is ErrNoHost.
func alwaysOnHosts(ctx context.Context, tx pgx.Tx, account int64, prefer string, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT h.name FROM hosts h JOIN host_keys k ON k.host = h.name
		WHERE k.account_id = $1 AND h.bot_turns_allowed AND h.archived_at IS NULL AND NOT h.draining AND NOT h.ephemeral AND NOT h.intermittent
		  AND h.connected AND h.last_seen > $3::timestamptz - interval '1 minute'
		ORDER BY h.name = $2 DESC, h.name`, account, prefer, now)
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err == nil && len(hosts) == 0 {
		err = noHostUp(ctx, tx, account, now)
	}
	return hosts, err
}

// hostWhy is what keeps an allowed host h from a bot's work as of now, in SQL.
func hostWhy(now string) string {
	return `CASE WHEN h.draining THEN 'its computer ' || h.name || ' is being put away'
				WHEN h.ephemeral OR h.intermittent THEN 'its computer ' || h.name || ' is not one that is always on'
				ELSE coalesce(nullif(host_off(h.name, ` + now + `), ''), 'its computer ' || h.name || ' is not ready') END`
}

// noHostUp is ErrNoHost with why none of the account's hosts takes a bot's turn now: what is wrong with each that
// may, or that none may.
func noHostUp(ctx context.Context, tx pgx.Tx, account int64, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT `+hostWhy("$2")+`
		FROM hosts h JOIN host_keys k ON k.host = h.name
		WHERE k.account_id = $1 AND h.bot_turns_allowed AND h.archived_at IS NULL ORDER BY h.name LIMIT $3`, account, now, maxHostWhys)
	if err != nil {
		return err
	}
	whys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(whys) == 0 {
		return noHost("none of this account's computers is allowed to run bot turns: allow one on the account page, or with `intelligence hosts bot-turns <host> on`")
	}
	return noHost(strings.Join(whys, "; ") + ". No other computer is allowed to run bot turns")
}

// placing is what counts when a host is chosen for a bot's work.
type placing struct {
	bot    Bot
	prefer string // where the bot's folder is
	warm   bool   // an agent or gate there may go on with the work: it stays there while that host is not short of room
	agent  bool   // it is an agent: it stays also while that host is short of processors alone, since elsewhere it would start over
	loaded bool   // and one that is loaded: it stays also while that host only has no memory for one more
	stay   bool   // it stays there however full that is: its agent is at work there, or a keep_host bot's gate on its good host
}

// hosts are the hosts that work placed at may go to, best first. A bot that keeps its host (bots.keep_host), or
// has a checkout on it, is not moved for room.
func (p PaseoLauncher) hosts(ctx context.Context, tx pgx.Tx, account int64, at placing, now time.Time) ([]string, error) {
	hosts, err := alwaysOnHosts(ctx, tx, account, at.prefer, now)
	there := len(hosts) > 0 && hosts[0] == at.prefer
	if err != nil || p.Room == nil || len(hosts) < 2 || at.bot.KeepHost || at.bot.sharesCheckout() {
		return hosts, err
	}
	rooms, err := p.Room.BotRoomsTx(ctx, tx, hosts)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rooms))
	for _, r := range rooms {
		if there && r.Host == at.prefer && (at.stay || at.warm && r.Short == "" || at.agent && r.OnlyCPU || at.loaded && r.Holds) {
			out = slices.Insert(out, 0, r.Host)
			continue
		}
		out = append(out, r.Host)
	}
	return out, nil
}

// gateRanOn is the host that ran the gate which woke turn id, or "".
func gateRanOn(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	var host string
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT c.host FROM bot_routine_firings f JOIN commands c ON c.id = f.gate_command_id WHERE f.turn_id = $1 ORDER BY f.id DESC LIMIT 1), '')`, id).Scan(&host)
	return host, err
}

// A lane's turns run one at a time (bot_turns_one_active), but an agent may go on after its turn ended: a stop that
// did not reach its host, or work of its own that it left running. While the lane stays on one host that is one agent, or one folder that the
// host guards. On two hosts nothing would keep the two apart, so the server does.

// errAtWorkElsewhere: agents of the turn's lane are still at work on other hosts than the one it would go to.
type errAtWorkElsewhere struct{ agents []laneAgent }

func (errAtWorkElsewhere) Error() string {
	return "an agent of its thread is still at work on another computer"
}

type laneAgent struct{ Host, Agent string }

// onlyReloaded is the condition on an agent g that is initializing that it is loaded anew with nothing to do, as a host does with a
// warm agent ahead of its next turn (hostclient's early reloads), which may take a minute: the host said that it was idle after its last message
// (transcripts.whole_at), and the server has sent it none since. A host that never says so has it at work.
const onlyReloaded = `EXISTS (SELECT 1 FROM transcripts w WHERE w.host = g.host AND w.agent_id = g.id AND w.whole_at >= g.last_user_message_at
		AND NOT EXISTS (SELECT 1 FROM commands s WHERE s.host = g.host AND s.created_at > w.whole_at AND s.status IN ('queued', 'sent', 'running', 'succeeded')
			AND (s.kind = 'bot_turn_start' AND s.args->>'reuseAgentId' = g.id OR s.kind = 'send_message' AND s.args->>'agentId' = g.id)))`

// atWorkSQL is the condition on an ended turn a that its agent g, on host h, is still at work there, as h says now ($1), and
// for no other turn: not one that is only reloaded (onlyReloaded), and the main chat's old agent may go on in the background, or the other way round (sessionOf).
var atWorkSQL = `a.status IN ('succeeded', 'failed', 'canceled') AND a.runtime = 'paseo' AND a.agent_id <> '' AND a.finished_at > $1::timestamptz - interval '7 days'
	AND g.host = a.host AND g.id = a.agent_id AND (g.status = 'running' OR g.status = 'initializing' AND NOT ` + onlyReloaded + `)
	AND h.name = a.host AND h.connected AND h.last_seen > $1::timestamptz - interval '1 minute'
	AND NOT ` + agentInUse("a.host", "a.agent_id")

// laneFreeFor refuses, with errAtWorkElsewhere, a start of lane on host while an agent of it works on another.
func laneFreeFor(ctx context.Context, tx pgx.Tx, lane, host string, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT a.host, a.agent_id FROM bot_turns a, agents g, hosts h WHERE a.lane_id = $2::uuid AND a.host <> $3 AND `+atWorkSQL+` ORDER BY 1, 2`, now, lane, host)
	if err != nil {
		return err
	}
	agents, err := pgx.CollectRows(rows, pgx.RowToStructByPos[laneAgent])
	if err != nil || len(agents) == 0 {
		return err
	}
	return errAtWorkElsewhere{agents}
}

// stopAgainAfter is how long an agent that was told to stop has before it is told again.
const stopAgainAfter = time.Minute

// stopOnceTx is stopAgentTx, unless a stop is on its way there or was sent less than stopAgainAfter ago, whatever came of it.
func stopOnceTx(ctx context.Context, tx pgx.Tx, a laneAgent, now time.Time) error {
	var sent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = $2 AND args->>'agentId' = $3
		AND (status IN ('queued', 'sent', 'running') AND expires_at > $4 OR created_at > $5))`, a.Host, hostclient.CancelAgentKind, a.Agent, now, now.Add(-stopAgainAfter)).Scan(&sent); err != nil || sent {
		return err
	}
	return stopAgentTx(ctx, tx, a.Host, a.Agent, now)
}

// waitsForAgentsTx has turn t wait until agents, of its lane, have stopped, and stops them.
func waitsForAgentsTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, agents []laneAgent, now time.Time) error {
	var hosts []string
	for _, a := range agents {
		if err := stopOnceTx(ctx, tx, a, now); err != nil {
			return err
		}
		if !slices.Contains(hosts, a.Host) {
			hosts = append(hosts, a.Host)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET agent_wait_since = $2 WHERE id = $1 AND agent_wait_since IS NULL`, t.ID, now); err != nil {
		return err
	}
	if t.Kind == KindReflect { // nobody waits for it
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE bot_turns SET start_delayed_since = coalesce(start_delayed_since, $2), error = $3
		WHERE id = $1 AND (start_delayed_since IS NULL OR error <> $3)`, t.ID, now, couldNotStart+"its thread's last agent is still at work on "+strings.Join(hosts, " and ")+", and is being stopped")
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return publish(ctx, tx, account, t.BotID)
}

// A turn waits agentWaitMax for the agents of its lane to stop, and up to alertGrace more for the owner to be told that it cannot
// start (alertDelayed), which comes later in a pass than the starts.
const (
	agentWaitMax = alertAfter
	alertGrace   = 30 * time.Second
)

// agentWaitOverTx reports whether turn id has waited as long as it may for the agents of its lane to stop.
func agentWaitOverTx(ctx context.Context, tx pgx.Tx, id string, now time.Time) (bool, error) {
	var since *time.Time
	var told bool
	if err := tx.QueryRow(ctx, `SELECT agent_wait_since, start_alerted FROM bot_turns WHERE id = $1`, id).Scan(&since, &told); err != nil || since == nil {
		return false, err
	}
	waited := now.Sub(*since)
	return waited >= agentWaitMax+alertGrace || told && waited >= agentWaitMax, nil
}

// oneHost is the host that all of agents are on, or "".
func oneHost(agents []laneAgent) string {
	if len(agents) == 0 || slices.ContainsFunc(agents, func(a laneAgent) bool { return a.Host != agents[0].Host }) {
		return ""
	}
	return agents[0].Host
}

// onlyOn refuses unless host, where the lane's last agent goes on, is among hosts, which may take the turn.
func onlyOn(ctx context.Context, tx pgx.Tx, hosts []string, host string, now time.Time) error {
	if slices.Contains(hosts, host) {
		return nil
	}
	ok, err := mayRunBots(ctx, tx, host)
	if err != nil {
		return err
	}
	if !ok {
		return &Error{Status: 409, Msg: notAllowed(host)}
	}
	var why string
	if err := tx.QueryRow(ctx, `SELECT `+hostWhy("$2")+` FROM hosts h WHERE h.name = $1`, host, now).Scan(&why); err != nil {
		return err
	}
	return &Error{Status: 409, Msg: why}
}

// stuckAgents is why a turn is given up on once agents of its lane would not stop: a second one never starts while they are
// at work. why is what keeps the turn from host, the one host they are on; "" when they are on several.
func stuckAgents(agents []laneAgent, host, why string) string {
	var hosts []string
	for _, a := range agents {
		if !slices.Contains(hosts, a.Host) {
			hosts = append(hosts, a.Host)
		}
	}
	msg := "its thread's last agent is still at work on " + strings.Join(hosts, " and ") + ", though it was told to stop for 10 minutes, and no second one starts on another computer meanwhile"
	if why != "" {
		msg += ". The turn cannot go to " + host + " either: " + why
	}
	return msg + ". Stop the agent there, then retry"
}

// stopElsewhere stops each agent of a lane that is at work on one host while the lane's turn runs on another: its host was
// lost, the lane went on without it, and now it is back.
func (e *Engine) stopElsewhere(ctx context.Context) error {
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT a.host, a.agent_id FROM bot_turns r, bot_turns a, agents g, hosts h
		WHERE r.status IN ('starting', 'running') AND a.lane_id = r.lane_id AND a.host <> r.host AND `+atWorkSQL+` ORDER BY 1, 2`, now)
	if err != nil {
		return err
	}
	agents, err := pgx.CollectRows(rows, pgx.RowToStructByPos[laneAgent])
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range agents {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) { return nil, stopOnceTx(ctx, tx, a, now) }))
	}
	return errors.Join(errs...)
}
