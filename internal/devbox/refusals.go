package devbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

const (
	// Sold and refused listings share a cooldown. Only refusals count toward a pause.
	soldOutCode     = "SOLD_OUT"
	listingCooldown = 24 * time.Hour
	// From the second refusal in a row the detector pauses: an hour, doubling to at most a day.
	refusalPause    = time.Hour
	maxRefusalPause = 24 * time.Hour
	// refusalMemory: refusals further back than this do not count toward a row of them.
	refusalMemory = 48 * time.Hour
)

// ErrMaybeOrdered: Create failed without knowing whether its order was taken, so the box keeps its
// estimated cost until someone looks.
var ErrMaybeOrdered = errors.New("the order may have been placed: check Hetzner Robot (https://robot.hetzner.com) before trying again")

// OrderRefusedError is a listing for sale that the provider would not sell to this account
// (Hetzner Robot's 412 PRECONDITION_FAILED). Nothing was ordered.
type OrderRefusedError struct {
	ProductID, Code, Message string
}

func (e *OrderRefusedError) Error() string {
	return fmt.Sprintf("Hetzner refused to sell auction listing %s (%s: %s), so nothing was ordered. "+
		"Look in Hetzner Robot (https://robot.hetzner.com) for what the account must do first", e.ProductID, e.Code, e.Message)
}

var _ ListingChecker = (*RobotProvider)(nil)

const insertListingRefusal = `INSERT INTO devbox_listing_refusals
	(account_id, provider, product_id, code, message, refused_at, retry_after, orders_paused_until)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`

func (r *Reconciler) recordSoldListing(ctx context.Context, inst Instance, productID, message string) error {
	now := r.now()
	_, err := r.DB.Exec(ctx, insertListingRefusal, inst.AccountID, inst.Provider, productID, soldOutCode,
		truncate([]byte(message), 500), now, now.Add(listingCooldown), nil)
	return err
}

// recordRefusal keeps a refused order and returns the pause notice to send if no order goes through.
func (r *Reconciler) recordRefusal(ctx context.Context, inst Instance, refused *OrderRefusedError) (*pushItem, error) {
	now := r.now()
	var paused *time.Time
	if err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		var before int
		if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM devbox_listing_refusals f
			WHERE f.provider = $1 AND f.refused_at > $2 AND f.code <> $3 AND NOT `+orderedSince,
			inst.Provider, now.Add(-refusalMemory), soldOutCode).Scan(&before); err != nil {
			return err
		}
		if before > 0 {
			until := now.Add(min(refusalPause<<min(before-1, 10), maxRefusalPause))
			paused = &until
		}
		_, err := tx.Exec(ctx, insertListingRefusal, inst.AccountID, inst.Provider, refused.ProductID, refused.Code,
			truncate([]byte(refused.Message), 500), now, now.Add(listingCooldown), paused)
		return err
	}); err != nil {
		return nil, err
	}
	if paused != nil {
		return &pushItem{accountID: inst.AccountID, msg: webpush.Message{
			Title: "Hetzner refuses devbox orders",
			Body: fmt.Sprintf("It refused several listings in a row, so the account needs something: look in Hetzner Robot (https://robot.hetzner.com). "+
				"A long queue proposes no devbox for %d h.", int(paused.Sub(now).Hours())),
			URL: "/hosts#devboxes",
			Tag: fmt.Sprintf("devbox-refused-%d", now.Unix()),
		}}, nil
	}
	return nil, nil
}

// A replacement can succeed on the very box that saw the refusal, created before it.
// Its first robot_ready step marks placement. Later resumes also report that step.
const orderedSince = `EXISTS (SELECT 1 FROM devbox_instances o
	WHERE o.provider = f.provider AND (o.provider_order_id <> '' OR o.provider_instance_id <> '')
	AND (o.created_at > f.refused_at OR (SELECT min(e.at) FROM devbox_instance_events e
		WHERE e.instance_id = o.id AND e.step = 'robot_ready') >= f.refused_at))`

// Quotes and orders skip both sold and refused listings until the cooldown ends.
func refusedListings(ctx context.Context, q queryRunner, provider string, now time.Time) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT product_id FROM devbox_listing_refusals
		WHERE provider = $1 AND retry_after > $2 ORDER BY product_id`, provider, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ordersPaused: provider refused several orders in a row lately and none has gone through since.
func ordersPaused(ctx context.Context, q queryRunner, provider string, now time.Time) (paused bool, err error) {
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devbox_listing_refusals f
		WHERE f.provider = $1 AND f.orders_paused_until > $2 AND f.code <> $3 AND NOT `+orderedSince+`)`,
		provider, now, soldOutCode).Scan(&paused)
	return paused, err
}
