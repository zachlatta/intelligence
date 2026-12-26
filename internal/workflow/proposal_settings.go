package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// Proposals for model groups (model_group_*) and for the plan of a provider (plan_update). A model group's
// is applied by what the Model groups editor saves with, so it is checked the same.

// ModelGroupPatch is a new model group, or what changes of one: its name, or all its members in order.
type ModelGroupPatch struct {
	Name    *string           `json:"name,omitempty"`
	Members *[]ProposedMember `json:"members,omitempty"`
}

// ProposedMember is a ModelMember, enabled unless it says otherwise.
type ProposedMember struct {
	Provider      string     `json:"provider"`
	Model         string     `json:"model"`
	Thinking      string     `json:"thinking,omitempty"`
	Login         string     `json:"login"`
	LongWindow    string     `json:"longWindow,omitempty"`
	EligibleUntil *time.Time `json:"eligibleUntil,omitempty"`
	Enabled       *bool      `json:"enabled,omitempty"`
}

// PlanSetting is whether agents may be started with a provider (provider_plan_settings).
type PlanSetting struct {
	Provider string `json:"provider"`
	Enabled  *bool  `json:"enabled"`
}

// modelGroupSnapshot is a model group in workflow_proposals' states.
type modelGroupSnapshot struct {
	ModelGroup
	Deleted bool `json:"deleted,omitempty"`
}

type planSnapshot struct {
	Name     string `json:"name"` // the provider, for what shows any proposal by its state's name
	Provider string `json:"provider"`
	Enabled  bool   `json:"enabled"`
}

var errNoModelGroup = bad("no such model group in this account: modelGroupId is a live group's id or token (model_groups)")

func (p ModelGroupPatch) onto(g ModelGroup) ModelGroup {
	if p.Name != nil {
		g.Name = strings.TrimSpace(*p.Name)
	}
	if p.Members != nil {
		g.Members = make([]ModelMember, 0, len(*p.Members))
		for _, m := range *p.Members {
			g.Members = append(g.Members, ModelMember{Provider: m.Provider, Model: m.Model, Thinking: m.Thinking, Login: m.Login,
				LongWindow: m.LongWindow, EligibleUntil: m.EligibleUntil, Enabled: m.Enabled == nil || *m.Enabled})
		}
	}
	return g
}

// readModelGroupTx is the account's group id, also a deleted one.
func readModelGroupTx(ctx context.Context, tx pgx.Tx, account int64, id string) (modelGroupSnapshot, error) {
	var g modelGroupSnapshot
	err := tx.QueryRow(ctx, `SELECT id::text, name, token, revision, deleted_at IS NOT NULL FROM model_groups WHERE id = $1 AND account_id = $2`, id, account).
		Scan(&g.ID, &g.Name, &g.Token, &g.Revision, &g.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, err
	}
	rows, err := tx.Query(ctx, `SELECT provider,model,thinking,login,long_window,eligible_until,enabled FROM model_group_members WHERE group_id=$1 ORDER BY position`, id)
	if err != nil {
		return g, err
	}
	g.Members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ModelMember])
	return g, err
}

// tryTx runs fn as it would be and takes back all it did, so that a proposal is refused for what its approval
// would be refused for.
func tryTx(ctx context.Context, tx pgx.Tx, fn func(tx pgx.Tx) error) error {
	try, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	return errors.Join(fn(try), try.Rollback(ctx))
}

func (e *Engine) prepareSettingsTx(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest) (before, proposed []byte, err error) {
	if r.Operation == "plan_update" {
		return preparePlanTx(ctx, tx, account, *r.Plan)
	}
	var was *modelGroupSnapshot
	var will modelGroupSnapshot
	if r.Operation != "model_group_create" {
		id := strings.ToLower(strings.TrimSpace(r.ModelGroupID))
		if !uuidRe.MatchString(id) {
			if id, _, err = modelGroupByToken(ctx, tx, account, id); errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, errNoModelGroup
			} else if err != nil {
				return nil, nil, err
			}
		}
		g, err := readModelGroupTx(ctx, tx, account, id)
		switch {
		case errors.Is(err, ErrNotFound) || err == nil && g.Deleted:
			return nil, nil, errNoModelGroup
		case err != nil:
			return nil, nil, err
		case r.BaseRevision != 0 && r.BaseRevision != g.Revision:
			return nil, nil, conflict("model group changed; read its latest state and propose again")
		}
		was, will = &g, g
	}
	if r.Operation == "model_group_delete" {
		will.Deleted = true
		if err := tryTx(ctx, tx, func(tx pgx.Tx) error { return e.deleteModelGroupTx(ctx, tx, account, will.ID) }); err != nil {
			return nil, nil, err
		}
	} else {
		next := r.ModelGroup.onto(will.ModelGroup)
		if was != nil && reflect.DeepEqual(modelGroupState(was.ModelGroup), modelGroupState(next)) {
			return nil, nil, bad("this changes nothing about the model group %s", was.Name)
		}
		if err := tryTx(ctx, tx, func(tx pgx.Tx) error {
			next, err = e.saveModelGroupTx(ctx, tx, account, will.ID, next)
			return err
		}); err != nil {
			return nil, nil, err
		}
		if was == nil {
			next.ID = "" // it has none until it is made
		}
		if next.Members == nil {
			next.Members = []ModelMember{}
		}
		will.ModelGroup = next
	}
	before, err = json.Marshal(was)
	if err != nil {
		return nil, nil, err
	}
	proposed, err = json.Marshal(will)
	return before, proposed, err
}

func (e *Engine) applySettingsTx(ctx context.Context, tx pgx.Tx, account int64, op string, before, proposed []byte) (after []byte, stale bool, err error) {
	if fresh, err := e.settingsFreshTx(ctx, tx, account, op, before); err != nil || !fresh {
		return nil, !fresh && err == nil, err
	}
	if op == "plan_update" {
		var will planSnapshot
		if err := json.Unmarshal(proposed, &will); err != nil {
			return nil, false, err
		}
		return proposed, false, e.savePlanTx(ctx, tx, account, will)
	}
	var was, will modelGroupSnapshot // was is empty for a new group, whose state before is null
	if err := errors.Join(json.Unmarshal(before, &was), json.Unmarshal(proposed, &will)); err != nil {
		return nil, false, err
	}
	switch op {
	case "model_group_delete":
		err = e.deleteModelGroupTx(ctx, tx, account, will.ID)
	case "model_group_create":
		will.ModelGroup, err = e.saveModelGroupTx(ctx, tx, account, "", ModelGroup{Name: will.Name, Members: will.Members})
	default:
		will.Revision = was.Revision
		will.ModelGroup, err = e.saveModelGroupTx(ctx, tx, account, was.ID, will.ModelGroup)
	}
	if err != nil {
		return nil, false, err
	}
	after, err = json.Marshal(will)
	return after, false, err
}

func (e *Engine) undoSettingsTx(ctx context.Context, tx pgx.Tx, account int64, op string, before, after []byte) ([]byte, error) {
	if op == "plan_update" {
		var was, is planSnapshot
		if err := errors.Join(json.Unmarshal(before, &was), json.Unmarshal(after, &is)); err != nil {
			return nil, err
		}
		if on, err := planTx(ctx, tx, is.Provider); err != nil {
			return nil, err
		} else if on != is.Enabled {
			return nil, conflict("plan changed after approval; cannot undo")
		}
		return before, e.savePlanTx(ctx, tx, account, was)
	}
	var was, is modelGroupSnapshot
	if err := errors.Join(json.Unmarshal(before, &was), json.Unmarshal(after, &is)); err != nil {
		return nil, err
	}
	if err := lockModels(ctx, tx, account); err != nil {
		return nil, err
	}
	cur, err := readModelGroupTx(ctx, tx, account, is.ID)
	if err != nil {
		return nil, err
	}
	if cur.Revision != is.Revision || cur.Deleted != is.Deleted {
		return nil, conflict("model group changed after approval; cannot undo")
	}
	switch op {
	case "model_group_create":
		cur.Deleted = true
		err = e.deleteModelGroupTx(ctx, tx, account, is.ID)
	case "model_group_delete":
		cur.Deleted = false
		err = e.restoreModelGroupTx(ctx, tx, account, cur.ModelGroup)
	default:
		cur.ModelGroup, err = e.saveModelGroupTx(ctx, tx, account, is.ID, ModelGroup{Name: was.Name, Members: was.Members, Revision: cur.Revision})
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(cur)
}

// restoreModelGroupTx brings deleted group g back; its members stayed with it.
func (e *Engine) restoreModelGroupTx(ctx context.Context, tx pgx.Tx, account int64, g ModelGroup) error {
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_groups WHERE account_id = $1 AND deleted_at IS NULL AND lower(name) = lower($2))`, account, g.Name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return conflict("another model group is named %s now; cannot undo", g.Name)
	}
	if _, err := tx.Exec(ctx, `UPDATE model_groups SET deleted_at = NULL WHERE id = $1`, g.ID); err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: e.Now(), AccountID: audit.AccountID(account), Action: "model_group.restore",
		ObjectType: "model_group", ObjectID: g.ID, Summary: modelGroupState(g)})
}

// settingsFreshTx reports whether what a proposal of op is about is still as before says. Until tx ends, it stays so.
func (e *Engine) settingsFreshTx(ctx context.Context, tx pgx.Tx, account int64, op string, before []byte) (bool, error) {
	if op == "plan_update" {
		var was planSnapshot
		if err := json.Unmarshal(before, &was); err != nil {
			return false, err
		}
		on, err := planTx(ctx, tx, was.Provider)
		return on == was.Enabled, err
	}
	if op == "model_group_create" {
		return true, nil
	}
	var was modelGroupSnapshot
	if err := json.Unmarshal(before, &was); err != nil {
		return false, err
	}
	if err := lockModels(ctx, tx, account); err != nil {
		return false, err
	}
	cur, err := readModelGroupTx(ctx, tx, account, was.ID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return !cur.Deleted && cur.Revision == was.Revision, err
}

// planTx is whether provider's plan is on. One change to plans at a time: the setting may have no row to lock.
func planTx(ctx context.Context, tx pgx.Tx, provider string) (on bool, err error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('provider_plan_settings'))`); err != nil {
		return false, err
	}
	err = tx.QueryRow(ctx, `SELECT coalesce((SELECT enabled FROM provider_plan_settings WHERE provider = $1), true)`, provider).Scan(&on)
	return on, err
}

// checkPlanAccountTx refuses any account but the server's first. A plan's setting is the whole server's, and
// anyone who reaches the server can make an account.
func checkPlanAccountTx(ctx context.Context, tx pgx.Tx, account int64) error {
	var first bool
	if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM accounts WHERE id < $1)`, account).Scan(&first); err != nil {
		return err
	}
	if !first {
		return forbidden("a provider's plan is a setting of the whole server: only the account that was made first on it changes one")
	}
	return nil
}

// knownProviderTx is provider, when a host of account's reports it or it has a setting.
func knownProviderTx(ctx context.Context, tx pgx.Tx, account int64, provider string) (string, error) {
	var known bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM provider_plan_settings WHERE provider = $1)
		OR EXISTS (SELECT 1 FROM provider_models m JOIN host_keys k ON k.host = m.host WHERE m.provider = $1 AND k.account_id = $2)`, provider, account).Scan(&known); err != nil {
		return "", err
	}
	if !known {
		return "", bad("unknown provider %q: name one that a host of yours reports (provider_models) or that has a setting (provider_plan_settings)", provider)
	}
	return provider, nil
}

func preparePlanTx(ctx context.Context, tx pgx.Tx, account int64, p PlanSetting) (before, proposed []byte, err error) {
	if err := checkPlanAccountTx(ctx, tx, account); err != nil {
		return nil, nil, err
	}
	provider, err := knownProviderTx(ctx, tx, account, strings.ToLower(strings.TrimSpace(p.Provider)))
	if err != nil {
		return nil, nil, err
	}
	on, err := planTx(ctx, tx, provider)
	if err != nil {
		return nil, nil, err
	}
	if on == *p.Enabled {
		return nil, nil, bad("the plan of %s is already %s", provider, map[bool]string{true: "on", false: "off"}[on])
	}
	before, err = json.Marshal(planSnapshot{provider, provider, on})
	if err != nil {
		return nil, nil, err
	}
	proposed, err = json.Marshal(planSnapshot{provider, provider, !on})
	return before, proposed, err
}

func (e *Engine) savePlanTx(ctx context.Context, tx pgx.Tx, account int64, p planSnapshot) error {
	if err := checkPlanAccountTx(ctx, tx, account); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO provider_plan_settings (provider, enabled) VALUES ($1, $2) ON CONFLICT (provider) DO UPDATE SET enabled = excluded.enabled`, p.Provider, p.Enabled); err != nil {
		return err
	}
	if !p.Enabled { // what waits for a host starts nothing, and hosts pause the schedules they have
		if err := errors.Join(fleet.RefuseDisabled(ctx, tx, "", e.Now()), fleet.PauseDisabledSchedulesTx(ctx, tx, p.Provider, e.Now())); err != nil {
			return err
		}
	}
	return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: e.Now(), AccountID: audit.AccountID(account), Action: "provider_plan.update",
		ObjectType: "provider_plan", ObjectID: p.Provider, Summary: map[string]any{"provider": p.Provider, "before": !p.Enabled, "after": p.Enabled}})
}
