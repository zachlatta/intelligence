package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// evidenceOf wants the server to answer name about sha with want, "" for a question it leaves to the host.
func evidenceOf(t *testing.T, e *Engine, a trainAuthority, sha, name, want string) {
	t.Helper()
	var s trainSample
	var mine bool
	if err := pgx.BeginFunc(t.Context(), e.p, func(tx pgx.Tx) error {
		var err error
		s, mine, err = e.serverEvidence(t.Context(), tx, a, sha, name)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if mine != (want != "") || s.Result != want {
		t.Errorf("%s: %q (the server's: %t), want %q", name, s.Result, mine, want)
	}
	if mine && (s.Head != sha || s.At.IsZero()) {
		t.Errorf("%s: %+v is not about %s", name, s, sha)
	}
}

func TestServerEvidenceSetup(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	tip := s.built().Train.Tip
	evidenceOf(t, s.e, s.a, tip, "setup", "pass")
	evidenceOf(t, s.e, s.a, strings.Repeat("c", 40), "setup", "unknown")
	for _, name := range []string{"ci:checks", "health:app", "smoke:a:true", "post:smoke", "other"} {
		evidenceOf(t, s.e, s.a, tip, name, "")
	}
	other := s.a
	other.host.Rules.Suite = "another suite"
	evidenceOf(t, s.e, other, tip, "setup", "fail")
	local := s.a
	local.signer = nil
	evidenceOf(t, s.e, local, tip, "setup", "")
	s.exec(`UPDATE repo_land_requests SET handover=jsonb_set(handover,'{Item,patch}','[]') WHERE run_id=$1`, s.first)
	evidenceOf(t, s.e, s.a, tip, "setup", "unknown")
	s.exec(`UPDATE repo_land_requests SET handover=jsonb_set(handover,'{Item,patch}',jsonb_build_array('id '||$2::text)) WHERE run_id=$1`, s.first, runner.EnvironmentFile)
	evidenceOf(t, s.e, s.a, tip, "setup", "fail")
}

func TestServerEvidenceGates(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.a.signer = &fleet.TrainSigner{Target: runner.TrainTarget{Account: 1, Repo: g.k.repo, Host: "builder"}}
	g.exec(`UPDATE workflow_versions SET definition='{"steps":[{"id":"build","kind":"step"},{"id":"check","kind":"gate"},{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}'`)
	v1, v2 := g.add("first", "one", "a"), g.add("container", "two", "b")
	g.exec("UPDATE workflow_runs SET step=3")
	e := g.engine()
	other := strings.Repeat("c", 40)
	want := func(id, sha, result string) {
		t.Helper()
		evidenceOf(t, e, g.a, sha, "gate:"+id+":check", result)
	}
	// move is one of v1's moves, from a clean checkout at head, "" when it brought none.
	move := func(kind string, from, to int, head string) {
		t.Helper()
		g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),$2,$3,$4,'')", v1, kind, from, to)
		m := Move{Move: kind}
		if head != "" {
			m.Change = &SignoffChange{Head: head}
		}
		if err := pgx.BeginFunc(t.Context(), e.p, func(tx pgx.Tx) error {
			r, err := scanRun(tx.QueryRow(t.Context(), runSelect+"WHERE r.id=$1", v1))
			if err != nil {
				return err
			}
			r.Step = from
			return e.recordGateHead(t.Context(), tx, r, m)
		}); err != nil {
			t.Fatal(err)
		}
	}

	signed := g.heads[v1]
	want(v1, signed, "fail") // it only entered the gate
	move("next", 1, 2, signed)
	want(v1, signed, "pass")
	want(v1, other, "fail")
	evidenceOf(t, e, g.a, signed, "gate:"+v1+":build", "fail")
	evidenceOf(t, e, g.a, signed, "gate:"+v1+":none", "fail")
	move("back", 2, 0, signed)
	want(v1, signed, "fail")
	move("next", 0, 1, signed)
	move("skip", 1, 2, signed)
	want(v1, signed, "fail")
	move("back", 2, 1, "")
	move("next", 1, 2, other) // the gate passed another commit, and the first sign-off after it has signed
	want(v1, signed, "fail")
	want(v1, other, "pass")
	move("back", 2, 1, "")
	move("next", 1, 2, "") // a CLI that does not say, or a checkout with uncommitted work
	want(v1, signed, "fail")
	move("back", 2, 1, "")
	move("next", 1, 2, signed)
	want(v1, signed, "pass")

	sha := g.heads[v2]
	want(v2, sha, "fail")
	review := func(sha, result string) {
		t.Helper()
		g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,agent_id) VALUES(1,$1,1,$2,'review','review',$3,'checker')`, v2, sha, result)
	}
	review(other, "pass")
	want(v2, sha, "fail")
	review(sha, "pass")
	want(v2, sha, "fail") // no checks ran there
	command := g.one(`INSERT INTO commands(host,kind,args,status,created_at,expires_at) VALUES('builder',$1,jsonb_build_object('runId',$2::text,'sha',$3::text),'sent',now(),now()+interval '1 hour') RETURNING id::text`,
		hostclient.RunContainerGateKind, v2, sha)
	want(v2, sha, "waiting")
	g.exec("UPDATE commands SET status='succeeded',finished_at=now() WHERE id=$1", command)
	g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,command_id) VALUES(1,$1,1,$2,'check','test','pass',$3)`, v2, sha, command)
	want(v2, sha, "pass")
	review(sha, "fail")
	want(v2, sha, "fail")
}

func TestServerEvidenceBot(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	tip := s.built().Train.Tip
	s.exec(`INSERT INTO bots(account_id,slug,name,provider,model,bg_provider,bg_model) VALUES(1,'helper','The Helper','claude','m','claude','m'),(1,'other','Other','claude','m','claude','m')`)
	s.exec(`INSERT INTO bot_threads(account_id,bot_id,is_default) SELECT 1,id,true FROM bots`)
	turn := func(bot, status, at string) {
		t.Helper()
		s.exec(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,started_at,finished_at)
 SELECT 1,b.id,h.id,'message',$2::text,'builder',now()+$3::text::interval,CASE WHEN $2::text IN ('succeeded','failed') THEN now() END FROM bots b JOIN bot_threads h ON h.bot_id=b.id WHERE b.slug=$1`, bot, status, at)
	}
	want := func(result string) {
		t.Helper()
		for _, name := range []string{"bot:helper", "bot:The Helper"} {
			evidenceOf(t, s.e, s.a, tip, name, result)
		}
	}
	turn("helper", "succeeded", "-1 hour")
	want("waiting") // the release is not seen in deployment yet
	evidenceOf(t, s.e, s.a, tip, "bot:any", "waiting")
	s.exec("UPDATE repo_merge_trains SET healthy_at=now()-interval '30 minutes'")
	want("waiting")
	evidenceOf(t, s.e, s.a, tip, "bot:any", "waiting")
	turn("helper", "failed", "-2 minutes")
	want("waiting")
	evidenceOf(t, s.e, s.a, tip, "bot:any", "waiting")
	turn("other", "succeeded", "-1 minute")
	want("waiting") // another bot's
	evidenceOf(t, s.e, s.a, tip, "bot:any", "pass")
	turn("helper", "running", "-1 minute")
	want("pass")
	evidenceOf(t, s.e, s.a, tip, "bot:", "waiting")
	evidenceOf(t, s.e, s.a, tip, "bot:nobody", "waiting")
}

// reviewed brings s to a release that is ready but for the second reviews of both its changes.
func (s *signedRig) reviewed() (train, tip string) {
	s.t.Helper()
	b := s.built()
	s.exec("UPDATE repo_merge_train_items SET needs_second_review=true,review_why='the base branch changed the same file.'")
	s.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(jsonb_set(release_build,'{Train,items,0,secondReview}','true'),'{Train,items,1,secondReview}','true')`)
	s.tested(b, false)
	for range 3 {
		s.pass()
	}
	if got := s.one("SELECT release_phase||': '||why FROM repo_merge_trains"); got != "ready: waiting for second review" {
		s.t.Fatalf("the release is %s", got)
	}
	return s.one("SELECT id::text FROM repo_merge_trains"), b.Train.Tip
}

func (s *signedRig) as(agent string, agents ...runner.RunAgent) context.Context {
	return WithRunnerReport(WithCallerAgentID(s.t.Context(), agent), RunnerReport{Agents: agents, HasAgents: len(agents) > 0})
}

const found = "what it found"

// review is the answer to the request that run's change has in the release now.
func (s *signedRig) review(run, train, verdict string) runner.ReviewVerdict {
	s.t.Helper()
	return runner.ReviewVerdict{Run: run, Train: train, Verdict: verdict, Summary: found,
		Request: s.one("SELECT coalesce(review_request::text,'') FROM repo_merge_train_items WHERE run_id=$1 AND train_id=$2", run, train)}
}

func (s *signedRig) refuses(ctx context.Context, v runner.ReviewVerdict, why string) {
	s.t.Helper()
	_, err := s.e.RecordTrainReview(ctx, "builder", v)
	var refusal *Refusal
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), why) {
		s.t.Errorf("got %v, want a refusal with %q", err, why)
	}
}

func (s *signedRig) records(ctx context.Context, v runner.ReviewVerdict) {
	s.t.Helper()
	if _, err := s.e.RecordTrainReview(ctx, "builder", v); err != nil {
		s.t.Fatal(err)
	}
}

// shown is ctx for agent of a V2 run whose host shows it giving v, with fresh started for the request.
func (s *signedRig) shown(agent string, v runner.ReviewVerdict, fresh []string, roster ...runner.RunAgent) context.Context {
	return WithRunnerReport(WithCallerAgentID(s.t.Context(), agent), RunnerReport{Agents: roster, HasAgents: len(roster) > 0, Review: runner.ProveReview(agent, v, fresh...)})
}

// builders are the agents of the first change's run from before its release: its orchestrator, and one that
// worked, whose clock is ahead.
func (s *signedRig) builders() {
	s.t.Helper()
	s.exec("INSERT INTO workspaces(host,id,name) VALUES('builder','w','w') ON CONFLICT DO NOTHING")
	s.exec(`INSERT INTO agents(host,id,workspace_id,status,parent_id,created_at) VALUES
 ('builder','operator','w','idle','',now()-interval '2 days'),('builder','old','w','idle','operator',now()+interval '1 day')`)
}

// started are agents from after the request, on a clock that is behind: one that a builder started, a fresh
// checker, one that this started, one from nowhere, and one that its host was late to report, with its child.
func (s *signedRig) started() {
	s.t.Helper()
	s.exec(`INSERT INTO agents(host,id,workspace_id,status,parent_id,created_at) VALUES
 ('builder','child','w','idle','old',now()-interval '3 days'),('builder','fresh','w','running','operator',now()-interval '3 days'),
 ('builder','nested','w','running','fresh',NULL),('builder','stray','w','idle','',now()),
 ('builder','late','w','idle','operator',now()),('builder','aside','w','idle','late',now())`)
}

// tells puts item at the end of agent's timeline, as its host sends it.
func (s *signedRig) tells(agent string, item map[string]any) {
	s.t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		s.t.Fatal(err)
	}
	s.exec("INSERT INTO transcripts(host,agent_id,epoch,synced_at) VALUES('builder',$1,'e',now()) ON CONFLICT DO NOTHING", agent)
	s.exec(`INSERT INTO transcript_entries(host,agent_id,seq_start,seq_end,item) SELECT 'builder',$1::text,n,n,$2::text::jsonb
 FROM (SELECT coalesce(max(seq_end),0)+1 AS n FROM transcript_entries WHERE host='builder' AND agent_id=$1::text) x`, agent, string(b))
}

func (s *signedRig) asked(agent, text string) {
	s.t.Helper()
	s.tells(agent, map[string]any{"type": "user_message", "text": text})
}

func (s *signedRig) calls(agent, command string) {
	s.t.Helper()
	s.tells(agent, map[string]any{"type": "tool_call", "name": "Bash", "status": "running", "detail": map[string]any{"type": "shell", "command": command}})
}

func reviewCommand(v runner.ReviewVerdict) string {
	return "intelligence workflow review --run " + v.Run + " --train " + v.Train + " --request " + v.Request + " " + v.Verdict + " --summary '" + v.Summary + "'"
}

func TestSecondReview(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.builders()
	train, tip := s.reviewed()
	pass, other := s.review(s.first, train, "pass"), s.review(s.second, train, "pass")
	for _, v := range []runner.ReviewVerdict{pass, other} {
		for range 2 {
			s.pass() // it is asked once, however often the queue looks
		}
		s.wantTold(v.Run, 0, "second review", "the base branch changed the same file", s.heads[v.Run], "workflow review --run "+v.Run+" --train "+train+" --request "+v.Request)
	}
	if pass.Request == other.Request {
		t.Fatal("two changes have one request")
	}
	evidenceOf(t, s.e, s.a, tip, "review:"+s.first, "pending")

	s.started()
	s.refuses(s.as("operator"), pass, "The orchestrator")
	s.refuses(s.as(""), pass, "PASEO_AGENT_ID")
	s.refuses(s.as("old"), pass, "no fresh agent")
	s.refuses(s.as("child"), pass, "does not show") // and once it does:
	s.asked("child", reviewCommand(pass))
	s.refuses(s.as("child"), pass, "started by old")
	s.asked("stray", reviewCommand(pass))
	s.refuses(s.as("stray"), pass, "cannot be traced")
	s.refuses(s.as("nobody"), pass, "cannot be traced")
	for _, c := range []struct {
		change func(*runner.ReviewVerdict)
		why    string
	}{
		{func(v *runner.ReviewVerdict) { v.Verdict = "perhaps" }, "pass or fail"},
		{func(v *runner.ReviewVerdict) { v.Summary = " " }, "--summary"},
		{func(v *runner.ReviewVerdict) { v.Train = "release" }, "id of the release"},
		{func(v *runner.ReviewVerdict) { v.Train = "" }, "id of the release"},
		{func(v *runner.ReviewVerdict) { v.Train = s.first }, "does not wait"},
		{func(v *runner.ReviewVerdict) { v.Request = "" }, "not the request"},
		{func(v *runner.ReviewVerdict) { v.Request = other.Request }, "not the request"},
	} {
		v := pass
		c.change(&v)
		s.refuses(s.as("fresh"), v, c.why)
	}

	// The host reported this agent only after the request, but its timeline is older: it was told of the
	// request later.
	s.asked("late", "Build the change.")
	s.asked("late", reviewCommand(pass))
	s.calls("late", reviewCommand(pass))
	s.refuses(s.as("late"), pass, "does not show")
	s.asked("aside", reviewCommand(pass))
	s.calls("aside", reviewCommand(pass))
	s.refuses(s.as("aside"), pass, "that late was started for this review")

	// The id is a claim: only the checker's own timeline shows that it gave this verdict, and with these words.
	s.refuses(s.as("fresh"), pass, "or not yet") // its host has not sent how it began
	s.asked("fresh", "Check this: "+reviewCommand(pass))
	s.calls("operator", reviewCommand(pass))
	s.refuses(s.as("fresh"), pass, "does not show this call")
	fail, stale, changed := pass, pass, pass
	fail.Verdict, stale.Request, changed.Summary = "fail", s.first, "something else"
	for _, v := range []runner.ReviewVerdict{fail, stale, changed, other} {
		s.calls("fresh", reviewCommand(v))
	}
	s.calls("fresh", "echo "+reviewCommand(pass))
	s.refuses(s.as("fresh"), pass, "does not show this call")
	s.refuses(s.shown("fresh", pass, []string{"fresh"}), pass, "does not show this call") // a header proves nothing for a V1 run
	if got := s.one("SELECT count(*)::text FROM repo_train_reviews"); got != "0" {
		t.Fatalf("%s refused reviews recorded", got)
	}

	// A V2 run's agents are those its host reports and those recorded at any step, also a later one that
	// the run went back from. between was started after the handover and before the request: no record has it.
	s.exec(`INSERT INTO workflow_run_step_agents(run_id,account_id,step,agent_id,parent_id,step_kind) VALUES
 ($1,1,0,'builder','operator','step'),($1,1,1,'again','operator','step'),($1,1,7,'later','operator','step')`, s.second)
	roster := []runner.RunAgent{{ID: "operator"}, {ID: "builder", Parent: "operator"}, {ID: "helper", Parent: "builder"},
		{ID: "again", Parent: "operator"}, {ID: "later", Parent: "operator"}, {ID: "after", Parent: "later"},
		{ID: "gone", Parent: "operator", Archived: true}, {ID: "between", Parent: "operator"}, {ID: "below", Parent: "between"},
		{ID: "checker", Parent: "operator"}, {ID: "nested", Parent: "checker"}}
	s.refuses(s.shown("checker", other, []string{"checker"}), other, "could not read this run's agents")
	s.refuses(s.shown("operator", other, nil, roster...), other, "The orchestrator")
	for _, agent := range []string{"builder", "again", "later"} {
		s.refuses(s.shown(agent, other, []string{agent}, roster...), other, "no fresh agent")
	}
	s.refuses(s.shown("helper", other, []string{"helper"}, roster...), other, "started by builder")
	s.refuses(s.shown("after", other, []string{"after"}, roster...), other, "started by later")
	s.refuses(s.shown("gone", other, []string{"gone"}, roster...), other, "archived")
	s.refuses(s.shown("elsewhere", other, []string{"elsewhere"}, roster...), other, "not an agent")
	s.refuses(s.shown("between", other, nil, roster...), other, "that between was started for this review")
	s.refuses(s.shown("below", other, []string{"below"}, roster...), other, "that between was started for this review")
	s.refuses(s.as("checker", roster...), other, "that checker was started for this review") // its host could not look
	byOther := WithRunnerReport(WithCallerAgentID(t.Context(), "nested"), RunnerReport{Agents: roster, HasAgents: true, Review: runner.ProveReview("checker", other, "nested", "checker")})
	s.refuses(byOther, other, "that nested was started for this review")
	stale, changed = other, other
	stale.Request, changed.Summary = pass.Request, "something else"
	for _, v := range []runner.ReviewVerdict{stale, changed} {
		s.refuses(s.shown("checker", v, []string{"checker"}, roster...), other, "does not show checker making this call")
	}

	s.asked("nested", reviewCommand(pass))
	s.calls("nested", reviewCommand(pass))
	s.records(s.as("nested"), pass)
	evidenceOf(t, s.e, s.a, tip, "review:"+s.first, "pass")
	evidenceOf(t, s.e, s.a, tip, "review:"+s.second, "pending")
	s.pass()
	if got := s.one("SELECT release_phase FROM repo_merge_trains"); got != "ready" {
		t.Fatalf("the release is %s with one review missing", got)
	}
	// A pass of what the release was before it was put together again is none of what it is now.
	old := strings.Repeat("c", 40)
	s.exec("INSERT INTO repo_train_reviews(train_id,run_id,account_id,tip,verdict,reviewer_id,at) VALUES($1,$2,1,$3,'pass','checker',now())", train, s.second, old)
	evidenceOf(t, s.e, s.a, tip, "review:"+s.second, "pending")
	evidenceOf(t, s.e, s.a, old, "review:"+s.second, "pending")
	s.pass()
	if got := s.one("SELECT release_phase FROM repo_merge_trains"); got != "ready" {
		t.Fatalf("the release is %s on a review of another commit", got)
	}
	s.records(s.shown("nested", other, []string{"nested", "checker"}, roster...), other)
	if got := s.one("SELECT run_id::text||tip||verdict||summary||reviewer_id FROM repo_train_reviews WHERE run_id=$1", s.first); got != s.first+tip+"pass"+found+"nested" {
		t.Fatalf("recorded %s", got)
	}
	if _, arg := s.next("push"); arg.TrainID != train {
		t.Fatal("another release is sent")
	}
}

func TestSecondReviewFails(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.builders()
	train, tip := s.reviewed()
	s.started()
	pass, fail := s.review(s.first, train, "pass"), s.review(s.first, train, "fail")
	s.asked("fresh", reviewCommand(pass))
	s.calls("fresh", reviewCommand(pass))
	s.records(s.as("fresh"), pass)
	s.calls("fresh", reviewCommand(fail))
	s.records(s.as("fresh"), fail) // a later failure takes the pass back
	s.refuses(s.as("fresh"), pass, "already failed")
	evidenceOf(t, s.e, s.a, tip, "review:"+s.first, "fail")
	s.pass()
	s.wantReviewFailed(train)
	s.refuses(s.as("fresh"), pass, "does not wait")
}

func (s *signedRig) wantReviewFailed(train string) {
	s.t.Helper()
	if s.one("SELECT status FROM repo_land_requests WHERE run_id=$1", s.first) != "review_needed" ||
		s.one("SELECT status FROM repo_land_requests WHERE run_id=$1", s.second) != landLanding ||
		s.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", train) != "restarted" {
		s.t.Fatal("the failed review did not take out its change alone")
	}
}

// TestSecondReviewWithdrawnBeforeThePush: a pass is taken back after the push's evidence was collected and
// before the push is allowed. It is not allowed.
func TestSecondReviewWithdrawnBeforeThePush(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.builders()
	train, _ := s.reviewed()
	s.started()
	pass, fail, other := s.review(s.first, train, "pass"), s.review(s.first, train, "fail"), s.review(s.second, train, "pass")
	s.asked("fresh", reviewCommand(pass))
	s.calls("fresh", reviewCommand(pass))
	s.records(s.as("fresh"), pass)
	s.records(s.shown("checker", other, []string{"checker"}, runner.RunAgent{ID: "operator"}, runner.RunAgent{ID: "checker", Parent: "operator"}), other)
	c, arg := s.next("push")

	hold, err := s.p.Begin(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.WithoutCancel(s.ctx)) }()
	if _, err := hold.Exec(s.ctx, "SELECT 1 FROM repo_queue_settings FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	claimed := make(chan error, 1)
	go func() {
		_, err := s.e.ClaimTrain(s.ctx, 1, "builder", c.ID, hostclient.TrainClaim{Digest: arg.Digest(), Lease: arg.Lease})
		claimed <- err
	}()
	for s.one("SELECT count(*)::text FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'") == "0" {
		select {
		case err := <-claimed:
			t.Fatalf("the claim did not wait: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	s.calls("fresh", reviewCommand(fail))
	s.records(s.as("fresh"), fail)
	if err := hold.Commit(s.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err == nil {
		t.Fatal("the push was allowed")
	}
	s.wantReviewFailed(train)
	if s.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
		t.Fatal("the release keeps its lease")
	}
}

// TestSecondReviewRequest: no verdict counts before its request, and a request that could not be sent is
// sent later, once.
func TestSecondReviewRequest(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.builders()
	train, _ := s.reviewed()
	stale := s.review(s.first, train, "pass")
	s.exec("UPDATE repo_merge_train_items SET review_asked_at=NULL,review_request=NULL,review_known_agents='{}' WHERE run_id=$1", s.first)
	s.asked("fresh", reviewCommand(stale))
	s.calls("fresh", reviewCommand(stale))
	s.refuses(s.as("fresh"), stale, "has not asked")
	const asked = "SELECT (review_asked_at IS NOT NULL)::text FROM repo_merge_train_items WHERE run_id=$1"
	for _, away := range []string{"orchestrator_id=''", "status='" + StartingOrchestrator + "'"} {
		s.exec("UPDATE workflow_runs SET "+away+" WHERE id=$1", s.first)
		if err := s.e.askTrainReviews(s.ctx, s.k); err != nil {
			t.Fatal(err)
		}
		if s.one(asked, s.first) != "false" || len(s.told(s.first)) != 1 {
			t.Fatalf("with %s the request counts as sent", away)
		}
		s.exec("UPDATE workflow_runs SET orchestrator_id='operator',status='running' WHERE id=$1", s.first)
	}
	errs := make(chan error, 3)
	for range cap(errs) {
		go func() { errs <- s.e.askTrainReviews(s.ctx, s.k) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	s.wantTold(s.first, 1, "second review")
	if s.one(asked, s.first) != "true" {
		t.Fatal("a sent request is not marked")
	}
	// What was started, and what was found, for the request before this one is not for this one, also when
	// the host reports that agent only now.
	s.started()
	s.refuses(s.as("fresh"), stale, "not the request")
	again := s.review(s.first, train, "pass")
	if again.Request == stale.Request {
		t.Fatal("asked twice with one id")
	}
	s.calls("fresh", reviewCommand(again))
	s.refuses(s.as("fresh"), again, "does not show")
}

// TestReleaseHealthySince: the time the release was first seen in deployment stays while it is there, and
// goes with it.
func TestReleaseHealthySince(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "a"))
	health := "waiting"
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "health:") {
			return sha, health
		}
		return sha, "pass"
	}
	const since = "SELECT coalesce(healthy_at::text,'') FROM repo_merge_trains"
	g.until("deploying")
	look := func(result string) string {
		t.Helper()
		health = result
		g.now = g.now.Add(10 * time.Second)
		g.tick()
		return g.one(since)
	}
	if got := look("waiting"); got != "" {
		t.Fatalf("healthy since %s", got)
	}
	first := look("pass")
	if first == "" || look("pass") != first || look("unknown") != first {
		t.Fatalf("the time did not stay: %q", first)
	}
	if got := look("waiting"); got != "" {
		t.Fatalf("another version runs, and the release is healthy since %s", got)
	}
	if again := look("pass"); again == "" || again == first {
		t.Fatalf("back since %q", again)
	}
}

// TestReleaseHealthySinceWithoutABranch: a rollback that is seen while the branch, or the release's commits,
// cannot be read still ends the time. A bot's turn on that other version does not count when the release is back.
func TestReleaseHealthySinceWithoutABranch(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"branch", "range"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "one", "a"))
			health := "waiting"
			g.probe = func(sha, name string) (string, string) {
				if strings.HasPrefix(name, "health:") {
					return sha, health
				}
				return sha, "pass"
			}
			g.until("deploying")
			tip := g.tip()
			look := func(result string) string {
				t.Helper()
				health = result
				g.now = g.now.Add(10 * time.Second)
				g.tick()
				return g.one("SELECT coalesce(healthy_at::text,'') FROM repo_merge_trains")
			}
			first := look("pass")
			if first == "" {
				t.Fatal("never healthy")
			}
			hide := func(away bool) {
				t.Helper()
				if missing == "branch" {
					g.git(g.a.host.Remote, "config", "receive.denyDeletes", map[bool]string{true: "false", false: "true"}[away])
					return
				}
				at, to := ".git", ".away"
				if !away {
					at, to = to, at
				}
				repos, err := filepath.Glob(filepath.Join(g.a.host.Dir, "*"+at))
				if err != nil || len(repos) == 0 {
					t.Fatal("no copy of the repository", err)
				}
				for _, repo := range repos {
					if err := os.Rename(repo, strings.TrimSuffix(repo, at)+to); err != nil {
						t.Fatal(err)
					}
				}
			}
			hide(true)
			if got := look("pass"); got != first {
				t.Fatalf("healthy since %q, want %s", got, first)
			}
			if got := look("waiting"); got != "" {
				t.Fatalf("another version runs, and the release is healthy since %s", got)
			}
			g.exec(`INSERT INTO bots(account_id,slug,name,provider,model,bg_provider,bg_model) VALUES(1,'helper','Helper','claude','m','claude','m')`)
			g.exec(`INSERT INTO bot_threads(account_id,bot_id,is_default) SELECT 1,id,true FROM bots`)
			turn := func() {
				t.Helper()
				g.exec(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,started_at,finished_at)
 SELECT 1,b.id,h.id,'message','succeeded','builder',$1,$1 FROM bots b JOIN bot_threads h ON h.bot_id=b.id`, g.now.Add(time.Second))
			}
			turn()
			hide(false)
			if got := look("pass"); got == "" || got == first {
				t.Fatalf("back since %q", got)
			}
			want := func(result string) {
				t.Helper()
				for _, bot := range []string{"helper", "any"} {
					var got string
					if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
						var err error
						got, err = botEvidence(t.Context(), tx, g.k, bot, tip)
						return err
					}); err != nil || got != result {
						t.Fatalf("bot:%s is %q, want %q: %v", bot, got, result, err)
					}
				}
			}
			want("waiting")
			turn()
			want("pass")
		})
	}
}

// TestReleaseWatchNeedsNewAnswers: a watch does not end on what its host saw before it could see no more:
// CI that stopped answering, or a post check that does not come back.
func TestReleaseWatchNeedsNewAnswers(t *testing.T) {
	t.Parallel()
	for _, lost := range []string{"", "ci", "post"} {
		t.Run("lost "+lost, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			var down atomic.Bool
			ci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				head := strings.Split(r.URL.Path, "/")[5]
				_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []map[string]string{
					{"name": "checks", "head_sha": head, "status": "completed", "conclusion": "success"}}})
			}))
			t.Cleanup(ci.Close)
			var live atomic.Value
			live.Store("")
			app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tip, _ := live.Load().(string)
				_, _ = w.Write([]byte(tip))
			}))
			t.Cleanup(app.Close)
			var clock atomic.Int64
			clock.Store(g.now.UnixNano())
			now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
			dir := t.TempDir()
			check := hostclient.ReleaseChecks(hostclient.ReleaseCheckOptions{Repo: "github.com/acme/app", API: ci.URL, Now: now, Lifetime: t.Context(),
				Health: map[string]string{"app": app.URL}, Commands: map[string]string{"smoke": "test ! -e slow || sleep 30"},
				Checkout: func(context.Context, string) (string, func(), error) { return dir, nil, nil }})
			g.a.observe = func(ctx context.Context, sha, name string) trainSample {
				if strings.HasPrefix(name, "bot:") {
					return trainSample{Head: sha, Result: "pass", At: now()}
				}
				v, err := check(ctx, sha, name)
				if err != nil {
					return trainSample{Result: "unknown", At: now()}
				}
				return trainSample{Head: v.Head, Result: v.Result, At: now()} // as a signed answer is timed
			}
			g.hand(g.add("first", "one", "a"))
			g.until("deploying")
			live.Store(g.tip())
			phase := func() string { return g.one("SELECT release_phase FROM repo_merge_trains") }
			for end := time.Now().Add(20 * time.Second); phase() != "watching"; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("never watched: %s", g.one("SELECT why FROM repo_merge_trains"))
				}
				g.tick()
			}
			switch lost {
			case "ci":
				down.Store(true)
			case "post":
				putReleaseFile(t, dir, "slow", "")
			}
			for range 8 {
				g.now = g.now.Add(time.Minute)
				clock.Store(g.now.UnixNano())
				g.tick()
				time.Sleep(50 * time.Millisecond) // a check that runs beside may end
			}
			if got := phase(); (got == "closed") != (lost == "") {
				t.Fatalf("the release is %s: %s", got, g.one("SELECT why FROM repo_merge_trains"))
			}
		})
	}
}

func TestCLINextSaysACleanHead(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	home := boxHome(t, s.URL)
	work, _, _, _ := siblingRepos(t)
	head := siblingGit(t, work, "rev-parse", "HEAD")
	next := func(dir string) *SignoffChange {
		t.Helper()
		if code, _, errb := runCLIIn(t, home, dir, "next", "--run", "r1"); code != 0 {
			t.Fatal(errb)
		}
		return (*moves)[len(*moves)-1].Change
	}
	if c := next(work); c == nil || c.Head != head {
		t.Fatalf("next says %+v, want %s", c, head)
	}
	putReleaseFile(t, work, "uncommitted", "x")
	if c := next(work); c != nil {
		t.Fatalf("next says %s with uncommitted work", c.Head)
	}
	if c := next(t.TempDir()); c != nil {
		t.Fatalf("next says %s outside a checkout", c.Head)
	}
}

// TestSignedTrainWaitsForTheTestLine: a test or a triage that never got its turn on its host is asked
// again, with all its time and however often, and counts for nothing.
func TestSignedTrainWaitsForTheTestLine(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	busy := func(op, phase string, times int) {
		t.Helper()
		var last fleet.Command
		for range times {
			c, arg := s.next(op)
			if c.ID == last.ID || arg.Attempt != 1 {
				t.Fatal("the same command again, or another attempt")
			}
			if left := c.ExpiresAt.Sub(s.e.Now()); left < 5*time.Hour-time.Minute {
				t.Fatalf("the command has %s left", left)
			}
			last = c
			s.reply(c, arg, hostclient.TrainResult{Failure: "line"})
			if got := s.one("SELECT release_phase||': '||why||coalesce(command_id::text,'') FROM repo_merge_trains"); got != phase+": waiting for this host's test line" {
				t.Fatalf("the release is %s", got)
			}
			count := "SELECT count(*)::text FROM commands WHERE args->>'op'=$1"
			before := s.one(count, op)
			s.pass()
			if s.one(count, op) != before {
				t.Fatal("the host was asked again at once")
			}
			s.elapsed.Add(int64(lineWait + time.Second))
			s.running()
		}
		if got := s.one("SELECT max(release_tries)::text||'/'||(SELECT count(*) FROM repo_merge_train_steps WHERE kind IN ('time_limit','no_verdict')) FROM repo_land_requests"); got != "0/0" {
			t.Fatalf("tries counted: %s", got)
		}
	}
	b := s.built()
	busy("test", "testing", maxTrainRetries+1)
	s.tested(b, true)
	busy("triage", "triage", 2)
	s.next("triage")
}

func TestCLITrainReview(t *testing.T) {
	t.Parallel()
	const run, train, request = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	for _, args := range [][]string{
		{"review", "--run", run, "--train", train, "--request", request, "pass", "--summary", "Good."},
		{"review", "pass", "--train", train, "--summary", "Good.", "--request=" + request, "--run", run},
	} {
		m, got, _, err := parseCLI(args, nil)
		if err != nil || got != run || m.TrainID != train || m.Request != request || m.Train || m.Verdict != "pass" || m.Summary != "Good." {
			t.Errorf("%v: %+v %q %v", args, m, got, err)
		}
	}
	for _, args := range [][]string{
		{"review", "--run", run, "--train", "pass"},
		{"review", "--run", run, "--train", "release", "--request", request, "pass"},
		{"review", "--run", run, "--train", train, "--request", request},
		{"review", "--run", run, "--train", train, "pass"},
		{"review", "--run", run, "--request", request, "pass"},
		{"review", "--run", run, "--train", train, "--request", "", "pass"},
		{"review", "--run", run, "--train", "", "pass"},
		{"review", "--run", run, "--train=", "pass"},
		{"land", "--run", run, "--train", train},
	} {
		if _, _, _, err := parseCLI(args, nil); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

// A signed release asks its host nothing that the server knows by itself.
func TestServerEvidenceIsNotAsked(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.tested(s.built(), false)
	s.next("push")
	if got := s.one("SELECT coalesce(string_agg(DISTINCT args->'inspect'->>'check',','),'') FROM commands WHERE args->'inspect'->>'kind'='check'"); got != "" {
		t.Fatalf("the host was asked %s", got)
	}
}
