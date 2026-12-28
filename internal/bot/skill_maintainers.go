package bot

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

var sharedSkillRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// SetSkillMaintainer says, for actor, whether the account's bot ref may edit the shared skill with a fixed
// action (workflow.StartFixedAction). It is an edit of the bot: the owner's, or an agent token's that may edit
// bots. A bot's own session cannot make it.
func (s *Store) SetSkillMaintainer(ctx context.Context, account int64, actor Actor, ref, skill string, maintains bool) error {
	if !sharedSkillRe.MatchString(skill) {
		return bad("skill is the shared skill's name, such as example-skill")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, ref, true)
		if err != nil {
			return err
		}
		if err := s.useToken(ctx, tx, account, actor, ActionBotUpdate, b.ID); err != nil {
			return err
		}
		change := `DELETE FROM skill_maintainers WHERE account_id = $1 AND skill = $2 AND bot_id = $3`
		args := []any{account, skill, b.ID}
		if maintains {
			change = `INSERT INTO skill_maintainers (account_id, skill, bot_id, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`
			args = append(args, s.now())
		}
		tag, err := tx.Exec(ctx, change, args...)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: s.now(), AccountID: audit.AccountID(account), Action: "bot.maintains_skill",
			ObjectType: "bot", ObjectID: b.ID, Summary: map[string]any{"slug": b.Slug, "skill": skill, "after": maintains}})
	})
}
