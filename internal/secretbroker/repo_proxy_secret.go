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

// The owner's grant of a static proxy secret to one GitHub repository (docs/runtime-and-security.md,
// Repository secrets), under the same rules as a workflow's from the account page
// (proxy_secret.go). A repository's .intelligence/environment.yaml only asks (secret_requests,
// source repo): nothing in it reaches this path, registers an entry or grants one.

// ErrBroaderRepoGrant: the repository already has a grant of the entry that allows more, or one
// under another of its names, which the broker could pick instead; revoke it first.
var ErrBroaderRepoGrant = errors.New("this repository already has a grant of this secret that is broader (no expiry, or a delivery other than proxy) or under another of its names: revoke it first")

// RepoProxySecretAccess is a proxy_secret_repo_access row: what one repository is granted of one
// entry.
type RepoProxySecretAccess struct {
	CatalogID       string              `json:"catalog_id"`
	CatalogName     string              `json:"catalog_name"`
	Repo            string              `json:"repo"`
	Declared        bool                `json:"declared"`
	Why             string              `json:"why"`
	Eligible        bool                `json:"eligible"`
	CatalogApproval string              `json:"catalog_approval"`
	GrantID         string              `json:"grant_id"`
	GrantApproval   string              `json:"grant_approval"`
	GrantDelivery   string              `json:"grant_delivery"`
	GrantExpiresAt  *time.Time          `json:"grant_expires_at"`
	GrantGrantedBy  string              `json:"grant_granted_by"`
	GrantGrantedAt  *time.Time          `json:"grant_granted_at"`
	State           string              `json:"state"`
	OtherGrants     []ProxyBroaderGrant `json:"other_grants"`
	ReviewDigest    string              `json:"review_digest"`
}

// ProxySecretRepo reads what the account's repository repo (github.com/<owner>/<repo>) is granted
// of its static entry catalog (proxy_secret_repo_access).
func (a *Admin) ProxySecretRepo(ctx context.Context, account int64, catalog, repo string) (RepoProxySecretAccess, error) {
	return proxySecretRepo(ctx, a.DB, account, catalog, repo)
}

func proxySecretRepo(ctx context.Context, q querier, account int64, catalog, repo string) (RepoProxySecretAccess, error) {
	var out RepoProxySecretAccess
	if !isUUID(catalog) {
		return out, ErrNotFound
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT to_jsonb(x) FROM proxy_secret_repo_access x WHERE catalog_id = $1::uuid AND repo = $2 AND account_id = $3`,
		catalog, repo, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if out.OtherGrants == nil {
		out.OtherGrants = []ProxyBroaderGrant{}
	}
	return out, nil
}

// RepoProxySecretGrant is the owner's confirmed grant of one entry to one repository: until when
// (required, at most MaxProxySecretGrant away), the approval each run waits on ("": the entry's,
// never lower), and the review_digest of the proxy_secret_repo_access row they reviewed.
type RepoProxySecretGrant struct {
	Repo         string     `json:"repo"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Approval     string     `json:"approval"`
	ReviewDigest string     `json:"review_digest"`
}

// GrantProxySecretRepo grants the account's static entry catalog to its repository g.Repo,
// delivered only by proxy, until g.ExpiresAt, and returns the repository's access as it then is.
// It locks the entry and its live grants, reads the row the owner reviewed and refuses
// (ErrStaleReview) unless its digest is the one they saw. A live or expired grant from this path is
// replaced; one that allows more, or a grant under another of the repository's names, is
// ErrBroaderRepoGrant. An account-wide grant is never changed; its stricter approval, and a
// replaced grant's, carry into the new one.
func (a *Admin) GrantProxySecretRepo(ctx context.Context, account int64, by, catalog string, g RepoProxySecretGrant) (RepoProxySecretAccess, error) {
	g.Approval, g.ReviewDigest = strings.TrimSpace(g.Approval), strings.TrimSpace(g.ReviewDigest)
	repo, ok := normalizeRepo(g.Repo)
	now := a.now()
	switch {
	case by == "":
		return RepoProxySecretAccess{}, ErrBadRequest
	case !isUUID(catalog):
		return RepoProxySecretAccess{}, ErrNotFound
	case !ok:
		return RepoProxySecretAccess{}, &InputError{Msg: "repo: the repository, as github.com/<owner>/<repo>"}
	}
	if err := checkProxyGrantTerms(now, g.ExpiresAt, g.Approval, g.ReviewDigest); err != nil {
		return RepoProxySecretAccess{}, err
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		// The entry, then its live grants, in the order every grant takes them: what the review
		// showed holds still until this commits.
		var engine string
		err := tx.QueryRow(ctx, `SELECT engine FROM secret_catalog WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`, catalog, account).Scan(&engine)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if engine != "static" {
			return &InputError{Msg: "only a static Vaultwarden entry is granted here; PDW and GitHub have their own controls"}
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM secret_grants WHERE catalog_id = $1::uuid AND revoked_at IS NULL FOR UPDATE`, catalog); err != nil {
			return err
		}
		cur, err := proxySecretRepo(ctx, tx, account, catalog, repo)
		if err != nil {
			return err
		}
		pol, err := proxySecretPolicy(ctx, tx, account, catalog)
		if err != nil {
			return err
		}
		approval := stricter(g.Approval, pol.Approval)
		if cur.State == "granted" {
			approval = stricter(approval, cur.GrantApproval)
		}
		otherName := false
		for _, o := range cur.OtherGrants {
			otherName = otherName || o.PrincipalKind == "repo"
			if o.Approval != nil {
				approval = stricter(approval, *o.Approval)
			}
		}
		switch {
		case cur.ReviewDigest != g.ReviewDigest:
			return ErrStaleReview
		case !pol.Eligible:
			return &InputError{Msg: "this secret cannot be granted here: " + pol.IneligibleReason}
		case cur.State == "broader" || otherName:
			return ErrBroaderRepoGrant
		}
		if cur.GrantID != "" {
			tag, err := tx.Exec(ctx, `UPDATE secret_grants SET revoked_at = $2, revoked_by = $3 WHERE id = $1::uuid AND revoked_at IS NULL`, cur.GrantID, now, by)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrStaleReview
			}
		}
		var id string
		err = tx.QueryRow(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, delivery, approval, expires_at, granted_by, granted_at)
			VALUES ($1, $2::uuid, 'repo', $3, 'proxy', $4, $5, $6, $7) RETURNING id::text`,
			account, catalog, repo, approval, g.ExpiresAt, by, now).Scan(&id)
		if isUnique(err) {
			return ErrStaleReview
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "proxy_secret.grant",
			ObjectType: "secret_grant",
			ObjectID:   id,
			Summary:    map[string]any{"catalog_id": catalog, "repo": repo, "approval": approval, "expires_at": g.ExpiresAt},
		})
	})
	if err != nil {
		return RepoProxySecretAccess{}, err
	}
	return a.ProxySecretRepo(ctx, account, catalog, repo)
}

// RevokeProxySecretRepoGrant ends exactly the account's repository grant grant of its static entry
// catalog, live or expired, whichever of the repository's names it has. One already replaced or
// revoked, a workflow's or account-wide grant, or another entry's or account's is ErrNotFound.
func (a *Admin) RevokeProxySecretRepoGrant(ctx context.Context, account int64, by, catalog, grant string) (RepoProxySecretAccess, error) {
	if by == "" {
		return RepoProxySecretAccess{}, ErrBadRequest
	}
	if !isUUID(catalog) || !isUUID(grant) {
		return RepoProxySecretAccess{}, ErrNotFound
	}
	var repo string
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE secret_grants g SET revoked_at = $4, revoked_by = $5
			FROM secret_catalog c
			WHERE g.id = $1::uuid AND g.catalog_id = $2::uuid AND g.account_id = $3 AND g.principal_kind = 'repo' AND g.revoked_at IS NULL
			  AND c.id = g.catalog_id AND c.account_id = g.account_id AND c.engine = 'static'
			RETURNING g.principal`, grant, catalog, account, now, by).Scan(&repo)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "proxy_secret.revoke",
			ObjectType: "secret_grant",
			ObjectID:   grant,
			Summary:    map[string]any{"catalog_id": catalog, "repo": repo},
		})
	})
	if err != nil {
		return RepoProxySecretAccess{}, err
	}
	out, err := a.ProxySecretRepo(ctx, account, catalog, repo)
	if errors.Is(err, ErrNotFound) {
		// Known by that grant only, or by another name: it is ended all the same.
		return RepoProxySecretAccess{CatalogID: catalog, Repo: repo, State: "none", OtherGrants: []ProxyBroaderGrant{}}, nil
	}
	return out, err
}
