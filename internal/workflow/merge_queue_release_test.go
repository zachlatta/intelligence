package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
)

func TestMain(m *testing.M) { os.Exit(dbtest.RunWithTemplate(m)) }

type releaseRig struct {
	t            *testing.T
	p            *pgxpool.Pool
	now          time.Time
	k            queueRepo
	a            trainAuthority
	heads, files map[string]string
	wf, base     string
	more         int // files with long names that add puts in a change, besides its own
	probe        func(string, string) (string, string)
}

func (g *releaseRig) git(dir string, args ...string) string {
	g.t.Helper()
	c := exec.CommandContext(g.t.Context(), "git", args...)
	c.Dir = dir
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_TEMPLATE_DIR=" + gittest.Template(g.t), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file", "GIT_AUTHOR_NAME=Builder", "GIT_AUTHOR_EMAIL=builder@example.com", "GIT_COMMITTER_NAME=Builder", "GIT_COMMITTER_EMAIL=builder@example.com"}
	out, err := c.CombinedOutput()
	if err != nil {
		g.t.Fatalf("%v %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}
func (g *releaseRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.p.Exec(g.t.Context(), q, args...); err != nil {
		g.t.Fatal(q, err)
	}
}
func (g *releaseRig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.p.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatal(q, err)
	}
	return s
}
func (g *releaseRig) engine() *Engine {
	now := g.now
	e := NewEngine(g.p, func() time.Time { return now })
	e.Version = "current"
	e.trains = map[queueRepo]trainAuthority{g.k: g.a}
	e.SecretBox = releaseBox(g.t)
	return e
}

func releaseBox(t *testing.T) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

// confirm has the owner's confirmation of g's setup stand, as of its since, for the settings as they are.
func (g *releaseRig) confirm() {
	g.t.Helper()
	ctx, e := g.t.Context(), g.engine()
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		s, err := readLandSettings(ctx, tx, g.k)
		if err != nil {
			return err
		}
		return e.saveConfirmation(ctx, tx, g.k, landConfirmation{Account: g.k.account, Repo: g.k.repo, SessionID: "a session",
			ConfirmedAt: g.a.since.UTC(), Write: s.updatedAt, Binding: g.a.binding, Policy: g.a.policy})
	}); err != nil {
		g.t.Fatal(err)
	}
}
func putReleaseFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func releaseFixture(t *testing.T, suite string) *releaseRig {
	t.Helper()
	g := &releaseRig{t: t, p: dbtest.New(t).Owner, k: queueRepo{1, "example.com/group/app"}, now: time.Now().UTC(), heads: map[string]string{}, files: map[string]string{}}
	g.exec("INSERT INTO accounts (id,username,password_hash,role_name) VALUES (1,'owner','x','reader') ON CONFLICT DO NOTHING")
	g.exec(`INSERT INTO hosts (stream_id,name,client_version,last_seen,connected,projects) VALUES (gen_random_uuid(),'builder','current',now(),true,'[{"directory":"first","kind":"git","originUrl":"https://example.com/group/app"},{"directory":"second","kind":"git","originUrl":"https://example.com/group/app.git"}]')`)
	g.exec("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('builder',1,'synthetic',now())")
	g.wf = g.one(`INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES(1,'task',1,now(),now()) RETURNING id::text`)
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,1,1,'{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',now())`, g.wf)
	g.exec("INSERT INTO repo_queue_settings(account_id,repo,mode,file_mode) VALUES(1,$1,'land','land')", g.k.repo)
	h := runner.TrainHost{Dir: t.TempDir(), Remote: filepath.Join(t.TempDir(), "app.git"), Name: "builder", Rules: runner.ReleaseRules{Branch: "stable", Lane: "shared", Watch: "2m", MigrationOrder: "timestamp", Migrations: []string{"schema/"}, Schema: []string{"models/"}, Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "test -f file", Suite: suite, Docker: "test -f ./file", Compatibility: "test -r file", Health: "app", BotStart: "job", Post: []string{"smoke"}}, Bundle: func(_ context.Context, id string) (string, error) { return g.files[id], nil }}
	g.probe = func(sha, _ string) (string, string) { return sha, "pass" }
	g.a = trainAuthority{walled: true, binding: "a setup", policy: "its rules", sampling: new(trainSampling), workers: new(sync.WaitGroup), lifetime: t.Context(), observe: func(_ context.Context, sha, name string) trainSample {
		got, status := g.probe(sha, name)
		return trainSample{Head: got, Result: status, At: g.now}
	}, host: h, since: g.now.Add(-time.Minute), head: func(_ context.Context, id string) string { return g.heads[id] }, probe: func(_ context.Context, sha, name string) (string, string) { return g.probe(sha, name) }}
	seed := t.TempDir()
	g.git(seed, "init", "-qb", "stable")
	b, _ := json.Marshal(h.Rules)
	putReleaseFile(t, seed, runner.ReleaseFile, string(b))
	putReleaseFile(t, seed, runner.QueueFile, "mode land\n")
	putReleaseFile(t, seed, "file", "base")
	g.git(seed, "add", ".")
	g.git(seed, "commit", "-qm", "initial")
	g.git(seed, "clone", "-q", "--bare", seed, h.Remote)
	for _, key := range []string{"receive.denyDeletes", "receive.denyNonFastForwards"} {
		g.git(h.Remote, "config", key, "true")
	}
	g.base = g.tip()
	g.confirm()
	return g
}

func (g *releaseRig) tip() string { return g.git(g.a.host.Remote, "rev-parse", "HEAD") }
func (g *releaseRig) add(folder, name, body string) string {
	t := g.t
	t.Helper()
	dir := t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	putReleaseFile(t, dir, name, body)
	for i := range g.more {
		putReleaseFile(t, dir, longPath(name, i), body)
	}
	g.git(dir, "add", ".")
	g.git(dir, "commit", "-qm", "change")
	sha, base := g.git(dir, "rev-parse", "HEAD"), g.tip()
	b, err := runner.ChangeBundle(t.Context(), []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}, dir, base, sha, runner.MaxChangeBundle)
	if err != nil {
		t.Fatal(err)
	}
	runtime := RuntimePaseo
	if folder == "container" {
		runtime = RuntimeContainer
		folder = "https://" + g.k.repo
	}
	id := g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,created_at,updated_at,orchestrator_id)
 VALUES(1,$1,1,'builder','task','in','running',1,$2,$3,now(),now(),'operator') RETURNING id::text`, g.wf, folder, runtime)
	g.heads[id] = sha
	event := g.one(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'signoff_approved',0,'') RETURNING id::text`, id)
	patch, err := runner.PatchIDs(t.Context(), []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}, dir, base, sha)
	if err != nil {
		t.Fatal(err)
	}
	g.exec(`INSERT INTO signoff_changes(account_id, run_id, step, sha, base, created_at, approved_at, approved_event_id, patch)
		VALUES (1, $1, 0, $2, $3, now(), now(), $4::text::bigint, $5)`, id, sha, base, event, patch)
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'next',0,1,'')", id)
	sum := fmt.Sprintf("%x", sha256.Sum256(b))
	var bundle string
	if runtime == RuntimeContainer {
		bundle = g.one(`INSERT INTO run_artifacts(checkpoint_id,account_id,run_id,kind,reason,host,container_id,generation,head,base_commit,object_key,bytes,sha256,uploaded_at,expires_at)
 VALUES(gen_random_uuid(),1,$1,'bundle','next','builder','c',1,$2,$3,$4,$5,$6,now(),now()+interval '1 day') RETURNING id::text`, id, sha, base, "objects/"+id, len(b), sum)
	} else {
		bundle = g.one(`INSERT INTO repo_change_bundles(account_id,run_id,repo,host,head,base,object_key,size_bytes,sha256,created_at,upload_expires_at,uploaded_at,expires_at)
 VALUES(1,$1,$2,'builder',$3,$4,$5,$6,$7,now(),now(),now(),now()+interval '1 day') RETURNING id::text`, id, g.k.repo, sha, base, "objects/"+id, len(b), sum)
	}
	putReleaseFile(t, dir, "bundle", string(b))
	g.files[bundle] = filepath.Join(dir, "bundle")
	return id
}
func (g *releaseRig) ask(id string) error {
	caller := g.one("SELECT orchestrator_id FROM workflow_runs WHERE id=$1", id)
	ctx := WithRunnerReport(WithCallerAgentID(g.t.Context(), caller), RunnerReport{Head: g.heads[id], HasDelivery: true})
	_, err := g.engine().MoveRun(ctx, "builder", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}})
	return err
}
func (g *releaseRig) hand(id string) {
	g.t.Helper()
	if err := g.ask(id); err != nil {
		g.t.Fatal(err)
	}
}
func (g *releaseRig) tick() {
	g.t.Helper()
	if err := g.engine().ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	g.waitWorker()
}
func (g *releaseRig) until(phase string) {
	g.t.Helper()
	for range 12 {
		if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase=$1", phase) != "0" {
			return
		}
		g.tick()
	}
	g.t.Fatalf("no %s: %s / %s", phase, g.one("SELECT coalesce(string_agg(release_phase||why,','),'') FROM repo_merge_trains"), g.one("SELECT coalesce(string_agg(status||detail,','),'') FROM repo_land_requests"))
}

func TestTrainDeliberateHandover(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "a")
	g.tick()
	if g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
		t.Fatal("approval queued itself")
	}
	ctx := t.Context()
	if _, err := NewEngine(g.p, nil).MoveRun(WithCallerAgentID(ctx, "operator"), "builder", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}}); err == nil {
		t.Fatal("accepted while disabled")
	}
	if _, err := g.engine().MoveRun(WithCallerAgentID(ctx, "another"), "builder", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}}); err == nil {
		t.Fatal("another agent handed it over")
	}
	for _, set := range []string{"paused_at=now()", "status='stalled',paused_at=NULL", "status='canceled',finished_at=now()", "step=0"} {
		g.exec("UPDATE workflow_runs SET " + set)
		if err := g.ask(id); err == nil {
			t.Error("accepted", set)
		}
		g.exec("UPDATE workflow_runs SET status='running',paused_at=NULL,finished_at=NULL,step=1")
	}
	g.exec("UPDATE signoff_changes SET approved_at=now()-interval '1 day'")
	if err := g.ask(id); err == nil {
		t.Error("grandfathered manual approval")
	}
	g.exec("UPDATE signoff_changes SET approved_at=now(),hold_kind='lands',hold_state='released'")
	g.tick()
	if g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
		t.Fatal("hold release queued itself")
	}
	g.hand(id)
	g.until("ready")
	g.exec("UPDATE workflow_runs SET paused_at=now()")
	g.tick()
	g.tick()
	if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases") != "0" {
		t.Fatal("pause after tests did not block dispatch")
	}
}

func TestTrainMixedTwoFolders(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "test ! -f bad")
	var ids []string
	for i, name := range []string{"file", "bad", "file", "four", "five"} {
		id := g.add([]string{"first", "second", "container", "container", "first"}[i], name, fmt.Sprint(i))
		ids = append(ids, id)
		g.hand(id)
	}
	refused := g.listenForRefusals()
	g.until("ready")
	refused(map[string]expectedTrainRefusal{
		ids[2]: {"conflict", "conflict"},
		ids[1]: {"checks_failed", "suite"},
	})
	if g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
		t.Fatal("no full rerun")
	}
	g.until("watching")
	if g.tip() == g.base || g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing' AND landed_sha<>''") != "3" {
		t.Fatal("mixed train not delivered")
	}
	first := g.tip()
	g.hand(g.add("second", "six", "new"))
	g.until("ready")
	g.tick()
	if g.tip() != first {
		t.Fatal("pushed through watch")
	}
	g.watchTicks()
	g.until("closed")
	g.until("watching")
	if g.tip() == first || g.one("SELECT count(*)::text FROM repo_land_leases") != "2" {
		t.Fatal("second train did not follow exactly once")
	}
}

func TestTrainEligibilityBeforeReview(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"denied", "ended"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			first := g.add("first", "keep", "one")
			second := g.add("second", "omit", "two")
			g.hand(first)
			g.hand(second)
			g.until("ready")
			g.exec("UPDATE repo_merge_train_items SET needs_second_review=true WHERE run_id=$1", second)
			g.exec("UPDATE repo_merge_trains SET release_build=jsonb_set(release_build,'{Train,items,1,secondReview}','true')")
			g.probe = func(sha, name string) (string, string) {
				if name == "review:"+second {
					return sha, "pending"
				}
				return sha, "pass"
			}
			g.tick()
			if g.one("SELECT why FROM repo_merge_trains WHERE release_phase='ready'") != "waiting for second review" {
				t.Fatal("expected an outstanding review")
			}
			if cause == "denied" {
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", second)
			} else {
				g.exec("UPDATE workflow_runs SET status='canceled',finished_at=now() WHERE id=$1", second)
			}
			refused := g.listenForRefusals()
			g.tick()
			refused(map[string]expectedTrainRefusal{second: {landCanceled, cause}})
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases") != "0" {
				t.Fatal("reserved or sent the original train")
			}
			g.until("watching")
			g.watchTicks()
			if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", first) != landLanded ||
				g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "keep", "omit") != "keep" {
				t.Fatal("the surviving change did not land alone")
			}
			g.wantCompleteChecks(2)
		})
	}
}

func TestTrainMissingCheckout(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"assembling", "ready", "reserved"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			first := g.add("first", "one", "a")
			second := g.add("second", "two", "b")
			g.hand(first)
			g.hand(second)
			const saved = "SELECT id::text||handover::text FROM repo_land_requests WHERE run_id=$1"
			const waiting = `SELECT detail FROM repo_land_requests WHERE run_id=$1 AND status='landing'
 AND train_id IS NULL AND lease_id IS NULL AND finished_at IS NULL`
			const message = "Waiting for a clean checkout report."
			before := g.one(saved, second)
			sha := g.heads[second]
			checks := 2
			if phase == "assembling" {
				g.until("assembling")
				g.heads[second] = ""
				g.tick()
			} else {
				checks++
				g.until("ready")
				if phase == "reserved" {
					id := g.reserve()
					g.heads[second] = ""
					if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, id); err != nil {
						t.Fatal(err)
					}
				} else {
					g.heads[second] = ""
					g.tick()
				}
				if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
					t.Fatal("sent or retained the original reservation")
				}
			}
			if g.one(waiting, second) != message || g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", first) == message {
				t.Fatal("the checkout wait did not stay with its own request")
			}
			g.until("watching")
			g.watchTicks()
			if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", first) != landLanded ||
				g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "one", "two") != "one" {
				t.Fatal("the reported change did not land alone")
			}
			g.until("assembling")
			trains := g.one("SELECT count(*)::text FROM repo_merge_trains")
			for range 4 {
				g.tick()
			}
			if g.one("SELECT count(*)::text FROM repo_merge_trains") != trains ||
				g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='assembling'") != "1" {
				t.Fatal("restarted while waiting for a checkout")
			}
			if g.one(waiting, second) != message ||
				g.one("SELECT count(*)::text FROM workflow_run_events WHERE kind='land_refused'") != "0" {
				t.Fatal("missing checkout lost its place or caused a refusal")
			}
			g.heads[second] = sha
			g.until("watching")
			g.watchTicks()
			if g.one(saved, second) != before || g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landed'") != "2" ||
				g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "one", "two") != "one\ntwo" {
				t.Fatal("the original waiting request did not land when its report returned")
			}
			g.wantCompleteChecks(checks)
		})
	}
}

func TestTrainRechecks(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"denial", "withdrawn", "edit", "stalled", "owner", "removed", "stop", "host", "setup", "moved", "incomplete", "wrong tip", "wrong approval", "wrong lease"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			id := g.add("first", "one", "a")
			g.hand(id)
			g.until("ready")
			switch kind {
			case "owner":
				g.exec("UPDATE workflow_runs SET orchestrator_id='another'")
			case "removed":
				g.exec("INSERT INTO repo_queue_items(account_id,run_id,repo,removed_at,updated_at) VALUES(1,$1,$2,now(),now())", id, g.k.repo)
			case "denial":
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", id)
			case "withdrawn":
				g.exec("UPDATE signoff_changes SET hold_kind='lands',hold_state='withdrawn'")
			case "edit":
				g.heads[id] = g.base
			case "stalled":
				g.exec("UPDATE workflow_runs SET status='stalled',paused_at=NULL")
			case "stop":
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
			case "host":
				g.exec("UPDATE hosts SET client_version='old'")
			case "setup":
				g.probe = func(sha, _ string) (string, string) { return sha, "waiting" }
			case "wrong tip":
				g.exec("UPDATE repo_merge_trains SET tip_sha=base_sha")
			case "wrong approval":
				g.exec("UPDATE repo_merge_train_items SET sha=tip_sha,needs_second_review=true")
			case "wrong lease":
				g.exec("UPDATE repo_merge_trains SET release_lane='other'")
			case "incomplete":
				g.exec("UPDATE repo_merge_trains SET release_proof=NULL")
			case "moved":
				dir := t.TempDir()
				g.git(dir, "clone", "-q", g.a.host.Remote, ".")
				g.git(dir, "commit", "--allow-empty", "-qm", "other")
				g.git(dir, "push", "-q", "origin", "HEAD:stable")
				g.base = g.tip()
			}
			g.tick()
			g.tick()
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases") != "0" {
				t.Fatal("released stale train")
			}
		})
	}
}

func TestTrainStopAndRecovery(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"lost receipt", "watch failure", "stopped in flight", "red base", "rollback", "unknown", "shared lane", "lost checkout", "second review", "expired attempt", "stop and resume", "old cycle", "stale deploy", "competing dispatch"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			suite := "true"
			if kind == "red base" {
				suite = "false"
			}
			g := releaseFixture(t, suite)
			first := g.add("first", "one", "a")
			g.hand(first)
			if kind == "red base" {
				g.until("blocked")
				if g.tip() != g.base || g.one("SELECT stopped::text FROM repo_queue_settings") != "true" || g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
					t.Fatal("red on base was not rerun and stopped")
				}
				return
			}
			if kind == "expired attempt" {
				g.until("testing")
				g.exec("UPDATE repo_merge_trains SET release_phase='checking',release_until=now()-interval '1 minute',release_epoch=gen_random_uuid()")
				g.until("ready")
				if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='restarted'") != "1" {
					t.Fatal("stale attempt survived")
				}
				return
			}
			g.until("ready")
			before := g.tip()
			switch kind {
			case "second review":
				g.exec(`UPDATE repo_merge_trains SET release_build=jsonb_set(release_build,'{Train,items,0,secondReview}','true')`)
				g.exec("UPDATE repo_merge_train_items SET needs_second_review=true WHERE run_id=$1", first)
				g.probe = func(sha, name string) (string, string) {
					if strings.HasPrefix(name, "review:") {
						return sha, "fail"
					}
					return sha, "pass"
				}
				refused := g.listenForRefusals()
				g.tick()
				refused(map[string]expectedTrainRefusal{first: {"review_needed", "review"}})
				if g.tip() != before {
					t.Fatal("review finding ignored")
				}
				return
			case "stop and resume":
				if err := g.engine().StopQueue(t.Context(), QueueActor{Account: 1, Username: "owner"}, g.k.repo, true, "pause"); err != nil {
					t.Fatal(err)
				}
				if err := g.engine().StopQueue(t.Context(), QueueActor{Account: 1, Username: "owner"}, g.k.repo, false, ""); err != nil {
					t.Fatal(err)
				}
				g.tick()
				if g.tip() != before {
					t.Fatal("revived a stale dispatch")
				}
				return
			case "old cycle":
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'next',0,1,'')", first)
				g.tick()
				if g.tip() != before {
					t.Fatal("old visit released")
				}
				return
			case "lost checkout":
				dir := g.one("SELECT release_build->>'Checkout' FROM repo_merge_trains WHERE release_phase='ready'")
				if err := os.Rename(dir, dir+"-gone"); err != nil {
					t.Fatal(err)
				}
				g.tick()
				g.until("ready")
				if g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
					t.Fatal("reused missing checkout")
				}
			case "shared lane":
				g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_lane,release_phase,created_at) VALUES(1,'example.com/group/other','land','releasing','shared','watching',now())`)
				g.tick()
				if g.tip() != before {
					t.Fatal("crossed shared lane")
				}
				return
			case "competing dispatch":
				errs := make(chan error, 2)
				for range 2 {
					go func() { errs <- g.engine().ReconcileLand(t.Context()) }()
				}
				for range 2 {
					if err := <-errs; err != nil {
						t.Fatal(err)
					}
				}
				g.waitWorker()
				if g.one("SELECT count(*)::text FROM repo_land_leases") != "1" || g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='push'") != "1" {
					t.Fatal("dispatch was not unique")
				}
				return
			case "unknown":
				id := g.reserve()
				if _, err := g.engine().beginTrainPush(t.Context(), g.k, g.a, id); err != nil {
					t.Fatal(err)
				}
				g.exec("UPDATE repo_merge_trains SET release_until=now()-interval '1 minute'")
				if g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
					t.Fatal("missing reservation")
				}
				g.tick()
				g.tick()
				if g.tip() != before || g.one("SELECT release_phase FROM repo_merge_trains") != "uncertain" {
					t.Fatal("unknown outcome retried")
				}
				return
			}
			g.until("pushing")
			tip := g.tip()
			if tip == before {
				t.Fatal("missing push")
			}
			if kind == "stopped in flight" {
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
			}
			if kind == "lost receipt" {
				g.exec("DELETE FROM repo_merge_train_steps WHERE kind='push'")
			}
			if kind == "stale deploy" {
				g.probe = func(sha, name string) (string, string) {
					if strings.HasPrefix(name, "ci:") {
						return before, "pass"
					}
					return sha, "pass"
				}
				g.tick()
				g.tick()
				if g.one("SELECT release_phase FROM repo_merge_trains") != "deploying" {
					t.Fatal("stale CI counted")
				}
				return
			}
			g.until("watching")
			if kind == "watch failure" || kind == "rollback" {
				g.hand(g.add("second", "other", "b"))
				g.until("ready")
				if kind == "rollback" {
					dir := t.TempDir()
					g.git(dir, "clone", "-q", g.a.host.Remote, ".")
					g.git(dir, "revert", "--no-edit", "HEAD")
					g.git(dir, "push", "-q", "origin", "HEAD:stable")
				} else {
					g.probe = func(sha, name string) (string, string) {
						if strings.HasPrefix(name, "bot:") {
							return sha, "fail"
						}
						return sha, "pass"
					}
				}
				g.tick()
				if g.one("SELECT stopped::text FROM repo_queue_settings") != "true" || g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='ready'") != "0" {
					t.Fatal("watch failure did not invalidate preparation")
				}
				return
			}
			g.watchTicks()
			g.until("closed")
			if g.tip() != tip || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" ||
				g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='closed'") != "1" {
				t.Fatal("incomplete delivery or repeated push")
			}
		})
	}
}

func (g *releaseRig) waitWorker() {
	g.t.Helper()
	done := make(chan struct{})
	go func() {
		g.a.sampling.passes.Wait()
		g.a.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		g.t.Fatal("worker did not finish")
	}
}

func (g *releaseRig) watchTicks() {
	for range 2 {
		g.now = g.now.Add(time.Minute)
		g.tick()
	}
}

func (g *releaseRig) reserve() string {
	g.t.Helper()
	var id string
	ctx := g.t.Context()
	e := g.engine()
	ready := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase='ready'")
	ctx, err := e.sampleTrain(ctx, trainSubject{k: g.k, id: ready}, g.a)
	if err != nil {
		g.t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, g.k); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT "+releaseColumns+" FROM repo_merge_trains WHERE release_phase='ready' FOR UPDATE")
		if err != nil {
			return err
		}
		tr, err := pgx.CollectExactlyOneRow(rows, readRelease)
		if err != nil {
			return err
		}
		return e.armTrain(ctx, tx, g.k, g.a, tr, &id)
	}); err != nil || id == "" {
		g.t.Fatalf("reservation: %q %v", id, err)
	}
	return id
}

func TestTrainFinalDispatch(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pause", "stop", "base moved", "sending"} {
		t.Run(kind, func(t *testing.T) {
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "item", "new"))
			g.until("ready")
			id := g.reserve()
			e := g.engine()
			ctx := t.Context()
			if kind == "sending" {
				// Synchronize on the receiver, after Git has actually sent the update.
				remote := g.a.host.Remote
				hook := "hooks/pre-receive"
				putReleaseFile(t, remote, hook, "#!/bin/sh\n: > entered\nn=0; while [ ! -f proceed ]; do n=$((n+1)); [ \"$n\" -lt 20 ] || exit 1; sleep 1; done\n")
				if err := os.Chmod(filepath.Join(remote, hook), 0700); err != nil {
					t.Fatal(err)
				}
				send, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- e.dispatchTrain(send, g.k, g.a, id) }()
				for {
					if _, err := os.Stat(filepath.Join(remote, "entered")); err == nil {
						break
					}
					select {
					case err := <-done:
						t.Fatalf("push ended before receiver: %v", err)
					case <-send.Done():
						t.Fatal(send.Err())
					case <-time.After(10 * time.Millisecond):
					}
				}
				if err := e.StopQueue(send, QueueActor{Account: 1, Username: "owner"}, g.k.repo, true, "hold"); err != nil {
					t.Fatal(err)
				}
				if g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
					t.Fatal("lost in-flight lease")
				}
				lease := g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL")
				resolution := QueueSettingsChange{Repo: g.k.repo, ResolveLease: lease, ObservedTip: g.base, SendersDrained: true, Resolution: "review branch"}
				if e.SetQueue(send, releaseOwner(), resolution) == nil {
					t.Fatal("cleared an in-flight send")
				}
				putReleaseFile(t, remote, "proceed", "")
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				g.until("watching")
				tip := g.tip()
				if tip == g.base || g.ask(g.add("second", "another", "new")) == nil {
					t.Fatal("failed to observe delivery or accepted successor")
				}
				g.tick()
				if g.tip() != tip || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
					t.Fatal("stop lost the watch fence")
				}
				return
			}
			switch kind {
			case "pause":
				g.exec("UPDATE workflow_runs SET paused_at=now()")
			case "stop":
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
			case "base moved":
				dir := t.TempDir()
				g.git(dir, "clone", "-q", g.a.host.Remote, ".")
				g.git(dir, "commit", "--allow-empty", "-qm", "advance")
				g.git(dir, "push", "-q", "origin", "HEAD:stable")
				g.base = g.tip()
			}
			if err := e.dispatchTrain(ctx, g.k, g.a, id); err != nil {
				t.Fatal(err)
			}
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
				t.Fatal("sent or retained an unsent reservation")
			}
			if kind == "base moved" {
				g.until("ready")
				if g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
					t.Fatal("missing rerun on new base")
				}
			}
		})
	}
}

func TestTrainDeploymentRecovery(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"missing checks", "missing member", "mixed", "gap", "expired sample", "pass"} {
		t.Run(kind, func(t *testing.T) {
			g := releaseFixture(t, "true")
			g.exec(`UPDATE workflow_versions SET definition=definition::jsonb || '{"runtime":"v2","signoff":"always"}'::jsonb WHERE workflow_id=$1`, g.wf)
			id := g.add("container", "one", "new")
			g.exec("INSERT INTO repo_queue_items(account_id,run_id,repo,change_id,state,updated_at) SELECT 1,run_id,$2,id,'ready',now() FROM signoff_changes WHERE run_id=$1", id, g.k.repo)
			g.hand(id)
			g.until("deploying")
			if g.one("SELECT state FROM repo_queue_items WHERE run_id=$1", id) != "left" || g.one("SELECT status FROM repo_land_requests") != "landing" ||
				g.one("SELECT status FROM repo_deploy_verifications") != "verifying" ||
				g.one("SELECT count(*)::text FROM workflow_run_events WHERE kind='land_landed'") != "1" {
				t.Fatal("missing pending delivery")
			}
			e := g.engine()
			if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
				line, err := e.queueLine(t.Context(), tx, g.k)
				if err != nil || len(line) != 0 {
					return fmt.Errorf("delivered work remained in queue: %d %v", len(line), err)
				}
				r, err := e.lockRun(t.Context(), tx, 1, id)
				if err != nil {
					return err
				}
				msg, err := e.land(t.Context(), tx, r, Move{Move: "land"})
				if err != nil || !strings.Contains(msg, "verifying") || e.refuseLeavingLand(t.Context(), tx, r, "next") == nil || e.refuseLeavingLand(t.Context(), tx, r, "back") == nil {
					return fmt.Errorf("pending status: %s %v", msg, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "missing member":
				g.exec("DELETE FROM repo_merge_train_items")
			case "missing checks":
				g.exec("UPDATE repo_merge_trains SET release_build=release_build-'Post'")
			case "mixed":
				g.probe = func(sha, name string) (string, string) {
					if strings.HasPrefix(name, "post:") {
						return sha, "fail"
					}
					return sha, "pending"
				}
			case "expired sample":
				g.a.observe = func(_ context.Context, head, _ string) trainSample {
					return trainSample{Head: head, Result: "pass", At: g.now.Add(-time.Hour)}
				}
				g.tick()
				if g.one("SELECT release_phase FROM repo_merge_trains") != "deploying" {
					t.Fatal("stale sample counted")
				}
				return
			default:
				g.until("watching")
				if kind == "gap" {
					g.now = g.now.Add(time.Hour)
					g.tick()
					if g.one("SELECT release_phase FROM repo_merge_trains") != "watching" {
						t.Fatal("downtime counted as healthy coverage")
					}
				}
				g.watchTicks()
				if g.one("SELECT status FROM repo_land_requests") != "landed" || g.one("SELECT status FROM repo_deploy_verifications") != "verified" || g.ask(id) == nil {
					t.Fatal("missing verification or repeated delivery")
				}
				return
			}
			g.until("stopped")
			if g.one("SELECT status FROM repo_deploy_verifications") != "failed" || g.one("SELECT status FROM repo_land_requests") == "landed" {
				t.Fatal("failure lost")
			}
			if kind == "mixed" && g.one("SELECT release_samples->'post:smoke'->>'Result' FROM repo_merge_trains") != "fail" {
				t.Fatal("missing failed observation")
			}
			ctx := WithRunnerReport(WithCallerAgentID(t.Context(), "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true, HasAgents: true})
			for _, move := range []string{"next", "skip", "done"} {
				if _, err := e.MoveRun(ctx, "builder", id, Move{Move: move}); err == nil || !strings.Contains(err.Error(), "failed verification") {
					t.Fatalf("failed delivery allowed %s or returned an unrelated error: %v", move, err)
				}
			}
			if _, err := e.MoveRun(ctx, "builder", id, Move{Move: "back", Step: "sign", Why: "review deployment failure"}); err != nil {
				t.Fatal(err)
			}
			if g.one("SELECT step::text FROM workflow_runs WHERE id=$1", id) != "0" {
				t.Fatal("could not return to sign-off")
			}
			// Model a new approval and a fresh visit to land.
			event := g.one("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'signoff_approved',0,'') RETURNING id::text", id)
			g.exec("INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id) VALUES(1,$1,0,repeat('a',40),$2,now(),now(),$3::text::bigint)", id, g.tip(), event)
			g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'next',0,1,'')", id)
			g.exec("UPDATE workflow_runs SET step=1,status='running' WHERE id=$1", id)
			if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
				member, err := e.lockRun(ctx, tx, 1, id)
				if err != nil {
					return err
				}
				return e.refuseLeavingLand(ctx, tx, member, "next")
			}); err != nil {
				t.Fatalf("new approval inherited an old hold: %v", err)
			}
		})
	}
}

func TestTrainWorkerLifetime(t *testing.T) {
	t.Parallel()
	for _, cancelJob := range []bool{false, true} {
		g := releaseFixture(t, "if test -f slow; then : > ../started; while test ! -f ../continue; do sleep 1; done; fi")
		g.hand(g.add("first", "one", "new"))
		g.until("watching")
		g.hand(g.add("second", "slow", "new"))
		g.until("testing")
		lifetime, stop := context.WithCancel(t.Context())
		g.a.lifetime = lifetime
		pass, cancel := context.WithCancel(t.Context())
		err := g.engine().ReconcileLand(pass)
		cancel()
		if err != nil {
			stop()
			t.Fatal(err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(g.a.host.Dir, "started")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				stop()
				t.Fatal("suite did not begin after watchdog cancellation")
			}
			time.Sleep(10 * time.Millisecond)
		}
		g.a.sampling.passes.Wait()
		g.now = g.now.Add(time.Minute)
		if err := g.engine().ReconcileLand(t.Context()); err != nil {
			stop()
			t.Fatal(err)
		}
		g.a.sampling.passes.Wait()
		g.now = g.now.Add(time.Minute)
		if err := g.engine().ReconcileLand(t.Context()); err != nil {
			stop()
			t.Fatal(err)
		}
		g.a.sampling.passes.Wait()
		if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase IN ('closed','checking')") != "2" {
			stop()
			t.Fatal("watch stalled behind a check or watchdog killed the worker")
		}
		if cancelJob {
			stop()
		} else {
			putReleaseFile(t, g.a.host.Dir, "continue", "ok")
		}
		g.waitWorker()
		stop()
		if cancelJob {
			g.a.lifetime = t.Context()
			putReleaseFile(t, g.a.host.Dir, "continue", "ok")
			if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='restarted'") != "1" {
				t.Fatal("canceled worker did not release its claim")
			}
		}
		g.until("ready")
	}
}

func TestTrainMemberCannotReportWorkerDelivery(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "new")
	g.hand(id)
	ctx := t.Context()
	e := g.engine()
	held, err := g.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(ctx) }()
	if err := lockLandLane(ctx, held, g.k, g.a.host.Rules.Lane); err != nil {
		t.Fatal(err)
	}
	work, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err = pgx.BeginFunc(work, g.p, func(tx pgx.Tx) error {
		r, err := e.lockRun(work, tx, 1, id)
		if err != nil {
			return err
		}
		return e.finishWorker(work, tx, r, LandReport{Base: g.base, Landed: g.heads[id]})
	})
	if err == nil || !strings.Contains(err.Error(), "open train request") {
		t.Fatal("expected refusal before waiting for the lane", err)
	}
}

func TestTrainSingleLandFence(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"worker first", "train first", "legacy", "container", "other lane owner"} {
		t.Run(kind, func(t *testing.T) {
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "one", "new"))
			g.until("ready")
			folder := "second"
			if kind == "container" {
				folder = "container"
			}
			id := g.add(folder, "two", "new")
			sha := g.heads[id]
			ctx := WithRunnerReport(WithCallerAgentID(t.Context(), "operator"), RunnerReport{Head: sha, HasDelivery: true})
			e := g.engine()
			c := &runner.LandCheck{Head: sha, Approved: sha, Base: g.base, From: g.base, Branch: "stable", Tested: true}
			if kind == "worker first" {
				g.overdue()
				msg, err := e.MoveRun(ctx, "builder", id, Move{Move: "land", Check: c})
				if err != nil || !strings.Contains(msg, "Push now") {
					t.Fatalf("worker grant: %s %v", msg, err)
				}
				g.tick()
				if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases WHERE worker_run_id IS NOT NULL AND run_id IS NULL AND released_at IS NULL") != "1" {
					t.Fatal("train raced outstanding worker")
				}
				report := func(base string) error {
					ctx, err := e.sampleMove(ctx, "builder", id, Move{Move: "landed"})
					if err != nil {
						return err
					}
					return pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
						member, err := e.lockRun(ctx, tx, 1, id)
						if err != nil {
							return err
						}
						return e.finishWorker(ctx, tx, member, LandReport{Base: base, Landed: sha})
					})
				}
				if report(g.base) == nil {
					t.Fatal("unobserved delivery released the lane")
				}
				bundle := g.one("SELECT id::text FROM repo_change_bundles WHERE run_id=$1", id)
				g.git(filepath.Dir(g.files[bundle]), "push", "-q", "origin", "HEAD:stable")
				if report(sha) == nil || report(g.base) != nil || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
					t.Fatal("only the matching observed push should release the lane")
				}
				return
			}
			if kind == "other lane owner" {
				g.exec("INSERT INTO repo_land_leases(account_id,repo,run_id,release_lane,expires_at) VALUES(1,'example.com/group/other',$1,'shared',now()+interval '1 hour')", id)
				g.tick()
				if g.tip() != g.base {
					t.Fatal("train crossed occupied lane")
				}
				return
			}
			g.reserve()
			if kind == "legacy" {
				g.exec("DELETE FROM signoff_changes WHERE run_id=$1", id)
				c = nil
			}
			msg, err := e.MoveRun(ctx, "builder", id, Move{Move: "land", Check: c})
			if kind != "container" && err == nil || strings.Contains(msg, "Push now") {
				t.Fatalf("worker raced reservation: %s %v", msg, err)
			}
			if kind == "container" && (err != nil || g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", id) != "waiting") {
				t.Fatalf("container did not wait: %s %v", msg, err)
			}
			if g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
				t.Fatal("duplicate grant")
			}
		})
	}
}

func TestTrainWaitsForContainerLand(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("container", "ordinary", "new")
	ctx := WithRunnerReport(WithCallerAgentID(t.Context(), "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
	if _, err := g.engine().MoveRun(ctx, "builder", id, Move{Move: "land"}); err != nil {
		t.Fatal(err)
	}
	if g.one("SELECT count(*)::text FROM repo_land_leases WHERE run_id=$1 AND release_lane='shared' AND released_at IS NULL", id) != "1" {
		t.Fatal("ordinary container did not hold the lane")
	}
	g.hand(g.add("first", "train", "new"))
	g.tick()
	g.tick()
	if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_merge_trains") != "0" {
		t.Fatal("train started under an ordinary container land")
	}
}

func TestTrainWorkerRenewal(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "feature", "new")
	other := g.add("second", "other", "new")
	ctx := WithCallerAgentID(t.Context(), "operator")
	e := g.engine()
	land := func(runID, base, head string) error {
		c := &runner.LandCheck{Head: head, Approved: g.heads[runID], Base: base, From: g.base, Branch: "stable", Moved: base != g.base, Tested: true}
		c.Commits = []string{head}
		_, err := e.MoveRun(ctx, "builder", runID, Move{Move: "land", Check: c})
		return err
	}
	if err := land(id, g.base, g.heads[id]); err != nil {
		t.Fatal(err)
	}
	if err := land(id, g.base, g.heads[id]); err != nil {
		t.Fatal("lost reply", err)
	}
	if land(other, g.base, g.heads[other]) == nil || land(id, g.base, g.heads[other]) == nil {
		t.Fatal("reservation was reassigned")
	}
	work := filepath.Dir(g.files[g.one("SELECT id::text FROM repo_change_bundles WHERE run_id=$1", id)])
	dir := t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	g.git(dir, "commit", "--allow-empty", "-qm", "advance")
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	base := g.tip()
	g.git(work, "pull", "--rebase", "-q", "origin", "stable")
	head := g.git(work, "rev-parse", "HEAD")
	if err := land(id, base, head); err != nil {
		t.Fatal("renewal after branch movement", err)
	}
	if g.one("SELECT worker_head FROM repo_land_leases WHERE released_at IS NULL") != head {
		t.Fatal("wrong reservation")
	}
	g.git(work, "push", "-q", "origin", "HEAD:stable")
	g.git(work, "commit", "--allow-empty", "-qm", "later")
	g.git(work, "push", "-q", "origin", "HEAD:stable")
	if land(id, g.tip(), g.heads[other]) == nil {
		t.Fatal("renewed a delivered commit behind a later tip")
	}
}

func TestTrainOwnerResolution(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"missing records", "uncertain", "container", "worker", "legacy null lane", "legacy empty lane"} {
		t.Run(kind, func(t *testing.T) {
			g := releaseFixture(t, "true")
			e := g.engine()
			ctx := t.Context()
			owner := releaseOwner()
			legacy := kind == "legacy null lane" || kind == "legacy empty lane"
			if kind == "worker" {
				id := g.add("first", "ordinary", "new")
				check := &runner.LandCheck{Head: g.heads[id], Approved: g.heads[id], Base: g.base, From: g.base, Branch: "stable", Tested: true}
				if _, err := e.MoveRun(WithCallerAgentID(ctx, "operator"), "builder", id, Move{Move: "land", Check: check}); err != nil {
					t.Fatal(err)
				}
			} else if kind == "container" || legacy {
				id := g.add("container", "ordinary", "new")
				report := WithRunnerReport(WithCallerAgentID(ctx, "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
				if legacy {
					e.trains = nil
				}
				if _, err := e.MoveRun(report, "builder", id, Move{Move: "land"}); err != nil {
					t.Fatal(err)
				}
				if legacy {
					if g.one("SELECT (release_lane IS NULL)::text FROM repo_land_leases WHERE released_at IS NULL") != "true" {
						t.Fatal("unbound grant unexpectedly reserved a lane")
					}
					if kind == "legacy empty lane" {
						g.exec("UPDATE repo_land_leases SET release_lane='' WHERE released_at IS NULL")
					}
					e = g.engine()
				}
				g.exec("UPDATE repo_land_requests SET status='uncertain',finished_at=now()")
			} else {
				g.hand(g.add("first", "feature", "new"))
				g.until("ready")
				id := g.reserve()
				if kind == "uncertain" {
					if _, err := e.beginTrainPush(ctx, g.k, g.a, id); err != nil {
						t.Fatal(err)
					}
					g.exec("UPDATE repo_merge_trains SET release_until=now()-interval '1 minute'")
					g.until("uncertain")
				} else {
					if err := e.dispatchTrain(ctx, g.k, g.a, id); err != nil {
						t.Fatal(err)
					}
					g.exec("DELETE FROM repo_merge_train_items")
					g.until("stopped")
					if g.one("SELECT status FROM repo_land_requests") != "failed" || g.one("SELECT count(*)::text FROM workflow_run_events WHERE kind='deploy_failed'") != "1" {
						t.Fatal("partial records left a member pending")
					}
					// Its push is long over: the server looks at that too, whatever the owner says of it.
					g.exec("UPDATE repo_merge_trains SET release_until=$1", g.now.Add(-2*time.Minute))
				}
			}
			lease := g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL")
			c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: lease, ObservedTip: g.tip(), SendersDrained: true, Resolution: "inspected branch and stopped all senders"}
			if kind != "missing records" {
				if e.SetQueue(ctx, owner, c) == nil {
					t.Fatal("resolved without stopping")
				}
				if err := e.StopQueue(ctx, owner, g.k.repo, true, "review"); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "worker" {
				if e.SetQueue(ctx, owner, c) == nil {
					t.Fatal("cleared an active worktree instruction")
				}
				g.exec("UPDATE repo_land_leases SET acquired_at=now()-interval '2 hours',expires_at=now()-interval '1 hour'")
			}
			if kind == "container" || legacy {
				if legacy {
					g.exec("UPDATE repo_land_leases SET acquired_at=now()-interval '2 hours',expires_at=now()-interval '1 hour' WHERE id=$1", lease)
				}
				if e.SetQueue(ctx, owner, c) == nil {
					t.Fatal("cleared an outstanding command")
				}
				g.exec("UPDATE commands SET status='expired',finished_at=now() WHERE id IN (SELECT command_id FROM repo_land_requests)")
				if !legacy {
					// It is over, but a token that it could push with still lives.
					g.exec(`WITH c AS (INSERT INTO run_credentials(account_id,run_id,host,container_id,generation,token_hash,created_at,hard_expires_at)
						SELECT 1,run_id,'builder','c',1,decode(repeat('ab',32),'hex'),$1,$1::timestamptz+interval '1 day' FROM repo_land_requests RETURNING id)
						INSERT INTO derived_credentials(account_id,run_credential_id,kind,host,token_hash,delivery,routes,minted_at,expires_at)
						SELECT 1,id,'gateway','builder',decode(repeat('cd',32),'hex'),'exec_env','{git,land}',$1,$1::timestamptz+interval '10 minutes' FROM c`, g.now)
					if err := e.SetQueue(ctx, owner, c); err == nil || !strings.Contains(err.Error(), "may still be accepted") {
						t.Fatal("cleared while its token lives", err)
					}
					g.exec("UPDATE derived_credentials SET revoked_at=$1", g.now.Add(-landPushOver))
				}
				if legacy {
					g.exec("UPDATE repo_land_leases SET expires_at=now()+interval '1 hour' WHERE id=$1", lease)
					if e.SetQueue(ctx, owner, c) == nil {
						t.Fatal("cleared an unexpired legacy lease")
					}
					g.exec("UPDATE repo_land_leases SET release_lane='other',expires_at=now()-interval '1 hour' WHERE id=$1", lease)
					if e.SetQueue(ctx, owner, c) == nil {
						t.Fatal("cleared another lane")
					}
					var lane *string
					if kind == "legacy empty lane" {
						lane = new(string)
					}
					g.exec("UPDATE repo_land_leases SET release_lane=$1 WHERE id=$2", lane, lease)
				}
			}
			if kind == "missing records" {
				if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
					var id string
					if err := tx.QueryRow(ctx, "SELECT id::text FROM repo_merge_trains WHERE release_lease=$1 FOR UPDATE", lease).Scan(&id); err != nil {
						return err
					}
					wait, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					err := e.SetQueue(wait, owner, c)
					var refused *Refusal
					if !errors.As(err, &refused) || refused == nil || !refused.Conflict || !strings.Contains(refused.Msg, "in flight") {
						return fmt.Errorf("busy train %s should report a conflict: %v", id, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL") != lease {
					t.Fatal("contention released the lease")
				}
			}
			if e.SetQueue(ctx, QueueActor{Account: 1, BotID: "helper"}, c) == nil || e.SetQueue(ctx, QueueActor{Account: 2, Username: "other"}, c) == nil {
				t.Fatal("another principal resolved a hold")
			}
			for _, change := range []func(*QueueSettingsChange){
				func(c *QueueSettingsChange) { c.ObservedTip = strings.Repeat("f", 40) },
				func(c *QueueSettingsChange) { c.ResolveLease = "00000000-0000-4000-8000-000000000001" },
				func(c *QueueSettingsChange) { c.SendersDrained = false },
				func(c *QueueSettingsChange) { c.Resolution = "" },
			} {
				bad := c
				change(&bad)
				if e.SetQueue(ctx, owner, bad) == nil {
					t.Fatal("accepted stale or incomplete recovery")
				}
			}
			if err := e.SetQueue(ctx, owner, c); err != nil {
				t.Fatal(err)
			}
			if e.SetQueue(ctx, owner, c) == nil || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" ||
				g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing'") != "0" ||
				g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.resolve_lease' AND result='done'") != "1" ||
				g.one("SELECT count(*)::text FROM repo_queue_events WHERE kind='settings' AND actor='account:owner' AND strpos(text,$1)>0 AND strpos(text,$2)>0", lease, c.ObservedTip) != "1" ||
				g.one("SELECT stopped::text FROM repo_queue_settings") != "true" || g.tip() != c.ObservedTip {
				t.Fatal("resolution replayed, unaudited or resumed work")
			}
			if err := e.StopQueue(ctx, owner, g.k.repo, false, ""); err != nil {
				t.Fatal(err)
			}
			g.hand(g.add("second", "recovery", "reviewed"))
			g.until("watching")
			if g.tip() == c.ObservedTip {
				t.Fatal("lane stayed wedged")
			}
		})
	}
}

func (g *releaseRig) progress(id string, paused bool) {
	g.t.Helper()
	m := Move{Move: "status", Now: "Waiting for the changes to pass their checks", Paused: paused}
	if paused {
		m.WaitingOn = "owner"
	}
	ctx := WithCallerAgentID(g.t.Context(), "operator")
	if _, err := g.engine().MoveRun(ctx, "builder", id, m); err != nil {
		g.t.Fatal(err)
	}
}

func TestTrainProgress(t *testing.T) {
	t.Parallel()
	for _, watch := range []bool{false, true} {
		t.Run(fmt.Sprintf("watch=%t", watch), func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			id := g.add("first", "one", "a")
			g.hand(id)
			if watch {
				g.exec("INSERT INTO workspaces(host, id) VALUES ('builder', 'work')")
				g.exec("INSERT INTO agents(host, id, workspace_id, status) VALUES ('builder', 'operator', 'work', 'idle')")
				g.exec("UPDATE hosts SET report_received_at = $1, last_seen = $1", g.now)
				if err := g.engine().ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				// Without progress the next pass would exhaust the two continuations.
				g.exec(`INSERT INTO workflow_run_continuations(run_id, account_id, event_id, attempt, created_at)
					SELECT run_id, 1, event_id, n, now() FROM workflow_run_latest_transition
					CROSS JOIN generate_series(1, 2) n WHERE run_id = $1`, id)
				g.exec("UPDATE workflow_runs SET idle_since = now() - interval '15 minutes'")
			}
			g.progress(id, false)
			if watch {
				if err := g.engine().ReconcileStalls(t.Context()); err != nil {
					t.Fatal(err)
				}
				// It waits for the queue, which tells it: nobody asks it to go on, however long that takes.
				if g.one("SELECT status||':'||(idle_since IS NULL)::text||':'||(SELECT count(*) FROM workflow_run_continuations) FROM workflow_runs") != Running+":true:2" {
					t.Fatal("a run whose change is in the queue counts as idle")
				}
			}
			g.until("ready")
			train := g.reserve()
			g.progress(id, false)
			if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, train); err != nil {
				t.Fatal(err)
			}
			if g.tip() == g.base {
				t.Fatal("progress invalidated the handover")
			}
			g.wantCompleteChecks(1)
		})
	}
}

func TestTrainVisitEnds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pause", "denied", "ask", "back", "next", "skip", "done", "fail", "cancel", "signoff_approved", "signoff_auto", "step"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			id := g.add("first", "one", "a")
			g.hand(id)
			switch kind {
			case "pause":
				g.progress(id, true)
				g.progress(id, false)
			case "step":
				g.exec("UPDATE workflow_runs SET step = 0 WHERE id = $1", id)
			default:
				g.exec(`INSERT INTO workflow_run_events(run_id, account_id, kind, step, at, text)
					VALUES ($1, 1, $2, 0, now(), '')`, id, kind)
			}
			g.until("assembling")
			g.tick()
			if g.one("SELECT status FROM repo_land_requests") != landCanceled || g.tip() != g.base {
				t.Fatal("the previous handover survived", kind)
			}
		})
	}
}

func TestTrainMemberWaits(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"model", "waiting_quota", "waiting_gateway", "returned", "landing", "scheduled_landing", "unmarked"} {
		for _, phase := range []string{"ready", "reserved"} {
			t.Run(cause+"/"+phase, func(t *testing.T) {
				t.Parallel()
				g := releaseFixture(t, "true")
				first := g.add("first", "one", "a")
				id := g.add("second", "two", "b")
				g.exec(`INSERT INTO hosts(stream_id, name, client_version, last_seen, connected, projects)
					SELECT gen_random_uuid(), 'other', client_version, last_seen, connected, projects FROM hosts WHERE name = 'builder'`)
				g.exec("INSERT INTO host_keys(host, account_id, key_hash, created_at) VALUES ('other', 1, 'other', now())")
				g.exec("UPDATE workflow_runs SET host = 'other' WHERE id = $1", id)
				g.exec("UPDATE repo_change_bundles SET host = 'other' WHERE run_id = $1", id)
				g.exec("INSERT INTO model_groups(account_id, name, token) VALUES (1, 'Review', 'review_model')")
				setWait := func(wait bool) {
					switch cause {
					case "model":
						if wait {
							g.exec(`INSERT INTO workflow_model_waits(account_id, run_id, host, step, group_id, token, since, last_checked_at)
								SELECT 1, $1, 'other', 1, id, token, now(), now() FROM model_groups WHERE token = 'review_model'`, id)
						} else {
							g.exec("UPDATE workflow_model_waits SET resolved_at = now(), resolved_reason = 'available'")
						}
					case "waiting_quota", "waiting_gateway":
						status := Running
						if wait {
							status = cause
						}
						g.exec("UPDATE workflow_runs SET status = $2 WHERE id = $1", id, status)
					default:
						mark := ""
						if wait && cause != "unmarked" {
							mark = cause
						}
						g.exec("UPDATE hosts SET ephemeral = $1 WHERE name = 'other'", wait)
						g.exec("UPDATE workflow_runs SET burst_barred = $2 WHERE id = $1", id, mark)
					}
				}
				ask := func() error {
					ctx := WithCallerAgentID(t.Context(), "operator")
					_, err := g.engine().MoveRun(ctx, "other", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}})
					return err
				}
				want := "return from its devbox"
				switch cause {
				case "model", "waiting_quota":
					want = "model quota"
				case "waiting_gateway":
					want = "Agent API gateway"
				case "unmarked":
					want = "permanent run host"
				}
				setWait(true)
				if err := ask(); err == nil || !strings.Contains(err.Error(), want) || g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
					t.Fatalf("expected refusal for %s, got %v", cause, err)
				}
				setWait(false)
				g.hand(first)
				if err := ask(); err != nil {
					t.Fatal(err)
				}
				const saved = "SELECT id::text || handover::text FROM repo_land_requests WHERE run_id = $1"
				before := g.one(saved, id)
				g.until("ready")
				var train string
				if phase == "reserved" {
					train = g.reserve()
				}
				setWait(true)
				if train == "" {
					g.tick()
				} else if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, train); err != nil {
					t.Fatal(err)
				}
				if g.tip() != g.base || g.one(`SELECT status FROM repo_land_requests
					WHERE run_id = $1 AND train_id IS NULL AND lease_id IS NULL AND finished_at IS NULL`, id) != "landing" {
					t.Fatal("the wait lost the handover or allowed a push")
				}
				if detail := g.one("SELECT detail FROM repo_land_requests WHERE run_id = $1", id); !strings.Contains(detail, want) {
					t.Fatalf("expected wait for %s, got %s", cause, detail)
				}
				g.until("watching")
				g.watchTicks()
				if g.one("SELECT status FROM repo_land_requests WHERE run_id = $1", first) != landLanded ||
					g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "one", "two") != "one" {
					t.Fatal("the eligible member did not land alone")
				}
				setWait(false)
				g.until("watching")
				g.watchTicks()
				if g.one(saved, id) != before || g.one("SELECT status FROM repo_land_requests WHERE run_id = $1", id) != landLanded {
					t.Fatal("the original handover did not resume")
				}
			})
		}
	}
}

func TestTrainEnvironmentChange(t *testing.T) {
	t.Parallel()
	for _, folder := range []string{"first", "container"} {
		t.Run(folder, func(t *testing.T) {
			g := releaseFixture(t, "true")
			id := g.add(folder, runner.EnvironmentFile, "version: 1\n")
			if err := g.ask(id); err == nil || !strings.Contains(err.Error(), runner.EnvironmentFile) || !strings.Contains(err.Error(), "ordinary") {
				t.Fatalf("expected ordinary landing instructions, got %v", err)
			}
			if g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
				t.Fatal("queued an environment change")
			}
		})
	}
	t.Run("recheck", func(t *testing.T) {
		g := releaseFixture(t, "true")
		id := g.add("first", "one", "a")
		g.hand(id)
		g.until("ready")
		g.exec("UPDATE signoff_changes SET patch = ARRAY[repeat('a', 40) || ' ' || $1::text] WHERE run_id = $2", runner.EnvironmentFile, id)
		g.tick()
		if detail := g.one("SELECT detail FROM repo_land_requests WHERE status = 'canceled'"); !strings.Contains(detail, runner.EnvironmentFile) || g.tip() != g.base {
			t.Fatalf("expected setup change refusal before dispatch, got %s", detail)
		}
	})
}

// TestTrainWorkflowFileChange: the App that pushes releases may not write GitHub's workflow files, so a change
// of one is refused as it is handed over, and again if its list turns out to have one.
func TestTrainWorkflowFileChange(t *testing.T) {
	t.Parallel()
	const want = "Changes to .github/workflows must land the ordinary way, without --train."
	for folder, path := range map[string]string{"first": ".github/workflows/ci.yml", "container": ".GitHub/Workflows/nested/ci.yml"} {
		t.Run(folder, func(t *testing.T) {
			g := releaseFixture(t, "true")
			err := g.ask(g.add(folder, path, "on: push\n"))
			var refusal *Refusal
			if !errors.As(err, &refusal) || refusal == nil || refusal.Msg != want {
				t.Fatalf("got %v", err)
			}
			if g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
				t.Fatal("queued a workflow file")
			}
			g.hand(g.add(folder, ".github/CODEOWNERS", "* @acme/app\n"))
		})
	}
	t.Run("recheck", func(t *testing.T) {
		g := releaseFixture(t, "true")
		id := g.add("first", "one", "a")
		g.hand(id)
		g.until("ready")
		g.exec("UPDATE signoff_changes SET patch = ARRAY[repeat('a', 40) || ' .github/workflows/ci.yml'] WHERE run_id = $1", id)
		g.tick()
		if got := g.one("SELECT detail FROM repo_land_requests WHERE status = 'canceled'"); got != want || g.tip() != g.base {
			t.Fatalf("not refused before the send: %s", got)
		}
	})
}

func TestTrainStopDuringHandover(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "a")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Hold the run while the handover locks settings. A concurrent stop
	// cannot pass the handover, even before the latter acquires the run.
	gate, err := g.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(context.Background()) }()
	if _, err := gate.Exec(ctx, "SELECT id FROM workflow_runs WHERE id = $1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	e := g.engine()
	handed, stopped := make(chan error, 1), make(chan error, 1)
	var holder int
	if err := gate.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holder); err != nil {
		t.Fatal(err)
	}
	waitLocked := func(done <-chan error, blocker int) int {
		t.Helper()
		for {
			var pid int
			if err := g.p.QueryRow(ctx, `SELECT coalesce(min(pid), 0) FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if pid != 0 {
				return pid
			}
			select {
			case err := <-done:
				t.Fatalf("returned before acquiring locks: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	go func() {
		_, err := e.MoveRun(WithCallerAgentID(ctx, "operator"), "builder", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}})
		handed <- err
	}()
	handoverPID := waitLocked(handed, holder)
	go func() {
		stopped <- e.StopQueue(ctx, QueueActor{Account: 1, Username: "owner"}, g.k.repo, true, "hold")
	}()
	waitLocked(stopped, handoverPID)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-handed; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	g.tick()
	if g.tip() != g.base || g.one("SELECT status FROM repo_land_requests") != landCanceled {
		t.Fatal("stop did not fence the handover")
	}
}

func TestTrainWithoutQueueSettings(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.exec("DELETE FROM repo_queue_settings WHERE account_id = $1 AND repo = $2", g.k.account, g.k.repo)
	g.tick()
	g.tick()
	if g.one("SELECT count(*)::text FROM repo_queue_settings") != "0" ||
		g.one("SELECT count(*)::text FROM repo_merge_trains") != "0" ||
		g.one("SELECT count(*)::text FROM repo_land_leases") != "0" || g.tip() != g.base {
		t.Fatal("reconciliation started a release without queue settings")
	}
}

// TestTrainMultiFaultEjection: two bad commits in one batch are both ejected by triage without
// halting the queue, and the remaining good commits land cleanly.
func TestTrainMultiFaultEjection(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "test ! -f bad1 && test ! -f bad2")
	good1 := g.add("first", "good1", "1")
	bad1 := g.add("second", "bad1", "x")
	bad2 := g.add("container", "bad2", "y")
	good2 := g.add("first", "good2", "2")
	for _, id := range []string{good1, bad1, bad2, good2} {
		g.hand(id)
	}
	refused := g.listenForRefusals()
	for range 20 {
		if g.one("SELECT count(*)::text FROM repo_merge_trains WHERE release_phase='watching'") != "0" {
			break
		}
		if g.one("SELECT stopped::text FROM repo_queue_settings") == "true" {
			t.Fatalf("queue halted on multi-fault batch: %s", g.one("SELECT stopped_reason FROM repo_queue_settings"))
		}
		g.tick()
	}
	if g.one("SELECT release_phase FROM repo_merge_trains") != "watching" {
		t.Fatalf("train did not reach watching: %s", g.one("SELECT release_phase||': '||why FROM repo_merge_trains"))
	}
	refused(map[string]expectedTrainRefusal{
		bad1: {"checks_failed", "suite"},
		bad2: {"checks_failed", "suite"},
	})
	g.watchTicks()
	g.until("closed")
	if g.one("SELECT stopped::text FROM repo_queue_settings") != "false" {
		t.Fatal("queue halted after multi-fault ejection")
	}
	for _, id := range []string{good1, good2} {
		if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", id); got != landLanded {
			t.Errorf("good run %s status=%s, want landed", id, got)
		}
	}
	if got := g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "good1", "good2", "bad1", "bad2"); got != "good1\ngood2" {
		t.Fatalf("landed files=%q, want good1+good2 only", got)
	}
}

// TestTrainMultiFaultCapsAtBound: ejecting fails stops once the bounded attempt cap is reached.
func TestTrainMultiFaultCapsAtBound(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "test ! -f bad1 && test ! -f bad2 && test ! -f bad3 && test ! -f bad4 && test ! -f bad5 && test ! -f bad6")
	for i := 1; i <= 6; i++ {
		g.hand(g.add("first", fmt.Sprintf("bad%d", i), "x"))
	}
	g.hand(g.add("second", "good", "ok"))
	for range 40 {
		if g.one("SELECT stopped::text FROM repo_queue_settings") == "true" {
			break
		}
		g.tick()
	}
	if g.one("SELECT stopped::text FROM repo_queue_settings") != "true" || g.one("SELECT release_phase FROM repo_merge_trains") != "blocked" {
		t.Fatalf("did not hit bounded cap: stopped=%s phase=%s", g.one("SELECT stopped::text FROM repo_queue_settings"), g.one("SELECT release_phase FROM repo_merge_trains"))
	}
	if got := g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='checks_failed'"); got != "5" {
		t.Fatalf("expected 5 ejected before hitting cap of 6, got %s", got)
	}
}
