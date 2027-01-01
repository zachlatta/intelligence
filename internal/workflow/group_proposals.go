package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// One proposal that updates several workflows (workflow_update) or several schedules
// (schedule_update): one summary, one decision, and every item of it is changed or none.

const (
	OpWorkflowUpdate = "workflow_update"
	OpScheduleUpdate = "schedule_update"
	// MaxGroupItems is the most workflows or schedules that one proposal changes. Each has a change
	// of its own to read, unlike the bots of a bot_update.
	MaxGroupItems = 20
)

// IsGroupOperation reports whether op updates several workflows or schedules, whose states are GroupStates.
func IsGroupOperation(op string) bool { return op == OpWorkflowUpdate || op == OpScheduleUpdate }

// WorkflowChange is one workflow of a workflow_update proposal, as operation update takes it alone.
type WorkflowChange struct {
	WorkflowID  string         `json:"workflowId"`
	BaseVersion int            `json:"baseVersion"`
	Workflow    *WorkflowState `json:"workflow"`
}

// ScheduleChange is one schedule of a schedule_update proposal. Schedule is a schedule.Patch.
type ScheduleChange struct {
	ScheduleID   string          `json:"scheduleId"`
	BaseRevision int             `json:"baseRevision,omitempty"` // optional drift guard: workflow_schedules.revision
	Schedule     json.RawMessage `json:"schedule"`
}

// GroupState is the before_state, proposed_state, after_state or undo_state of a group's proposal.
type GroupState struct {
	Name  string      `json:"name"` // its one item's, or how many it changes
	Items []GroupItem `json:"items"`
}

// GroupItem is one of the group's workflows (State is a WorkflowState) or schedules (a schedule.Snapshot).
type GroupItem struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"` // before the change
	State json.RawMessage `json:"state"`
}

// ScheduleProposalHandler checks and changes schedules in the decision transaction.
// *schedule.Service uses ActionSnapshot for one action and Snapshot for group edits.
type ScheduleProposalHandler interface {
	PrepareActionTx(context.Context, pgx.Tx, int64, ProposalRequest) (before, proposed []byte, err error)
	ActionFreshTx(ctx context.Context, tx pgx.Tx, account int64, op string, before []byte) (bool, error)
	ApplyActionTx(ctx context.Context, tx pgx.Tx, account int64, owner, op string, state []byte, details map[string]any) (after []byte, run string, stale bool, err error)
	PrepareProposalTx(ctx context.Context, tx pgx.Tx, account int64, id string, baseRevision int, patch json.RawMessage) (name string, before, proposed json.RawMessage, err error)
	// ProposalFreshTx says whether schedule id is still as state has it, but for what firing it moves.
	ProposalFreshTx(ctx context.Context, tx pgx.Tx, account int64, id string, state json.RawMessage) (bool, error)
	// ApplyProposalTx gives schedule id the settings of state, as its owner's own edit does, and is what it is then.
	ApplyProposalTx(ctx context.Context, tx pgx.Tx, account int64, owner, id string, state json.RawMessage) (json.RawMessage, error)
}

func groupNoun(op string) string {
	if op == OpScheduleUpdate {
		return "schedule"
	}
	return "workflow"
}

func groupName(op string, items []GroupItem) string {
	if len(items) == 1 {
		return items[0].Name
	}
	return fmt.Sprintf("%d %ss", len(items), groupNoun(op))
}

// ofItem says which item of a group err is about, and what came of the others.
func ofItem(op, item string, err error, outcome string) error {
	var refusal *Refusal
	switch {
	case errors.Is(err, ErrNotFound):
		return bad("no %s %s: %s", groupNoun(op), item, outcome)
	case errors.As(err, &refusal):
		return refusal.saying("%s: %s (%s)", item, refusal, audit.Words(outcome))
	}
	return err
}

// checkGroupRequest checks the shape of a request for a group, before any of it is read.
func checkGroupRequest(r ProposalRequest, schedules ScheduleProposalHandler) error {
	if r.WorkflowID != "" || r.BaseVersion != 0 || r.Workflow != nil {
		return bad("%s takes no workflowId, baseVersion or workflow of its own: each item has them", r.Operation)
	}
	n, other := len(r.Workflows), len(r.Schedules)
	if r.Operation == OpScheduleUpdate {
		n, other = other, n
	}
	if other > 0 {
		return bad("%s takes %ss only", r.Operation, groupNoun(r.Operation))
	}
	if n == 0 || n > MaxGroupItems {
		return bad("%ss names 1 to %d %ss", groupNoun(r.Operation), MaxGroupItems, groupNoun(r.Operation))
	}
	if r.Operation == OpScheduleUpdate && schedules == nil {
		return bad("schedule proposals are not enabled on this server")
	}
	return nil
}

// prepareGroupTx is what the group r changes, as it is and as r would have it. To file it (check false) the
// caller holds the account lock, and has all of its workflows locked. A check does not hold the account's, so it
// waits for each workflow with no other locked, and keeps none: whoever saves several has them in an order of
// its own.
func prepareGroupTx(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest, schedules ScheduleProposalHandler, check bool) (before, proposed GroupState, err error) {
	seen := map[string]bool{}
	type prepared func(tx pgx.Tx) (name string, was, will json.RawMessage, err error)
	add := func(id string, prepare prepared) error {
		if !uuidRe.MatchString(id) {
			return bad("each of %ss names one by its id: %q is not one", groupNoun(r.Operation), id)
		}
		if seen[id] {
			return bad("%ss names %s twice", groupNoun(r.Operation), id)
		}
		seen[id] = true
		var name string
		var was, will json.RawMessage
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) (err error) {
			if name, was, will, err = prepare(sp); err == nil && check {
				err = errUndo // the savepoint's lock goes with it
			}
			return err
		})
		if err != nil && !errors.Is(err, errUndo) {
			if name == "" {
				name = id
			}
			return ofItem(r.Operation, name, err, "nothing was proposed")
		}
		before.Items = append(before.Items, GroupItem{ID: id, Name: name, State: was})
		proposed.Items = append(proposed.Items, GroupItem{ID: id, Name: name, State: will})
		return nil
	}
	if !check {
		var ids []string
		for _, c := range r.Workflows {
			if id := strings.ToLower(strings.TrimSpace(c.WorkflowID)); uuidRe.MatchString(id) { // add refuses another
				ids = append(ids, id)
			}
		}
		if err = lockWorkflowsTx(ctx, tx, account, ids); err != nil {
			return
		}
	}
	for _, c := range r.Workflows {
		id := strings.ToLower(strings.TrimSpace(c.WorkflowID))
		if err = add(id, func(tx pgx.Tx) (string, json.RawMessage, json.RawMessage, error) {
			if check { // locked, then read: see lockForStart
				if err := lockWorkflowsTx(ctx, tx, account, []string{id}); err != nil {
					return "", nil, nil, err
				}
			}
			return prepareWorkflowUpdateTx(ctx, tx, account, id, c)
		}); err != nil {
			return
		}
	}
	for _, c := range r.Schedules {
		id := strings.ToLower(strings.TrimSpace(c.ScheduleID))
		if err = add(id, func(tx pgx.Tx) (string, json.RawMessage, json.RawMessage, error) {
			return schedules.PrepareProposalTx(ctx, tx, account, id, c.BaseRevision, c.Schedule)
		}); err != nil {
			return
		}
	}
	if r.Operation == OpWorkflowUpdate {
		if err = noVariantWithSource(ctx, tx, account, before.Items); err != nil {
			return
		}
	}
	before.Name, proposed.Name = groupName(r.Operation, before.Items), groupName(r.Operation, before.Items)
	return
}

// copyWorkflowChanges is changes with workflows of its own: preparing one gives it its next version, and the
// caller's request may be filed after that.
func copyWorkflowChanges(changes []WorkflowChange) []WorkflowChange {
	out := slices.Clone(changes)
	for i, c := range out {
		if c.Workflow != nil {
			w := *c.Workflow
			out[i].Workflow = &w
		}
	}
	return out
}

// groupFiling is what the group r would change (groupChange), for the check before a bot files it. It
// leaves r as it is.
func groupFiling(ctx context.Context, tx pgx.Tx, account int64, r ProposalRequest, bots BotProposalHandler) ([]byte, error) {
	var schedules ScheduleProposalHandler
	if h, ok := bots.(interface {
		ScheduleProposalHandler() ScheduleProposalHandler
	}); ok {
		schedules = h.ScheduleProposalHandler()
	}
	if err := checkGroupRequest(r, schedules); err != nil {
		return nil, err
	}
	r.Workflows = copyWorkflowChanges(r.Workflows)
	before, proposed, err := prepareGroupTx(ctx, tx, account, r, schedules, true)
	if err != nil {
		return nil, err
	}
	return groupChange(before, proposed), nil
}

// groupChange is changeOf for each item of a group, by its id: the order they were named in makes no difference.
func groupChange(before, proposed GroupState) []byte {
	was := map[string]json.RawMessage{}
	for _, it := range before.Items {
		was[it.ID] = it.State
	}
	out := map[string]json.RawMessage{}
	for _, it := range proposed.Items {
		out[it.ID] = changeOf(was[it.ID], it.State)
	}
	b, _ := json.Marshal(out)
	return b
}

func prepareWorkflowUpdateTx(ctx context.Context, tx pgx.Tx, account int64, id string, c WorkflowChange) (string, json.RawMessage, json.RawMessage, error) {
	if c.BaseVersion < 1 {
		return "", nil, nil, bad("baseVersion is required")
	}
	before, err := workflowState(ctx, tx, account, id)
	if err != nil {
		return "", nil, nil, err
	}
	name := before.Name
	if before.Deleted || before.Version != c.BaseVersion {
		return name, nil, nil, conflict("workflow changed; read its latest state and propose again")
	}
	if err := checkProposedWorkflow(c.Workflow); err != nil {
		return name, nil, nil, err
	}
	if err := checkWorkflowUpdateTx(ctx, tx, account, id, before, c.Workflow); err != nil {
		return name, nil, nil, err
	}
	same := *before
	same.Version, same.Definition = c.Workflow.Version, before.Definition.normalized()
	target := *c.Workflow
	target.Definition = target.Definition.normalized()
	was, _ := json.Marshal(same)
	will, _ := json.Marshal(target)
	if bytes.Equal(was, will) {
		return name, nil, nil, bad("nothing changes")
	}
	b, _ := json.Marshal(before)
	p, _ := json.Marshal(c.Workflow)
	return name, b, p, nil
}

// checkProposedWorkflow checks and tidies the workflow a create or update proposal gives.
func checkProposedWorkflow(w *WorkflowState) error {
	if w == nil {
		return bad("workflow is required")
	}
	name, err := checkName(w.Name)
	if err != nil {
		return err
	}
	w.Name = name
	w.Description = strings.TrimSpace(w.Description)
	if w.Version != 0 || w.IsDefault || w.Deleted {
		return bad("workflow takes only name, description and definition")
	}
	if err := w.Definition.Validate(); err != nil {
		return bad("%s", err)
	}
	return nil
}

// checkProposedDefinitionTx checks definition d for workflow id ("": a new one) against the account.
func checkProposedDefinitionTx(ctx context.Context, tx pgx.Tx, account int64, id string, d Definition) error {
	if err := validateModelTokens(ctx, tx, account, d); err != nil {
		return err
	}
	if err := ownsDefinitionHost(ctx, tx, account, d); err != nil {
		return err
	}
	return uniqueEmailTrigger(ctx, tx, account, id, d)
}

// checkWorkflowUpdateTx checks w as the update of workflow id from before, and gives it the version
// and default that approval saves.
func checkWorkflowUpdateTx(ctx context.Context, tx pgx.Tx, account int64, id string, before, w *WorkflowState) error {
	if err := checkProposedDefinitionTx(ctx, tx, account, id, w.Definition); err != nil {
		return err
	}
	if err := keepsInherited(ctx, tx, account, id, w.Definition); err != nil {
		return err
	}
	w.Version = before.Version + 1
	w.IsDefault = before.IsDefault && w.Definition.Trigger == TriggerTask
	return nil
}

// noVariantWithSource refuses a model variant beside its source: saving the source saves its variants
// too, so what was reviewed of the variant would not be what is applied.
func noVariantWithSource(ctx context.Context, tx pgx.Tx, account int64, items []GroupItem) error {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	var variant, source string
	err := tx.QueryRow(ctx, `SELECT v.name, s.name FROM workflows v JOIN workflows s ON s.id = v.variant_of
		WHERE v.account_id = $1 AND v.id = ANY($2::uuid[]) AND s.id = ANY($2::uuid[]) ORDER BY v.id LIMIT 1`, account, ids).Scan(&variant, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return bad("%s is a model variant of %s, whose change reaches it: propose them one after the other (nothing was proposed)", variant, source)
}

// lockGroupSchedulesTx locks the schedules that proposal id changes, including a single action. A
// decision calls it before it locks the account, since a schedule that fires is locked first and then
// starts its run under the account's lock. FOR NO KEY UPDATE, as lockQueue asks of whoever may go on to
// wait: a run that refers to the schedule is written meanwhile.
func lockGroupSchedulesTx(ctx context.Context, tx pgx.Tx, account int64, id string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM workflow_schedules s WHERE s.account_id = $2 AND s.id IN (
		SELECT (i->>'id')::uuid FROM workflow_proposals p, jsonb_array_elements(p.before_state->'items') i
		WHERE p.id = $1 AND p.account_id = $2 AND p.operation = 'schedule_update'
		UNION ALL
		SELECT p.object_id::uuid FROM workflow_proposals p WHERE p.id=$1 AND p.account_id=$2
			AND p.operation IN ('schedule_pause','schedule_resume','schedule_run','schedule_delete')) ORDER BY s.id FOR NO KEY UPDATE OF s`, id, account)
	return err
}

func readGroupState(raw []byte) (GroupState, error) {
	var g GroupState
	if err := json.Unmarshal(raw, &g); err != nil {
		return g, err
	}
	if len(g.Items) == 0 {
		return g, errors.New("a group's proposal has no items")
	}
	return g, nil
}

// lockWorkflowsTx locks the account's workflows ids, by id: whoever locks several of a group's locks them all here
// first, whatever order its items are in.
func lockWorkflowsTx(ctx context.Context, tx pgx.Tx, account int64, ids []string) error {
	_, err := tx.Exec(ctx, "SELECT 1 FROM workflows WHERE account_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR NO KEY UPDATE", account, ids)
	return err
}

// groupWorkflowIDs is every workflow that saving items reads or writes: they, their sources and their variants.
// The caller holds the account lock, under which none becomes a variant.
func groupWorkflowIDs(ctx context.Context, tx pgx.Tx, account int64, items []GroupItem) ([]string, error) {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM workflows WHERE account_id = $1 AND (id = ANY($2::uuid[]) OR variant_of = ANY($2::uuid[])
		OR id IN (SELECT variant_of FROM workflows WHERE id = ANY($2::uuid[])))`, account, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// changedGroupItemTx is the name of the first item of raw that is not as raw has it ("" when all are). The caller
// holds the account lock. It locks every workflow that saving them reads or writes; a decision has the schedules
// locked already (lockGroupSchedulesTx).
func (e *Engine) changedGroupItemTx(ctx context.Context, tx pgx.Tx, account int64, op string, raw []byte) (string, error) {
	g, err := readGroupState(raw)
	if err != nil {
		return "", err
	}
	if op == OpScheduleUpdate && e.ScheduleProposals == nil {
		return "", bad("schedule proposals are not enabled on this server")
	}
	if op == OpWorkflowUpdate {
		ids, err := groupWorkflowIDs(ctx, tx, account, g.Items)
		if err != nil {
			return "", err
		}
		if err := lockWorkflowsTx(ctx, tx, account, ids); err != nil {
			return "", err
		}
	}
	for _, it := range g.Items {
		fresh := false
		if op == OpScheduleUpdate {
			fresh, err = e.ScheduleProposals.ProposalFreshTx(ctx, tx, account, it.ID, it.State)
		} else {
			var current, base *WorkflowState
			if err = json.Unmarshal(it.State, &base); err != nil {
				return "", err
			}
			current, err = workflowState(ctx, tx, account, it.ID)
			fresh = reflect.DeepEqual(current, base)
		}
		if errors.Is(err, ErrNotFound) {
			return it.Name, nil
		}
		if err != nil {
			return "", err
		}
		if !fresh {
			return it.Name, nil
		}
	}
	return "", nil
}

// applyGroupTx has every item of from become as it is in to, and is what they are then. changed names
// an item that is no longer as from has it: then nothing was written. Any error is to roll tx back.
func (e *Engine) applyGroupTx(ctx context.Context, tx pgx.Tx, account int64, owner, op string, from, to []byte) (applied []byte, changed string, err error) {
	// All of them are checked before the first is written: the caller commits a refusal for drift.
	if changed, err = e.changedGroupItemTx(ctx, tx, account, op, from); err != nil || changed != "" {
		return nil, changed, err
	}
	target, err := readGroupState(to)
	if err != nil {
		return nil, "", err
	}
	if op == OpWorkflowUpdate {
		if err := e.lockGroupQueuesTx(ctx, tx, account, target.Items); err != nil {
			return nil, "", err
		}
	}
	out := GroupState{Name: target.Name}
	for _, it := range target.Items {
		var state json.RawMessage
		if op == OpScheduleUpdate {
			state, err = e.ScheduleProposals.ApplyProposalTx(ctx, tx, account, owner, it.ID, it.State)
		} else {
			state, err = e.applyGroupWorkflowTx(ctx, tx, account, it)
		}
		if err != nil {
			return nil, "", ofItem(op, it.Name, err, "nothing was changed")
		}
		out.Items = append(out.Items, GroupItem{ID: it.ID, Name: it.Name, State: state})
	}
	applied, err = json.Marshal(out)
	return applied, "", err
}

// lockGroupQueuesTx takes the queue locks that saving items takes one workflow at a time, in name order: every
// queue that retryFailedRunsForWorkflow may add to. changedGroupItemTx has locked the workflows, which come
// first (lockQueue). A run still going counts as one that may have failed by then.
func (e *Engine) lockGroupQueuesTx(ctx context.Context, tx pgx.Tx, account int64, items []GroupItem) error {
	var hosts []string
	for _, it := range items {
		var target WorkflowState
		if err := json.Unmarshal(it.State, &target); err != nil {
			return err
		}
		if target.Definition.Host != "" {
			hosts = append(hosts, target.Definition.Host)
		}
	}
	ids, err := groupWorkflowIDs(ctx, tx, account, items)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT host FROM workflow_runs
		WHERE workflow_id = ANY($1::uuid[]) AND account_id = $2 AND (host_chosen OR host_named IS TRUE)
		  AND (finished_at IS NULL OR status = $3 AND finished_at >= $4)`, ids, account, Failed, e.Now().Add(-AutoRetryWindow))
	if err != nil {
		return err
	}
	chosen, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if hosts, err = retryQueues(ctx, tx, account, append(hosts, chosen...)); err != nil {
		return err
	}
	return lockQueues(ctx, tx, hosts...)
}

func (e *Engine) applyGroupWorkflowTx(ctx context.Context, tx pgx.Tx, account int64, it GroupItem) (json.RawMessage, error) {
	var target WorkflowState
	if err := json.Unmarshal(it.State, &target); err != nil {
		return nil, err
	}
	current, err := workflowState(ctx, tx, account, it.ID)
	if err != nil {
		return nil, err
	}
	_, saved, err := e.applyWorkflowState(ctx, tx, account, it.ID, current, &target)
	if err != nil {
		return nil, err
	}
	return json.Marshal(saved)
}

// agentTokenProposalInScope reports whether t's scope covers a proposal, and each item of a group:
// t may do to a group only what it may do to each. A schedule's change is outside every narrower
// scope than all.
func agentTokenProposalInScope(t AgentToken, op, workflowID, repo string, before, proposed []byte) bool {
	if op != OpWorkflowUpdate {
		return agentTokenProposalScopeMatches(t, workflowID, proposalScopeRepo(op, repo, before, proposed))
	}
	was, err := readGroupState(before)
	if err != nil {
		return false
	}
	will, err := readGroupState(proposed)
	if err != nil || len(was.Items) != len(will.Items) {
		return false
	}
	for i, it := range was.Items {
		if will.Items[i].ID != it.ID || !agentTokenProposalScopeMatches(t, it.ID, proposalScopeRepo("update", "", it.State, will.Items[i].State)) {
			return false
		}
	}
	return true
}
