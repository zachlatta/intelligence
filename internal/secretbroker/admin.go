package secretbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
)

// Admin is the policy side, as the server's owner role: the catalog, grants and approval
// decisions. The server calls it only from a signed-in browser session's routes, never from a
// host key, an API key or the broker, whose role cannot write these at all.
type Admin struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

func (a *Admin) now() time.Time {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	return now().UTC().Truncate(time.Microsecond)
}

// InputError is a person's mistake in a catalog entry or grant.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

// ErrConflict: the name is in the catalog already, or the grant is live already.
var ErrConflict = errors.New("already exists")

// ErrRunEnded: the approval's run has ended (succeeded, failed or canceled), so it is no longer a
// decision to make. The approval stays as it was asked, as a record.
var ErrRunEnded = errors.New("this run has ended: its request is no longer open, and nothing was approved or denied")

// ErrShellEnded is ErrRunEnded for a request of a shell session.
var ErrShellEnded = errors.New("this shell has ended: its request is no longer open, and nothing was approved or denied")

// CatalogEntry is a catalog row as a browser writes it: metadata, never a value.
type CatalogEntry struct {
	Name            string          `json:"name"`
	Engine          string          `json:"engine"` // "": static (a Vaultwarden item); pdw: per-run PDW child tokens; github_app: the repository it is named after
	VaultItemID     string          `json:"vault_item_id"`
	Field           string          `json:"field"`             // "": password
	Kind            string          `json:"kind"`              // "": static_api_key
	DeliveryDefault string          `json:"delivery_default"`  // "": proxy
	ProxyRule       json.RawMessage `json:"proxy_rule"`        // needed when delivery_default is proxy
	Sensitivity     string          `json:"sensitivity"`       // "": high
	Approval        string          `json:"approval"`          // "": by sensitivity
	MaxLeaseSeconds int64           `json:"max_lease_seconds"` // 0: 8 hours
	Notes           string          `json:"notes"`
}

// ProxyRule is how the gateway injects a proxy secret: into requests to Host (under PathPrefix,
// with one of Methods), as the header Header with {{value}} replaced by the value.
type ProxyRule struct {
	Host       string   `json:"host"`
	PathPrefix string   `json:"path_prefix,omitempty"`
	Methods    []string `json:"methods,omitempty"`
	Header     string   `json:"header"`
}

var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

var (
	kinds         = []string{"static_api_key", "password", "ssh_key", "db_dsn", "oauth_client", "other"}
	sensitivities = []string{"low", "high", "spend"}
	approvals     = []string{"none", "per_run", "per_use"}
	engines       = []string{"static", "pdw", "github_app"}
	accesses      = []string{"read", "write"}
	httpMethods   = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
)

func noCredential(field, s string) error {
	if agenttext.Validate(s) != nil {
		return &InputError{Msg: field + " holds what looks like a credential: the catalog keeps names, never values"}
	}
	return nil
}

func (e *CatalogEntry) clean() error {
	def := func(p *string, d string) {
		*p = strings.TrimSpace(*p)
		if *p == "" {
			*p = d
		}
	}
	def(&e.Engine, "static")
	def(&e.Field, "password")
	def(&e.Kind, "static_api_key")
	def(&e.DeliveryDefault, "proxy")
	def(&e.Sensitivity, "high")
	e.Name, e.VaultItemID, e.Approval = strings.TrimSpace(e.Name), strings.TrimSpace(e.VaultItemID), strings.TrimSpace(e.Approval)
	switch {
	case !nameRE.MatchString(e.Name):
		return &InputError{Msg: "name: letters, digits and . _ / -, up to 128, like acme/APIFY_TOKEN"}
	case !slices.Contains(engines, e.Engine):
		return &InputError{Msg: "engine: static (a Vaultwarden item), pdw (per-run PDW tokens) or github_app (a GitHub repository)"}
	case e.Engine == "pdw":
		return e.cleanPDW()
	case e.Engine == "github_app":
		return e.cleanGitHub()
	case e.VaultItemID == "" || len(e.VaultItemID) > 128:
		return &InputError{Msg: "vault_item_id: the Vaultwarden item's id"}
	case len(e.Field) > 128:
		return &InputError{Msg: "field: up to 128 characters"}
	case !slices.Contains(kinds, e.Kind):
		return &InputError{Msg: "kind: one of " + strings.Join(kinds, ", ")}
	case !knownDelivery(e.DeliveryDefault):
		return &InputError{Msg: "delivery_default: proxy, exec_env or tmpfs_file"}
	case !slices.Contains(sensitivities, e.Sensitivity):
		return &InputError{Msg: "sensitivity: low, high or spend"}
	case e.Approval != "" && !slices.Contains(approvals, e.Approval):
		return &InputError{Msg: "approval: none, per_run or per_use (or empty: by sensitivity)"}
	case e.MaxLeaseSeconds < 0 || e.MaxLeaseSeconds > 24*3600:
		return &InputError{Msg: "max_lease_seconds: up to 86400 (24 hours)"}
	case len(e.Notes) > 2000:
		return &InputError{Msg: "notes: up to 2000 characters"}
	}
	for _, f := range []struct{ name, v string }{{"name", e.Name}, {"vault_item_id", e.VaultItemID}, {"field", e.Field}, {"notes", e.Notes}, {"proxy_rule", string(e.ProxyRule)}} {
		if err := noCredential(f.name, f.v); err != nil {
			return err
		}
	}
	if e.MaxLeaseSeconds == 0 {
		e.MaxLeaseSeconds = 8 * 3600
	}
	if len(bytes.TrimSpace(e.ProxyRule)) == 0 || string(bytes.TrimSpace(e.ProxyRule)) == "null" {
		e.ProxyRule = nil
		if e.DeliveryDefault == "proxy" {
			return &InputError{Msg: "proxy_rule: a proxy secret needs one: {\"host\": \"api.example.com\", \"header\": \"Authorization: Bearer {{value}}\"}"}
		}
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(e.ProxyRule))
	dec.DisallowUnknownFields()
	var r ProxyRule
	if err := dec.Decode(&r); err != nil {
		return &InputError{Msg: "proxy_rule: " + err.Error()}
	}
	name, tmpl, ok := strings.Cut(r.Header, ":")
	switch {
	case !hostRE.MatchString(r.Host):
		return &InputError{Msg: "proxy_rule.host: a host name like api.example.com"}
	case !ok || strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \r\n") || strings.Count(tmpl, "{{value}}") != 1 || strings.ContainsAny(tmpl, "\r\n"):
		return &InputError{Msg: "proxy_rule.header: like \"Authorization: Bearer {{value}}\", with {{value}} once"}
	case r.PathPrefix != "" && !strings.HasPrefix(r.PathPrefix, "/"):
		return &InputError{Msg: "proxy_rule.path_prefix: starts with /"}
	}
	for _, m := range r.Methods {
		if !slices.Contains(httpMethods, m) {
			return &InputError{Msg: "proxy_rule.methods: HTTP methods in capitals"}
		}
	}
	norm, err := json.Marshal(r)
	if err != nil {
		return err
	}
	e.ProxyRule = norm
	return nil
}

// cleanGitHub checks a github_app entry: named after the repository it grants
// (github.com/<owner>/<repo>, kept in lower case), with no vault item or proxy rule. Its approval
// is none or per_run: a repository is reached many times a run, never per use.
func (e *CatalogEntry) cleanGitHub() error {
	name, ok := normalizeRepo(e.Name)
	switch {
	case !ok || strings.HasSuffix(strings.ToLower(strings.TrimSpace(e.Name)), ".git"):
		return &InputError{Msg: "name: a github_app entry is named after its repository, like github.com/acme/app"}
	case strings.TrimSpace(e.VaultItemID) != "" || len(bytes.TrimSpace(e.ProxyRule)) > 0 && string(bytes.TrimSpace(e.ProxyRule)) != "null":
		return &InputError{Msg: "a github_app entry has no vault_item_id or proxy_rule: the broker mints its tokens"}
	}
	e.Name, e.VaultItemID, e.ProxyRule = name, "", nil
	e.Field, e.Kind, e.DeliveryDefault = "password", "other", "proxy"
	e.Sensitivity, e.Approval = strings.TrimSpace(e.Sensitivity), strings.TrimSpace(e.Approval)
	if e.Sensitivity == "" {
		e.Sensitivity = "high"
	}
	switch {
	case e.Sensitivity != "low" && e.Sensitivity != "high":
		return &InputError{Msg: "sensitivity: low or high for a github_app entry"}
	case e.Approval != "" && e.Approval != "none" && e.Approval != "per_run":
		return &InputError{Msg: "approval: none or per_run for a github_app entry (or empty: by sensitivity)"}
	case e.MaxLeaseSeconds < 0 || e.MaxLeaseSeconds > 24*3600:
		return &InputError{Msg: "max_lease_seconds: up to 86400 (24 hours)"}
	case len(e.Notes) > 2000:
		return &InputError{Msg: "notes: up to 2000 characters"}
	}
	if err := noCredential("notes", e.Notes); err != nil {
		return err
	}
	if e.MaxLeaseSeconds == 0 {
		e.MaxLeaseSeconds = 8 * 3600
	}
	return nil
}

// cleanPDW checks a pdw engine entry: no vault item and no proxy rule (the gateway's /pdw/ route
// is its rule), delivered only by proxy, and an approval the engine can honour (none or per_run:
// one child token serves many requests, so per_use, and spend's default of it, cannot apply).
func (e *CatalogEntry) cleanPDW() error {
	switch {
	case e.VaultItemID != "":
		return &InputError{Msg: "vault_item_id: a pdw entry has none; the broker mints a PDW token per run"}
	case e.DeliveryDefault != "proxy":
		return &InputError{Msg: "delivery_default: a pdw entry is delivered only by proxy (the gateway's /pdw/ route)"}
	case len(bytes.TrimSpace(e.ProxyRule)) != 0 && string(bytes.TrimSpace(e.ProxyRule)) != "null":
		return &InputError{Msg: "proxy_rule: a pdw entry has none; the gateway's /pdw/ route is its rule"}
	case !slices.Contains(sensitivities, e.Sensitivity) || e.Sensitivity == "spend":
		return &InputError{Msg: "sensitivity: low or high for a pdw entry"}
	case e.Approval != "" && e.Approval != "none" && e.Approval != "per_run":
		return &InputError{Msg: "approval: none or per_run for a pdw entry (or empty: by sensitivity)"}
	case e.MaxLeaseSeconds < 0 || e.MaxLeaseSeconds > 24*3600:
		return &InputError{Msg: "max_lease_seconds: up to 86400 (24 hours)"}
	case len(e.Notes) > 2000 || len(e.Field) > 128 || !slices.Contains(kinds, e.Kind):
		return &InputError{Msg: "notes: up to 2000 characters; field up to 128; kind one of " + strings.Join(kinds, ", ")}
	}
	for _, f := range []struct{ name, v string }{{"name", e.Name}, {"field", e.Field}, {"notes", e.Notes}} {
		if err := noCredential(f.name, f.v); err != nil {
			return err
		}
	}
	if e.MaxLeaseSeconds == 0 {
		e.MaxLeaseSeconds = 8 * 3600
	}
	e.ProxyRule = nil
	return nil
}

func isUnique(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// CreateCatalog adds e to the account's catalog and returns its id.
func (a *Admin) CreateCatalog(ctx context.Context, account int64, by string, e CatalogEntry) (string, error) {
	if err := e.clean(); err != nil {
		return "", err
	}
	var id string
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO secret_catalog (account_id, name, vault_item_id, field, kind, delivery_default,
				proxy_rule, sensitivity, approval, max_lease, created_by, notes, created_at, updated_at, engine)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, make_interval(secs => $10), $11, $12, $13, $13, $14) RETURNING id::text`,
			account, e.Name, e.VaultItemID, e.Field, e.Kind, e.DeliveryDefault, e.ProxyRule, e.Sensitivity, nullable(e.Approval),
			e.MaxLeaseSeconds, by, e.Notes, now, e.Engine).Scan(&id); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_catalog.create",
			ObjectType: "secret_catalog",
			ObjectID:   id,
			Summary:    map[string]any{"name": e.Name, "kind": e.Kind, "delivery": e.DeliveryDefault, "sensitivity": e.Sensitivity},
		})
	})
	if isUnique(err) {
		return "", ErrConflict
	}
	return id, err
}

// UpdateCatalog replaces the account's catalog entry id with e. Live leases keep their value
// until they end; the next delivery follows e.
func (a *Admin) UpdateCatalog(ctx context.Context, account int64, id string, e CatalogEntry) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	if err := e.clean(); err != nil {
		return err
	}
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		var was CatalogEntry
		err := tx.QueryRow(ctx, `SELECT name, engine, vault_item_id, field, kind, delivery_default, proxy_rule, sensitivity, coalesce(approval, ''),
				extract(epoch FROM max_lease)::bigint, notes FROM secret_catalog WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`, id, account).
			Scan(&was.Name, &was.Engine, &was.VaultItemID, &was.Field, &was.Kind, &was.DeliveryDefault, &was.ProxyRule, &was.Sensitivity, &was.Approval,
				&was.MaxLeaseSeconds, &was.Notes)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE secret_catalog SET name = $3, vault_item_id = $4, field = $5, kind = $6,
				delivery_default = $7, proxy_rule = $8, sensitivity = $9, approval = $10, max_lease = make_interval(secs => $11),
				notes = $12, updated_at = $13, engine = $14
			WHERE id = $1::uuid AND account_id = $2`,
			id, account, e.Name, e.VaultItemID, e.Field, e.Kind, e.DeliveryDefault, e.ProxyRule, e.Sensitivity, nullable(e.Approval),
			e.MaxLeaseSeconds, e.Notes, now, e.Engine); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_catalog.update",
			ObjectType: "secret_catalog",
			ObjectID:   id,
			Summary: map[string]any{"name": e.Name, "before": catalogState(was), "after": catalogState(e),
				"changed_fields": audit.ChangedFields(was.comparable(), e.comparable())},
		})
	})
	if isUnique(err) {
		return ErrConflict
	}
	return err
}

// catalogState is what of e its audit rows show. Where the secret is kept, its proxy rule and its
// notes are only ever named.
func catalogState(e CatalogEntry) map[string]any {
	return map[string]any{"name": e.Name, "engine": e.Engine, "kind": e.Kind, "delivery": e.DeliveryDefault, "sensitivity": e.Sensitivity,
		"approval": e.Approval, "max_lease_seconds": e.MaxLeaseSeconds}
}

// comparable is e with its proxy rule as Postgres keeps one (no spacing, keys in order), so that
// the same rule compares equal however it was written.
func (e CatalogEntry) comparable() CatalogEntry {
	var rule any
	if len(e.ProxyRule) > 0 && json.Unmarshal(e.ProxyRule, &rule) == nil {
		e.ProxyRule, _ = json.Marshal(rule)
	}
	if rule == nil {
		e.ProxyRule = nil
	}
	return e
}

// DeleteCatalog removes the account's catalog entry id, with its grants and approvals. Its
// leases and audit stay.
func (a *Admin) DeleteCatalog(ctx context.Context, account int64, id string) error {
	if !isUUID(id) {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		var name string
		var grants, approvals int64 // they go with it
		err := tx.QueryRow(ctx, `DELETE FROM secret_catalog c WHERE id = $1::uuid AND account_id = $2 RETURNING name,
			(SELECT count(*) FROM secret_grants g WHERE g.catalog_id = c.id), (SELECT count(*) FROM secret_approvals p WHERE p.catalog_id = c.id)`, id, account).
			Scan(&name, &grants, &approvals)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     a.now(),
			AccountID:     audit.AccountID(account),
			Action:        "secret_catalog.delete",
			ObjectType:    "secret_catalog",
			ObjectID:      id,
			Summary:       map[string]any{"name": name},
			DeletedCounts: map[string]int64{"secret_catalog": 1, "secret_grants": grants, "secret_approvals": approvals},
		})
	})
}

// GrantSpec is a grant as a browser writes it: the catalog entry by name, to whom, and optionally
// a pinned delivery, a stricter approval and an expiry.
type GrantSpec struct {
	Catalog       string     `json:"catalog"`
	PrincipalKind string     `json:"principal_kind"` // workflow, repo or account_default
	Principal     string     `json:"principal"`      // a workflow id, a repository (directory or name); "" for account_default
	Delivery      string     `json:"delivery"`
	Approval      string     `json:"approval"`
	Access        string     `json:"access"` // a minting engine's (pdw): read refuses writes; "": as the engine allows
	ExpiresAt     *time.Time `json:"expires_at"`
}

// Grant gives the account's catalog entry to a principal and returns the grant's id.
func (a *Admin) Grant(ctx context.Context, account int64, by string, g GrantSpec) (string, error) {
	g.Principal = strings.TrimSpace(g.Principal)
	switch {
	case by == "":
		return "", ErrBadRequest
	case !slices.Contains([]string{"workflow", "repo", "account_default"}, g.PrincipalKind):
		return "", &InputError{Msg: "principal_kind: workflow, repo or account_default"}
	case (g.PrincipalKind == "account_default") != (g.Principal == ""):
		return "", &InputError{Msg: "principal: a workflow id or repository, and none for account_default"}
	case g.PrincipalKind == "workflow" && !isUUID(g.Principal):
		return "", &InputError{Msg: "principal: a workflow's id"}
	case len(g.Principal) > 512 || strings.ContainsAny(g.Principal, "\r\n"):
		return "", &InputError{Msg: "principal: up to 512 characters on one line"}
	case !knownDelivery(g.Delivery):
		return "", &InputError{Msg: "delivery: proxy, exec_env or tmpfs_file (or empty)"}
	case g.Approval != "" && !slices.Contains(approvals, g.Approval):
		return "", &InputError{Msg: "approval: none, per_run or per_use (or empty: the catalog's)"}
	case g.Access != "" && !slices.Contains(accesses, g.Access):
		return "", &InputError{Msg: "access: read or write (or empty: as the engine allows)"}
	case g.ExpiresAt != nil && !g.ExpiresAt.After(a.now()):
		return "", &InputError{Msg: "expires_at: in the future"}
	}
	if err := noCredential("principal", g.Principal); err != nil {
		return "", err
	}
	var id string
	now := a.now()
	err := pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, principal, delivery, approval,
				expires_at, granted_by, granted_at, access)
			SELECT $1, c.id, $3, $4, $5, $6, $7, $8, $9, $10 FROM secret_catalog c WHERE c.account_id = $1 AND c.name = $2
			RETURNING id::text`,
			account, g.Catalog, g.PrincipalKind, g.Principal, nullable(g.Delivery), nullable(g.Approval), g.ExpiresAt, by, now,
			nullable(g.Access)).Scan(&id); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_grant.create",
			ObjectType: "secret_grant",
			ObjectID:   id,
			Summary:    map[string]any{"catalog": g.Catalog, "principal_kind": g.PrincipalKind, "principal": g.Principal, "approval": g.Approval},
		})
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrNotFound
	case isUnique(err):
		return "", ErrConflict
	}
	return id, err
}

// RevokeGrant ends the account's grant id: from now, no delivery is made under it (the broker
// decides each delivery as it comes, and a live lease is no authority for another). It cannot recall
// a value already handed over: one in a container stays there until the process ends, and a static
// key works upstream until it is rotated.
func (a *Admin) RevokeGrant(ctx context.Context, account int64, by, id string) error {
	if !isUUID(id) || by == "" {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		// The table lock first, as every grant change takes it, so two never wait on each other.
		if err := lockGrants(ctx, tx); err != nil {
			return err
		}
		var kind string
		err := tx.QueryRow(ctx, `SELECT principal_kind FROM secret_grants WHERE id = $1::uuid AND account_id = $2 AND revoked_at IS NULL FOR UPDATE`,
			id, account).Scan(&kind)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if kind == standingKind {
			// Standing read-only PDW: as PDW settings revokes it, restoring the grants it superseded.
			return a.revokeStanding(ctx, tx, account, by, id)
		}
		now := a.now()
		if _, err = tx.Exec(ctx, `UPDATE secret_grants SET revoked_at = $3, revoked_by = $4 WHERE id = $1::uuid AND account_id = $2`,
			id, account, now, by); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_grant.revoke",
			ObjectType: "secret_grant",
			ObjectID:   id,
			Summary:    map[string]any{"principal_kind": kind},
		})
	})
}

// DecideApproval approves or denies the account's pending approval id, while its run has not
// ended. An approval of a run that has ended (succeeded, failed or canceled) is no longer a
// decision: it is refused with ErrRunEnded and left exactly as it was asked (secret_approval_status
// reads it as run_ended). The run's row is locked for share while deciding, so a run ending at the
// same moment either ends first (and the decision is refused) or waits for the decision. A shell
// session's approval is decided the same way, while the session is open (ErrShellEnded).
func (a *Admin) DecideApproval(ctx context.Context, account int64, by, id string, approve bool) error {
	return a.DecideShownApproval(ctx, account, by, id, approve, "")
}

func (a *Admin) DecideShownApproval(ctx context.Context, account int64, by, id string, approve bool, version string) error {
	if !isUUID(id) || by == "" {
		return ErrNotFound
	}
	status := "denied"
	if approve {
		status = "approved"
	}
	return pgx.BeginFunc(ctx, a.DB, func(tx pgx.Tx) error {
		var current, run string
		err := tx.QueryRow(ctx, `SELECT sa.status, r.status FROM secret_approvals sa JOIN workflow_runs r ON r.id = sa.run_id
			WHERE sa.id = $1::uuid AND sa.account_id = $2
			FOR NO KEY UPDATE OF sa FOR UPDATE OF r`, id, account).Scan(&current, &run)
		shell, ended := false, false
		if errors.Is(err, pgx.ErrNoRows) && version == "" { // no review card shows a shell's
			shell = true
			err = tx.QueryRow(ctx, `SELECT sa.status, s.ended_at IS NOT NULL FROM secret_approvals sa JOIN shell_sessions s ON s.id = sa.shell_id
				WHERE sa.id = $1::uuid AND sa.account_id = $2
				FOR NO KEY UPDATE OF sa FOR UPDATE OF s`, id, account).Scan(&current, &ended)
		}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case current != "pending":
			return ErrNotFound
		case shell && ended:
			return ErrShellEnded
		case runEnded(run):
			return ErrRunEnded
		}
		if version != "" {
			if err := a.checkReview(ctx, tx, account, id, version); err != nil {
				return err
			}
		}
		now := a.now()
		if _, err = tx.Exec(ctx, `UPDATE secret_approvals SET status = $2, decided_at = $3, decided_by = $4
			WHERE id = $1::uuid AND status = 'pending'`, id, status, now, by); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "secret_approval." + status,
			ObjectType: "secret_approval",
			ObjectID:   id,
			Summary:    map[string]any{"status": status, "shell": shell},
		})
	})
}

// runEnded says a workflow run's status is final: succeeded, failed or canceled.
func runEnded(status string) bool {
	return status == "succeeded" || status == "failed" || status == "canceled"
}
