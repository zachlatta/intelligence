package web

import (
	"context"
	_ "embed"
	"net/http"
	"net/mail"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

//go:embed credentials.html
var credentialsHTML string

//go:embed dist/credentials.js
var credentialsJS []byte

var credentialsScript = asset("credentials.js", "text/javascript; charset=utf-8", credentialsJS)

// derefTime is *t, or the zero time (which at shows as nothing).
func derefTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

type credLogin struct {
	ID, Provider, Login, Plan, Status, Health, LastError string
	Enabled                                              bool
	AccessExpiresAt                                      time.Time
	LoginExpiresAt, LastRefreshedAt                      *time.Time
	RefreshFailures                                      int
	LimitPct                                             *int
	LeasedHosts                                          []string
}

// HasEmailID applies the same identity rule to usage readings and host alerts.
func (l credLogin) HasEmailID() bool {
	addr, err := mail.ParseAddress(l.Login)
	if err != nil || addr == nil {
		return false
	}
	return addr.Address == l.Login && l.Login == subbroker.NormalizeLogin(l.Login)
}

type credLease struct {
	ID, Host, Provider, Login           string
	ExpiresAt                           time.Time
	LastSyncedAt, SyncedAccessExpiresAt *time.Time
}

type credHost struct {
	Name            string
	Ephemeral, Live bool
	Leased          bool // the broker leases to it on its own
	Providers       []string
	LeaseHours      int
}

type credProvider struct {
	ID, Name, Command, Note string
	// Warning: why the server cannot keep this provider's logins (it would refuse to enroll one)
	Warning string
	Browser bool // a browser sign-in is offered
	Count   int
}

var providerNames = map[string]string{subbroker.Claude: "Claude", subbroker.Codex: "Codex", subbroker.Antigravity: "Antigravity"}

// Leave Location fragment-free so the browser carries any existing anchor.
// credentials.js consumes the setup flag and supplies the default anchor.
func credentialsRedirect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	q.Set("setup", "1")
	http.Redirect(w, r, "/usage?"+q.Encode(), http.StatusFound)
}

// Only read metadata with the account's page role. A failed query should
// leave the other sections usable and distinguishable from an empty list.
func (v viewer) savedLogins(ctx context.Context) ([]credLogin, error) {
	rows, err := v.pool.Query(ctx, `SELECT id::text, provider, login, plan, status,
                CASE WHEN health = 'ok' AND access_expires_at <= now() THEN 'access_expired'
                     WHEN health = 'ok' AND last_refreshed_at IS NULL THEN 'unconfirmed'
                     ELSE health END, last_error, enabled, access_expires_at,
				login_expires_at, last_refreshed_at, refresh_failures, leased_hosts,
               (SELECT f.limit_pct FROM plan_fees f WHERE f.provider=b.provider AND f.login=b.login)
			FROM broker_login_health b ORDER BY array_position(ARRAY['claude','codex','antigravity'], provider), login`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (credLogin, error) {
		var l credLogin
		return l, row.Scan(&l.ID, &l.Provider, &l.Login, &l.Plan, &l.Status, &l.Health, &l.LastError, &l.Enabled, &l.AccessExpiresAt,
			&l.LoginExpiresAt, &l.LastRefreshedAt, &l.RefreshFailures, &l.LeasedHosts, &l.LimitPct)
	})
}

func (v viewer) liveLeases(ctx context.Context) ([]credLease, error) {
	rows, err := v.pool.Query(ctx, `SELECT id::text, host, provider, login, expires_at, last_synced_at, synced_access_expires_at
			FROM devbox_credential_leases WHERE revoked_at IS NULL AND expires_at > now()
			ORDER BY host, array_position(ARRAY['claude','codex','antigravity'], provider), login`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (credLease, error) {
		var l credLease
		return l, row.Scan(&l.ID, &l.Host, &l.Provider, &l.Login, &l.ExpiresAt, &l.LastSyncedAt, &l.SyncedAccessExpiresAt)
	})
}

func (v viewer) leaseHosts(ctx context.Context) ([]credHost, error) {
	rows, err := v.pool.Query(ctx, `SELECT h.name, h.ephemeral, h.online, b.host IS NOT NULL AND b.enabled,
				coalesce(b.providers, ARRAY[]::text[]), coalesce(b.lease_hours, 24)
			FROM host_status h LEFT JOIN broker_lease_hosts b ON b.host = h.name
			WHERE NOT h.archived AND coalesce(h.availability, 'offline') <> 'archived'
			  AND (NOT h.ephemeral OR b.host IS NOT NULL)
			ORDER BY h.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (credHost, error) {
		var h credHost
		return h, row.Scan(&h.Name, &h.Ephemeral, &h.Live, &h.Leased, &h.Providers, &h.LeaseHours)
	})
}

func credentialProviders(cfg Config, logins []credLogin) []credProvider {
	var providers []credProvider
	for _, p := range subbroker.Providers {
		cp := credProvider{ID: p, Name: providerNames[p], Command: "intelligence broker enroll " + p + " --login <email>", Browser: p != subbroker.Antigravity}
		if p == subbroker.Antigravity {
			cp.Note = "Signs in only with agy. Long-lived hosts keep their own Google grant by default (it does not rotate); devboxes lease it."
		}
		if err := cfg.BrokerEndpoints.CanRefresh(p); err != nil {
			cp.Warning = err.Error()
		}
		for _, l := range logins {
			if l.Provider == p {
				cp.Count++
			}
		}
		providers = append(providers, cp)
	}

	return providers
}

func (l credLogin) HealthLabel() string {
	switch l.Health {
	case "disabled":
		return "Off"
	case "needs_enroll":
		return "Sign in again"
	case "refresh_failing":
		return "Refresh failed"
	case "expiring":
		return "Sign-in ending soon"
	case "expired":
		return "Sign-in expired"
	case "access_expired":
		return "Access expired"
	case "unconfirmed":
		return "Awaiting first refresh"
	case "ok":
		return "Refresh OK"
	}
	return "Refresh status unknown"
}
