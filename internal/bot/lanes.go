package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Lanes (README, Bots: Lanes). A bot's turns run one at a time in each lane, and lanes run side by
// side: a thread's chat and goal turns are one lane, each routine's turns another (bot_turns.lane_id).
// The main chat works in the bot's main folder on its host; every other lane has a folder of its
// own, on a host that keeps them (hosts.bot_lanes). On an older host every turn works in the main
// folder, so there they still run one at a time.

// DefaultMaxTurns is how many turns of one bot run at once unless its maxTurns setting
// (bots.max_turns) says otherwise: more than one is opted into, bot by bot. Three is a goal, a
// routine and a chat; an agent is a process of several hundred MB, and the smallest hosts have
// 8 CPUs and 16 GiB for every bot's and every workflow's agents.
const DefaultMaxTurns = 1

// maxMaxTurns is the most a bot may be set to.
const maxMaxTurns = 20

// laneCollectWindow is how long after a turn in its own folder ended its files may still be
// fetched. An older server never fetches them (a revert), so it is long; each is tried once.
const laneCollectWindow = "7 days"

// errFolderBusy: the turn's host has only the bot's main folder for it, and another turn has it.
var errFolderBusy = errors.New("the bot's folder is in use")

// turnsAtOnce is how many of b's turns run at once, one place always chat's.
func (b Bot) turnsAtOnce() int {
	if b.MaxTurns > 0 {
		return b.MaxTurns
	}
	return DefaultMaxTurns
}

// oneAtATime: b's turns share one folder and never overlap. With a repository attached, its Paseo
// turns would edit one checkout (a container turn has a clone of its own).
func (b Bot) oneAtATime() bool {
	return b.turnsAtOnce() == 1 || b.sharesCheckout()
}

func (b Bot) sharesCheckout() bool {
	return b.Runtime == RuntimePaseo && (b.Repo != "" || b.RepoURL != "")
}

// chatDuringGoal ends the line that says b started a goal: whether its other threads answer
// meanwhile, and if they could, how.
func chatDuringGoal(b Bot) string {
	switch {
	case !b.oneAtATime():
		return "; you can keep chatting here."
	case b.sharesCheckout():
		return ". Messages here wait for the round at work, as this bot's turns share one checkout."
	}
	return ". Messages here wait for the round at work; to chat meanwhile, let it run more turns at once: `intelligence bot update " + b.Slug + " --max-turns 3`."
}

// uncollectedLane is the condition on a finished turn (alias a, or "") whose own folder still holds
// what it changed, as of now (an SQL expression).
func uncollectedLane(a, now string) string {
	return strings.NewReplacer("~", a, "$now", now).Replace(`(~own_folder AND ~status IN ('succeeded', 'failed') AND ~collected_at IS NULL AND ~agent_id <> ''
		AND ~finished_at > $now::timestamptz - interval '` + laneCollectWindow + `')`)
}

// blocksNextTurn is the condition on a turn a, as of now, that keeps the folder it works in: a is
// starting or running, or a finished turn whose workspace is not back yet, its
// bot_workspace_collect queued but not landed or a is not settled (settleTurn queues the
// collect). bot_turn_start rewrites the folder, so starting before the collect has read it would
// lose what a's agent wrote there. settleFinished settles only the last day's turns, so an older
// unsettled one blocks nothing.
func blocksNextTurn(now string) string {
	return `(a.status IN ('starting', 'running') OR ` + uncollectedLane("a.", now) + `
	OR NOT a.own_folder AND a.status IN ('succeeded', 'failed') AND (a.collect_command_id IS NOT NULL AND a.collected_at IS NULL
		OR a.settled_at IS NULL AND a.agent_id <> '' AND a.finished_at > ` + now + `::timestamptz - interval '1 day'))`
}

// goalBusy is the condition on a goal g, as of now, that holds back its next round: its thread has
// a turn queued or one that blocks the next, or the turn of the bot that made it is still at work.
// A message there that waits to be tried again holds the goal up no more than another thread does.
func goalBusy(now string) string {
	return `(EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = g.bot_id AND a.lane_id = g.thread_id AND (a.status = 'queued'
				AND (a.start_retry_at IS NULL OR a.start_retry_at <= ` + now + ` OR a.goal_id = g.id) OR ` + blocksNextTurn(now) + `))
		OR EXISTS (SELECT 1 FROM bot_turns s WHERE s.id = g.source_turn_id AND s.bot_id = g.bot_id AND s.status IN ('starting', 'running')))`
}

// placesFor is how many of a bot's turns may run at once when one of kind is to start (SQL
// expressions, as places is): one place is always left for chat.
func placesFor(kind, places string) string {
	return `CASE WHEN ` + kind + ` = 'message' THEN ` + places + ` ELSE greatest(` + places + ` - 1, 1) END`
}

// dispatch starts the oldest queued turn of each free lane of each active bot, chat first, while
// the bot has a place for it. A turn whose start failed is left out until its next try is due, so it
// holds up no other, of its lane or another. startTurn checks all of it again under the bot's lock.
func (e *Engine) dispatch(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT q.id::text, q.account_id FROM (
			SELECT DISTINCT ON (t.bot_id, t.lane_id) t.id, t.account_id, t.bot_id, t.kind, t.created_at,
				coalesce(b.max_turns, $3::int) AS places FROM bot_turns t JOIN bots b ON b.id = t.bot_id
			WHERE t.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
			  AND (t.start_retry_at IS NULL OR t.start_retry_at <= $2)
			  AND NOT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.lane_id = t.lane_id AND `+blocksNextTurn("$2")+`)
			ORDER BY t.bot_id, t.lane_id, t.created_at, t.id) q
		WHERE (SELECT count(*) FROM bot_turns r WHERE r.bot_id = q.bot_id AND r.status IN ('starting', 'running'))
			< `+placesFor("q.kind", "q.places")+`
		ORDER BY q.kind = 'message' DESC, q.created_at, q.id LIMIT $1`, engineBatch, e.Store.now(), DefaultMaxTurns)
	if err != nil {
		return err
	}
	type cand struct {
		id      string
		account int64
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.id, &c.account)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range list {
		if err := e.startTurn(ctx, c.account, c.id); err != nil {
			errs = append(errs, fmt.Errorf("start bot turn %s: %w", c.id, err))
		}
	}
	return errors.Join(errs...)
}

// mustWait reports whether bot b's queued turn t, in lane, stays queued for now, and whether
// another turn has the bot's main folder. b must be locked.
func (e *Engine) mustWait(ctx context.Context, tx pgx.Tx, b Bot, t Turn, lane string, now time.Time) (wait, mainBusy bool, err error) {
	var laneBusy, anyBusy bool
	var active int
	if err := tx.QueryRow(ctx, `SELECT coalesce(bool_or(a.lane_id = $2::uuid), false), count(*) > 0, coalesce(bool_or(NOT a.own_folder AND a.runtime <> 'container'), false),
			count(*) FILTER (WHERE a.status IN ('starting', 'running'))
		FROM bot_turns a WHERE a.bot_id = $1 AND `+blocksNextTurn("$3"), b.ID, lane, now).Scan(&laneBusy, &anyBusy, &mainBusy, &active); err != nil {
		return false, false, err
	}
	places := b.turnsAtOnce()
	if t.Kind != "message" { // one place is always left for chat
		places = max(places-1, 1)
	}
	return laneBusy || anyBusy && b.oneAtATime() || active >= places, mainBusy, nil
}

// hostKeepsLanes reports whether host gives each lane a folder of its own (hosts.bot_lanes).
func hostKeepsLanes(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT bot_lanes FROM hosts WHERE name = $1), false)`, host).Scan(&ok)
	return ok, err
}

// otherTurns is botID's turns at work beside turn.
func otherTurns(ctx context.Context, tx pgx.Tx, botID, turn string) ([]OtherTurn, error) {
	rows, err := tx.Query(ctx, `SELECT t.kind, coalesce(g.title, r.name, th.title), th.is_default FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
			LEFT JOIN bot_goals g ON g.id = t.goal_id LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.bot_id = $1 AND t.id <> $2 AND t.status IN ('starting', 'running') ORDER BY t.created_at, t.id LIMIT 20`, botID, turn)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OtherTurn, error) {
		var o OtherTurn
		return o, r.Scan(&o.Kind, &o.Title, &o.Main)
	})
}

// gateArgs run command as routine's gate, or with no routine as one being written. A routine's
// runs in its lane's folder, with the bot's files as they are now unless its turn is at work there:
// the routine itself, the bot's other threads and the owner all change them between its turns.
func (e *Engine) gateArgs(ctx context.Context, tx pgx.Tx, b Bot, routine, command string, now time.Time) (hostclient.BotGateRunArgs, error) {
	args := hostclient.BotGateRunArgs{BotID: b.ID, Command: command}
	if routine == "" || b.Runtime != RuntimePaseo || b.oneAtATime() {
		return args, nil
	}
	args.LaneID = strings.ToLower(routine)
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = $1 AND a.lane_id = $2::uuid AND `+blocksNextTurn("$3")+`)`,
		b.ID, routine, now).Scan(&busy); err != nil || busy {
		return args, err
	}
	rows, err := tx.Query(ctx, `SELECT path, content FROM bot_files WHERE bot_id = $1 ORDER BY path`, b.ID)
	if err != nil {
		return args, err
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hostclient.BotFile])
	if err != nil {
		return args, err
	}
	size := 0
	for _, f := range files {
		if hostclient.BotFilePath(f.Path) == nil && size+len(f.Content) <= maxSentFileBytes {
			size += len(f.Content)
			args.Files = append(args.Files, f)
		}
	}
	return args, nil
}

// dropGateFiles takes the bot's files out of a finished bot_gate_run: a gate runs often, and the
// queue keeps its commands.
func (e *Engine) dropGateFiles(ctx context.Context, commandID string) error {
	_, err := e.Store.DB.Exec(ctx, `UPDATE commands SET args = args - 'files' WHERE id = $1 AND kind = $2 AND args ? 'files'`, commandID, hostclient.BotGateRunKind)
	return err
}
