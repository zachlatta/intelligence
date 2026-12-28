package bot

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// ProductionApp is an app whose failed deployment a fixed action may build again, once a bot cleared it.
type ProductionApp struct {
	hostclient.ProductionTarget
	Name   string `json:"name"`
	Claim  string `json:"claim"` // the deploy claim of everything that deploys it
	Remove bool   `json:"remove,omitempty"`
}

// SetProductionApp records app, for actor, with the bot ref as the one that clears its rebuilds
// (workflow.ClearProduction), or removes it. It is an edit of the bot: a bot's own session cannot make it.
func (s *Store) SetProductionApp(ctx context.Context, account int64, actor Actor, ref string, app ProductionApp) error {
	app.Claim = strings.Join(strings.Fields(strings.ToLower(app.Claim)), " ") // as workflow.DeliverableKey keeps a name
	if !sharedSkillRe.MatchString(app.Name) {
		return bad("name is the app's name, such as example-app")
	}
	if !app.LiveAt.IsZero() || !app.SeenAt.IsZero() {
		return bad("liveAt and seenAt are the server's")
	}
	if !app.Remove {
		if err := app.Check(); err != nil {
			return bad("%s", err)
		}
		if app.Claim == "" || len(app.Claim) > 200 || strings.Contains(app.Claim, "://") {
			return bad("claim is the name of the deploy claim, such as acme/app deploy")
		}
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Before the bot's row, as a request takes them (workflow.StartFixedAction).
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('workflow_fixed_actions:' || $1::bigint, 0))", account); err != nil {
			return err
		}
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotUpdate, b.ID); err != nil {
			return err
		}
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_fixed_actions WHERE account_id = $1 AND kind = 'production_retry' AND state <> 'ended'
			AND request->'production'->>'app' = $2)`, account, app.Name).Scan(&open); err != nil {
			return err
		}
		if open {
			return conflict("a rebuild of this app is on its way: change its record once that has ended")
		}
		if app.Remove {
			tag, err := tx.Exec(ctx, `DELETE FROM production_apps WHERE account_id = $1 AND name = $2 AND clearer_bot_id = $3`, account, app.Name, b.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 { // another bot may clear it still
				return conflict("bot %s does not clear rebuilds of %s: nothing was removed", b.Slug, app.Name)
			}
		} else if _, err := tx.Exec(ctx, `INSERT INTO production_apps (account_id, name, provider_id, repo, branch, health_url, claim, watch_minutes, clearer_bot_id, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (account_id, name) DO UPDATE SET provider_id = excluded.provider_id, repo = excluded.repo,
			branch = excluded.branch, health_url = excluded.health_url, claim = excluded.claim, watch_minutes = excluded.watch_minutes,
			clearer_bot_id = excluded.clearer_bot_id, updated_at = excluded.updated_at`,
			account, app.Name, app.ProviderID, app.Repo, app.Branch, app.HealthURL, app.Claim, app.WatchMinutes, b.ID, s.now()); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: s.now(), AccountID: audit.AccountID(account), Action: "bot.clears_production",
			ObjectType: "bot", ObjectID: b.ID, Summary: map[string]any{"slug": b.Slug, "app": app.Name, "repo": app.Repo, "after": !app.Remove}})
	})
}
