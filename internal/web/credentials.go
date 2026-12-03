package web

import (
	_ "embed"
	"html/template"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

//go:embed credentials.html
var credentialsHTML string

//go:embed dist/credentials.js
var credentialsJS []byte

var (
	credentialsTmpl   = template.Must(template.New("credentials").Funcs(localFuncs).Funcs(template.FuncMap{"short": short, "deref": derefTime}).Parse(credentialsHTML + layoutHTML))
	credentialsScript = asset("credentials.js", "text/javascript; charset=utf-8", credentialsJS)
)

// The Credentials page: the subscription broker's logins, any number per provider, each with its
// refresh health and the hosts it is leased to; every host with what the broker leases it on its
// own; and every live lease. It reads with the account's read-only SQL role, as /api/sql would;
// credentials.js makes its changes through /api/broker/*. Nothing here can show a token: the
// views it reads hold none.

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
	LoginExpiresAt, NextRefreshAt, LastRefreshedAt       *time.Time
	RefreshFailures, LiveLeases                          int
	LeasedHosts                                          []string
}

type credLease struct {
	ID, Host, Provider, Login           string
	IssuedAt, ExpiresAt                 time.Time
	LastSyncedAt, SyncedAccessExpiresAt *time.Time
}

type credHost struct {
	Name, Kind      string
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
	Logins  []credLogin
}

var providerNames = map[string]string{subbroker.Claude: "Claude", subbroker.Codex: "Codex", subbroker.Antigravity: "Antigravity"}

func credentialsPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
		rows, err := v.pool.Query(ctx, `SELECT id::text, provider, login, plan, status, health, last_error, enabled, access_expires_at,
				login_expires_at, next_refresh_at, last_refreshed_at, refresh_failures, live_leases, leased_hosts
			FROM broker_login_health ORDER BY array_position(ARRAY['claude','codex','antigravity'], provider), login`)
		if err != nil {
			fail(err)
			return
		}
		logins, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (credLogin, error) {
			var l credLogin
			return l, row.Scan(&l.ID, &l.Provider, &l.Login, &l.Plan, &l.Status, &l.Health, &l.LastError, &l.Enabled, &l.AccessExpiresAt,
				&l.LoginExpiresAt, &l.NextRefreshAt, &l.LastRefreshedAt, &l.RefreshFailures, &l.LiveLeases, &l.LeasedHosts)
		})
		if err != nil {
			fail(err)
			return
		}
		rows, err = v.pool.Query(ctx, `SELECT id::text, host, provider, login, issued_at, expires_at, last_synced_at, synced_access_expires_at
			FROM devbox_credential_leases WHERE revoked_at IS NULL AND expires_at > now()
			ORDER BY host, array_position(ARRAY['claude','codex','antigravity'], provider), login`)
		if err != nil {
			fail(err)
			return
		}
		leases, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (credLease, error) {
			var l credLease
			return l, row.Scan(&l.ID, &l.Host, &l.Provider, &l.Login, &l.IssuedAt, &l.ExpiresAt, &l.LastSyncedAt, &l.SyncedAccessExpiresAt)
		})
		if err != nil {
			fail(err)
			return
		}
		rows, err = v.pool.Query(ctx, `SELECT h.name, coalesce(b.kind, ''), h.ephemeral, h.online, b.host IS NOT NULL AND b.enabled,
				coalesce(b.providers, ARRAY[]::text[]), coalesce(b.lease_hours, 24)
			FROM host_status h LEFT JOIN broker_lease_hosts b ON b.host = h.name
			WHERE NOT h.archived AND coalesce(h.availability, 'offline') <> 'archived'
			  AND (NOT h.ephemeral OR b.host IS NOT NULL)
			ORDER BY h.name`)
		if err != nil {
			fail(err)
			return
		}
		hosts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (credHost, error) {
			var h credHost
			return h, row.Scan(&h.Name, &h.Kind, &h.Ephemeral, &h.Live, &h.Leased, &h.Providers, &h.LeaseHours)
		})
		if err != nil {
			fail(err)
			return
		}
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
					cp.Logins = append(cp.Logins, l)
				}
			}
			providers = append(providers, cp)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := credentialsTmpl.ExecuteTemplate(w, "credentials", map[string]any{
			"Version": cfg.Version, "Providers": providers, "Leases": leases, "Hosts": hosts, "Now": time.Now(),
			"AllProviders": subbroker.Providers, "Names": providerNames,
			"Has": func(list []string, s string) bool { return slices.Contains(list, s) },
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}
