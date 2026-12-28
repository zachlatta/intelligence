package bot

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
)

// Attachments (README, Bots: attachments): the owner attaches images and files to a message as
// the shared picker does everywhere else, by uploading each to POST /api/attachments and putting
// its [attachment:<id>] reference in the message's text. The message keeps the references; when
// its turn starts, the command queue (fleet) resolves those in the turn's own prompt into files
// the host writes under the bot's directory, and the prompt names their paths.

// attachmentIDs are the distinct attachment ids text references, in order.
func attachmentIDs(text string) []string {
	var ids []string
	for _, m := range attachment.Reference.FindAllStringSubmatch(text, -1) {
		ids = append(ids, m[1])
	}
	return distinct(ids)
}

// distinct is ids without repeats, in order.
func distinct(ids []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// attachmentBytes is the size of the account's attachments ids, all together; an id that is not
// one of the account's is refused (400).
func attachmentBytes(ctx context.Context, q querier, account int64, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var n, total int
	if err := q.QueryRow(ctx, `SELECT count(*), coalesce(sum(octet_length(data)), 0) FROM attachments WHERE account_id = $1 AND id = ANY($2::uuid[])`,
		account, ids).Scan(&n, &total); err != nil {
		return 0, err
	}
	if n != len(ids) {
		return 0, bad("an attached file is not one of this account's: upload it with POST /api/attachments")
	}
	return total, nil
}

// checkAttachments checks the files a message from actor attaches: only the owner attaches files,
// each is one of the account's, and they stay within the shared limits. It returns their ids.
func checkAttachments(ctx context.Context, tx pgx.Tx, account int64, actor Actor, text string) ([]string, error) {
	ids := attachmentIDs(text)
	if len(ids) == 0 {
		return nil, nil
	}
	if actor.Origin != OriginOwner {
		return nil, forbidden("only the bot's owner attaches files to its messages")
	}
	total, err := attachmentBytes(ctx, tx, account, ids)
	if err != nil {
		return nil, err
	}
	if len(ids) > attachment.MaxCount || total > attachment.MaxTotal {
		return nil, bad("attach at most %d files, %d MiB in all, to one message", attachment.MaxCount, attachment.MaxTotal>>20)
	}
	return ids, nil
}

// joinsQueuedTurn reports whether a message attaching ids may join the thread's queued turn: the
// files of all of a turn's messages go to its host together, so they stay within the shared
// limits; a message that would pass them gets a turn of its own.
func joinsQueuedTurn(ctx context.Context, tx pgx.Tx, account int64, turnID string, ids []string) (bool, error) {
	if len(ids) == 0 {
		return true, nil
	}
	rows, err := tx.Query(ctx, `SELECT body FROM bot_messages m WHERE turn_id = $1 AND role = 'user' AND `+messageInputSQL, turnID)
	if err != nil {
		return false, err
	}
	bodies, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	all := append([]string(nil), ids...)
	for _, b := range bodies {
		all = append(all, attachmentIDs(b)...)
	}
	all = distinct(all)
	if len(all) > attachment.MaxCount {
		return false, nil
	}
	total, err := attachmentBytes(ctx, tx, account, all)
	if err != nil {
		return false, err
	}
	return total <= attachment.MaxTotal, nil
}
