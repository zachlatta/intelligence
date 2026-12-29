package workflow

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/audit"
)

// JoinBrokerModelGroups runs at broker startup and on each tick. Both host
// reports and gateway headers feed usage_current. Never put group locks or
// failures on the path that records those readings.
func JoinBrokerModelGroups(ctx context.Context, p *pgxpool.Pool) error {
	rows, err := p.Query(ctx, `SELECT id::text FROM broker_provider_logins b
		WHERE enabled AND status='active' AND model_group_pending IS DISTINCT FROM '[]'::jsonb
		AND EXISTS (SELECT 1 FROM usage_current u WHERE u.provider=b.provider AND u.account=b.login
			AND u.window_seconds>0 AND (b.model_group_pending IS NULL OR
				b.model_group_pending @> jsonb_build_array(jsonb_build_object('window',u.window_id))))
		ORDER BY account_id,enrolled_at,id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
			return joinBrokerLogin(ctx, tx, id)
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// A pool may report later than the others. Only these exact choices from
// the first pass can still join, and only while the group still offers them.
type brokerChoice struct {
	Group    string `json:"group"`
	Model    string `json:"model"`
	Thinking string `json:"thinking"`
	Window   string `json:"window"`
}

func joinBrokerLogin(ctx context.Context, tx pgx.Tx, id string) error {
	var account int64
	var provider, login string
	var pending []brokerChoice
	err := tx.QueryRow(ctx, `SELECT account_id,provider,login,model_group_pending
		FROM broker_provider_logins WHERE id=$1 AND enabled AND status='active'
		AND model_group_pending IS DISTINCT FROM '[]'::jsonb FOR UPDATE`, id).Scan(&account, &provider, &login, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // removed, disabled or already handled by another server
	}
	if err != nil {
		return err
	}
	if err := lockWorkflowAccount(ctx, tx, account); err != nil {
		return err
	}
	if err := lockModels(ctx, tx, account); err != nil {
		return err
	}

	// As in checkQuotaPool, only the longest observed window of each pool
	// is usable. A member the owner already chose (even off) wins.
	rows, err := tx.Query(ctx, `WITH windows AS (
		SELECT window_id,window_seconds,max(window_seconds) OVER
			(PARTITION BY regexp_replace(window_id,'[^/]+$','')) AS longest
		FROM usage_current WHERE provider=$2 AND account=$3
	)
	SELECT m.group_id::text,m.model,m.thinking,m.long_window,max(m.position),
		(SELECT count(*) FROM model_group_members a WHERE a.group_id=m.group_id),
		EXISTS(SELECT 1 FROM windows w WHERE w.window_id=m.long_window AND w.window_seconds>0 AND w.window_seconds=w.longest)
	FROM model_group_members m JOIN model_groups g ON g.id=m.group_id
	WHERE m.account_id=$1 AND g.deleted_at IS NULL AND m.provider=$2
	GROUP BY m.group_id,m.model,m.thinking,m.long_window
	HAVING bool_or(m.enabled) AND NOT bool_or(m.login=$3)
	ORDER BY m.group_id,max(m.position)`, account, provider, login)
	if err != nil {
		return err
	}
	type match struct {
		brokerChoice
		position int
		size     int
		ready    bool
	}
	matches, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (match, error) {
		var m match
		return m, r.Scan(&m.Group, &m.Model, &m.Thinking, &m.Window, &m.position, &m.size, &m.ready)
	})
	if err != nil {
		return err
	}
	waiting := []brokerChoice{}
	groups := map[string][]int{}
	for _, m := range matches {
		if pending != nil && !slices.Contains(pending, m.brokerChoice) {
			continue
		}
		if !m.ready {
			waiting = append(waiting, m.brokerChoice)
			continue
		}
		if m.size+len(groups[m.Group]) < maxModelMembers {
			groups[m.Group] = append(groups[m.Group], m.position)
		}
	}
	for group, positions := range groups {
		// Park the original rows at negative positions to avoid collisions
		// with UNIQUE(group_id, position). Each copy follows its source plus
		// all earlier copies. Restore the originals with those same gaps.
		if _, err := tx.Exec(ctx, `UPDATE model_group_members SET position=-1-position WHERE group_id=$1`, group); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
			SELECT account_id,group_id,p.pos+p.n,provider,model,thinking,$3,long_window
			FROM model_group_members m JOIN unnest($2::int[]) WITH ORDINALITY p(pos,n) ON m.position=-1-p.pos
			WHERE m.group_id=$1`, group, positions, login); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE model_group_members m
			SET position=-1-position+(SELECT count(*) FROM unnest($2::int[]) pos WHERE pos < -1-m.position)
			WHERE group_id=$1 AND position<0`, group, positions); err != nil {
			return err
		}
		if err := brokerGroupChange(ctx, tx, account, group, provider, login, "enrolled login has observed quota", len(positions)); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE broker_provider_logins SET model_group_pending=$2 WHERE id=$1 AND model_group_pending IS DISTINCT FROM $2`, id, waiting)
	return err
}

// RemoveBrokerModelMembers runs in the transaction deleting the login.
// An empty group keeps its token and references, just like an empty editor save.
func RemoveBrokerModelMembers(ctx context.Context, tx pgx.Tx, account int64, provider, login string) error {
	if err := lockWorkflowAccount(ctx, tx, account); err != nil {
		return err
	}
	if err := lockModels(ctx, tx, account); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `DELETE FROM model_group_members m USING model_groups g
		WHERE m.group_id=g.id AND g.deleted_at IS NULL AND m.account_id=$1
			AND m.provider=$2 AND m.login=$3 RETURNING m.group_id::text`, account, provider, login)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, id := range ids {
		counts[id]++
	}
	for id, n := range counts {
		if err := brokerGroupChange(ctx, tx, account, id, provider, login, "broker login removed", -n); err != nil {
			return err
		}
	}
	return nil
}

func brokerGroupChange(ctx context.Context, tx pgx.Tx, account int64, group, provider, login, reason string, delta int) error {
	var revision int
	if err := tx.QueryRow(ctx, `UPDATE model_groups SET revision=revision+1 WHERE id=$1 AND account_id=$2 RETURNING revision`, group, account).Scan(&revision); err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		AccountID: audit.AccountID(account), Actor: audit.Actor{Kind: audit.ActorServer},
		Action: "model_group.update", ObjectType: "model_group", ObjectID: group,
		Summary: map[string]any{"reason": reason, "provider": provider, "login": login, "revision": revision, "member_delta": delta},
	})
}
