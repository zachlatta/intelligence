package workflow

import (
	"context"
	"fmt"
	"strings"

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
	// The logins the host's agents use, as model_group_candidates knows them: its own active ones, and
	// through the gateway the account's enabled broker logins. A signed-out one is listed to be counted.
	rows, err := tx.Query(ctx, `SELECT coalesce(p.account, b.login), coalesce(p.broken, false) OR coalesce(b.broken, false),
			coalesce((SELECT array_agg(c.window_id) FROM usage_current c
				WHERE c.provider = $3 AND c.account = coalesce(p.account, b.login) AND (c.remaining_pct < $4 OR $5 AND c.remaining_pct <= model_group_reserve_pct())
				  AND (c.resets_at IS NOT NULL OR NOT c.stale)), '{}') -- what is used up stays so until its reset
		FROM (SELECT account, status = 'broken' AS broken FROM plan_host_auth
			WHERE host = $2 AND provider = $3 AND (active OR status = 'broken')) p
		FULL JOIN (SELECT login, status = 'needs_enroll' OR status = 'refresh_failing' AND access_expires_at <= now()
				OR coalesce(login_expires_at <= now(), false) AS broken
			FROM broker_provider_logins WHERE account_id = $1 AND provider = $3 AND enabled
			  AND EXISTS (SELECT 1 FROM usage_sources g WHERE g.host = $2 AND g.provider = $3 AND g.account = ''
				AND g.gateway AND g.ok AND (g.received_at > now() - interval '15 minutes'
				  OR broker_provider_logins.status = 'active' AND EXISTS (SELECT 1 FROM hosts h WHERE h.name = g.host AND h.connected)))) b ON b.login = p.account`,
		account, host, provider, usedUpPct, ofGroup)
	if err != nil {
		return "", err
	}
	type login struct {
		name   string
		broken bool
		usedUp []string
	}
	logins, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (login, error) {
		var l login
		return l, r.Scan(&l.name, &l.broken, &l.usedUp)
	})
	if err != nil {
		return "", err
	}
	if len(logins) == 0 {
		return "", nil
	}
	for _, l := range logins {
		blocked := l.broken
		for _, w := range l.usedUp {
			blocked = blocked || windowCovers(w, model)
		}
		if !blocked {
			return "", nil
		}
	}
	return fmt.Sprintf("%s cannot run on %s: every login there is out of quota (or at its group's reserve) or signed out.", route, host), nil
}

// windowCovers says whether quota window id (usage_readings.window_id) limits model: a plain one
// ("7d") limits all of a login's models, a pool's ("fable/7d", "claude-gpt/5h") those with a word of
// the pool's name in their own.
func windowCovers(id, model string) bool {
	i := strings.LastIndexByte(id, '/')
	if i < 0 {
		return true
	}
	for word := range strings.SplitSeq(id[:i], "-") {
		if word != "" && strings.Contains(strings.ToLower(model), strings.ToLower(word)) {
			return true
		}
	}
	return false
}

// GroupOffers says whether provider and model is one of model group's members, enabled and with its
// plan not ended, whatever its quota.
func GroupOffers(ctx context.Context, tx pgx.Tx, account int64, group, provider, model string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_group_members WHERE account_id = $1 AND group_id = $2::uuid
		AND provider = $3 AND model = $4 AND enabled AND (eligible_until IS NULL OR eligible_until > now()))`, account, group, provider, model).Scan(&ok)
	return ok, err
}
