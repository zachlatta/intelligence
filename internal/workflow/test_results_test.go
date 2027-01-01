package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/runner"
)

// testResults reads workflow_test_attempts one row a named test, or a check or attempt without any. A
// merge train's row is each of its V2 members' at the time.
const testResults = `(SELECT coalesce(a.run_id, i.run_id) AS run_id, coalesce(a.step, i.step) AS step, a.source, a.attempt, a.train_id,
	c ->> 'try' AS try_no, c ->> 'verdict' AS check_result, t ->> 'key' AS test_key, coalesce(t ->> 'result', c ->> 'state', 'missing') AS result
	FROM workflow_test_attempts a LEFT JOIN repo_land_requests i ON i.id = ANY(a.train_requests)
	LEFT JOIN LATERAL jsonb_array_elements(a.checks) c ON true LEFT JOIN LATERAL jsonb_array_elements(c -> 'tests') t ON true) r`

func TestLandTestResultsRetry(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	run, sha, _, _ := r.addV2Run("worker-a", nil, "")
	q := landRequest{RunID: run, Step: 5, Command: "11111111-1111-4111-8111-111111111111", Sha: sha}
	var l runner.LandResult
	key := strings.Repeat("a", 64)
	if err := json.Unmarshal([]byte(`{"earlier":[{"try":1,"check":"suite","verdict":"fail","state":"complete","tests":[{"key":"`+key+`","result":"fail"}]}],"checks":[{"name":"suite","result":"pass","tests":{"state":"complete","tests":[{"key":"`+key+`","result":"pass"}]}}]}`), &l); err != nil {
		t.Fatal(err)
	}
	l.Attempts, l.Protocol, l.Sha = 2, runner.LandProtocol, sha
	ctx := t.Context()
	if err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		for range 2 {
			saveLandTests(ctx, tx, r.k.account, q, &l)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT string_agg(try_no||':'||result,',' ORDER BY try_no) FROM `+testResults+` WHERE source='land' AND run_id=$1 AND step=5 AND test_key=$2`, run, key); got != "1:fail,2:pass" {
		t.Fatal(got)
	}
	// When the base moves on every try, even the last offer is discarded.
	exhausted := l
	exhausted.Outcome, exhausted.Checks = runner.LandPushFailed, nil
	last := l.Earlier[0]
	last.Try = 2
	exhausted.Earlier = append(exhausted.Earlier, last)
	q.Command = "33333333-3333-4333-8333-333333333333"
	if err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		saveLandTests(ctx, tx, r.k.account, q, &exhausted)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT string_agg(try_no||':'||result,',' ORDER BY try_no) FROM `+testResults+` WHERE attempt=$1`, q.Command); got != "1:fail,2:fail" {
		t.Fatal(got)
	}
	// An older producer can report the try count but only the last check.
	q.Command = "22222222-2222-4222-8222-222222222222"
	l.Earlier = nil
	if err := pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		saveLandTests(ctx, tx, r.k.account, q, &l)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT string_agg(try_no||':'||result,',' ORDER BY try_no) FROM `+testResults+` WHERE attempt=$1`, q.Command); got != "1:missing,2:pass" {
		t.Fatal(got)
	}
}

func TestLandTestResultsUncountedReplay(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	pass := runner.GateOutcome{Name: "suite", Result: runner.GatePass}
	g.answerBent(runner.LandResult{Outcome: runner.LandNotRun, Earlier: runner.CheckHistory{pass.Evidence(1)}}, false,
		func(l *runner.LandResult) { l.Receipt.Replayed = true })
	g.want(landUncertain, true)
	if got := g.one("SELECT attempts::text FROM repo_land_requests WHERE run_id=$1", g.run); got != "0" {
		t.Fatal("invented try count", got)
	}
	if got := g.one("SELECT string_agg(coalesce(try_no::text,'?')||':'||result,',') FROM "+testResults+" WHERE attempt=$1", g.command); got != "?:missing" {
		t.Fatal("uncounted replay", got)
	}
}

func TestContainerTrainTestResultsMixedRuntimes(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	direct := g.signedV1()
	g.around(direct)
	g.goes(direct)
	g.landedV1(direct)
	if got := g.one("SELECT count(*)::text FROM repo_land_requests WHERE run_id=$1 AND command_id IS NULL AND status='landed'", direct); got != "1" {
		t.Fatal("no direct push", got)
	}
	v2, first := g.release()
	v1 := g.signedV1()
	g.queues(v1)
	g.finish(first, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	train := g.train(v2)
	if train == "" || train != g.train(v1) {
		t.Fatal("expected a mixed train")
	}
	var args runner.ContainerTrainArgs
	if err := g.p.QueryRow(t.Context(), "SELECT args FROM commands WHERE id=(SELECT command_id FROM repo_merge_trains WHERE id=$1)", train).Scan(&args); err != nil {
		t.Fatal(err)
	}
	var items []runner.ContainerTrainItemResult
	for _, it := range args.Items {
		items = append(items, runner.ContainerTrainItemResult{RunID: it.RunID, RequestID: it.RequestID, HeadSHA: it.HeadSHA, Status: "applied"})
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Items: items,
		Checks: []runner.GateOutcome{{Name: "suite", Result: runner.GatePass}}})
	if got := g.one("SELECT count(*)::text FROM "+testResults+" WHERE run_id IN ($1,$2)", v1, direct); got != "0" {
		t.Error("attributed V2 tests to a V1 run", got)
	}
	if got := g.one("SELECT count(*)::text FROM "+testResults+" WHERE run_id=$1 AND train_id=$2 AND step=2 AND check_result='pass'", v2, train); got != "1" {
		t.Error("missing V2 member", got)
	}
	if got := g.one("SELECT cardinality(train_requests)::text FROM workflow_test_attempts WHERE train_id=$1", train); got != "1" {
		t.Error("stored a V1 train member", got)
	}
}

func TestContainerTrainTestResultsSurviveRequeue(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	first, second, deferred := r.queueChange(), r.queueChange(), r.queueChange()
	r.reconcile()
	train := r.one("SELECT train_id::text FROM repo_land_requests WHERE run_id=$1", first)
	var args runner.ContainerTrainArgs
	if err := r.p.QueryRow(t.Context(), "SELECT args FROM commands WHERE id=(SELECT command_id FROM repo_merge_trains WHERE id=$1)", train).Scan(&args); err != nil {
		t.Fatal(err)
	}
	if len(args.Items) != 3 {
		t.Fatal(len(args.Items))
	}
	var items []runner.ContainerTrainItemResult
	for _, it := range args.Items {
		status := "applied"
		if it.RunID == deferred {
			status = "queued"
		}
		items = append(items, runner.ContainerTrainItemResult{RunID: it.RunID, RequestID: it.RequestID, Status: status, HeadSHA: it.HeadSHA})
	}
	result := runner.ContainerTrainResult{Items: items, Outcome: runner.TrainOutcomeBaseMoved, Checks: []runner.GateOutcome{{Name: "suite", Run: "private-value", Result: runner.GatePass}}}
	cmd := r.finishCommand(train, 2, result)
	for range 2 {
		if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.one("SELECT count(*)::text FROM "+testResults+" WHERE run_id=$1 AND attempt=$2", deferred, cmd); got != "0" {
		t.Fatal("attributed a test to a deferred change", got)
	}
	for _, run := range []string{first, second} {
		if got := r.one("SELECT count(*)::text FROM "+testResults+" WHERE run_id=$1 AND step=2 AND source='train' AND attempt=$2 AND check_result='pass' AND result='missing'", run, cmd); got != "1" {
			t.Fatal("train evidence", got)
		}
	}
	if got := r.one("SELECT count(*)::text FROM workflow_test_attempts WHERE train_id=$1", train); got != "1" {
		t.Fatal("duplicate train result", got)
	}
}
