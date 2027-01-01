package workflow

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans"
)

// usedUpPct is how little of a quota window is left when it counts as used up. It is far below the
// reserve a model group keeps (model_group_reserve_pct() in SQL), which ofGroup has ModelCannotRun
// respect.
const usedUpPct = 1

// ModelCannotRun says why host cannot run an agent of provider and model for account now, or ""
// when it can on any of its logins. It cannot when the provider is disabled, the host does not have
// the model (HostsWithModel), or every login the host uses for the provider is signed out or has a
// quota window that covers the model used up: under usedUpPct left, or for a model of a model group
// (ofGroup) down at the reserve the group keeps for other work. What is not known counts for the model: a host
// that reports no login in use, or a login with no meter, may run it.
func ModelCannotRun(ctx context.Context, tx pgx.Tx, account int64, host, provider, model string, ofGroup bool) (string, error) {
	route := provider + "/" + model
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return "", err
	}
	if plans.IsDisabled(disabled, provider) {
		return fmt.Sprintf("%s cannot run: provider %s is disabled.", route, provider), nil
	}
	capable, err := HostsWithModel(ctx, tx, []string{host}, provider, model)
	if err != nil {
		return "", err
	}
	var available bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts h, jsonb_array_elements(h.providers) p
		WHERE h.name = $1 AND p ->> 'name' = $2 AND p ->> 'available' = 'true')`, host, provider).Scan(&available); err != nil {
		return "", err
	}
	if len(capable) == 0 || !available {
		return fmt.Sprintf("%s cannot run on %s: the host does not have it.", route, host), nil
	}
	return loginRefusal(ctx, tx, account, host, provider, model, ofGroup, false)
}

// FixedModelLimitReason checks only explicit plan limits. Pinned bots can
// start without a reported catalog, but still need this check.
func FixedModelLimitReason(ctx context.Context, tx pgx.Tx, account int64, host, provider, model string) (string, error) {
	// A pinned start must not wait on optional usage data while holding
	// the bot lock. A fee without a custom limit needs no meter at all.
	var configured bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM plan_fees
 WHERE account_id=$1 AND provider=$2 AND limit_pct IS NOT NULL)`, account, provider).Scan(&configured); err != nil || !configured {
		return "", err
	}
	return loginRefusal(ctx, tx, account, host, provider, model, false, true)
}

// Fixed models normally have no reserve. A limit entered on Plans also
// applies to them, while unconfigured logins retain their existing rules.
func loginRefusal(ctx context.Context, tx pgx.Tx, account int64, host, provider, model string, ofGroup, customOnly bool) (string, error) {
	// The logins the host's agents use, as model_group_candidates knows them: its own active ones, and
	// through the gateway the account's enabled broker logins. A signed-out one is listed to be counted.
	rows, err := tx.Query(ctx, `SELECT coalesce(p.broken, false) OR coalesce(b.broken, false),
            coalesce(f.limit_pct=0,false),
			coalesce((SELECT array_agg(c.window_id) FROM plan_windows($1) c
				WHERE c.provider = $3 AND c.account = coalesce(p.account, b.login) AND CASE
                  WHEN f.limit_pct IS NOT NULL THEN c.remaining_pct <= 100 - f.limit_pct
                  ELSE NOT $6 AND (c.remaining_pct < $4 OR $5 AND c.remaining_pct <= model_group_reserve_pct())
                    AND (c.resets_at IS NOT NULL OR NOT c.stale) END), '{}') -- what is used up stays so until its reset
		FROM (
            SELECT account, status = 'broken' AS broken FROM plan_host_auth
            WHERE host = $2 AND provider = $3 AND (active OR status = 'broken')
            UNION
            -- A late report is not evidence of a login change. Keep the
            -- latest local identity for explicit limits until a switch.
            SELECT a.account, false
            FROM (SELECT account FROM usage_active WHERE host=$2 AND provider=$3 ORDER BY since DESC LIMIT 1) a
            JOIN plan_fees f ON f.account_id=$1 AND f.provider=$3 AND f.login=a.account AND f.limit_pct IS NOT NULL
            WHERE NOT EXISTS (SELECT FROM plan_host_auth h WHERE h.host=$2 AND h.provider=$3
                              AND (h.active OR (h.account=a.account AND h.status='broken')))
        ) p
		FULL JOIN (SELECT login, status = 'needs_enroll' OR status = 'refresh_failing' AND access_expires_at <= now()
				OR coalesce(login_expires_at <= now(), false) AS broken
			FROM broker_provider_logins WHERE account_id = $1 AND provider = $3 AND enabled
			  AND EXISTS (SELECT 1 FROM usage_sources g WHERE g.host = $2 AND g.provider = $3 AND g.account = ''
				AND g.gateway AND g.ok AND (g.received_at > now() - interval '15 minutes'
				  OR broker_provider_logins.status = 'active' AND EXISTS (SELECT 1 FROM hosts h WHERE h.name = g.host AND h.connected)))) b ON b.login = p.account
        LEFT JOIN plan_fees f ON f.account_id=$1 AND f.provider=$3 AND f.login=coalesce(p.account,b.login)`,
		account, host, provider, usedUpPct, ofGroup, customOnly)
	if err != nil {
		return "", err
	}
	type login struct {
		broken, paused bool
		usedUp         []string
	}
	logins, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (login, error) {
		var l login
		return l, r.Scan(&l.broken, &l.paused, &l.usedUp)
	})
	if err != nil {
		return "", err
	}
	if len(logins) == 0 {
		return "", nil
	}
	limited := false
	for _, l := range logins {
		blocked := l.paused
		for _, w := range l.usedUp {
			blocked = blocked || (customOnly && model == "") || plans.WindowCovers(w, model)
		}
		limited = limited || blocked
		if !blocked && !l.broken {
			return "", nil
		}
	}
	if customOnly && !limited {
		return "", nil
	}
	return fmt.Sprintf("%s/%s cannot run on %s: every login there is out of quota (or at its group's reserve) or signed out.", provider, model, host), nil
}

// GroupOffers says whether provider and model is one of model group's members, enabled and with its
// plan not ended, whatever its quota.
func GroupOffers(ctx context.Context, tx pgx.Tx, account int64, group, provider, model string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_group_members WHERE account_id = $1 AND group_id = $2::uuid
		AND provider = $3 AND model = $4 AND enabled AND (eligible_until IS NULL OR eligible_until > now()))`, account, group, provider, model).Scan(&ok)
	return ok, err
}
