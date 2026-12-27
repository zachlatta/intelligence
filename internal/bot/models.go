package bot

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// turnModel is a model a turn may run on.
type turnModel struct{ Provider, Model, Thinking string }

func (m turnModel) route() string { return m.Provider + "/" + m.Model }

// fill has args start the turn on m.
func (m turnModel) fill(args *hostclient.BotTurnStartArgs) {
	args.Provider, args.Model, args.Thinking = m.Provider, m.Model, m.Thinking
	args.Mode = paseo.UnattendedMode(m.Provider)
}

// firstModel is a model a turn runs on, when it can, without asking the bot's group.
type firstModel struct {
	turnModel
	ofGroup   bool   // it came from the group, whose quota reserve it leaves alone
	backupFor string // bot_turns.backup_for
}

// firstModels are the models turn t of a bot with a model group runs on, when it can, without asking
// the group, best first: the bot's fixed model when it prefers that (prefer), then the one its
// session is on, unless it starts afresh (an isolated turn, or one that leaves a large session). A retry
// leaves out the model that failed.
func (e *Engine) firstModels(ctx context.Context, tx pgx.Tx, b Bot, t Turn, lane string, fixed turnModel, group, groupName string, prefer, afresh bool) ([]firstModel, error) {
	var out []firstModel
	if prefer && fixed.route() != t.ExcludeModel {
		out = append(out, firstModel{turnModel: fixed})
	}
	if afresh {
		return out, nil
	}
	m, err := sessionModel(ctx, tx, b, t, lane)
	if err != nil || m.Model == "" || m.route() == t.ExcludeModel || prefer && m.route() == fixed.route() {
		return out, err
	}
	kept := firstModel{turnModel: m}
	if kept.ofGroup, err = workflow.GroupOffers(ctx, tx, t.Account, group, m.Provider, m.Model); err != nil {
		return nil, err
	}
	switch {
	case prefer && kept.ofGroup:
		kept.backupFor = fixed.route()
	case kept.ofGroup:
	case !prefer && m.route() == fixed.route():
		kept.backupFor = groupName
	default:
		return out, nil // the group has dropped it since
	}
	return append(out, kept), nil
}

// sessionModel is the model the session turn t of b carries on is on: that of its session's last succeeded
// turn, whose agent t may go on with, else (none has succeeded yet) of the last that had an agent. It
// is none for a session's first turn, and once the bot's model settings have changed since.
func sessionModel(ctx context.Context, tx pgx.Tx, b Bot, t Turn, lane string) (turnModel, error) {
	var m turnModel
	var stands bool
	err := tx.QueryRow(ctx, `SELECT p.provider, p.model, p.thinking, p.model_class = $3 AND coalesce(p.started_at
				>= CASE WHEN $3 = 'background' THEN b.bg_model_changed_at ELSE b.model_changed_at END, true)
			FROM bot_turns p JOIN bots b ON b.id = p.bot_id
			WHERE p.bot_id = $1 AND `+b.sessionOf(lane)+` AND p.runtime = $2 AND p.agent_id <> '' AND NOT p.isolated_session
			  AND p.status IN ('succeeded', 'failed', 'canceled')
			ORDER BY p.status = 'succeeded' DESC, p.finished_at DESC LIMIT 1`, t.BotID, b.Runtime, t.ModelClass).
		Scan(&m.Provider, &m.Model, &m.Thinking, &stands)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !stands {
		return turnModel{}, nil
	}
	return m, err
}
