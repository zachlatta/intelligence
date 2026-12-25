package devbox

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// tellOnceTx is tellTx for the one notice that b's sessions are not confirmed.
func (r *Reconciler) tellOnceTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, title, body string, now time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE devbox_instances SET session_notice_at = $2 WHERE id = $1 AND session_notice_at IS NULL`, b.id, now)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return r.tellTx(ctx, tx, pushes, b, title, body, now)
}

// tellTx writes a notice about b's sessions to its owner's notification feed in tx, so exactly once,
// and adds it to pushes for Web Push. As with a silent host (internal/hostwatch), a phone that has
// both may show it twice, and the feed's link is /bots: the bots-only phone app drops any other.
func (r *Reconciler) tellTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, title, body string, now time.Time) error {
	tag := "devbox-sessions-" + b.id
	if _, err := webpush.RecordEvent(ctx, tx, b.account, webpush.NotificationEvent{Kind: "devbox_sessions", ConversationID: tag,
		ConversationTitle: b.host, Title: title, Body: body, URL: "/bots", Tag: tag, CreatedAt: now}); err != nil {
		return err
	}
	*pushes = append(*pushes, pushItem{accountID: b.account, msg: webpush.Message{Title: title, Body: body, URL: "/hosts#devboxes", Tag: tag}})
	return nil
}

// ownerTime is at in the zone the account's owner last used, else UTC, for a notice.
func ownerTime(ctx context.Context, tx pgx.Tx, account int64, at time.Time) (string, error) {
	loc := time.UTC
	var name string
	err := tx.QueryRow(ctx, `SELECT time_zone FROM owner_time_zones WHERE account_id = $1`, account).Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if l, lerr := time.LoadLocation(name); err == nil && lerr == nil {
		loc = l
	}
	return at.In(loc).Format("Mon 2 Jan, 3:04 PM MST"), nil
}
