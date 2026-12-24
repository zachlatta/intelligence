package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// A V2 workflow's owner gives it read-only PDW from its page (README "Secret broker", Read-only
// PDW for a workflow): a grant of the account's pdw catalog entry to the workflow, read access
// only, until a time the owner chooses. The first one on an account sets PDW up in the catalog,
// only when the owner asks to. It never touches a broader grant (account-wide or per repository)
// or the catalog's own policy, carries their stricter approval into the workflow's grant (which
// takes their place for this workflow's runs), and never narrows a workflow grant that already
// allows more behind the owner's back.

// MaxWorkflowPDWGrant is the furthest a workflow's read-only PDW grant may run; renew it after.
const MaxWorkflowPDWGrant = 90 * 24 * time.Hour

var (
	// ErrSetupNeeded: the account has no pdw catalog entry yet, and the owner did not ask to set
	// one up.
	ErrSetupNeeded = errors.New("PDW is not set up for this account yet: confirm first-time setup to add it to the secret catalog")
	// ErrBroaderGrant: the workflow already has a live grant that allows more (write access, or no
	// expiry); revoke it first to narrow it.
	ErrBroaderGrant = errors.New("this workflow already has broader PDW access (write, or no expiry): revoke it first to replace it with a read-only grant")
)

// WorkflowPDWGrant is what the owner chooses: when the grant ends, the approval each run waits on
// (none or per_run; "": the catalog's, and never below a stricter policy) and, on an account with
// no PDW catalog entry yet, that it should be set up.
type WorkflowPDWGrant struct {
	ExpiresAt *time.Time `json:"expires_at"`
	Approval  string     `json:"approval"`
	SetUp     bool       `json:"set_up"`
}

// BroaderGrant is a live account-wide or repository grant of PDW that also reaches a workflow.
type BroaderGrant struct {
	ID            string     `json:"id"`
	PrincipalKind string     `json:"principal_kind"`
	Principal     string     `json:"principal"`
	Access        string     `json:"access"`
	Approval      *string    `json:"approval"`
	Delivery      *string    `json:"delivery"`
	ExpiresAt     *time.Time `json:"expires_at"`
}

// WorkflowPDWAccess is a workflow_pdw_access row: the workflow's PDW access as its owner sees it.
type WorkflowPDWAccess struct {
	WorkflowID      string         `json:"workflow_id"`
	WorkflowName    string         `json:"workflow_name"`
	V2              bool           `json:"v2"`
	DeclaredAccess  string         `json:"declared_access"`
	FixedRepo       string         `json:"fixed_repo"`
	CatalogName     string         `json:"catalog_name"`
	CatalogApproval string         `json:"catalog_approval"`
	CatalogDelivery string         `json:"catalog_delivery"`
	GrantID         string         `json:"grant_id"`
	GrantAccess     string         `json:"grant_access"`
	GrantApproval   string         `json:"grant_approval"`
	GrantDelivery   string         `json:"grant_delivery"`
	GrantExpiresAt  *time.Time     `json:"grant_expires_at"`
	GrantGrantedBy  string         `json:"grant_granted_by"`
	GrantGrantedAt  *time.Time     `json:"grant_granted_at"`
	State           string         `json:"state"`
	CoveredBy       string         `json:"covered_by"`
	BroaderGrants   []BroaderGrant `json:"broader_grants"`
	RunsGetPDW      bool           `json:"runs_get_pdw"`
	// CoverageAmbiguous: several grants of the fixed project's repository (under different names)
	// decide with different terms, and the broker takes whichever it reads first; the effective
	// terms they differ in are "".
	CoverageAmbiguous bool   `json:"coverage_ambiguous"`
	EffectiveAccess   string `json:"effective_access"`
	EffectiveApproval string `json:"effective_approval"`
	EffectiveDelivery string `json:"effective_delivery"`
	PendingApprovals  int    `json:"pending_approvals"`
	// DeclaredByDefault: the V2 workflow names no pdw, so its runs ask for read, the default
	// (DeclaredAccess "read"); a workflow that opts out (pdw none) has DeclaredAccess "".
	DeclaredByDefault bool `json:"declared_by_default"`
	// GrantSupersededAt: the workflow's own grant was moved to standing read then, and decides only
	// for its runs created before.
	GrantSupersededAt *time.Time `json:"grant_superseded_at"`
	// StandingRead: the account has standing PDW for its V2 workflows on; StandingFull: saved as full
	// access (EffectiveAccess is write through it only while a broker that enforces it reports).
	StandingRead bool `json:"standing_read"`
	StandingFull bool `json:"standing_full"`
}

// WorkflowPDW reads the account's workflow wf's PDW access (workflow_pdw_access).
func (a *Admin) WorkflowPDW(ctx context.Context, account int64, wf string) (WorkflowPDWAccess, error) {
	var out WorkflowPDWAccess
	if !isUUID(wf) {
		return out, ErrNotFound
	}
	var raw []byte
	err := a.DB.QueryRow(ctx, `SELECT to_jsonb(x) FROM workflow_pdw_access x WHERE workflow_id = $1::uuid AND account_id = $2`, wf, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	if out.BroaderGrants == nil {
		out.BroaderGrants = []BroaderGrant{}
	}
	return out, err
}

// workflowDefinition is the part of a workflow's current definition PDW access depends on.
type workflowDefinition struct {
	Runtime string `json:"runtime"`
}

func (d workflowDefinition) v2() bool { return d.Runtime == "v2" || d.Runtime == "container" }

// lockWorkflow reads the account's live workflow wf's definition, holding the workflow's row so
// two grants of it go one after the other.
func lockWorkflow(ctx context.Context, tx pgx.Tx, account int64, wf string) (workflowDefinition, error) {
	var d workflowDefinition
	if !isUUID(wf) {
		return d, ErrNotFound
	}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1::uuid AND w.account_id = $2 AND w.deleted_at IS NULL FOR UPDATE OF w`, wf, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	return d, json.Unmarshal(raw, &d)
}

// stricter is the stricter of two approvals ("" is neither).
func stricter(a, b string) string {
	if b != "" && (a == "" || approvalRank[b] > approvalRank[a]) {
		return b
	}
	return a
}

// GrantWorkflowPDWRead gives the account's V2 workflow wf read-only PDW until g.ExpiresAt, and
// returns its access as it then is. On an account with no pdw catalog entry it is ErrSetupNeeded
// unless g.SetUp, which adds one (sensitivity high, the approval the owner chose, per_run by
// default). A live read grant of the workflow with an expiry is renewed (replaced); an expired one
// is closed and replaced; one that allows more is ErrBroaderGrant.
func (a *Admin) GrantWorkflowPDWRead(ctx context.Context, account int64, by, wf string, g WorkflowPDWGrant) (WorkflowPDWAccess, error) {
	g.Approval = strings.TrimSpace(g.Approval)
	now := a.now()
	switch {
	case by == "":
		return WorkflowPDWAccess{}, ErrBadRequest
	case g.ExpiresAt == nil:
		return WorkflowPDWAccess{}, &InputError{Msg: "expires_at: choose when the grant ends"}
	case !g.ExpiresAt.After(now):
		return WorkflowPDWAccess{}, &InputError{Msg: "expires_at: in the future"}
	case g.ExpiresAt.Sub(now) > MaxWorkflowPDWGrant:
		return WorkflowPDWAccess{}, &InputError{Msg: "expires_at: at most 90 days from now; renew it after"}
	case g.Approval != "" && g.Approval != "none" && g.Approval != "per_run":
		return WorkflowPDWAccess{}, &InputError{Msg: "approval: none or per_run (or empty: the account's PDW policy)"}
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		// The grants' table lock first, as every grant change takes it (lockGrants).
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		def, err := lockWorkflow(ctx, tx, account, wf)
		if err != nil {
			return err
		}
		if !def.v2() {
			return &InputError{Msg: "PDW through the proxy is for V2 workflows: a V1 workflow's agents use their host's own PDW login"}
		}
		var catalogID string
		err = tx.QueryRow(ctx, `SELECT id::text FROM secret_catalog WHERE account_id = $1 AND engine = 'pdw' FOR UPDATE`, account).Scan(&catalogID)
		switch {
		case errors.Is(err, pgx.ErrNoRows) && !g.SetUp:
			return ErrSetupNeeded
		case errors.Is(err, pgx.ErrNoRows):
			approval := g.Approval
			if approval == "" {
				approval = "per_run"
			}
			err = tx.QueryRow(ctx, `INSERT INTO secret_catalog (account_id, name, engine, kind, delivery_default, sensitivity, approval,
					created_by, notes, created_at, updated_at)
				VALUES ($1, 'pdw', 'pdw', 'other', 'proxy', 'high', $2, $3,
					'PDW through the gateway''s /pdw/ route, set up from a workflow''s page.', $4, $4) RETURNING id::text`,
				account, approval, by, now).Scan(&catalogID)
			if isUnique(err) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
		case err != nil:
			return err
		}

		approval := g.Approval
		var oldID string
		var delivery any // a replaced live grant's pinned delivery stays; else the catalog's (proxy)
		var oldAccess, oldApproval, oldDelivery *string
		var oldExpires *time.Time
		err = tx.QueryRow(ctx, `SELECT id::text, access, approval, delivery, expires_at FROM secret_grants
			WHERE catalog_id = $1::uuid AND principal_kind = 'workflow' AND principal = $2 AND revoked_at IS NULL FOR UPDATE`,
			catalogID, wf).Scan(&oldID, &oldAccess, &oldApproval, &oldDelivery, &oldExpires)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		default:
			if oldExpires == nil || oldExpires.After(now) {
				if oldExpires == nil || oldAccess == nil || *oldAccess != "read" {
					return ErrBroaderGrant
				}
				if oldApproval != nil {
					approval = stricter(approval, *oldApproval) // a live grant's stricter approval stays
				}
				if oldDelivery != nil {
					delivery = *oldDelivery
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE secret_grants SET revoked_at = $2, revoked_by = $3 WHERE id = $1::uuid`, oldID, now, by); err != nil {
				return err
			}
		}

		// The broader grants this one takes the place of for the workflow's runs (workflow_pdw_access
		// matches them as the broker does): their stricter approval carries over.
		var broader []BroaderGrant
		var raw []byte
		if err := tx.QueryRow(ctx, `SELECT broader_grants FROM workflow_pdw_access WHERE workflow_id = $1::uuid AND account_id = $2`,
			wf, account).Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &broader); err != nil {
			return err
		}
		for _, b := range broader {
			if b.Approval != nil {
				approval = stricter(approval, *b.Approval)
			}
		}

		var grantID string
		err = tx.QueryRow(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, approval, expires_at,
				granted_by, granted_at, access, delivery)
			VALUES ($1, $2::uuid, 'workflow', $3, $4, $5, $6, $7, 'read', $8) RETURNING id::text`,
			account, catalogID, wf, nullable(approval), g.ExpiresAt, by, now, delivery).Scan(&grantID)
		if isUnique(err) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_grant.pdw_grant",
			ObjectType: "secret_grant",
			ObjectID:   grantID,
			Summary:    map[string]any{"workflow_id": wf, "access": "read", "approval": approval, "expires_at": g.ExpiresAt},
		})
	})
	if err != nil {
		return WorkflowPDWAccess{}, err
	}
	return a.WorkflowPDW(ctx, account, wf)
}

// RevokeWorkflowPDW ends the account's workflow wf's own PDW grant (live or expired), and returns
// its access as it then is: a broader grant, which this never touches, may still reach it. It is
// ErrNotFound when the workflow has no grant to end.
func (a *Admin) RevokeWorkflowPDW(ctx context.Context, account int64, by, wf string) (WorkflowPDWAccess, error) {
	if by == "" {
		return WorkflowPDWAccess{}, ErrBadRequest
	}
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		if _, err := lockWorkflow(ctx, tx, account, wf); err != nil {
			return err
		}
		var grantID string
		err := tx.QueryRow(ctx, `UPDATE secret_grants g SET revoked_at = $3, revoked_by = $4
			FROM secret_catalog c
			WHERE c.id = g.catalog_id AND c.engine = 'pdw' AND g.account_id = $2 AND g.principal_kind = 'workflow'
			  AND g.principal = $1 AND g.revoked_at IS NULL RETURNING g.id::text`, wf, account, now, by).Scan(&grantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_grant.pdw_revoke",
			ObjectType: "secret_grant",
			ObjectID:   grantID,
			Summary:    map[string]any{"workflow_id": wf},
		})
	})
	if err != nil {
		return WorkflowPDWAccess{}, err
	}
	return a.WorkflowPDW(ctx, account, wf)
}
