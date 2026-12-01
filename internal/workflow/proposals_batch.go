package workflow

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// BatchApprovalPlan is how a batch approval goes through a set of proposal IDs.
type BatchApprovalPlan struct {
	// Order is every ID given, each upstream proposal before the proposals in the set that
	// depend on it, otherwise in the order given.
	Order []string
	// SecretSlots maps an ID of the account's proposal that declares secret slots to how many.
	// Those are approved one at a time, where the human can fill the slots.
	SecretSlots map[string]int
}

// PlanBatchApproval orders ids (UUIDs of the account's proposals; any other ID keeps its place
// and is refused when decided) so that a proposal another one in the set waits on comes first.
func (e *Engine) PlanBatchApproval(ctx context.Context, account int64, ids []string) (BatchApprovalPlan, error) {
	plan := BatchApprovalPlan{SecretSlots: map[string]int{}}
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if uuidRe.MatchString(id) {
			valid = append(valid, id)
		}
	}
	rows, err := e.p.Query(ctx, `SELECT id::text, jsonb_array_length(secret_slots) FROM workflow_proposals
		WHERE account_id = $1 AND id = ANY($2::uuid[]) AND jsonb_array_length(secret_slots) > 0`, account, valid)
	if err != nil {
		return plan, err
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return plan, err
		}
		plan.SecretSlots[id] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return plan, err
	}

	rows, err = e.p.Query(ctx, `SELECT proposal_id::text, depends_on_proposal_id::text FROM workflow_proposal_dependencies
		WHERE account_id = $1 AND proposal_id = ANY($2::uuid[]) AND depends_on_proposal_id = ANY($2::uuid[])
		ORDER BY id`, account, valid)
	if err != nil {
		return plan, err
	}
	edges, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var edge [2]string
		err := r.Scan(&edge[0], &edge[1])
		return edge, err
	})
	if err != nil {
		return plan, err
	}
	waitsOn := map[string][]string{}
	for _, ed := range edges {
		waitsOn[ed[0]] = append(waitsOn[ed[0]], ed[1])
	}

	// Depth-first, in the order given: each proposal's upstreams in the set go out before it.
	// Proposals never form a cycle (the engine refuses one); a visit in progress is skipped.
	state := map[string]int{} // 1 visiting, 2 placed
	var visit func(id string)
	visit = func(id string) {
		if state[id] != 0 {
			return
		}
		state[id] = 1
		for _, up := range waitsOn[id] {
			visit(up)
		}
		state[id] = 2
		plan.Order = append(plan.Order, id)
	}
	for _, id := range ids {
		visit(id)
	}
	return plan, nil
}
