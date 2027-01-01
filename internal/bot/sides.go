package bot

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The two sides of a bot (README, Bots: The main chat). With OwnerMain its main chat is only the
// owner and the bot. All other work goes on in its one background thread, or in a thread of its own
// (goals), and reaches the main chat as a post that says why it needs the owner (owner_posts.go) or
// from a routine they want to read (Routine.PostsToMain).
//
// The background keeps the bot's main folder, and with it the session the main chat had: most of that
// session is background work. The main chat works in a folder of its own.

// backgroundTitle is what the background thread is called.
const backgroundTitle = "Background"

// threadFor is where a message from origin goes when it names no thread: who sent it decides.
func (b Bot) threadFor(origin string) string {
	if origin == OriginOwner {
		return b.DefaultThreadID
	}
	return b.workThread()
}

// workThread is where b's work for anyone but the owner goes on: its background thread, or the main
// chat of a bot without OwnerMain.
func (b Bot) workThread() string {
	if b.OwnerMain && b.BackgroundThreadID != "" {
		return b.BackgroundThreadID
	}
	return b.DefaultThreadID
}

// ownFolder reports whether a turn of b in lane works in a folder of its own rather than in the bot's
// main one, on a host that keeps them (bot_lanes of hosts.features).
func (b Bot) ownFolder(lane string) bool {
	switch {
	case b.Runtime != RuntimePaseo || b.sharesCheckout():
		return false
	case b.OwnerMain && lane == b.DefaultThreadID:
		return true
	case b.OwnerMain && lane == b.BackgroundThreadID:
		return false
	}
	return lane != b.DefaultThreadID && b.turnsAtOnce() > 1
}

// sessionOf is the condition on a turn p of b that its session is one that b's next turn in lane may
// go on with: its lane's, in the folder that turn gets. The main folder's session passes between the
// main chat and the background as OwnerMain is switched (main_seen_id is set on a turn that ran with it
// on). Turning it on again starts a new one in the main chat, as the last one there missed what came between.
func (b Bot) sessionOf(lane string) string {
	const ofMain = `EXISTS (SELECT 1 FROM bot_threads h WHERE h.id = p.lane_id AND h.is_default)`
	own := `p.lane_id = '` + lane + `'::uuid`
	if b.BackgroundThreadID == "" || lane != b.DefaultThreadID && lane != b.BackgroundThreadID {
		return own
	}
	switch {
	case b.OwnerMain && lane == b.DefaultThreadID:
		return `(` + own + ` AND p.main_seen_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM bot_turns o
			WHERE o.lane_id = p.lane_id AND o.main_seen_id IS NULL AND o.started_at > p.started_at))`
	case !b.OwnerMain && lane == b.BackgroundThreadID: // an ordinary thread again
		return `(` + own + ` AND p.own_folder = ` + fmt.Sprint(b.ownFolder(lane)) + `)`
	}
	return `(p.lane_id IN ('` + b.DefaultThreadID + `'::uuid, '` + b.BackgroundThreadID + `'::uuid) AND NOT p.own_folder
		AND NOT (` + ofMain + ` AND p.main_seen_id IS NOT NULL))`
}

// handoffFrom is sessionOf for what a new session in lane is told of the one before it: the main chat's
// is told of the last one there, whatever folder that had.
func (b Bot) handoffFrom(lane string) string {
	if b.OwnerMain && lane == b.DefaultThreadID {
		return `p.lane_id = '` + lane + `'::uuid`
	}
	return b.sessionOf(lane)
}

// switchSidesTx follows a change of bot id's OwnerMain from was to on. No message moves or goes.
//
// On: the background thread is made (once), and what waits there or works in the main chat for anyone
// else goes on in it from its next turn. A turn that is queued or at work for a message stays where it
// is: its answer belongs under the question.
//
// Off: the database posts the decisions that waited behind an open one, as nothing will make them wait any more.
func switchSidesTx(ctx context.Context, tx pgx.Tx, id string, was, on bool, now time.Time) error {
	if was && !on {
		// The database trigger releases waiting posts. The one already displayed
		// must not become a new question if the main chat is enabled again.
		_, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status='released',closed_at=$2 WHERE bot_id=$1 AND reason='decision' AND status='posted'`, id, now)
		return err
	}
	if was == on {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_background, created_by, created_at)
		SELECT b.account_id, b.id, $2, true, 'system', $3 FROM bots b
		WHERE b.id = $1 AND NOT EXISTS (SELECT 1 FROM bot_threads h WHERE h.bot_id = b.id AND h.is_background)`, id, backgroundTitle, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_threads SET archived_at = NULL WHERE bot_id = $1 AND is_background AND archived_at IS NOT NULL`, id); err != nil {
		return err
	}
	const sides = ` FROM bot_threads m, bot_threads w WHERE m.bot_id = $1 AND m.is_default AND w.bot_id = $1 AND w.is_background `
	if _, err := tx.Exec(ctx, `UPDATE bot_goals g SET thread_id = w.id`+sides+`AND g.bot_id = $1 AND g.thread_id = m.id
		AND g.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns t SET thread_id = w.id, lane_id = w.id`+sides+`AND t.bot_id = $1 AND t.lane_id = m.id
		AND t.kind = 'goal' AND t.status = 'queued'`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns t SET thread_id = w.id`+sides+`AND t.bot_id = $1 AND t.thread_id = m.id
		AND t.status = 'queued' AND EXISTS (SELECT 1 FROM bot_routines r WHERE r.id = t.routine_id AND NOT r.posts_to_main)`, id)
	return err
}
