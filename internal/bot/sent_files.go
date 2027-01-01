package bot

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The queue keeps its commands, and each start and gate carries all of its bot's files: up to
// megabytes a time. Nothing reads them in a finished one (a start tried again is made anew), so they
// go, and its ids and prompt stay.

// filesMayGo is of which commands the files may go, by what the row itself says. One past its
// expires_at whose row still says sent or running may be sent again (fleet's Claim), and a host
// that gets a start without files takes its bot to have none, and removes those in its folder.
const filesMayGo = `kind IN ('` + hostclient.BotTurnStartKind + `', '` + hostclient.BotGateRunKind + `')
	AND status IN ('` + hostclient.CommandSucceeded + `', '` + hostclient.CommandFailed + `', '` + hostclient.CommandExpired + `')`

const (
	dropBatch = 25
	// dropRest is how long dropOldFiles rests after a batch, and once more for each row it cleaned: a
	// clean row costs next to nothing to pass, and a full one is megabytes to read and delete.
	dropRest = 50 * time.Millisecond
	// gatesWithin is how old a gate dropOldFiles still looks at. Gates never kept their files, but for the few that
	// were missed, and there are thousands more each day to pass over.
	gatesWithin = 48 * time.Hour
)

// dropFiles takes the bot's files out of those of commands ids that are finished, and says how
// many had any. It passes over one that is locked: dropOldFiles comes back to it.
func (e *Engine) dropFiles(ctx context.Context, ids ...string) (int64, error) {
	tag, err := e.Store.DB.Exec(ctx, `UPDATE commands SET args = args - 'files' WHERE id IN (SELECT id FROM commands
		WHERE id = ANY($1::uuid[]) AND `+filesMayGo+` AND args ? 'files' FOR UPDATE SKIP LOCKED)`, ids)
	return tag.RowsAffected(), err
}

// dropOldFiles is one walk over the finished starts, and the newest gates, for those that still have their
// files: from before these were dropped, missed by a server that stopped, or expired by the queue
// after the engine had given them up. Run walks once, so each deploy does.
//
// It looks only at ids, kinds and statuses until it has a batch: to test args, Postgres reads all of
// them. No index has the kinds, so it goes by the primary key. ORDER BY id alone would be the text
// it selects, and sort the whole table for each batch.
func (e *Engine) dropOldFiles(ctx context.Context, rest time.Duration) error {
	var dropped int64
	defer func() {
		if dropped > 0 {
			e.logf("bots: dropped the sent files of %d finished commands", dropped)
		}
	}()
	after := "00000000-0000-0000-0000-000000000000"
	for {
		rows, err := e.Store.DB.Query(ctx, `SELECT id::text FROM commands WHERE id > $1::uuid AND `+filesMayGo+`
			AND (kind = '`+hostclient.BotTurnStartKind+`' OR created_at > $3) ORDER BY commands.id LIMIT $2`, after, dropBatch, e.Store.now().Add(-gatesWithin))
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		n, err := e.dropFiles(ctx, ids...)
		if err != nil {
			return err
		}
		dropped += n
		after = ids[len(ids)-1]
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rest * time.Duration(1+n)):
		}
	}
}
