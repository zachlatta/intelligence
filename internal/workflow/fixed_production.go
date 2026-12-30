package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Production rebuilds: one more build of a commit whose deployment failed, as a fixed action. The shortcut
// replaces the work, not the word: without a clearance that the app's clearing bot recorded for exactly this
// release, commit and failed deployment, and for the bot that asks, nothing is let act.

const (
	// clearanceFor is how long a clearance lasts unused. What it was given for can change.
	clearanceFor = 2 * time.Hour
	// fixedBuildFor is how long a build may take to go live, and fixedWatchSlack what a watch may run over.
	fixedBuildFor   = time.Hour
	fixedWatchSlack = 30 * time.Minute
)

func (q FixedActionRequest) checkProduction() error {
	if q.Production == nil || q.CI != nil || q.Skill != nil || q.Start != nil {
		return errors.New("production_retry needs production, and only that")
	}
	if q.Production.Target != nil {
		return errors.New("production takes app, release, commit and deployment: the rest is in the app's record")
	}
	return q.Production.Check()
}

type productionApp struct {
	Target  hostclient.ProductionTarget
	Claim   string
	Clearer string // the bot whose clearance counts
}

func loadProductionApp(ctx context.Context, tx pgx.Tx, account int64, name string) (productionApp, error) {
	var p productionApp
	err := tx.QueryRow(ctx, `SELECT provider_id, repo, branch, health_url, watch_minutes, claim, clearer_bot_id::text FROM production_apps WHERE account_id = $1 AND name = $2 FOR SHARE`, account, name).
		Scan(&p.Target.ProviderID, &p.Target.Repo, &p.Target.Branch, &p.Target.HealthURL, &p.Target.WatchMinutes, &p.Claim, &p.Clearer)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, forbidden("%s is not an app that a fixed action may build again: the owner says which are (intelligence bot clears)", name)
	}
	return p, err
}

// fixedProductionAuthority: t's bot is the release owner that p's clearance names, and t reaches the app's
// repository.
func fixedProductionAuthority(ctx context.Context, tx pgx.Tx, t AgentToken, d Definition, p hostclient.ProductionRetry, now time.Time) error {
	app, err := loadProductionApp(ctx, tx, t.Account, p.App)
	if err != nil {
		return err
	}
	if err := fixedRepoAuthority(ctx, tx, t, d, "github.com/"+strings.ToLower(app.Target.Repo)); err != nil {
		return err
	}
	var release, deployment, owner, by string
	var expires time.Time
	var used bool
	err = tx.QueryRow(ctx, `SELECT release, deployment, release_owner_bot_id::text, cleared_by_bot_id::text, expires_at, used_at IS NOT NULL
		FROM production_clearances WHERE account_id = $1 AND app = $2 AND commit_sha = $3 AND withdrawn_at IS NULL FOR SHARE`,
		t.Account, p.App, p.Commit).Scan(&release, &deployment, &owner, &by, &expires, &used)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return forbidden("no clearance is recorded for a rebuild of %s at %s: ask the bot that clears it", p.App, p.Commit)
	case err != nil:
		return err
	case by != app.Clearer || by == t.BotID:
		return forbidden("the clearance was not given by the bot that clears %s now", p.App)
	case owner != t.BotID:
		return forbidden("the clearance is for another bot, the release owner")
	case release != p.Release || deployment != p.Deployment:
		return forbidden("the clearance is for release %s and deployment %s, not what was asked for", release, deployment)
	case used:
		return nil // the request has its run already (dedupeKey); clearProduction lets no other act on it
	case !expires.After(now):
		return forbidden("the clearance expired at %s: ask for it again", expires.UTC().Format(time.RFC3339))
	}
	return nil
}

// claimProduction takes the app's deploy claim for r. The release owner's own live run may hold it already:
// both then do, so it stays taken until both are over. Any other holder refuses it.
func (e *Engine) claimProduction(ctx context.Context, tx pgx.Tx, r run, p hostclient.ProductionRetry) error {
	app, err := loadProductionApp(ctx, tx, r.Account, p.App)
	if err != nil {
		return err
	}
	_, err = e.claim(ctx, tx, r, app.Claim) // which holds the account's claims still from here on
	var ref *Refusal
	if err == nil || !errors.As(err, &ref) || !ref.Conflict {
		return err
	}
	key, err := DeliverableKey(app.Claim)
	if err != nil {
		return err
	}
	var others int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_claims c JOIN workflow_runs h ON h.id = c.run_id JOIN workflow_runs me ON me.id = $2
		WHERE c.account_id = $1 AND h.id <> me.id AND h.status NOT IN `+overStatuses+`
		AND (c.deliverable = $3 OR starts_with($3, c.deliverable || '/') OR starts_with(c.deliverable, $3 || '/'))
		AND (h.fixed_action <> '' OR h.owner_bot_id IS DISTINCT FROM (SELECT a.release_owner_bot_id FROM production_clearances a
			WHERE a.account_id = $1 AND a.app = $4 AND a.commit_sha = $5 AND a.withdrawn_at IS NULL))`,
		r.Account, r.ID, key, p.App, p.Commit).Scan(&others); err != nil {
		return err
	}
	if others > 0 {
		return conflict("busy, and nothing was started: %s", strings.SplitN(ref.Msg, " Do not build", 2)[0])
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_claims (run_id, account_id, deliverable, claimed_at) VALUES ($1, $2, $3, $4)`, r.ID, r.Account, key, e.Now()); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "claim", ptr(r.Step), nil, key)
}

// clearProduction is the server's half of the last look before a build: why a may not act now, or "" with its
// clearance used up. Its authority, the clearance with it, was checked just before in this transaction.
func (e *Engine) clearProduction(ctx context.Context, tx pgx.Tx, a fixedAction, p hostclient.ProductionRetry) (string, error) {
	app, err := loadProductionApp(ctx, tx, a.Account, p.App)
	if err != nil {
		return "", err
	}
	key, err := DeliverableKey(app.Claim)
	if err != nil {
		return "", err
	}
	// Both runtimes are releasing before they have a lease (container trains start
	// in checking). A stopped train keeps that state until cleared, but cannot push.
	var claimed, releasing bool
	var boxes int
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_claims WHERE run_id = $1 AND deliverable = $2),
		EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $3 AND repo = $4 AND state = 'releasing' AND release_phase <> 'stopped'),
		(SELECT count(*) FROM devbox_status WHERE state NOT IN ('ready', 'failed', 'deleted'))`,
		a.Run, key, a.Account, "github.com/"+strings.ToLower(app.Target.Repo)).Scan(&claimed, &releasing, &boxes); err != nil {
		return "", err
	}
	switch {
	case !claimed:
		return "the run does not hold the deploy claim", nil
	case releasing:
		return "busy: a release of the repository is on its way", nil
	case boxes > 0:
		return "busy: a dev box is being set up, which a new version would cut off", nil
	}
	tag, err := tx.Exec(ctx, `UPDATE production_clearances SET used_by_run = $4, used_at = $5
		WHERE account_id = $1 AND app = $2 AND commit_sha = $3 AND withdrawn_at IS NULL AND used_at IS NULL`, a.Account, p.App, p.Commit, a.Run, e.Now())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "the clearance was used already: a commit has one retry", nil
	}
	return "", nil
}

// productionTarget is a's request with what its host needs from the app's record.
func productionTarget(ctx context.Context, tx pgx.Tx, a fixedAction) (hostclient.ProductionRetry, error) {
	p := *a.Request.Production
	app, err := loadProductionApp(ctx, tx, a.Account, p.App)
	if err != nil {
		return p, err
	}
	if a.LiveAt != nil {
		app.Target.LiveAt, app.Target.SeenAt = *a.LiveAt, *a.LiveAt
		if at, err := time.Parse(time.RFC3339, a.Receipt[hostclient.WatchedAt]); err == nil && at.After(*a.LiveAt) {
			app.Target.SeenAt = at
		}
	}
	p.Target = &app.Target
	return p, nil
}

// productionLive records that a's commit is live since now, and returns when its watch is given up.
func (e *Engine) productionLive(ctx context.Context, tx pgx.Tx, r run, a fixedAction, now time.Time, summary string) (time.Time, error) {
	if a.Request.Production == nil {
		return now, errors.New("only a production rebuild goes live")
	}
	app, err := loadProductionApp(ctx, tx, a.Account, a.Request.Production.App)
	if err != nil {
		return now, err
	}
	until := now.Add(time.Duration(app.Target.WatchMinutes)*time.Minute + fixedWatchSlack)
	if _, err := tx.Exec(ctx, `UPDATE workflow_fixed_actions SET live_at = $2, follow_until = $3 WHERE run_id = $1`, a.Run, now, until); err != nil {
		return now, err
	}
	return until, e.event(ctx, tx, r, "status", ptr(r.Step), nil, cleanFixedSummary(summary))
}

// ProductionClearance is a bot's word that one failed deployment may be built again, once, by Owner.
type ProductionClearance struct {
	hostclient.ProductionRetry
	Owner    string `json:"owner"` // the release owner's slug
	Reason   string `json:"reason"`
	Withdraw bool   `json:"withdraw,omitempty"` // take back one not used yet
}

// ClearProduction records bot's clearance, given in turn, or takes it back. Only the app's clearing bot gives
// one, and never to itself. A new one replaces one that was not used; one that was used stands.
func (e *Engine) ClearProduction(ctx context.Context, account int64, bot, turn string, c ProductionClearance) (string, error) {
	if c.Target != nil {
		return "", bad("a clearance names app, release, commit and deployment")
	}
	if err := c.Check(); err != nil {
		return "", bad("%s", err)
	}
	c.Reason = strings.TrimSpace(c.Reason)
	if c.Reason == "" || len(c.Reason) > maxFixedReason || strings.ContainsRune(c.Reason, 0) {
		return "", bad("a clearance needs a reason of 1 to %d bytes", maxFixedReason)
	}
	if err := agenttext.Validate(c.Reason + "\n" + c.Release); err != nil {
		return "", credentialRefusal(err)
	}
	var msg string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('workflow_fixed_actions:' || $1::bigint, 0))", account); err != nil {
			return err
		}
		app, err := loadProductionApp(ctx, tx, account, c.App)
		if err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT status = 'active' AND deleted_at IS NULL FROM bots WHERE id = $1 AND account_id = $2`, bot, account).Scan(&active); err != nil {
			return err
		}
		if app.Clearer != bot || !active {
			return forbidden("this bot does not clear rebuilds of %s", c.App)
		}
		now := e.Now()
		var used bool
		err = tx.QueryRow(ctx, `UPDATE production_clearances SET withdrawn_at = CASE WHEN used_at IS NULL THEN $4::timestamptz END
			WHERE account_id = $1 AND app = $2 AND commit_sha = $3 AND withdrawn_at IS NULL RETURNING used_at IS NOT NULL`, account, c.App, c.Commit, now).Scan(&used)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if c.Withdraw {
				return conflict("there is no clearance to take back")
			}
		case err != nil:
			return err
		case used:
			return conflict("the one retry of %s at %s was used: it is not cleared again", c.App, c.Commit)
		}
		action := "production.clearance_withdraw"
		msg = fmt.Sprintf("Took back the clearance for %s at %s.", c.App, c.Commit)
		var owner string
		if !c.Withdraw {
			err := tx.QueryRow(ctx, `SELECT id::text FROM bots WHERE account_id = $1 AND slug = $2 AND deleted_at IS NULL`, account, c.Owner).Scan(&owner)
			if errors.Is(err, pgx.ErrNoRows) {
				return bad("owner is the slug of the bot that owns the release")
			}
			if err != nil {
				return err
			}
			if owner == bot {
				return forbidden("a bot does not clear its own rebuild")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO production_clearances (account_id, app, release, commit_sha, deployment, release_owner_bot_id, cleared_by_bot_id, cleared_in_turn, reason, cleared_at, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, account, c.App, c.Release, c.Commit, c.Deployment, owner, bot, turn, c.Reason, now, now.Add(clearanceFor)); err != nil {
				return err
			}
			action = "production.clearance"
			msg = fmt.Sprintf("Cleared one rebuild of %s at %s by %s, until %s. It has not started: %s asks for it.", c.App, c.Commit, c.Owner, now.Add(clearanceFor).UTC().Format(time.RFC3339), c.Owner)
		}
		return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: now, AccountID: audit.AccountID(account), Actor: audit.Actor{Kind: audit.ActorBotTurn, ID: turn}, Action: action,
			ObjectType: "production_app", ObjectID: c.App, Summary: map[string]any{"release": c.Release, "commit": c.Commit, "deployment": c.Deployment, "owner": c.Owner}})
	})
	return msg, err
}
