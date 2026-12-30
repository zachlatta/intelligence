package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
)

// An approved box that its provider would not sell is ordered again by itself for orderAgainFor from its approval: first
// after orderAgainAfter, then after twice as long each time, at most orderAgainMost.
//
// Hetzner refuses every listing while the account has as many servers as it may have, and for up to an hour after one
// of them was canceled. Until then the owner had to find that out, and to approve the same box once more.
const (
	orderAgainFor   = 3 * time.Hour
	orderAgainAfter = 15 * time.Minute
	orderAgainMost  = time.Hour
)

// OrderAgainUntilSQL reads until when box s (devbox_status) is ordered again by itself, NULL when it is not.
const OrderAgainUntilSQL = `SELECT p.decided_at + interval '3 hours' FROM devbox_instances i JOIN devbox_proposals p ON p.devbox_id = i.id
	WHERE i.id = s.id AND i.state = 'failed' AND i.not_sold_at IS NOT NULL AND NOT p.auto_approved AND p.decided_at > now() - interval '3 hours'
	  AND NOT EXISTS (SELECT 1 FROM devbox_proposals n WHERE n.account_id = p.account_id AND n.status = 'approved' AND NOT n.auto_approved
		AND n.decided_at > p.decided_at + interval '1 minute')`

// notSold says whether a Create that failed with err bought nothing because the provider would not sell: it may be
// tried again as it was approved. An order that may have been placed is never tried again.
func notSold(err error) bool {
	var refused *OrderRefusedError
	return (errors.As(err, &refused) || errors.Is(err, ErrSoldOut)) && !errors.Is(err, ErrMaybeOrdered)
}

// orderAgain orders each approved box anew that its provider would not sell, once it is due. The approval's price,
// spend cap and times hold for it as they did, and so do the account's limits as they are now: while one of them is
// in the way it waits. A box that the server approved by itself is left to the detector, which looks at the queue. The
// owner stops it with RequestEnd, or by approving another box after it failed, which takes its place.
func (d *Detector) orderAgain(ctx context.Context) error {
	if d.Reconciler == nil {
		return nil
	}
	now := d.now()
	rows, err := d.DB.Query(ctx, `SELECT p.id::text, p.account_id
		FROM devbox_proposals p JOIN devbox_instances i ON i.id = p.devbox_id
		WHERE p.status = 'approved' AND NOT p.auto_approved AND p.decided_at > $1::timestamptz - $2::interval
		  AND i.state = 'failed' AND i.not_sold_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM devbox_proposals n WHERE n.account_id = p.account_id AND n.status = 'approved' AND NOT n.auto_approved
			AND n.decided_at > p.decided_at + interval '1 minute')
		  AND i.not_sold_at <= $1::timestamptz - least($4::interval, $3::interval * power(2, (SELECT count(*) - 1 FROM devbox_instances b WHERE b.proposal_id = p.id)))
		ORDER BY p.decided_at`, now, orderAgainFor, orderAgainAfter, orderAgainMost)
	if err != nil {
		return err
	}
	type due struct {
		ID      string
		Account int64
	}
	boxes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range boxes {
		if err := d.orderOneAgain(ctx, b.Account, b.ID, now); err != nil {
			errs = append(errs, fmt.Errorf("order the devbox of proposal %s again: %w", b.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Detector) orderOneAgain(ctx context.Context, accountID int64, proposalID string, now time.Time) error {
	var box approvedBox
	taken := false
	err := pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		limits, err := d.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if err := limits.checkActive(ctx, tx, accountID); errors.Is(err, ErrMaxActiveBoxes) {
			return nil // it waits for one to end
		} else if err != nil {
			return err
		}
		var spec, repos []byte
		err = tx.QueryRow(ctx, `UPDATE devbox_instances i SET not_sold_at = NULL FROM devbox_proposals p
			WHERE p.id = $1 AND i.id = p.devbox_id AND i.state = 'failed' AND i.not_sold_at IS NOT NULL
			RETURNING p.runtime, p.pool, p.spec_json, p.repos, p.idle_timeout_min, p.hard_lifetime_min, p.spend_cap_usd`, proposalID).
			Scan(&box.runtime, &box.pool, &spec, &repos, &box.idleMin, &box.hardMin, &box.spendCap)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another server has it
		} else if err != nil {
			return err
		}
		if err := json.Unmarshal(spec, &box.spec); err != nil {
			return fmt.Errorf("decode proposal spec: %w", err)
		}
		if err := json.Unmarshal(repos, &box.repos); err != nil {
			return fmt.Errorf("decode proposal repos: %w", err)
		}
		taken = true
		return nil
	})
	if err != nil || !taken {
		return err
	}
	box.again = true
	inst, err := d.provisionApproved(ctx, accountID, proposalID, box, now)
	if err != nil {
		return err
	}
	log.Printf("devbox: ordering the box of proposal %s again, as %s", proposalID, inst.HostName)
	return nil
}

// approvedBox is a proposal as it was approved.
type approvedBox struct {
	spec             Spec
	runtime, pool    string
	idleMin, hardMin int
	spendCap         float64
	repos            []RepoSpec
	again            bool // its provider would not sell the one before
}

// provisionApproved orders the box of an approved proposal.
//
// Create (a Robot order and install, usually 5 to 10 min) runs on in the background, outside ctx: the caller is an
// HTTP request, and closing its tab must not cancel an approved box.
func (d *Detector) provisionApproved(ctx context.Context, accountID int64, proposalID string, box approvedBox, now time.Time) (Instance, error) {
	inst, err := d.Reconciler.StartProvision(ctx, accountID, NewHostName(d.HostNamePrefix, now), box.spec, ProvisionOpts{
		ProposalID:   proposalID,
		Runtime:      box.runtime,
		Pool:         box.pool,
		IdleTimeout:  time.Duration(box.idleMin) * time.Minute,
		HardLifetime: time.Duration(box.hardMin) * time.Minute,
		SpendCapUSD:  box.spendCap,
		Repos:        box.repos,
		Again:        box.again,
	}, func(_ Instance, _ error) {
		// Provision recorded the outcome (provider id, or failed with last_error); show it.
		nctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		d.notifyProposalChanged(nctx, accountID)
	})
	if err != nil {
		d.notifyProposalChanged(ctx, accountID)
		return Instance{}, err
	}
	if _, err := d.DB.Exec(ctx, `UPDATE devbox_proposals SET devbox_id = $2 WHERE id = $1`, proposalID, inst.ID); err != nil {
		return inst, err
	}
	d.notifyProposalChanged(ctx, accountID)
	return inst, nil
}
