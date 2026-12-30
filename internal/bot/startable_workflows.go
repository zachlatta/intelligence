package bot

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// StartableWorkflow is a GitHub workflow that a bot may start with a fixed action, and the inputs it may give it.
type StartableWorkflow struct {
	Repo   string   `json:"repo"`
	File   string   `json:"workflow"`
	Inputs []string `json:"inputs,omitempty"`
	Starts bool     `json:"starts"`
}

// SetStartableWorkflow says, for actor, whether the account's bot ref may start w (workflow.StartFixedAction), and
// replaces the inputs it may give. It is an edit of the bot: a bot's own session cannot make it.
func (s *Store) SetStartableWorkflow(ctx context.Context, account int64, actor Actor, ref string, w StartableWorkflow) error {
	if err := hostclient.CheckStartable(w.Repo, w.File, w.Inputs); err != nil {
		return bad("%s", err)
	}
	if !w.Starts && len(w.Inputs) > 0 {
		return bad("inputs are for a workflow that the bot may start")
	}
	w.Repo = strings.ToLower(w.Repo)
	slices.Sort(w.Inputs)
	w.Inputs = append([]string{}, slices.Compact(w.Inputs)...) // never null
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotUpdate, b.ID); err != nil {
			return err
		}
		change := `DELETE FROM startable_workflows WHERE account_id = $1 AND repo = $2 AND file = $3 AND bot_id = $4`
		args := []any{account, w.Repo, w.File, b.ID}
		if w.Starts {
			change = `INSERT INTO startable_workflows AS had (account_id, repo, file, bot_id, inputs, updated_at) VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (account_id, repo, file, bot_id) DO UPDATE SET inputs = excluded.inputs, updated_at = excluded.updated_at WHERE had.inputs <> excluded.inputs`
			args = append(args, w.Inputs, s.now())
		}
		tag, err := tx.Exec(ctx, change, args...)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: s.now(), AccountID: audit.AccountID(account), Action: "bot.starts_workflow",
			ObjectType: "bot", ObjectID: b.ID, Summary: map[string]any{"slug": b.Slug, "repo": w.Repo, "workflow": w.File, "inputs": w.Inputs, "after": w.Starts}})
	})
}
