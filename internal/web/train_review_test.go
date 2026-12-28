package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestTrainReviewCaller: over HTTP, the agent a request names is only a claim. A V2 run's second review
// counts when the run's host attests that very agent.
func TestTrainReviewCaller(t *testing.T) {
	t.Parallel()
	g := newTakeoverRig(t)
	ctx := workflow.WithRunnerReport(workflow.WithCallerAgentID(t.Context(), "operator"), workflow.RunnerReport{Head: g.hosts["host-3"].heads[g.run], HasDelivery: true})
	if _, err := g.wf.MoveRun(ctx, "host-3", g.run, workflow.Move{Move: "land", Train: true}); err != nil {
		t.Fatal(err)
	}
	const request = "33333333-2222-4333-8444-555555555555"
	sha, tip := g.hosts["host-3"].heads[g.run], strings.Repeat("d", 40)
	train := g.one(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,base_sha,tip_sha,created_at)
		VALUES($1,$2,'land','releasing','host-1','ready','shared',$3,$4,now()) RETURNING id::text`, g.target.Account, queueRepo, g.base, tip)
	g.exec(`INSERT INTO repo_merge_train_items(train_id,account_id,run_id,place,sha,base_sha,tip_sha,commits,needs_second_review,review_asked_at,review_request)
		VALUES($1,$2,$3,1,$4,$5,$6,1,true,now(),$7)`, train, g.target.Account, g.run, sha, g.base, tip, request)
	g.exec("UPDATE repo_land_requests SET train_id=$1 WHERE run_id=$2", train, g.run)
	roster := runner.EncodeRunAgentsAll([]runner.RunAgent{{ID: "operator"}, {ID: "checker", Parent: "operator"}})
	key := keyOf(t, g.h, "host-3")
	given := runner.ReviewVerdict{Run: g.run, Train: train, Request: request, Verdict: "pass", Summary: "fine"}
	other := given
	other.Summary = "not so fine"
	review := func(claims string, proof *runner.ReviewProof) int {
		t.Helper()
		headers := map[string]string{workflow.AgentHeader: claims, runner.AgentsAllHeader: roster}
		if proof != nil {
			headers[runner.ReviewHeader] = proof.Encode()
		}
		return callAPI(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/moves", key,
			`{"move":"review","trainId":"`+train+`","request":"`+request+`","verdict":"pass","summary":"fine"}`, headers).Code
	}
	for name, c := range map[string]struct {
		claims string
		proof  *runner.ReviewProof
		code   int
	}{
		"no proof":               {"checker", nil, http.StatusConflict},
		"another agent's":        {"checker", runner.ProveReview("operator", given, "operator"), http.StatusConflict},
		"not started for it":     {"checker", runner.ProveReview("checker", given), http.StatusConflict},
		"of other words":         {"checker", runner.ProveReview("checker", other, "checker"), http.StatusForbidden},
		"the orchestrator's own": {"operator", runner.ProveReview("operator", given, "operator"), http.StatusForbidden},
		"claimed by another":     {"operator", runner.ProveReview("checker", given, "checker"), http.StatusForbidden},
	} {
		if code := review(c.claims, c.proof); code != c.code {
			t.Errorf("%s: %d, want %d", name, code, c.code)
		}
	}
	if got := g.one("SELECT count(*)::text FROM repo_train_reviews"); got != "0" {
		t.Fatalf("%s reviews from a claim", got)
	}
	if code := review("checker", runner.ProveReview("checker", given, "checker")); code != http.StatusOK {
		t.Fatalf("the attested checker: %d", code)
	}
	if got := g.one("SELECT reviewer_id||verdict||tip FROM repo_train_reviews"); got != "checkerpass"+tip {
		t.Fatalf("recorded %s", got)
	}
}
