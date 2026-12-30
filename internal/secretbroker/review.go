package secretbroker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ApprovalReview is the owner's safe description of a request. No catalog
// payloads, vault references or credential material enter this projection.
type ApprovalReview struct {
	Version, Status, RunID, Title, WorkflowID, Source, Name, Engine, Scope, Why, Cost string
	RequestedDelivery, Delivery, Access                                               string
}

func (a *Admin) ReviewApproval(ctx context.Context, account int64, id string) (ApprovalReview, error) {
	return a.reviewApproval(ctx, a.DB, account, id)
}

func (a *Admin) reviewApproval(ctx context.Context, db querier, account int64, id string) (ApprovalReview, error) {
	var r ApprovalReview
	var rows, admitted string
	var catalog entry
	var asked *string
	var requested bool
	err := db.QueryRow(ctx, `SELECT v.effective_status,v.run_id::text, v.run_title, v.workflow_id::text,
 coalesce(v.request_source,'run'),v.catalog_name,v.catalog_engine,v.scope,v.why,v.cost_estimate,
 v.requested_access,coalesce(v.requested_delivery,''),sr.source IS NOT NULL,coalesce(sr.admitted_access,''),
 c.id::text,c.delivery_default,c.sensitivity,c.approval,
 concat_ws(':',sa.xmin::text,c.xmin::text,sr.xmin::text,
    (SELECT string_agg(g.id::text||':'||g.xmin::text,',' ORDER BY g.id)
       FROM secret_grants g WHERE g.catalog_id=c.id AND g.revoked_at IS NULL
         AND (g.expires_at IS NULL OR g.expires_at>clock_timestamp())))
 FROM secret_approval_status v
 JOIN secret_approvals sa ON sa.id=v.id
 JOIN secret_catalog c ON c.id=v.catalog_id
 LEFT JOIN secret_requests sr ON sr.run_id=v.run_id AND sr.name=c.name
 WHERE v.account_id=$1 AND v.id=$2`, account, id).Scan(&r.Status, &r.RunID, &r.Title, &r.WorkflowID, &r.Source, &r.Name, &r.Engine, &r.Scope, &r.Why, &r.Cost, &asked, &r.RequestedDelivery, &requested, &admitted,
		&catalog.ID, &catalog.DeliveryDefault, &catalog.Sensitivity, &catalog.Approval, &rows)
	if err != nil {
		return ApprovalReview{}, err
	}
	if requested {
		catalog.Name, catalog.Engine = r.Name, r.Engine
		if err := r.applyPolicy(ctx, db, &Broker{Now: a.Now}, account, catalog, asked, admitted); err != nil {
			return ApprovalReview{}, err
		}
	}
	b, _ := json.Marshal(r)
	r.Version = fmt.Sprintf("%x", sha256.Sum256(append(b, rows...)))
	return r, nil
}

func (r *ApprovalReview) applyPolicy(ctx context.Context, q querier, b *Broker, account int64, catalog entry, asked *string, admitted string) error {
	p, err := b.principals(ctx, q, account, Owner{RunID: r.RunID})
	if err != nil {
		return err
	}
	req := Requested{Name: r.Name, Source: r.Source, Delivery: r.RequestedDelivery}
	if r.Engine == "pdw" {
		// The gateway accepts only a workflow's PDW request and always uses proxy delivery.
		if r.Source == "repo" {
			return nil
		}
		req = Requested{Name: r.Name}
	}
	policy, err := b.resolveGrant(ctx, q, p, req, catalog)
	var denied *DeniedError
	if errors.As(err, &denied) {
		return nil
	}
	if err != nil {
		return err
	}
	if policy.approval != r.Scope || r.Source == "repo" && policy.delivery != "proxy" {
		return nil
	}
	if r.Engine == "pdw" {
		if policy.delivery != "proxy" || policy.approval != "per_run" {
			return nil
		}
		r.Access = policy.access(asked, admitted)
	}
	r.Delivery = policy.delivery
	return nil
}

// Lock the catalog and existing policy rows before re-reading the review.
// A new grant references the locked catalog. New requests reference the run.
func (a *Admin) checkReview(ctx context.Context, tx pgx.Tx, account int64, id, version string) error {
	for _, q := range []string{
		`SELECT c.id FROM secret_catalog c JOIN secret_approvals a ON a.catalog_id=c.id WHERE a.id=$1 FOR UPDATE OF c`,
		`SELECT g.id FROM secret_grants g JOIN secret_approvals a ON a.catalog_id=g.catalog_id WHERE a.id=$1 FOR SHARE OF g`,
		`SELECT r.name FROM secret_requests r JOIN secret_approvals a ON a.run_id=r.run_id WHERE a.id=$1 FOR SHARE OF r`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	review, err := a.reviewApproval(ctx, tx, account, id)
	if err != nil {
		return err
	}
	if review.Version != version {
		return ErrNotFound
	}
	return nil
}
