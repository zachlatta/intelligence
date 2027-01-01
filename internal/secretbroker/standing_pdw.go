package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Standing read-only PDW (README "Secret broker", Standing read-only PDW): the account's owner
// chooses, from PDW settings, that every V2 workflow's runs, current and future workflows alike,
// read PDW through the gateway's /pdw/ proxy with no further approval. It is one grant of the
// account's pdw catalog entry (principal_kind v2_workflows, principal all, access read, approval
// none) that the broker reads below every other grant and only for V2 runs created at or after it
// was granted, so a stricter workflow, repository or account grant keeps deciding, a run already
// queued or started keeps the approval it was asked for, and an approval already asked of a run
// (denied or pending) still decides for it. The catalog's own policy never changes.
//
// The owner reviews every grant it would sit under and may move selected read-only workflow
// grants to it in the same decision (they are superseded: they decide only for runs created
// before). The decision names the review it was made on (review_token): any change since is
// refused as stale. Revoking it restores the grants it superseded.
//
// The owner may then raise it to full access, the same as a V1 run's agents have on PDW's tools
// API, with a second decision (full_access_at on the same grant, whose access stays read, so a
// broker that predates it gives read). It covers the runs created from then on whose workflow names
// no pdw or write and that the server recorded as admitted with write, and never lifts an approval,
// what another grant decides or a workflow that names read.

var (
	// ErrStale: the account's PDW grants or policy changed since the owner reviewed them.
	ErrStale = errors.New("PDW access changed since you reviewed it: reload, review it again and decide")
)

// RefusedError is a decision that would be unsafe or ambiguous as the account stands.
type RefusedError struct{ Msg string }

func (e *RefusedError) Error() string { return e.Msg }

// StandingException is a live workflow or repository grant of PDW that keeps deciding for its runs.
type StandingException struct {
	ID                string     `json:"id"`
	PrincipalKind     string     `json:"principal_kind"`
	Principal         string     `json:"principal"`
	WorkflowName      *string    `json:"workflow_name"`
	Access            string     `json:"access"`
	Approval          *string    `json:"approval"`
	EffectiveApproval string     `json:"effective_approval"`
	Delivery          *string    `json:"delivery"`
	ExpiresAt         *time.Time `json:"expires_at"`
	GrantedBy         string     `json:"granted_by"`
	GrantedAt         *time.Time `json:"granted_at"`
	// Selectable: a read-only grant of a V2 workflow that may move to standing read; Reason: why not.
	Selectable bool   `json:"selectable"`
	Reason     string `json:"reason"`
}

// SupersededGrant is a workflow grant moved to standing read.
type SupersededGrant struct {
	ID           string     `json:"id"`
	Principal    string     `json:"principal"`
	WorkflowName *string    `json:"workflow_name"`
	Access       string     `json:"access"`
	Approval     *string    `json:"approval"`
	ExpiresAt    *time.Time `json:"expires_at"`
	SupersededAt *time.Time `json:"superseded_at"`
	SupersededBy string     `json:"superseded_by"`
}

// StandingPDWRead is a pdw_standing_read row: the account's standing read-only PDW as PDW
// settings shows it.
type StandingPDWRead struct {
	AccountID       int64  `json:"account_id"`
	CatalogID       string `json:"catalog_id"`
	CatalogName     string `json:"catalog_name"`
	CatalogApproval string `json:"catalog_approval"`
	// State: on or off.
	State     string     `json:"state"`
	GrantID   string     `json:"grant_id"`
	GrantedBy string     `json:"granted_by"`
	GrantedAt *time.Time `json:"granted_at"`
	// BlockedReason: account_grant (an account-wide PDW grant decides for every run) or
	// catalog_per_use; "" when it may be turned on.
	BlockedReason string              `json:"blocked_reason"`
	AccountGrants []json.RawMessage   `json:"account_grants"`
	Exceptions    []StandingException `json:"exceptions"`
	Superseded    []SupersededGrant   `json:"superseded"`
	ReviewToken   string              `json:"review_token"`
	IssuerSealed  bool                `json:"issuer_sealed"`
	// IssuerSealedAt is when the current issuer was sealed; the reach below counts only its
	// children, never a replaced issuer's.
	IssuerSealedAt      *time.Time `json:"issuer_sealed_at"`
	LastChildMintedAt   *time.Time `json:"last_child_minted_at"`
	ChildrenSinceIssuer int        `json:"children_since_issuer"`
	// UnassertedWorkflows: workflows the current issuer minted a child for without asserting them.
	UnassertedWorkflows []string `json:"unasserted_workflows"`
	// What the running broker reported (secret_broker_status); BrokerEnforcesStanding: a broker
	// that enforces standing read was seen in the last 5 minutes.
	BrokerVersion          *string    `json:"broker_version"`
	BrokerCapabilities     []string   `json:"broker_capabilities"`
	BrokerSeenAt           *time.Time `json:"broker_seen_at"`
	BrokerEnforcesStanding bool       `json:"broker_enforces_standing"`
	RepoWriteGrants        int        `json:"repo_write_grants"`
	// Standing full access (pdw_standing_full): FullState is on or off, FullReviewToken what turning
	// it on must name, ReadWorkflows the V2 workflows that name read themselves and keep it.
	FullState          string     `json:"full_state"`
	FullAccessAt       *time.Time `json:"full_access_at"`
	FullAccessBy       string     `json:"full_access_by"`
	BrokerEnforcesFull bool       `json:"broker_enforces_full"`
	FullReviewToken    string     `json:"full_review_token"`
	ReadWorkflows      []string   `json:"read_workflows"`
}

// StandingPDWReadChoice is the owner's decision: confirmed, on the review named, moving the
// selected workflow grants (Transition, by id) to standing read. Access is "read" (or empty), or
// "full" to raise standing read, on already, to full access (EnableStandingFullPDW).
type StandingPDWReadChoice struct {
	Access      string   `json:"access"`
	Confirm     bool     `json:"confirm"`
	ReviewToken string   `json:"review_token"`
	Transition  []string `json:"transition_grant_ids"`
}

func standingRead(ctx context.Context, q querier, account int64) (StandingPDWRead, error) {
	var out StandingPDWRead
	var raw []byte
	err := q.QueryRow(ctx, `SELECT to_jsonb(x) || to_jsonb(f) FROM pdw_standing_read x JOIN pdw_standing_full f USING (account_id) WHERE account_id = $1`, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrSetupNeeded
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if out.UnassertedWorkflows == nil {
		out.UnassertedWorkflows = []string{}
	}
	if out.BrokerCapabilities == nil {
		out.BrokerCapabilities = []string{}
	}
	if out.AccountGrants == nil {
		out.AccountGrants = []json.RawMessage{}
	}
	if out.Exceptions == nil {
		out.Exceptions = []StandingException{}
	}
	if out.Superseded == nil {
		out.Superseded = []SupersededGrant{}
	}
	return out, nil
}

// StandingPDWRead reads the account's standing read-only PDW (pdw_standing_read); ErrSetupNeeded
// when the account has no pdw catalog entry.
func (a *Admin) StandingPDWRead(ctx context.Context, account int64) (StandingPDWRead, error) {
	return standingRead(ctx, a.DB, account)
}

// lockGrants holds every grant change of the account's (any account's) grants until the
// decision commits, so the review it checks is the one it changes.
func lockGrants(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `LOCK TABLE secret_grants IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

func (a *Admin) policyEvent(ctx context.Context, tx pgx.Tx, account int64, by, action, grant, scope string, detail map[string]any, at time.Time) error {
	summary := map[string]any{"actor": by, "scope": scope}
	maps.Copy(summary, detail)
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: at, AccountID: audit.AccountID(account), Actor: audit.Actor{Kind: audit.ActorBrowser, ID: strings.TrimPrefix(by, "account:")}, Client: audit.Caller(ctx),
		Action: "grant." + action, ObjectType: "secret_policy", ObjectID: strings.ToLower(grant), GrantID: grant, Summary: summary,
	})
}

const standingScope = "read-only PDW through the /pdw/ proxy, no further approval, for every V2 workflow's runs created from now on (current and future workflows); stricter grants keep deciding"

// EnableStandingPDWRead turns standing read-only PDW on for the account's V2 workflows, moving the
// selected workflow grants to it, and returns it as it then is. The owner must confirm, on the
// review the decision names; a change since is ErrStale. It is refused (RefusedError) while an
// account-wide grant decides for every run, when the catalog asks for every use, and when a
// selected grant may not move (write, a repository's, a V1 workflow's...); ErrConflict when it is
// on already; ErrSetupNeeded with no pdw catalog entry.
func (a *Admin) EnableStandingPDWRead(ctx context.Context, account int64, by string, c StandingPDWReadChoice) (StandingPDWRead, error) {
	switch {
	case by == "":
		return StandingPDWRead{}, ErrBadRequest
	case c.Access != "" && c.Access != "read":
		return StandingPDWRead{}, &InputError{Msg: "access: read or full"}
	case !c.Confirm:
		return StandingPDWRead{}, &InputError{Msg: "confirm: tick that you understand who gets read-only PDW, then confirm"}
	case c.ReviewToken == "" || len(c.ReviewToken) > 64:
		return StandingPDWRead{}, &InputError{Msg: "review_token: the review this decision was made on"}
	case len(c.Transition) > 200:
		return StandingPDWRead{}, &InputError{Msg: "transition_grant_ids: at most 200"}
	}
	for _, id := range c.Transition {
		if !isUUID(id) {
			return StandingPDWRead{}, &InputError{Msg: "transition_grant_ids: grant ids"}
		}
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		s, err := standingRead(ctx, tx, account)
		if err != nil {
			return err
		}
		switch {
		case s.ReviewToken != c.ReviewToken:
			return ErrStale
		case s.State == "on":
			return ErrConflict
		case s.BlockedReason == "account_grant":
			return &RefusedError{Msg: "an account-wide PDW grant already decides for every run, so standing read would never apply: revoke it first, then review again"}
		case s.BlockedReason != "":
			return &RefusedError{Msg: "the account's PDW policy asks for approval of every use: standing read cannot apply"}
		}
		selected := map[string]StandingException{}
		for _, id := range c.Transition {
			i := slices.IndexFunc(s.Exceptions, func(e StandingException) bool { return e.ID == id })
			if i < 0 {
				return ErrStale // not one of this account's grants as reviewed
			}
			e := s.Exceptions[i]
			if !e.Selectable {
				return &RefusedError{Msg: fmt.Sprintf("the grant of %s cannot move to standing read: %s", name(e), e.Reason)}
			}
			selected[id] = e
		}
		// The time it starts from, taken once the lock is held and the review checked: a run queued
		// while this waited for the lock was created before it, so it keeps its own approval.
		now := a.now()
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, approval, access, granted_by, granted_at)
			VALUES ($1, $2::uuid, $3, 'all', 'none', 'read', $4, $5) RETURNING id::text`,
			account, s.CatalogID, standingKind, by, now).Scan(&id); err != nil {
			if isUnique(err) {
				return ErrConflict
			}
			return err
		}
		moved := make([]string, 0, len(selected))
		for gid, e := range selected {
			tag, err := tx.Exec(ctx, `UPDATE secret_grants SET superseded_at = $2, superseded_by = $3, superseded_for = $4::uuid
				WHERE id = $1::uuid AND account_id = $5 AND revoked_at IS NULL AND superseded_at IS NULL`, gid, now, by, id, account)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrStale
			}
			moved = append(moved, gid)
			if err := a.policyEvent(ctx, tx, account, by, "superseded", gid,
				"workflow "+e.Principal+": its runs created from now on follow standing read; earlier runs keep this grant",
				map[string]any{"standing_grant_id": id, "approval": e.EffectiveApproval, "access": e.Access}, now); err != nil {
				return err
			}
		}
		slices.Sort(moved)
		kept := []string{}
		for _, e := range s.Exceptions {
			if _, ok := selected[e.ID]; !ok {
				kept = append(kept, e.ID)
			}
		}
		return a.policyEvent(ctx, tx, account, by, "standing_read_enabled", id, standingScope,
			map[string]any{"catalog_approval": s.CatalogApproval, "transitioned": moved, "kept": kept}, now)
	})
	if err != nil {
		return StandingPDWRead{}, err
	}
	return a.StandingPDWRead(ctx, account)
}

func name(e StandingException) string {
	if e.WorkflowName != nil && *e.WorkflowName != "" {
		return "workflow " + *e.WorkflowName
	}
	return e.PrincipalKind + " " + e.Principal
}

const standingFullScope = "full PDW access, the same as V1 runs, for every V2 workflow's runs created from now on that do not name read or none; PDW's own review still decides each mutation, and other grants keep deciding for their runs"

// EnableStandingFullPDW raises the account's standing read-only PDW to full access: the V2 runs
// created from now on whose workflow does not name read or none reach every tool a V1 run's agents
// reach on PDW's tools API. Standing read must be on and in effect, and the owner must confirm on
// the review the decision names (FullReviewToken); a change since is ErrStale.
func (a *Admin) EnableStandingFullPDW(ctx context.Context, account int64, by string, c StandingPDWReadChoice) (StandingPDWRead, error) {
	switch {
	case by == "":
		return StandingPDWRead{}, ErrBadRequest
	case !c.Confirm:
		return StandingPDWRead{}, &InputError{Msg: "confirm: tick that you understand who gets full PDW access, then confirm"}
	case c.ReviewToken == "" || len(c.ReviewToken) > 64:
		return StandingPDWRead{}, &InputError{Msg: "review_token: the review this decision was made on"}
	case len(c.Transition) > 0:
		return StandingPDWRead{}, &InputError{Msg: "transition_grant_ids: grants move only as standing read is turned on"}
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		s, err := standingRead(ctx, tx, account)
		switch {
		case err != nil:
			return err
		case s.FullReviewToken != c.ReviewToken:
			return ErrStale
		case s.FullState == "on":
			return ErrConflict
		case s.State != "on" || s.BlockedReason != "":
			return &RefusedError{Msg: "standing read-only PDW must be on and in effect first: full access raises it"}
		}
		// Taken under the lock, as for standing read: a run created before the decision keeps read.
		now := a.now()
		if _, err := tx.Exec(ctx, `UPDATE secret_grants SET full_access_at = $3, full_access_by = $4 WHERE id = $1::uuid AND account_id = $2`,
			s.GrantID, account, now, by); err != nil {
			return err
		}
		return a.policyEvent(ctx, tx, account, by, "standing_full_enabled", s.GrantID, standingFullScope, nil, now)
	})
	if err != nil {
		return StandingPDWRead{}, err
	}
	return a.StandingPDWRead(ctx, account)
}

// RevokeStandingFullPDW returns the account's standing PDW to read-only: the next PDW request of
// every run it covered has read access. It names the standing grant reviewed, as
// RevokeStandingPDWRead does; ErrNotFound when full access is not on.
func (a *Admin) RevokeStandingFullPDW(ctx context.Context, account int64, by, grantID string) (StandingPDWRead, error) {
	switch {
	case by == "":
		return StandingPDWRead{}, ErrBadRequest
	case !isUUID(grantID):
		return StandingPDWRead{}, &InputError{Msg: "grant_id: the standing grant you reviewed"}
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		s, err := standingRead(ctx, tx, account)
		switch {
		case errors.Is(err, ErrSetupNeeded):
			return ErrNotFound
		case err != nil:
			return err
		case s.FullState != "on":
			return ErrNotFound
		case s.GrantID != grantID:
			return ErrStale
		}
		if _, err := tx.Exec(ctx, `UPDATE secret_grants SET full_access_at = NULL, full_access_by = '' WHERE id = $1::uuid AND account_id = $2`,
			grantID, account); err != nil {
			return err
		}
		return a.policyEvent(ctx, tx, account, by, "standing_full_revoked", grantID,
			"standing full PDW access off: the next PDW request of every run it covered is read-only", nil, a.now())
	})
	if err != nil {
		return StandingPDWRead{}, err
	}
	return a.StandingPDWRead(ctx, account)
}

// StandingPDWReadRevoke names the standing grant the owner reviewed and is revoking, or, with
// Access "full", returning to read-only.
type StandingPDWReadRevoke struct {
	GrantID string `json:"grant_id"`
	Access  string `json:"access"`
}

// RevokeStandingPDWRead turns the account's standing read-only PDW off and restores the workflow
// grants it superseded, and returns it as it then is: the next PDW request of every run it
// covered is refused. It revokes only the standing grant the owner reviewed (grantID): another
// one, turned on since, is ErrStale. ErrNotFound when it is not on.
func (a *Admin) RevokeStandingPDWRead(ctx context.Context, account int64, by, grantID string) (StandingPDWRead, error) {
	switch {
	case by == "":
		return StandingPDWRead{}, ErrBadRequest
	case !isUUID(grantID):
		return StandingPDWRead{}, &InputError{Msg: "grant_id: the standing grant you reviewed"}
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM secret_grants WHERE account_id = $1 AND principal_kind = $2 AND revoked_at IS NULL`,
			account, standingKind).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if id != grantID {
			return ErrStale
		}
		return a.revokeStanding(ctx, tx, account, by, id)
	})
	if err != nil {
		return StandingPDWRead{}, err
	}
	return a.StandingPDWRead(ctx, account)
}

// revokeStanding revokes the standing grant id and restores the grants it superseded, recording
// both. The caller holds lockGrants.
func (a *Admin) revokeStanding(ctx context.Context, tx pgx.Tx, account int64, by, id string) error {
	now := a.now()
	if _, err := tx.Exec(ctx, `UPDATE secret_grants SET revoked_at = $3, revoked_by = $4 WHERE id = $1::uuid AND account_id = $2`,
		id, account, now, by); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `UPDATE secret_grants SET superseded_at = NULL, superseded_by = '', superseded_for = NULL
		WHERE superseded_for = $1::uuid AND account_id = $2 AND revoked_at IS NULL RETURNING id::text, principal`, id, account)
	if err != nil {
		return err
	}
	type restored struct{ id, principal string }
	back, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (restored, error) {
		var x restored
		return x, r.Scan(&x.id, &x.principal)
	})
	if err != nil {
		return err
	}
	ids := []string{}
	for _, g := range back {
		ids = append(ids, g.id)
		if err := a.policyEvent(ctx, tx, account, by, "restored", g.id,
			"workflow "+g.principal+": its grant decides for its runs again, as it was", map[string]any{"standing_grant_id": id}, now); err != nil {
			return err
		}
	}
	return a.policyEvent(ctx, tx, account, by, "standing_read_revoked", id,
		"standing read-only PDW off: the next PDW request of every run it covered is refused unless another grant covers it",
		map[string]any{"restored": ids}, now)
}

// standingApproval is what a run under standing read waits on: nothing, unless the catalog asks
// for every use (never lowered), or the run's own per_run approval of PDW was asked already (by a
// grant that decided for it before): then that approval decides, as approved, pending or denied.
func (b *Broker) standingApproval(ctx context.Context, q querier, r resolved, p principals) (string, error) {
	if effectiveApproval(r.Approval, r.Sensitivity, nil) == "per_use" {
		return "per_use", nil
	}
	var asked bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM secret_approvals WHERE catalog_id = $1::uuid AND run_id = $2::uuid AND scope = 'per_run')`,
		r.ID, p.runID).Scan(&asked)
	if err != nil {
		return "", err
	}
	if asked {
		return "per_run", nil
	}
	return "none", nil
}

// Capabilities are what this broker enforces beyond what every broker does, as it reports them in
// secret_broker_status: standing_v2_read, standing read-only PDW for V2 workflows;
// standing_v2_full, standing full access over it; audit, it records in audit from when its role may;
// role_by_column, it checks its database role column by column (db.CheckSecretBrokerRole), so it starts
// once that role may write issued_credentials.
var Capabilities = []string{"standing_v2_read", "standing_v2_full", "audit", "role_by_column"}

// ReportStatus records, for every account with PDW in its catalog, this broker's version and
// capabilities and that it was seen now (rewritten at most once a minute while nothing changes),
// so PDW settings can tell a saved standing read a running broker enforces from one an older
// broker ignores.
func (b *Broker) ReportStatus(ctx context.Context) error {
	now := b.now()
	b.statusMu.Lock()
	if b.startedAt.IsZero() {
		b.startedAt = now
	}
	started := b.startedAt
	b.statusMu.Unlock()
	_, err := b.DB.Exec(ctx, `INSERT INTO secret_broker_status (account_id, version, capabilities, started_at, seen_at)
		SELECT DISTINCT account_id, $1, $2::text[], $3::timestamptz, $4::timestamptz FROM secret_catalog WHERE engine = 'pdw'
		ON CONFLICT (account_id) DO UPDATE SET version = excluded.version, capabilities = excluded.capabilities,
			started_at = excluded.started_at, seen_at = excluded.seen_at
		WHERE secret_broker_status.version <> excluded.version OR secret_broker_status.capabilities <> excluded.capabilities
		   OR secret_broker_status.started_at <> excluded.started_at OR secret_broker_status.seen_at < excluded.seen_at - interval '1 minute'`,
		b.Version, Capabilities, started, now)
	return err
}
