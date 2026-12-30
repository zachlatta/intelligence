package devbox

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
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

// recordRefusal returns the row ID if this refusal paused automatic proposals.
func (r *Reconciler) recordRefusal(ctx context.Context, inst Instance, refused *OrderRefusedError) (int64, error) {
	now := r.now()
	var id int64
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
		return tx.QueryRow(ctx, insertListingRefusal+" RETURNING id", inst.AccountID, inst.Provider, refused.ProductID, refused.Code,
			truncate([]byte(refused.Message), 500), now, now.Add(listingCooldown), paused).Scan(&id)
	}); err != nil {
		return 0, err
	}
	if paused == nil {
		return 0, nil
	}
	return id, nil
}

// Another order may have cleared or extended the pause while we tried replacements.
func (r *Reconciler) notifyOrderPause(ctx context.Context, inst Instance, pauseID int64) {
	ctx, cancel := freshCtx(ctx)
	defer cancel()
	now := r.now()
	id, until, err := currentOrderPause(ctx, r.DB, inst.Provider, now)
	if err != nil {
		log.Printf("devbox: checking the order pause for %s: %v", inst.HostName, err)
		return
	}
	if id == pauseID {
		r.sendPushes(ctx, []pushItem{{accountID: inst.AccountID, msg: webpush.Message{
			Title: "Hetzner refuses devbox orders",
			Body: fmt.Sprintf("It refused several listings in a row. The account may have as many servers as Hetzner allows it: one that ends makes room within about an hour. "+
				"A box you approved is ordered again by itself for 3 h; a long queue proposes no other for up to %d h. More is in Hetzner Robot (https://robot.hetzner.com).", int(math.Ceil(until.Sub(now).Hours()))),
			URL: "/hosts#devboxes",
			Tag: fmt.Sprintf("devbox-refused-%d", id),
		}}})
	}
}

// The placement time survives a resume. For older rows without one, creation
// after the refusal is sufficient evidence that the order also came later.
const orderedSince = `EXISTS (SELECT 1 FROM devbox_instances o
	WHERE o.provider = f.provider AND (o.provider_order_id <> '' OR o.provider_instance_id <> '')
	AND (o.order_placed_at >= f.refused_at OR (o.order_placed_at IS NULL AND o.created_at > f.refused_at)))`

// Quotes and orders skip both sold and refused listings until the cooldown ends. An order that is placed again skips
// only the sold ones (again): what was refused then was the account's order, for any listing.
func refusedListings(ctx context.Context, q queryRunner, provider string, now time.Time, again bool) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT product_id FROM devbox_listing_refusals
		WHERE provider = $1 AND retry_after > $2 AND (code = $3 OR NOT $4) ORDER BY product_id`, provider, now, soldOutCode, again)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func currentOrderPause(ctx context.Context, q queryRunner, provider string, now time.Time) (id int64, until time.Time, err error) {
	err = q.QueryRow(ctx, `SELECT f.id, f.orders_paused_until FROM devbox_listing_refusals f
		WHERE f.provider = $1 AND f.orders_paused_until > $2 AND f.code <> $3 AND NOT `+orderedSince+`
		ORDER BY f.refused_at DESC, f.id DESC LIMIT 1`, provider, now, soldOutCode).Scan(&id, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	return id, until, err
}

func ordersPaused(ctx context.Context, q queryRunner, provider string, now time.Time) (bool, error) {
	id, _, err := currentOrderPause(ctx, q, provider, now)
	return id != 0, err
}
