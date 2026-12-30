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
// side: a thread's chat and goal turns are one lane, each routine's turns another, and the bot's
// reflections one more (bot_turns.lane_id).
// The main chat works in the bot's main folder on its host; every other lane has a folder of its
// own, on a host that keeps them (hosts.bot_lanes). On an older host every turn works in the main
// folder, so there they still run one at a time.

// DefaultMaxTurns is how many turns of a bot with bots.max_turns IS NULL run at once: kept at 1 so
// existing bots never change concurrency on deploy. New bots start at NewBotDefaultMaxTurns.
const DefaultMaxTurns = 1

// NewBotDefaultMaxTurns is how many turns a newly created bot runs at once when maxTurns is not
// set: two lets the owner chat while a goal or routine works, with one place always kept for chat.
// Pass maxTurns: 1 for a single-lane bot (such as a canary); an attached Paseo checkout still runs
// one turn at a time regardless (oneAtATime).
const NewBotDefaultMaxTurns = 2

// maxMaxTurns is the most a bot may be set to.
const maxMaxTurns = 20

// laneCollectWindow is how long after a turn in its own folder ended its files may still be
// fetched. An older server never fetches them (a revert), so it is long; each is tried once.
const laneCollectWindow = "7 days"

// errFolderBusy: the turn's host has only the bot's main folder for it, and another turn has it.
var errFolderBusy = errors.New("the bot's folder is in use")

// DefaultMaxGoals is how many goals of a bot with bots.max_goals IS NULL run at once, and maxMaxGoals the most
// a bot may be set to. The migration that made the column has both.
const (
	DefaultMaxGoals = 2
	maxMaxGoals     = 5
)

// goalsAtOnce is how many of b's goals run (active or auditing) at once, the others queued: bot_goal_limit in
// SQL, which the database holds. Goals that shared a checkout would each find the other's half-done work in it.
func (b Bot) goalsAtOnce() int {
	if b.sharesCheckout() {
		return 1
	}
	if b.MaxGoals > 0 {
		return b.MaxGoals
	}
	return DefaultMaxGoals
}

// goalPlaces is how many of b's goal rounds can be at work at once: the places hasPlace leaves them.
func (b Bot) goalPlaces() int {
	if b.oneAtATime() {
		return 1
	}
	return max(b.turnsAtOnce()-1, 1)
}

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
	case b.OwnerMain || !b.oneAtATime():
		return "; you can keep chatting here."
	case b.sharesCheckout():
		return ". Messages here wait for the round at work, as this bot's turns share one checkout."
	}
	return ". Messages here wait for the round at work; to chat meanwhile, let it run more turns at once: `intelligence bot update " + b.Slug + " --max-turns 3`."
}

// uncollectedLane is the condition on a finished turn (alias a, or "") whose own folder still holds
// what it changed, as of now (an SQL expression).
func uncollectedLane(a, now string) string {
	return strings.NewReplacer("~", a, "$now", now).Replace(`(~own_folder AND ~status IN ('succeeded', 'failed') AND ~collected_at IS NULL AND ` + hadAgent("~") + `
		AND ~finished_at > $now::timestamptz - interval '` + laneCollectWindow + `')`)
}

// hadAgent is the condition that a finished turn (alias a) had an agent, though one in a container may have ended before the
// server knows which (endedStartTx).
func hadAgent(a string) string {
	return strings.ReplaceAll(`(~agent_id <> '' OR ~runtime = 'container' AND ~running_at IS NOT NULL)`, "~", a)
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
		OR a.settled_at IS NULL AND ` + hadAgent("a.") + ` AND a.finished_at > ` + now + `::timestamptz - interval '1 day'))`
}

// heldByWork is the condition that a turn a, as of now, has an agent and keeps the folder it works in
// (blocksNextTurn). A turn that is only starting has none yet, and may never get one.
func heldByWork(now string) string {
	return `(a.status <> 'starting' AND ` + blocksNextTurn(now) + `)`
}

// goalBusy is the condition on a goal g, as of now, that holds back its next round: its thread has
// a turn queued or one that blocks the next, or the turn of the bot that made it is still at work.
// A message there that waits to be tried again holds the goal up no more than another thread does, nor does
// an away turn whose computer died.
func goalBusy(now string) string {
	return `(EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = g.bot_id AND a.lane_id = g.thread_id AND (a.status = 'queued'
				AND (a.start_retry_at IS NULL OR a.start_retry_at <= ` + now + ` OR a.goal_id = g.id) OR ` + blocksNextTurn(now) + `))
		OR EXISTS (SELECT 1 FROM bot_turns s WHERE s.id = g.source_turn_id AND s.bot_id = g.bot_id AND s.status IN ('starting', 'running')
				AND NOT (s.away AND host_off(s.host, ` + now + `) <> '')))`
}

// ofMainChat is the condition on a turn a that it is its bot's main chat's own, not that of a routine
// that posts there.
func ofMainChat(a string) string {
	return a + `.lane_id = (SELECT h.id FROM bot_threads h WHERE h.bot_id = ` + a + `.bot_id AND h.is_default)`
}

// hasPlace is the condition that the bot b of a queued turn t has a place for it; n (an SQL
// expression) is how many of its turns run at once. One place is always left for chat. A bot whose main chat is
// the owner's alone (owner_main) keeps that place for the main chat, beside what else it runs: the owner waits for
// none of it. Topics' turns take none of these places (topicWaits), nor do away ones (routine_host.go), of which one runs at a time. Places in the function are counted as mustWait counts them.
func hasPlace(t, b, n string) string { return hasPlaceBeside(t, b, n, `'starting', 'running'`) }

// carriesOwnerAnswer is the condition on a turn t that it carries the owner's own answer to a post
// (copied from the main chat by passAnswerOnTx, bot_messages.copy_of_message_id), so it may use
// the last free place just as a from_owner turn may without changing what from_owner means.
func carriesOwnerAnswer(t string) string {
	return `EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = ` + t + `.id AND m.copy_of_message_id IS NOT NULL)`
}

// hasPlaceBeside is hasPlace with only the turns of the given statuses (an SQL list) taking places.
func hasPlaceBeside(t, b, n, statuses string) string {
	active := func(and string) string {
		return `(SELECT count(*) FROM bot_turns r WHERE r.bot_id = ` + t + `.bot_id AND r.kind <> 'comms' AND NOT r.away AND r.status IN (` + statuses + `)` + and + `)`
	}
	return `CASE WHEN ` + awayTurn(t) + ` THEN NOT EXISTS (SELECT 1 FROM bot_turns r WHERE r.bot_id = ` + t + `.bot_id AND r.away AND r.status IN (` + statuses + `))
		WHEN ` + b + `.owner_main THEN ` + ofMainChat(t) + ` OR ` + active(` AND NOT `+ofMainChat("r")) + ` < greatest(` + n + ` - 1, 1)
			OR (` + t + `.from_owner OR ` + carriesOwnerAnswer(t) + `) AND ` + t + `.kind = 'message' AND ` + active("") + ` < ` + n + `
		ELSE ` + active("") + ` < CASE WHEN ` + t + `.kind = 'message' THEN ` + n + ` ELSE greatest(` + n + ` - 1, 1) END END`
}

// topicWaits is the condition on a queued topic's turn t (of bot b, which runs places turns at once),
// as of now, that keeps it queued: it runs in what the bot's own work leaves free. That work is every
// turn that is no topic's, on either side of a bot with owner_main: none of it may be due (it goes first,
// however long the topic waited; but a reflection, which goes last of all), nor have the last place that is not chat's; for a bot that runs one turn
// at a time, none may be at work. And a bot answers one topic at a time. The other way round nothing waits: a
// topic's turn has a folder of its own, and no check of the bot's own work counts it (blocksNextTurn's users).
// An away turn is none of that work: the two do not wait for each other.
func topicWaits(places, now string) string {
	return topicWaitsFor(places, now, blocksNextTurn(now), `'starting', 'running'`, "true")
}

// topicWaitsForWork is topicWaits counting only turns that have an agent, and the bot's own queued work only
// where it waits for one too (waitsForWork): what is starting, or due, may be as unable to start as the topic's turn.
func topicWaitsForWork(places, now string) string {
	return topicWaitsFor(places, now, heldByWork(now), "'running'", waitsForWork("q", places, now))
}

// topicWaitsFor is topicWaits where held is the condition that a turn a keeps its folder, statuses (an SQL
// list) are those of the turns at work, and due is a further condition on a queued turn q that goes first.
func topicWaitsFor(places, now, held, statuses, due string) string {
	return `(EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id AND (a.lane_id = t.lane_id
				OR a.kind <> 'comms' AND NOT a.away AND ` + oneAtATimeSQL(places) + `) AND ` + held + `)
		OR EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.id <> t.id AND a.kind = 'comms' AND a.status IN (` + statuses + `))
		OR EXISTS (SELECT 1 FROM bot_turns q WHERE q.bot_id = t.bot_id AND q.kind NOT IN ('comms', 'reflect') AND q.status = 'queued'
			AND (q.start_retry_at IS NULL OR q.start_retry_at <= ` + now + `) AND NOT ` + awayTurn("q") + ` AND ` + due + `)
		OR (SELECT count(*) FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.kind <> 'comms' AND NOT a.away AND a.status IN (` + statuses + `)) >= greatest(` + places + ` - 1, 1))`
}

// waitsForWork is the condition that a queued turn t of bot b that is no topic's waits, as of now, for one
// that has an agent: its lane's, the bot's only one, or one that has the place it needs. An away one waits for
// its lane's or for another away one, and no other waits for that.
func waitsForWork(t, places, now string) string {
	return `(EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = ` + t + `.bot_id AND a.kind <> 'comms' AND ` + heldByWork(now) + `
				AND (a.lane_id = ` + t + `.lane_id OR NOT b.owner_main AND NOT a.away AND NOT ` + awayTurn(t) + ` AND ` + oneAtATimeSQL(places) + `)) -- owner_main shares no checkout
			OR NOT (` + hasPlaceBeside(t, "b", places, "'running'") + `))`
}

// oneAtATimeSQL is Bot.oneAtATime of b in SQL.
func oneAtATimeSQL(places string) string {
	return `(` + places + ` = 1 OR b.runtime = 'paseo' AND (b.repo <> '' OR b.repo_url <> ''))`
}

// turnRank is what a queued turn t of bot b goes before, lowest first: chat before goal rounds and
// routines, those before topics, and a reflection last. With owner_main also the main chat before the rest, there the
// owner's own words and answers to posts, then other urgent messages, then other messages.
func turnRank(t, b string) string {
	return `CASE WHEN ` + t + `.kind = 'reflect' THEN 6 WHEN ` + t + `.kind = 'comms' THEN 5 WHEN ` + t + `.kind <> 'message' THEN 4 WHEN NOT ` + b + `.owner_main THEN 0 WHEN ` + ofMainChat(t) + ` THEN 0 WHEN ` + t + `.from_owner OR ` + carriesOwnerAnswer(t) + ` THEN 1
		WHEN ` + t + `.urgent THEN 2 ELSE 3 END`
}

// dispatchSQL is the turns that dispatch starts, in their order: at most $1, as of $2, where a bot with no
// max_turns runs $3 at once. A run already waiting on an offline computer takes only a spare
// place in the batch, to refresh its reason. Its first try and its first pass back keep their rank.
func dispatchSQL() string {
	return `SELECT q.id::text, q.account_id FROM (
			SELECT DISTINCT ON (t.bot_id, t.lane_id) t.id, t.account_id, t.created_at,
				` + turnRank("t", "b") + ` AS rank,
				t.start_delayed_since IS NOT NULL AND EXISTS (SELECT 1 FROM bot_routines r
					WHERE r.id = t.routine_id AND r.host <> b.host AND host_off(r.host, $2) <> '') AS waiting_for_host,
				(t.kind = 'comms' OR ` + hasPlace("t", "b", "coalesce(b.max_turns, $3::int)") + `) AS place FROM bot_turns t JOIN bots b ON b.id = t.bot_id
			WHERE t.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
			  AND coalesce(CASE WHEN t.kind = 'comms' THEN t.topic_due_at ELSE t.start_retry_at END, $2) <= $2
			  AND (t.kind <> 'comms' OR NOT ` + topicWaits("coalesce(b.max_turns, $3::int)", "$2") + `)
			  AND NOT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.lane_id = t.lane_id AND ` + blocksNextTurn("$2") + `)
			ORDER BY t.bot_id, t.lane_id, CASE WHEN b.owner_main THEN ` + turnRank("t", "b") + ` END, t.created_at, t.id) q
		WHERE q.place ORDER BY q.waiting_for_host, q.rank, q.created_at, q.id LIMIT $1`
}

// dispatch starts the next queued turn of each free lane of each active bot, in turnRank's order, while
// the bot has a place for it. In a lane that is the oldest one, but with owner_main turnRank decides there
// too: all of the background is one lane. A turn whose start failed is left out until its next try is due, so it
// holds up no other, of its lane or another. startTurn checks all of it again under the bot's lock.
func (e *Engine) dispatch(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, dispatchSQL(), engineBatch, e.Store.now(), DefaultMaxTurns)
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
// another turn has the bot's main folder. away: it goes to its routine's own host. b must be locked.
func (e *Engine) mustWait(ctx context.Context, tx pgx.Tx, b Bot, t Turn, lane string, away bool, now time.Time) (wait, mainBusy bool, err error) {
	if t.Kind == KindComms {
		err := tx.QueryRow(ctx, `SELECT `+topicWaits("$2::int", "$3")+` FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE t.id = $1`, t.ID, b.turnsAtOnce(), now).Scan(&wait)
		return wait, false, err
	}
	if away {
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = $1 AND a.id <> $2
			AND (a.lane_id = $3::uuid AND `+blocksNextTurn("$4")+` OR a.away AND a.status IN ('starting', 'running')))`, b.ID, t.ID, lane, now).Scan(&wait)
		return wait, false, err
	}
	var laneBusy, anyBusy bool
	var active, background int
	if err := tx.QueryRow(ctx, `SELECT coalesce(bool_or(a.lane_id = $2::uuid), false), count(*) > 0, coalesce(bool_or(NOT a.own_folder AND a.runtime <> 'container'), false),
			count(*) FILTER (WHERE a.status IN ('starting', 'running')), count(*) FILTER (WHERE a.status IN ('starting', 'running') AND a.lane_id::text <> $4)
		FROM bot_turns a WHERE a.bot_id = $1 AND a.kind <> 'comms' AND (NOT a.away OR a.lane_id = $2::uuid) AND `+blocksNextTurn("$3"), b.ID, lane, now, b.DefaultThreadID).Scan(&laneBusy, &anyBusy, &mainBusy, &active, &background); err != nil {
		return false, false, err
	}
	if b.OwnerMain { // hasPlace
		n := b.turnsAtOnce()
		ownerAnswer := false
		if t.Kind == "message" && !t.FromOwner {
			if err := tx.QueryRow(ctx, `SELECT `+carriesOwnerAnswer("t")+` FROM bot_turns t WHERE t.id = $1`, t.ID).Scan(&ownerAnswer); err != nil {
				return false, false, err
			}
		}
		place := lane == b.DefaultThreadID || background < max(n-1, 1) || (t.FromOwner || ownerAnswer) && t.Kind == "message" && active < n
		return laneBusy || !place, mainBusy, nil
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

// otherTurns is botID's turns at work beside turn, but for a reflection: it is no one else's concern.
func otherTurns(ctx context.Context, tx pgx.Tx, botID, turn string) ([]OtherTurn, error) {
	rows, err := tx.Query(ctx, `SELECT t.kind, coalesce(g.title, r.name, th.title), th.is_default FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
			LEFT JOIN bot_goals g ON g.id = t.goal_id LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.bot_id = $1 AND t.id <> $2 AND t.kind <> 'reflect' AND t.status IN ('starting', 'running') ORDER BY t.created_at, t.id LIMIT 20`, botID, turn)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OtherTurn, error) {
		var o OtherTurn
		return o, r.Scan(&o.Kind, &o.Title, &o.Main)
	})
}

// gateArgs run command as routine's gate, or with no routine as one being written. A routine's
// runs in its lane's folder (one on a host of its own always has one), with the bot's files as they are now unless its turn is at work there:
// the routine itself, the bot's other threads and the owner all change them between its turns. A container
// bot's gate has a container of its own, so it always gets them.
func (e *Engine) gateArgs(ctx context.Context, tx pgx.Tx, b Bot, routine, command string, now time.Time) (hostclient.BotGateRunArgs, error) {
	args := hostclient.BotGateRunArgs{BotID: b.ID, Command: command}
	if b.Runtime == RuntimeContainer {
		err := addGateFiles(ctx, tx, b.ID, &args)
		return args, err
	}
	if routine == "" {
		return args, nil
	}
	if away, err := awayHost(ctx, tx, b, Turn{RoutineID: &routine}); err != nil || away == "" && !b.ownFolder(routine) {
		return args, err
	}
	args.LaneID = strings.ToLower(routine)
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = $1 AND a.lane_id = $2::uuid AND `+blocksNextTurn("$3")+`)`,
		b.ID, routine, now).Scan(&busy); err != nil || busy {
		return args, err
	}
	err := addGateFiles(ctx, tx, b.ID, &args)
	return args, err
}

// addGateFiles puts the bot's files in args, as far as they fit.
func addGateFiles(ctx context.Context, tx pgx.Tx, botID string, args *hostclient.BotGateRunArgs) error {
	rows, err := tx.Query(ctx, `SELECT path, content FROM bot_files WHERE bot_id = $1 ORDER BY `+sentFileOrder, botID)
	if err != nil {
		return err
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hostclient.BotFile])
	if err != nil {
		return err
	}
	room := sendRoom{hostclient.BotMaxFiles, maxSentFileBytes}
	for _, f := range files {
		switch {
		case hostclient.BotFilePath(f.Path) != nil:
		case room.take(f.Content):
			args.Files = append(args.Files, f)
		case hostclient.BotSkillCompanion(f.Path):
			args.KeepFiles = append(args.KeepFiles, f.Path)
		}
	}
	return nil
}

// dropGateFiles takes the bot's files out of a finished bot_gate_run: a gate runs often, and the
// queue keeps its commands.
func (e *Engine) dropGateFiles(ctx context.Context, commandID string) error {
	_, err := e.Store.DB.Exec(ctx, `UPDATE commands SET args = args - 'files' WHERE id = $1 AND kind = $2 AND args ? 'files'`, commandID, hostclient.BotGateRunKind)
	return err
}
