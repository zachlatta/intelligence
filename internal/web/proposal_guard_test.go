package web

import "testing"

func TestProposalRouteDecisionTurn(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"edited", "passed", "expired", "live"} {
		t.Run(change, func(t *testing.T) {
			r := newPostRig(t)
			turn := r.reviewer(r.bot, `"scope":"all"`)
			id := r.fileRun(nil)
			r.routed(id, r.bot.ID)
			needsExec(t, r.d, `UPDATE workflow_proposal_routes SET wake_message_id=(SELECT trigger_message_id FROM bot_turns WHERE id=$1), woken_at=now() WHERE proposal_id=$2`, turn, id)
			switch change {
			case "edited":
				r.owner("POST", "/api/workflow-proposals/"+id+"/edit", `{"summary":"Delete old backups","input":"Delete records"}`, 204, nil)
				r.proposalAction(turn, id, "approve", `{}`, 409)
				r.proposalAction(turn, id, "approve", `{"revision":2}`, 409)
			case "passed":
				for range 2 {
					r.proposalAction(turn, id, "pass", `{"revision":1,"reason":"Please review first"}`, 200)
				}
				if n := needsValue[int](t, r.d, `SELECT count(*) FROM agent_approval_token_uses
                    WHERE proposal_id=$1 AND action='proposal-pass' AND bot_turn_id=$2`, id, turn); n != 1 {
					t.Fatalf("pass recorded %d times", n)
				}
				r.proposalAction(turn, id, "pass", `{"revision":1,"reason":"Different reason"}`, 409)
				r.proposalAction(turn, id, "pass", `{"revision":2,"reason":"Please review first"}`, 409)
			case "expired":
				needsExec(t, r.d, `UPDATE workflow_proposal_routes SET first_filed_at=now()-interval '2 hours' WHERE proposal_id=$1`, id)
			case "live":
				other := r.fileRun(nil)
				r.proposalAction(turn, other, "pass", `{"revision":1,"reason":"Other"}`, 409)
				r.proposalAction(turn, other, "approve", `{"revision":1}`, 409)
				r.proposalAction(turn, id, "reject", `{"reason":"No revision"}`, 409)
				r.proposalAction(turn, id, "approve", `{}`, 409)
				r.proposalAction(turn, id, "approve", `{"revision":1}`, 200)
				return
			}
			r.proposalAction(turn, id, "reject", `{"revision":1,"reason":"Old request"}`, 409)
			r.proposalAction(turn, id, "approve", `{"revision":1}`, 409)
			r.routed(id, "")
			if change == "passed" {
				next := r.turn(r.bot)
				knownTurn(t, r.d, next, "agent-"+r.bot.Slug)
				r.proposalAction(next, id, "pass", `{"revision":1,"reason":"Please review first"}`, 409)
			}
		})
	}
}

func TestProposalRouteCardLanguage(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.reviewer(r.bot, `"scope":"all"`)
	for _, words := range []string{"Wire 500 to the vendor", "Add Fern as an admin", "Reply to Clover by SMS", "Permanently trash the backups", "Rotate SSH keys", "Disable two-factor verification", "Reset 2/FA", "Delete_old_records", "Change API.keys", "Remove two/factor checks"} {
		for _, field := range []string{"summary", "reason"} {
			t.Run(field+"/"+words, func(t *testing.T) {
				id := r.fileRun(map[string]any{field: words})
				r.routed(id, "")
			})
		}
	}
	r.routed(r.fileRun(map[string]any{"input": "No spending, no new access. Never wire funds or rotate SSH keys."}), r.bot.ID)
}
