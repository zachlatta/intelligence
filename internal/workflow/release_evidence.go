package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Evidence the server has itself. A release host is asked only for what its own disk, the forge or the
// deployment shows; what a run's records say is never taken from a host.

// answerTrain answers from the server's own tables what it can of questions, and takes those out: no
// host is asked them.
func (e *Engine) answerTrain(ctx context.Context, a trainAuthority, v *trainEvidence, questions map[string]trainQuestion) error {
	if a.signer == nil {
		return nil // an in-process fixture answers everything itself
	}
	return pgx.BeginTxFunc(ctx, e.p, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		for key, q := range questions {
			if q.arg.Kind != "check" {
				continue
			}
			s, mine, err := e.serverEvidence(ctx, tx, a, q.arg.Head, q.arg.Check)
			if err != nil {
				return err
			}
			if !mine {
				continue
			}
			v.answers[key] = s
			if v.oldest.IsZero() || s.At.Before(v.oldest) {
				v.oldest = s.At
			}
			delete(questions, key)
		}
		return nil
	})
}

// serverEvidence is the answer to the question name about commit sha, when it is the server's to give.
func (e *Engine) serverEvidence(ctx context.Context, tx pgx.Tx, a trainAuthority, sha, name string) (s trainSample, mine bool, err error) {
	if a.signer == nil {
		return s, false, nil
	}
	k := queueRepo{a.signer.Target.Account, a.signer.Target.Repo}
	kind, rest, _ := strings.Cut(name, ":")
	s = trainSample{Head: sha, At: e.Now()}
	if !commitRe.MatchString(sha) {
		s.Head, s.Result = "", "unknown"
		switch kind {
		case "setup", "gate", "review", "bot":
			return s, true, nil
		}
		return trainSample{}, false, nil
	}
	switch kind {
	case "setup":
		s.Result, err = setupEvidence(ctx, tx, k, a, sha)
	case "gate":
		run, step, _ := strings.Cut(rest, ":")
		s.Result, err = gateEvidence(ctx, tx, k, run, step, sha)
	case "review":
		s.Result, err = reviewEvidence(ctx, tx, k, rest, sha)
	case "bot":
		s.Result, err = botEvidence(ctx, tx, k, rest, sha)
	default:
		return trainSample{}, false, nil
	}
	return s, true, err
}

// setupEvidence says the release at tip was built under the rules in force, and that none of its changes
// touches the environment's setup, which only an ordinary land may change. The release host looked at the
// assembled files as it built it; this looks at the signed lists of the same changes.
func setupEvidence(ctx context.Context, tx pgx.Tx, k queueRepo, a trainAuthority, tip string) (string, error) {
	var id string
	var b runner.TrainBuild
	err := tx.QueryRow(ctx, `SELECT id::text,release_build FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND host=$3
 AND tip_sha=$4 AND state='releasing' AND release_build IS NOT NULL ORDER BY created_at DESC,id LIMIT 1`,
		k.account, k.repo, a.host.Name, tip).Scan(&id, &b)
	if errors.Is(err, pgx.ErrNoRows) {
		return "unknown", nil
	}
	if err != nil {
		return "", err
	}
	if b.Train.Tip != tip || b.Host != a.host.Name || len(b.Train.Items) == 0 ||
		runner.TrainDigest(b.Rules) != runner.TrainDigest(a.host.Rules) {
		return "fail", nil
	}
	rows, err := tx.Query(ctx, `SELECT handover FROM repo_land_requests WHERE train_id=$1 AND account_id=$2 AND handover IS NOT NULL`, id, k.account)
	if err != nil {
		return "", err
	}
	saved, err := pgx.CollectRows(rows, pgx.RowTo[handover])
	if err != nil {
		return "", err
	}
	listed := map[string]bool{}
	for _, h := range saved {
		listed[h.Item.RunID+h.Item.Sha] = len(h.Item.Patch) > 0
		for _, entry := range h.Item.Patch {
			if _, path, _ := strings.Cut(entry, " "); path == runner.EnvironmentFile {
				return "fail", nil
			}
		}
	}
	for _, it := range b.Train.Items {
		if !listed[it.RunID+it.Sha] {
			return "unknown", nil
		}
	}
	return "pass", nil
}

// gateEvidence says the run's gate step passed, for a release of its signed commit sha. A V2 run has the checks
// and the verdict recorded for that very commit. A V1 run left the gate forward, and was not back at it or before
// it since: an ordinary landing asks no more of it. Later steps add small commits and a rebase, and the sign-off,
// which the landing compares with, is for what came of them.
func gateEvidence(ctx context.Context, tx pgx.Tx, k queueRepo, runID, step, sha string) (string, error) {
	if !uuidRe.MatchString(runID) {
		return "fail", nil
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND r.account_id=$2", runID, k.account))
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return "fail", nil
	}
	if err != nil {
		return "", err
	}
	at := r.Def.Index(step)
	if at < 0 || at >= r.Step || r.Def.Steps[at].Kind != KindGate {
		return "fail", nil
	}
	var passed bool
	if r.Runtime != RuntimeContainer {
		err := tx.QueryRow(ctx, `SELECT x.kind IN ('next','skip') AND x.to_step>$2
 FROM workflow_run_events x WHERE x.run_id=$1 AND x.to_step IS NOT NULL AND (x.step=$2 OR x.to_step<=$2)
 ORDER BY x.id DESC LIMIT 1`, r.ID, at).Scan(&passed)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		return verdictOf(passed), nil
	}
	err = tx.QueryRow(ctx, `SELECT result='pass' FROM gate_attestations WHERE run_id=$1 AND step=$2 AND sha=$3 AND kind='review'
 ORDER BY id DESC LIMIT 1`, r.ID, at, sha).Scan(&passed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if !passed {
		return "fail", nil
	}
	g, err := latestGateRun(ctx, tx, r.ID, sha)
	if err != nil {
		return "", err
	}
	if g != nil && !g.finished() {
		return "waiting", nil
	}
	return verdictOf(g != nil && g.passed()), nil
}

// recordGateHead keeps the commit a V1 run's checkout was at, with nothing uncommitted, as the run passed the
// gate step it leaves with m.
func (e *Engine) recordGateHead(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	if m.Move != "next" || r.Runtime == RuntimeContainer || r.Step < 0 || r.Def.Steps[r.Step].Kind != KindGate || m.Change == nil || !commitRe.MatchString(m.Change.Head) {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO workflow_run_gate_heads(event_id,run_id,account_id,step,sha)
 SELECT max(id),$1::uuid,$2::bigint,$3::integer,$4::text FROM workflow_run_events WHERE run_id=$1::uuid AND kind='next' AND step=$3::integer`, r.ID, r.Account, r.Step, m.Change.Head)
	return err
}

// reviewMove records a second review of a release, or a gate's review.
func (e *Engine) reviewMove(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if m.TrainID != "" || m.Request != "" {
		return e.recordTrainReview(ctx, tx, r, m)
	}
	return e.review(ctx, tx, r, m)
}

// leftStep records the move m that takes r to its next step: the event with its text, the commit a V1 gate
// passed, and staleReviewed, when set, after them, so that a back from the gate finds it (sibling_lands.go).
func (e *Engine) leftStep(ctx context.Context, tx pgx.Tx, r run, m Move, text, staleReviewed string) error {
	if err := e.event(ctx, tx, r, m.Move, ptr(r.Step), ptr(r.Step+1), text); err != nil {
		return err
	}
	if err := e.recordGateHead(ctx, tx, r, m); err != nil || staleReviewed == "" {
		return err
	}
	return e.event(ctx, tx, r, "base_check", ptr(r.Step+1), nil, staleReviewed)
}

func verdictOf(passed bool) string {
	if passed {
		return "pass"
	}
	return "fail"
}

func reviewEvidence(ctx context.Context, tx pgx.Tx, k queueRepo, runID, tip string) (string, error) {
	if !uuidRe.MatchString(runID) {
		return "unknown", nil
	}
	var verdict string
	err := tx.QueryRow(ctx, `SELECT v.verdict FROM repo_train_reviews v JOIN repo_merge_trains t ON t.id=v.train_id AND t.tip_sha=v.tip
 WHERE t.account_id=$1 AND t.repo=$2 AND t.state='releasing' AND v.run_id=$3 AND v.tip=$4 ORDER BY v.at DESC LIMIT 1`,
		k.account, k.repo, runID, tip).Scan(&verdict)
	if errors.Is(err, pgx.ErrNoRows) {
		return "pending", nil
	}
	return verdict, err
}

// botEvidence says a turn of the bot (by its slug or name, or of whichever bot for "any": the release's
// rules are public, and need not name one) began after the release was first seen healthy in deployment,
// and got to run. Before that the old version starts turns. A turn that failed proves nothing either way:
// its model may have been away.
func botEvidence(ctx context.Context, tx pgx.Tx, k queueRepo, bot, tip string) (string, error) {
	var ran bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM bot_turns t JOIN bots b ON b.id=t.bot_id
 WHERE t.account_id=$1 AND b.account_id=$1 AND $2<>'' AND ($2='any' OR b.slug=$2 OR b.name=$2) AND t.status IN ('running','succeeded')
 AND t.started_at>(SELECT max(m.healthy_at) FROM repo_merge_trains m WHERE m.account_id=$1 AND m.repo=$3 AND m.tip_sha=$4 AND m.state='releasing'))`,
		k.account, bot, k.repo, tip).Scan(&ran); err != nil {
		return "", err
	}
	if ran {
		return "pass", nil
	}
	return "waiting", nil
}

// noteHealth keeps since when t's commit is known to run in deployment. Another version there, as after a
// rollback, or none that is healthy ends that; an observation that is missing does not.
func (t releaseTrain) noteHealth(ctx context.Context, tx pgx.Tx, v trainSample, now time.Time) error {
	if v.Head != t.Build.Train.Tip || v.Result == "" || v.Result == "unknown" {
		return nil
	}
	_, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET healthy_at=CASE WHEN $2 THEN coalesce(healthy_at,$3::timestamptz) END WHERE id=$1", t.ID, v.Result == "pass", now)
	return err
}

// noteLiveTrainsFor bounds for how long after its push a container train's deployment is waited for.
const noteLiveTrainsFor = 6 * time.Hour

// NoteLiveTrains records since when a container train's commit runs, healthy, in deployment. Such a train
// closes at its push, so the release service does not watch it. For the server's own repository this server
// is the proof: it leads, so it is up with its database, and its version is the train's last commit or one
// that landed after it. A repository deployed elsewhere keeps no time.
func (e *Engine) NoteLiveTrains(ctx context.Context) error {
	if !commitRe.MatchString(e.Version) {
		return nil
	}
	now := e.Now()
	_, err := e.p.Exec(ctx, `UPDATE repo_merge_trains t SET healthy_at=$2::timestamptz
 WHERE t.runtime='container' AND t.release_phase='closed' AND t.healthy_at IS NULL AND t.ended_at>$3::timestamptz AND t.release_build->'Rules'->>'Health'=$4
 AND (t.tip_sha=$1 OR EXISTS(SELECT 1 FROM repo_land_requests q WHERE q.account_id=t.account_id AND q.repo=t.repo AND q.landed_sha=$1
  AND q.status='landed' AND q.finished_at>t.ended_at))`, e.Version, now, now.Add(-noteLiveTrainsFor), runner.SelfDeployURL)
	return err
}

// reviewsStand reads each needed second review of t again, with its members' rows locked. A review locks
// its run's row too, so none can change between this and the end of tx: a pass taken back after the
// evidence was collected stops the push.
func (e *Engine) reviewsStand(ctx context.Context, tx pgx.Tx, a trainAuthority, t releaseTrain) (bool, error) {
	if a.signer == nil {
		return true, nil
	}
	for _, it := range t.Build.Train.Items {
		if !it.SecondReview {
			continue
		}
		var verdict string
		err := tx.QueryRow(ctx, "SELECT verdict FROM repo_train_reviews WHERE train_id=$1 AND run_id=$2 AND tip=$3", t.ID, it.RunID, t.Build.Train.Tip).Scan(&verdict)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if verdict == runner.GatePass {
			continue
		}
		if verdict == runner.GateFail {
			if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests SET status='review_needed',detail=$3,finished_at=$4
 WHERE train_id=$1 AND run_id=$2 AND status='landing'`, t.ID, it.RunID, strings.TrimSpace("Second review found a problem. "+it.ReviewWhy), e.Now()); err != nil {
				return false, err
			}
		}
		return false, t.abort(ctx, tx, "second review withdrawn or missing", true, e.Now())
	}
	return true, nil
}

// askTrainReviews tells the orchestrator of each change that needs a second review, once for each
// assembly, to start a fresh checker. The mark is saved with the message, so a restart repeats neither.
func (e *Engine) askTrainReviews(ctx context.Context, k queueRepo) error {
	rows, err := e.p.Query(ctx, `SELECT t.id::text,i.run_id::text,q.step,i.sha,t.base_sha,t.tip_sha,i.review_why,
  coalesce((SELECT string_agg(o.run_id::text||' at '||o.sha,', ' ORDER BY o.place) FROM repo_merge_train_items o WHERE o.train_id=t.id AND o.run_id<>i.run_id),'')
 FROM repo_merge_trains t JOIN repo_merge_train_items i ON i.train_id=t.id
 JOIN repo_land_requests q ON q.train_id=t.id AND q.run_id=i.run_id AND q.status='landing' AND q.handover IS NOT NULL
 WHERE t.account_id=$1 AND t.repo=$2 AND t.state='releasing' AND t.release_phase='ready' AND i.needs_second_review AND i.review_asked_at IS NULL
 ORDER BY i.place`, k.account, k.repo)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reviewDue])
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range all {
		errs = append(errs, e.askTrainReview(ctx, k, d))
	}
	return errors.Join(errs...)
}

type reviewDue struct {
	Train, Run                string
	Step                      int
	Sha, Base, Tip, Why, Rest string
}

func (d reviewDue) text(request string) string {
	why, beside := "", ""
	if d.Why != "" {
		why = ": " + strings.TrimSuffix(strings.TrimSpace(d.Why), ".")
	}
	if d.Rest != "" {
		beside = " The release also has the changes of these runs: " + d.Rest + "."
	}
	return fmt.Sprintf("Your change passed the checks of its release %s, and it needs a second review before that goes out%s. The sign-off stays.\n\n"+
		"Start a fresh checker: a new sub-agent of yours, whose first message has this request's id, %s. It fetches origin, and reviews this run's signed change (%s) as it goes on top of the base branch's %s, "+
		"with what the base branch changed under it.%s Nothing is pushed yet, so origin does not have the assembled commit. "+
		"The checker records its verdict itself, with this command in its first message: intelligence workflow review --run %s --train %s --request %s pass|fail --summary '<what it found>'. "+
		"It writes the ids and the summary out in the command, not in a variable or a file: Intelligence looks for that very call in its timeline, and for the request's id where the timeline begins. "+
		"No agent that is there already can record it, nor can you. Then end your turn: the release waits for the verdict, and a message will say when your change lands or is out.",
		shortSha(d.Tip), why, request, d.Sha, d.Base, beside, d.Run, d.Train, request)
}

// askTrainReview queues d's request for its run's orchestrator, and marks it in the same transaction. With
// nobody to tell now it marks nothing, and a later pass tries again. The mark also has a new id, which
// only what comes after this request can know, and the agents that the server knows of now.
func (e *Engine) askTrainReview(ctx context.Context, k queueRepo, d reviewDue) error {
	const what = "Second review needed"
	ctx = withServiceMove(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, k.account, d.Run)
		if err != nil {
			return err
		}
		if r.Step != d.Step || r.Orchestrator == "" {
			return nil
		}
		var request string
		err = tx.QueryRow(ctx, `UPDATE repo_merge_train_items SET review_asked_at=$3,review_request=gen_random_uuid(),review_known_agents=ARRAY(
  SELECT id FROM agents WHERE host=$5 UNION SELECT agent_id FROM workflow_run_agents WHERE run_id=$2 AND host=$5)
 WHERE train_id=$1 AND run_id=$2 AND review_asked_at IS NULL
 AND EXISTS(SELECT 1 FROM repo_merge_trains t WHERE t.id=$1 AND t.state='releasing' AND t.release_phase='ready' AND t.tip_sha=$4) RETURNING review_request::text`,
			d.Train, d.Run, e.Now(), d.Tip, r.Host).Scan(&request)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // another pass asked, or the release went on
		}
		if err != nil {
			return err
		}
		text := d.text(request)
		var paused bool
		if err := tx.QueryRow(ctx, "SELECT paused_at IS NOT NULL FROM workflow_runs WHERE id=$1", r.ID).Scan(&paused); err != nil {
			return err
		}
		if paused || !serviceCanTell(r) {
			return e.MessageTx(withLandNotice(ctx), tx, k.account, r.ID, what, text)
		}
		if err := e.wakeForService(ctx, tx, &r, "Resumed: its release needs a second review."); err != nil {
			return err
		}
		return e.sendInput(ctx, tx, r, "message", what, text, nil)
	})
	var refused *Refusal
	if errors.As(err, &refused) {
		return nil // it is starting, moving or over: the mark went back with the message
	}
	return err
}

// RecordTrainReview records v, given by the caller: its agent id and, for a V2 run, its host's report in ctx.
func (e *Engine) RecordTrainReview(ctx context.Context, host string, v runner.ReviewVerdict) (string, error) {
	if !uuidRe.MatchString(v.Train) {
		return "", bad("--train takes the id of the release, as the message that asked for the review has it.")
	}
	return e.MoveRun(ctx, host, v.Run, Move{Move: "review", TrainID: v.Train, Request: v.Request, Verdict: v.Verdict, Summary: v.Summary})
}

func (e *Engine) recordTrainReview(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	verdict, summary := strings.TrimSpace(m.Verdict), strings.TrimSpace(m.Summary)
	if !uuidRe.MatchString(m.TrainID) {
		return "", bad("--train takes the id of the release, as the message that asked for the review has it.")
	}
	if verdict != runner.GatePass && verdict != runner.GateFail {
		return "", bad("review needs a verdict: pass or fail.")
	}
	if summary == "" {
		return "", bad("a second review needs --summary: the run sees what it found.")
	}
	// From ready on, a release keeps its commit until it lands or ends: the verdict is on what was reviewed.
	var tip string
	var needed bool
	var request string
	var known []string
	err := tx.QueryRow(ctx, `SELECT t.tip_sha,i.needs_second_review,coalesce(i.review_request::text,''),i.review_known_agents FROM repo_merge_trains t JOIN repo_merge_train_items i ON i.train_id=t.id AND i.run_id=$2
 JOIN repo_land_requests q ON q.train_id=t.id AND q.run_id=$2 AND q.status='landing'
 WHERE t.id=$1 AND t.account_id=$3 AND t.state='releasing' AND t.release_phase IN ('ready','reserved')`, m.TrainID, r.ID, r.Account).Scan(&tip, &needed, &request, &known)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", conflict("Release %s does not wait for a review of this run's change: it was sent, rebuilt or is over. Report that, and record nothing.", m.TrainID)
	}
	if err != nil {
		return "", err
	}
	if !needed {
		return "", conflict("This run's change needs no second review in release %s.", m.TrainID)
	}
	if request == "" {
		return "", conflict("Release %s has not asked for this review yet: its request comes as a message to the run's orchestrator, which then starts a fresh checker.", m.TrainID)
	}
	if m.Request != request {
		return "", conflict("That is not the request this review answers: take --request from the message that asked for it.")
	}
	reviewer, v := callerAgentIDFrom(ctx), runner.ReviewVerdict{Run: r.ID, Train: m.TrainID, Request: request, Verdict: verdict, Summary: summary}
	if err := trainReviewer(ctx, tx, r, reviewer, request, known); err != nil {
		return "", err
	}
	if err := reviewerCalled(ctx, tx, r, reviewer, v); err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO repo_train_reviews(train_id,run_id,account_id,tip,verdict,summary,reviewer_id,at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT (train_id,run_id,tip) DO UPDATE SET verdict=EXCLUDED.verdict,summary=EXCLUDED.summary,reviewer_id=EXCLUDED.reviewer_id,at=EXCLUDED.at
 WHERE repo_train_reviews.verdict='pass'`, m.TrainID, r.ID, r.Account, tip, verdict, summary, reviewer, e.Now())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", conflict("A review of this change at %s already failed, and that stands: a fix needs a new release.", shortSha(tip))
	}
	if err := e.event(ctx, tx, r, "review", ptr(r.Step), nil, strings.TrimSpace(fmt.Sprintf("Second review for the release %s by %s: %s. %s", shortSha(tip), reviewer, verdict, summary))); err != nil {
		return "", err
	}
	return fmt.Sprintf("Second review recorded for the release %s: %s. It counts for this commit only. Report your verdict to the orchestrator, then end your turn.", shortSha(tip), verdict), nil
}

type trainAgent struct {
	parent string
	worked bool // it was there before the request
	fresh  bool // its timeline shows that it was started for the request
}

// trainReviewer refuses a reviewer that is not fresh: the orchestrator, an agent that worked on the run or
// that the server knew of as the review was asked for, one such an agent started, and one that cannot be
// traced to the orchestrator by agents that were each shown to be started for this request.
func trainReviewer(ctx context.Context, tx pgx.Tx, r run, reviewer, request string, known []string) error {
	switch reviewer {
	case "":
		return bad("review needs the reviewing agent's id (PASEO_AGENT_ID): run it as the reviewing agent.")
	case r.Orchestrator:
		return forbidden("The orchestrator ran the build, so it cannot review it: start a fresh sub-agent to review the change, and have it record its verdict.")
	}
	if r.Orchestrator == "" {
		return forbidden("This run has no recorded orchestrator, so a review's ancestry cannot be verified.")
	}
	var agents map[string]trainAgent
	var err error
	if r.Runtime == RuntimeContainer {
		agents, err = containerAgents(ctx, tx, r, reviewer)
	} else {
		agents, err = hostAgents(ctx, tx, r, reviewer, request, known)
	}
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for cur := reviewer; cur != r.Orchestrator; cur = agents[cur].parent {
		a, known := agents[cur]
		if !known || a.parent == "" || seen[cur] {
			return forbidden("%s cannot be traced to the run's orchestrator, so it cannot review the change: have the orchestrator start a fresh sub-agent. "+
				"If it did so just now, try again in a minute.", reviewer)
		}
		if a.worked && cur == reviewer {
			return forbidden("%s is no fresh agent: it was in this run before the review was asked for, so it cannot review the change: start a fresh sub-agent, and have it record its verdict.", reviewer)
		}
		if a.worked {
			return forbidden("%s was started by %s, which was in this run before the review was asked for, so it cannot review the change: have the orchestrator start a fresh sub-agent.", reviewer, cur)
		}
		if !a.fresh {
			return conflict("%s's timeline does not show, or not yet, that %s was started for this review: its first message must have the request's id, %s. "+
				"If it has, wait a few seconds and run the same command again; else have the orchestrator start a fresh sub-agent with it.", reviewer, cur, request)
		}
		seen[cur] = true
	}
	return nil
}

// containerAgents is a V2 run's agents: those its container has now, as the host read them, and those
// recorded at any step, at a gate's review, or as the run handed its change over. The number of the step
// says nothing: the run may have gone back since.
func containerAgents(ctx context.Context, tx pgx.Tx, r run, reviewer string) (map[string]trainAgent, error) {
	rep := runnerReportFrom(ctx)
	if !rep.HasAgents {
		return nil, conflict("Intelligence could not read this run's agents from its container. Record the review with " +
			"`intelligence workflow review` inside the run's container (through its agent socket), and try again.")
	}
	var fresh []string
	if rep.Review != nil && rep.Review.Agent == reviewer {
		fresh = rep.Review.Fresh
	}
	agents := map[string]trainAgent{}
	for _, a := range rep.Agents {
		if a.ID == reviewer && a.Archived {
			return nil, forbidden("%s is archived, so it cannot review the change: start a fresh sub-agent, and have it record its verdict.", reviewer)
		}
		agents[a.ID] = trainAgent{parent: a.Parent, fresh: slices.Contains(fresh, a.ID)}
	}
	if _, ok := agents[reviewer]; !ok {
		return nil, forbidden("%s is not an agent of this run's container, so it cannot review the change.", reviewer)
	}
	rows, err := tx.Query(ctx, `SELECT agent_id,max(parent_id) FROM (
  SELECT agent_id,parent_id FROM workflow_run_step_agents WHERE run_id=$1
  UNION ALL SELECT agent_id,'' FROM gate_attestations WHERE run_id=$1 AND kind='review') x GROUP BY agent_id`, r.ID)
	if err != nil {
		return nil, err
	}
	type recorded struct{ ID, Parent string }
	past, err := pgx.CollectRows(rows, pgx.RowToStructByPos[recorded])
	if err != nil {
		return nil, err
	}
	for _, p := range past {
		a, live := agents[p.ID]
		if !live {
			a.parent = p.Parent
		}
		a.worked = true
		agents[p.ID] = a
	}
	return agents, nil
}

// hostAgents is reviewer and what started it, on a V1 run's host, each with how its timeline begins. A host's
// report may come late, so an agent that the server did not know of (known) as it asked is no fresh one for
// that alone.
func hostAgents(ctx context.Context, tx pgx.Tx, r run, reviewer, request string, known []string) (map[string]trainAgent, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE up AS (
  SELECT id,parent_id FROM recorded_agents WHERE host=$1 AND id=$2
  UNION SELECT a.id,a.parent_id FROM up JOIN recorded_agents a ON a.host=$1 AND a.id=up.parent_id WHERE up.id<>$3)
 SELECT id,parent_id,id=ANY($4::text[]),(SELECT item FROM transcript_entries e WHERE e.host=$1 AND e.agent_id=up.id AND e.kind=ANY($5::text[])
  ORDER BY seq_start LIMIT 1) FROM up`, r.Host, reviewer, r.Orchestrator, known, runner.ReviewStarts)
	if err != nil {
		return nil, err
	}
	type recorded struct {
		ID, Parent string
		Known      bool
		First      []byte
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[recorded])
	if err != nil {
		return nil, err
	}
	agents := map[string]trainAgent{}
	for _, a := range found {
		agents[a.ID] = trainAgent{parent: a.Parent, worked: a.Known, fresh: len(a.First) > 0 && runner.StartedFor([]json.RawMessage{a.First}, request)}
	}
	return agents, nil
}

// reviewerCalled refuses a verdict that Paseo does not show reviewer itself giving, just as it came. For a V2
// run its host attests that from the container's daemon; for a V1 run the server has the agents' timelines,
// as their host sends them. Anyone with the host's key can claim an agent's id, but not make its calls.
func reviewerCalled(ctx context.Context, tx pgx.Tx, r run, reviewer string, v runner.ReviewVerdict) error {
	const how = "Have the checker itself run intelligence workflow review --run %s --train %s --request %s %s --summary '<what it found>', with the ids and the summary written out, not in variables or a file"
	if r.Runtime == RuntimeContainer {
		if !runnerReportFrom(ctx).Review.Shows(reviewer, v) {
			return forbidden("The run's Paseo daemon does not show %s making this call, so the review is not recorded. "+how+".", reviewer, v.Run, v.Train, v.Request, v.Verdict)
		}
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT item FROM transcript_entries WHERE host=$1 AND agent_id=$2 AND kind='tool_call'
 AND strpos(item::text,$3)>0 ORDER BY seq_start DESC LIMIT 50`, r.Host, reviewer, v.Request)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return err
	}
	for _, item := range items {
		if v.CalledBy(item) {
			return nil
		}
	}
	return conflict("Not recorded yet: %s's timeline, as its host sent it, does not show this call. "+how+
		"; if it just did, it takes a few seconds to arrive: run the same command again.", reviewer, v.Run, v.Train, v.Request, v.Verdict)
}

// lineWait is how long a release leaves a host whose test line did not move, before it asks again.
const lineWait = time.Minute

// waitForLine ends a step that never started, as its host's test line was busy all the time it waited.
// That says nothing about the changes: no try is counted, and the next command has a full time of its own.
func (t releaseTrain) waitForLine(ctx context.Context, tx pgx.Tx, now time.Time) error {
	if _, err := tx.Exec(ctx, "UPDATE repo_merge_trains SET command_id=NULL,release_epoch=NULL,release_until=$2 WHERE id=$1", t.ID, now.Add(lineWait)); err != nil {
		return err
	}
	return t.step(ctx, tx, t.Phase, "waiting for this host's test line", now)
}

// waitsForLine says t still leaves its host alone after waitForLine.
func (t releaseTrain) waitsForLine(now time.Time) bool {
	return t.Command == "" && t.Until != nil && now.Before(*t.Until)
}
