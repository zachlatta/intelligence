package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
)

// The owner's path for a static proxy secret (README "Secret broker", Proxy secrets from the
// account page). An owner registers a Vaultwarden item by its id and metadata only, under a
// policy this path makes safe (delivered only by proxy, high or spend sensitivity, approved at
// least once per run, one explicit host, a narrow path prefix, listed methods, a header template
// holding nothing but the value), grants it to one V2 workflow until a short explicit expiry, and
// revokes that exact grant. It never reads, holds or shows a value, never asks Vaultwarden
// anything, and never changes a broader grant, the catalog's other entries, the PDW, GitHub or SSH
// controls, or the routes API clients already use (/api/secret-catalog, /api/secret-grants).

// MaxProxySecretGrant is the furthest a workflow's grant from this path may run; renew it after.
const MaxProxySecretGrant = 7 * 24 * time.Hour

// Proxy secret lease bounds, in minutes: a delivery's lease ends by the first of this, the run
// credential and the grant.
const (
	defaultProxyLeaseMinutes = 60
	minProxyLeaseMinutes     = 5
	maxProxyLeaseMinutes     = 8 * 60
)

var (
	// ErrStaleReview: what the owner reviewed (the entry, the workflow, its grants) changed before
	// they confirmed; nothing was granted.
	ErrStaleReview = errors.New("this secret, the workflow or its grants changed after you reviewed them: nothing was granted; review it again")
	// ErrBroaderProxyGrant: the workflow already has a grant of the entry that allows more (no
	// expiry, or a delivery other than proxy); revoke it first.
	ErrBroaderProxyGrant = errors.New("this workflow already has a broader grant of this secret (no expiry, or a delivery other than proxy): revoke it first")
)

// ProxySecretSpec is a static proxy secret as the owner registers it: the item's id and metadata,
// never a value, a note, a login or a free-form header.
type ProxySecretSpec struct {
	Name         string   `json:"name"`
	VaultItemID  string   `json:"vault_item_id"`
	Field        string   `json:"field"` // "": password; else a custom field's name
	Host         string   `json:"host"`
	PathPrefix   string   `json:"path_prefix"`
	Methods      []string `json:"methods"`
	HeaderName   string   `json:"header_name"`   // "": Authorization
	HeaderScheme string   `json:"header_scheme"` // "" (the value alone), Bearer, Token or Bot
	Sensitivity  string   `json:"sensitivity"`   // "": high; or spend
	Approval     string   `json:"approval"`      // "": per_run (high) or per_use (spend); never lower
	// MaxLeaseMinutes bounds one delivery's lease: 0 is an hour; 5 to 480.
	MaxLeaseMinutes int64 `json:"max_lease_minutes"`
}

var (
	headerNameRE  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)
	fieldNameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,63}$`)
	pathPrefixRE  = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+/?$`)
	headerSchemes = []string{"", "Bearer", "Token", "Bot"}
	proxyMethods  = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
	// Headers a template may not set: the request's framing, routing, cookies and the gateway's own.
	forbiddenHeaders = []string{"Host", "Content-Length", "Content-Type", "Content-Encoding", "Transfer-Encoding", "Connection",
		"Keep-Alive", "Upgrade", "Te", "Trailer", "Cookie", "Set-Cookie", "Forwarded", "Via", "Origin", "Referer"}
	forbiddenHeaderPrefixes = []string{"Proxy-", "X-Forwarded-", "X-Real-", "X-Intelligence-", "Sec-"}
	// Item fields that are not a secret's value.
	forbiddenFields = []string{"notes", "totp", "uri", "username"}
	// Host suffixes that name a private network.
	privateSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home", ".corp", ".ts.net", ".home.arpa"}
)

// catalogEntry checks s and makes it a catalog entry. Its refusals never repeat what was sent.
func (s ProxySecretSpec) catalogEntry() (CatalogEntry, error) {
	s.Name, s.VaultItemID, s.Field = strings.TrimSpace(s.Name), strings.TrimSpace(s.VaultItemID), strings.TrimSpace(s.Field)
	s.Host, s.PathPrefix = strings.ToLower(strings.TrimSpace(s.Host)), strings.TrimSpace(s.PathPrefix)
	s.HeaderName, s.HeaderScheme = strings.TrimSpace(s.HeaderName), strings.TrimSpace(s.HeaderScheme)
	s.Sensitivity, s.Approval = strings.TrimSpace(s.Sensitivity), strings.TrimSpace(s.Approval)
	if s.Field == "" {
		s.Field = "password"
	}
	if s.HeaderName == "" {
		s.HeaderName = "Authorization"
	}
	if s.Sensitivity == "" {
		s.Sensitivity = "high"
	}
	if s.MaxLeaseMinutes == 0 {
		s.MaxLeaseMinutes = defaultProxyLeaseMinutes
	}
	var methods []string
	for _, m := range s.Methods {
		m = strings.ToUpper(strings.TrimSpace(m))
		if !slices.Contains(proxyMethods, m) {
			return CatalogEntry{}, &InputError{Msg: "methods: list the HTTP methods the API needs, from " + strings.Join(proxyMethods, ", ")}
		}
		if !slices.Contains(methods, m) {
			methods = append(methods, m)
		}
	}
	slices.SortFunc(methods, func(a, b string) int { return slices.Index(proxyMethods, a) - slices.Index(proxyMethods, b) })
	header := http.CanonicalHeaderKey(s.HeaderName)
	// Every field shown as metadata is checked for what looks like a key, so a value pasted into
	// the wrong box is refused, not stored and shown.
	for _, f := range []struct{ name, v string }{{"name", s.Name}, {"field", s.Field}, {"host", s.Host}, {"path_prefix", s.PathPrefix}, {"header_name", s.HeaderName}} {
		if looksLikeKey(f.v) {
			return CatalogEntry{}, &InputError{Msg: f.name + " looks like a credential: the catalog keeps names and metadata, never a value"}
		}
	}
	switch {
	case !validName(s.Name):
		return CatalogEntry{}, &InputError{Msg: "name: letters, digits and . _ / -, up to 128, like acme/BILLING_API"}
	case !isUUID(s.VaultItemID):
		return CatalogEntry{}, &InputError{Msg: "vault_item_id: the Vaultwarden item's id, a UUID (its metadata only: never its value)"}
	case !fieldNameRE.MatchString(s.Field) || slices.Contains(forbiddenFields, strings.ToLower(s.Field)):
		return CatalogEntry{}, &InputError{Msg: "field: password, or the name of the item's custom field that holds the key (never notes, username, uri or totp)"}
	case !publicHost(s.Host):
		return CatalogEntry{}, &InputError{Msg: "host: the API's one public host name, like api.example.com (no wildcard, address, port or private name)"}
	case !pathPrefixRE.MatchString(s.PathPrefix) || strings.Contains("/"+s.PathPrefix+"/", "/../") || strings.Contains("/"+s.PathPrefix+"/", "/./"):
		return CatalogEntry{}, &InputError{Msg: "path_prefix: the narrowest path the API needs, like /v1/invoices (not /, no query)"}
	case len(s.PathPrefix) > 256:
		return CatalogEntry{}, &InputError{Msg: "path_prefix: up to 256 characters"}
	case len(methods) == 0:
		return CatalogEntry{}, &InputError{Msg: "methods: list the HTTP methods the API needs, from " + strings.Join(proxyMethods, ", ")}
	case !headerNameRE.MatchString(s.HeaderName) || slices.Contains(forbiddenHeaders, header) || slices.ContainsFunc(forbiddenHeaderPrefixes, func(p string) bool { return strings.HasPrefix(header, p) }):
		return CatalogEntry{}, &InputError{Msg: "header_name: the header the API reads its key from, like Authorization or X-Api-Key"}
	case !slices.Contains(headerSchemes, s.HeaderScheme):
		return CatalogEntry{}, &InputError{Msg: "header_scheme: Bearer, Token, Bot, or empty for the value alone"}
	case s.Sensitivity != "high" && s.Sensitivity != "spend":
		return CatalogEntry{}, &InputError{Msg: "sensitivity: high, or spend for a key that costs money"}
	case s.MaxLeaseMinutes < minProxyLeaseMinutes || s.MaxLeaseMinutes > maxProxyLeaseMinutes:
		return CatalogEntry{}, &InputError{Msg: "max_lease_minutes: 5 to 480"}
	}
	least := defaultApproval(s.Sensitivity)
	if s.Approval == "" {
		s.Approval = least
	}
	if (s.Approval != "per_run" && s.Approval != "per_use") || approvalRank[s.Approval] < approvalRank[least] {
		return CatalogEntry{}, &InputError{Msg: "approval: per_run or per_use, and per_use for spend: a proxy secret is approved at least once per run"}
	}
	tmpl := header + ": {{value}}"
	if s.HeaderScheme != "" {
		tmpl = header + ": " + s.HeaderScheme + " {{value}}"
	}
	rule, err := json.Marshal(ProxyRule{Host: s.Host, PathPrefix: s.PathPrefix, Methods: methods, Header: tmpl})
	if err != nil {
		return CatalogEntry{}, err
	}
	return CatalogEntry{Name: s.Name, Engine: "static", VaultItemID: strings.ToLower(s.VaultItemID), Field: s.Field, Kind: "static_api_key",
		DeliveryDefault: "proxy", ProxyRule: rule, Sensitivity: s.Sensitivity, Approval: s.Approval, MaxLeaseSeconds: s.MaxLeaseMinutes * 60}, nil
}

var (
	// keyPrefixes start common API keys and private keys; keyToken is one run of letters and
	// digits between separators.
	keyPrefixRE = regexp.MustCompile(`(?i)(^|[^a-z0-9])(sk|pk|rk)[_-](live|test)[_-]|(^|[^a-z0-9])(ghp|gho|ghs|ghu|github[_]pat|glpat|xox[abpors])[_-]|AKIA[0-9A-Z]{12}|-----BEGIN|eyJ[A-Za-z0-9_-]{10,}`)
	keyTokenRE  = regexp.MustCompile(`[A-Za-z0-9]+`)
)

// looksLikeKey is whether s holds what looks like a credential rather than metadata: one the
// agent-text check refuses, a known key prefix, or a run of 20 or more letters and digits mixing
// both (names, hosts and paths are words; keys are random).
func looksLikeKey(s string) bool {
	if agenttext.Validate(s) != nil || keyPrefixRE.MatchString(s) {
		return true
	}
	for _, t := range keyTokenRE.FindAllString(s, -1) {
		if len(t) >= 20 && strings.ContainsAny(t, "0123456789") && strings.Trim(t, "0123456789") != "" {
			return true
		}
	}
	return false
}

// publicHost is whether h is one public DNS name: at least two labels, no address, port,
// wildcard or private suffix.
func publicHost(h string) bool {
	if len(h) > 253 || !hostRE.MatchString(h) || !strings.Contains(h, ".") || net.ParseIP(h) != nil || h == "localhost" {
		return false
	}
	last := h[strings.LastIndex(h, ".")+1:]
	if strings.Trim(last, "0123456789") == "" {
		return false // an address-like last label
	}
	return !slices.ContainsFunc(privateSuffixes, func(s string) bool { return strings.HasSuffix(h, s) })
}

// ProxySecretPolicy is a proxy_secret_policy row: an entry's policy as the owner sees it.
type ProxySecretPolicy struct {
	CatalogID        string            `json:"catalog_id"`
	Name             string            `json:"name"`
	VaultItemID      string            `json:"vault_item_id"`
	Field            string            `json:"field"`
	Kind             string            `json:"kind"`
	DeliveryDefault  string            `json:"delivery_default"`
	Host             string            `json:"host"`
	PathPrefix       string            `json:"path_prefix"`
	Methods          []string          `json:"methods"`
	HeaderName       string            `json:"header_name"`
	HeaderTemplate   string            `json:"header_template"`
	Sensitivity      string            `json:"sensitivity"`
	ApprovalSet      string            `json:"approval_set"`
	Approval         string            `json:"approval"`
	MaxLeaseSeconds  int64             `json:"max_lease_seconds"`
	CreatedBy        string            `json:"created_by"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	Eligible         bool              `json:"eligible"`
	IneligibleReason string            `json:"ineligible_reason"`
	LiveGrants       []json.RawMessage `json:"live_grants"`
	DeclaredBy       []json.RawMessage `json:"declared_by"`
}

// ProxyBroaderGrant is a live account-wide or repository grant of an entry that also reaches a
// workflow.
type ProxyBroaderGrant struct {
	ID            string     `json:"id"`
	PrincipalKind string     `json:"principal_kind"`
	Principal     string     `json:"principal"`
	Approval      *string    `json:"approval"`
	Delivery      *string    `json:"delivery"`
	ExpiresAt     *time.Time `json:"expires_at"`
}

// WorkflowProxySecretAccess is a proxy_secret_workflow_access row: what one workflow's runs get of
// one entry.
type WorkflowProxySecretAccess struct {
	CatalogID         string              `json:"catalog_id"`
	CatalogName       string              `json:"catalog_name"`
	WorkflowID        string              `json:"workflow_id"`
	WorkflowName      string              `json:"workflow_name"`
	WorkflowVersion   int                 `json:"workflow_version"`
	V2                bool                `json:"v2"`
	Declared          bool                `json:"declared"`
	ProjectMode       string              `json:"project_mode"`
	FixedRepo         string              `json:"fixed_repo"`
	ProjectRepos      []string            `json:"project_repos"`
	Eligible          bool                `json:"eligible"`
	CatalogApproval   string              `json:"catalog_approval"`
	GrantID           string              `json:"grant_id"`
	GrantApproval     string              `json:"grant_approval"`
	GrantDelivery     string              `json:"grant_delivery"`
	GrantExpiresAt    *time.Time          `json:"grant_expires_at"`
	GrantGrantedBy    string              `json:"grant_granted_by"`
	GrantGrantedAt    *time.Time          `json:"grant_granted_at"`
	State             string              `json:"state"`
	BroaderGrants     []ProxyBroaderGrant `json:"broader_grants"`
	CoveredBy         string              `json:"covered_by"`
	CoverageAmbiguous bool                `json:"coverage_ambiguous"`
	EffectiveApproval string              `json:"effective_approval"`
	EffectiveDelivery string              `json:"effective_delivery"`
	RunsGetSecret     bool                `json:"runs_get_secret"`
	PendingApprovals  int                 `json:"pending_approvals"`
	ReviewDigest      string              `json:"review_digest"`
}

// ProxySecrets reads the account's static entries (proxy_secret_policy), by name.
func (a *Admin) ProxySecrets(ctx context.Context, account int64) ([]ProxySecretPolicy, error) {
	rows, err := a.DB.Query(ctx, `SELECT to_jsonb(x) FROM proxy_secret_policy x WHERE account_id = $1 ORDER BY name`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ProxySecretPolicy, error) {
		var raw []byte
		var p ProxySecretPolicy
		if err := row.Scan(&raw); err != nil {
			return p, err
		}
		return p, json.Unmarshal(raw, &p)
	})
}

func proxySecretPolicy(ctx context.Context, q querier, account int64, id string) (ProxySecretPolicy, error) {
	var p ProxySecretPolicy
	var raw []byte
	err := q.QueryRow(ctx, `SELECT to_jsonb(x) FROM proxy_secret_policy x WHERE catalog_id = $1::uuid AND account_id = $2`, id, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(raw, &p)
}

// ProxySecretWorkflow reads what the account's workflow wf's runs get of its static entry catalog
// (proxy_secret_workflow_access).
func (a *Admin) ProxySecretWorkflow(ctx context.Context, account int64, catalog, wf string) (WorkflowProxySecretAccess, error) {
	return proxySecretWorkflow(ctx, a.DB, account, catalog, wf)
}

func proxySecretWorkflow(ctx context.Context, q querier, account int64, catalog, wf string) (WorkflowProxySecretAccess, error) {
	var out WorkflowProxySecretAccess
	if !isUUID(catalog) || !isUUID(wf) {
		return out, ErrNotFound
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT to_jsonb(x) FROM proxy_secret_workflow_access x WHERE catalog_id = $1::uuid AND workflow_id = $2::uuid AND account_id = $3`,
		catalog, wf, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if out.BroaderGrants == nil {
		out.BroaderGrants = []ProxyBroaderGrant{}
	}
	if out.ProjectRepos == nil {
		out.ProjectRepos = []string{}
	}
	return out, nil
}

// RegisterProxySecret adds a static proxy secret to the account's catalog under the safe policy
// (ProxySecretSpec) and returns its policy. The item is not read: a reference is not proof the
// broker can read it. A name already in the catalog is ErrConflict.
func (a *Admin) RegisterProxySecret(ctx context.Context, account int64, by string, s ProxySecretSpec) (ProxySecretPolicy, error) {
	if by == "" {
		return ProxySecretPolicy{}, ErrBadRequest
	}
	e, err := s.catalogEntry()
	if err != nil {
		return ProxySecretPolicy{}, err
	}
	id, err := a.CreateCatalog(ctx, account, by, e)
	if err != nil {
		return ProxySecretPolicy{}, err
	}
	return proxySecretPolicy(ctx, a.DB, account, id)
}

// ProxySecretGrant is the owner's confirmed grant of one entry to one V2 workflow: until when
// (required, at most MaxProxySecretGrant away), the approval each run waits on (per_run or
// per_use; "": the entry's, never lower), and the review_digest of the proxy_secret_workflow_access
// row they reviewed.
type ProxySecretGrant struct {
	WorkflowID   string     `json:"workflow_id"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Approval     string     `json:"approval"`
	ReviewDigest string     `json:"review_digest"`
}

// checkProxyGrantTerms is what every grant from the owner's path keeps to, whoever it is for: an
// explicit end at most MaxProxySecretGrant away, an approval no weaker than per_run (or "", the
// entry's) and a reviewed digest.
func checkProxyGrantTerms(now time.Time, until *time.Time, approval, digest string) error {
	switch {
	case until == nil:
		return &InputError{Msg: "expires_at: choose when the grant ends"}
	case !until.After(now):
		return &InputError{Msg: "expires_at: in the future"}
	case until.Sub(now) > MaxProxySecretGrant:
		return &InputError{Msg: "expires_at: at most 7 days from now; renew it after"}
	case approval != "" && approval != "per_run" && approval != "per_use":
		return &InputError{Msg: "approval: per_run or per_use (or empty: the secret's)"}
	case len(digest) != 32:
		return &InputError{Msg: "review_digest: review what the grant changes first"}
	}
	return nil
}

// GrantProxySecret grants the account's static entry catalog to its V2 workflow g.WorkflowID,
// delivered only by proxy, until g.ExpiresAt, and returns the workflow's access as it then is.
// In one transaction it locks the workflow, the entry and the entry's live grants, reads the row
// the owner reviewed and refuses (ErrStaleReview) unless its digest is the one they saw, so a
// replaced or modified entry, a changed workflow, a grant made meanwhile or a second confirm grants
// nothing. A live or expired grant of the workflow from this path is replaced (renewal); one that
// allows more is ErrBroaderProxyGrant. A broader grant is never changed; its stricter approval,
// and a replaced grant's, carry into the new one, which takes their place for the workflow's runs.
func (a *Admin) GrantProxySecret(ctx context.Context, account int64, by, catalog string, g ProxySecretGrant) (WorkflowProxySecretAccess, error) {
	g.Approval, g.WorkflowID, g.ReviewDigest = strings.TrimSpace(g.Approval), strings.TrimSpace(g.WorkflowID), strings.TrimSpace(g.ReviewDigest)
	now := a.now()
	switch {
	case by == "":
		return WorkflowProxySecretAccess{}, ErrBadRequest
	case !isUUID(catalog):
		return WorkflowProxySecretAccess{}, ErrNotFound
	case !isUUID(g.WorkflowID):
		return WorkflowProxySecretAccess{}, &InputError{Msg: "workflow_id: the V2 workflow's id"}
	}
	if err := checkProxyGrantTerms(now, g.ExpiresAt, g.Approval, g.ReviewDigest); err != nil {
		return WorkflowProxySecretAccess{}, err
	}
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		// The workflow, then the entry, then its live grants: what the review showed holds still
		// until this commits (a grant elsewhere waits on the entry's row).
		if _, err := lockWorkflow(ctx, tx, account, g.WorkflowID); err != nil {
			return err
		}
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
		cur, err := proxySecretWorkflow(ctx, tx, account, catalog, g.WorkflowID)
		if err != nil {
			return err
		}
		pol, err := proxySecretPolicy(ctx, tx, account, catalog)
		if err != nil {
			return err
		}
		switch {
		case cur.ReviewDigest != g.ReviewDigest:
			return ErrStaleReview
		case !cur.V2:
			return &InputError{Msg: "only a V2 workflow is granted a proxy secret: a V1 run's agents use intelligence secret"}
		case !pol.Eligible:
			return &InputError{Msg: "this secret cannot be granted here: " + pol.IneligibleReason}
		case cur.State == "broader":
			return ErrBroaderProxyGrant
		}
		approval := stricter(g.Approval, pol.Approval)
		if cur.State == "granted" {
			approval = stricter(approval, cur.GrantApproval)
		}
		for _, b := range cur.BroaderGrants {
			if b.Approval != nil {
				approval = stricter(approval, *b.Approval)
			}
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
		var newGrantID string
		err = tx.QueryRow(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, delivery, approval, expires_at, granted_by, granted_at)
			VALUES ($1, $2::uuid, 'workflow', $3, 'proxy', $4, $5, $6, $7) RETURNING id::text`,
			account, catalog, g.WorkflowID, approval, g.ExpiresAt, by, now).Scan(&newGrantID)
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
			ObjectID:   newGrantID,
			Summary:    map[string]any{"catalog_id": catalog, "workflow_id": g.WorkflowID, "approval": approval, "expires_at": g.ExpiresAt},
		})
	})
	if err != nil {
		return WorkflowProxySecretAccess{}, err
	}
	return a.ProxySecretWorkflow(ctx, account, catalog, g.WorkflowID)
}

// RevokeProxySecretGrant ends exactly the account's workflow grant grant of its static entry
// catalog, live or expired, and returns that workflow's access as it then is. A grant already
// replaced or revoked, a broader grant, or another entry's or account's grant is ErrNotFound: a
// stale page never ends what replaced the grant it showed.
func (a *Admin) RevokeProxySecretGrant(ctx context.Context, account int64, by, catalog, grant string) (WorkflowProxySecretAccess, error) {
	if by == "" {
		return WorkflowProxySecretAccess{}, ErrBadRequest
	}
	if !isUUID(catalog) || !isUUID(grant) {
		return WorkflowProxySecretAccess{}, ErrNotFound
	}
	var wf string
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE secret_grants g SET revoked_at = $4, revoked_by = $5
			FROM secret_catalog c
			WHERE g.id = $1::uuid AND g.catalog_id = $2::uuid AND g.account_id = $3 AND g.principal_kind = 'workflow' AND g.revoked_at IS NULL
			  AND c.id = g.catalog_id AND c.account_id = g.account_id AND c.engine = 'static'
			RETURNING g.principal`, grant, catalog, account, now, by).Scan(&wf)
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
			Summary:    map[string]any{"catalog_id": catalog, "workflow_id": wf},
		})
	})
	if err != nil {
		return WorkflowProxySecretAccess{}, err
	}
	out, err := a.ProxySecretWorkflow(ctx, account, catalog, wf)
	if errors.Is(err, ErrNotFound) {
		// The workflow was deleted since: the grant is ended all the same.
		return WorkflowProxySecretAccess{CatalogID: catalog, WorkflowID: wf, State: "none", BroaderGrants: []ProxyBroaderGrant{}, ProjectRepos: []string{}}, nil
	}
	return out, err
}
