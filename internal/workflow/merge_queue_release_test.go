package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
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
	probe        func(string, string) (string, string)
}

func (g *releaseRig) git(dir string, args ...string) string {
	g.t.Helper()
	c := exec.CommandContext(g.t.Context(), "git", args...)
	c.Dir = dir
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file", "GIT_AUTHOR_NAME=Builder", "GIT_AUTHOR_EMAIL=builder@example.com", "GIT_COMMITTER_NAME=Builder", "GIT_COMMITTER_EMAIL=builder@example.com"}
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
	e := NewEngine(g.p, func() time.Time { return g.now })
	e.Version = "current"
	e.trains = map[queueRepo]trainAuthority{g.k: g.a}
	return e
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
	h := runner.TrainHost{Dir: t.TempDir(), Remote: filepath.Join(t.TempDir(), "app.git"), Name: "builder", Rules: runner.ReleaseRules{Branch: "stable", Hosts: []string{"builder"}, Lane: "shared", Watch: "2m", Schema: []string{"schema/"}, Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "test -f file", Suite: suite, Docker: "test -f file", Compatibility: "test -f file", Health: "app", BotStart: "job", Post: []string{"smoke"}}, Bundle: func(_ context.Context, id string) (string, error) { return g.files[id], nil }}
	g.probe = func(sha, _ string) (string, string) { return sha, "pass" }
	g.a = trainAuthority{host: h, since: g.now.Add(-time.Minute), head: func(_ context.Context, id string) string { return g.heads[id] }, probe: func(_ context.Context, sha, name string) (string, string) { return g.probe(sha, name) }}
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
	return g
}

func (g *releaseRig) tip() string { return g.git(g.a.host.Remote, "rev-parse", "HEAD") }
func (g *releaseRig) add(folder, name, body string) string {
	t := g.t
	t.Helper()
	dir := t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	putReleaseFile(t, dir, name, body)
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
	g.exec("INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id) VALUES(1,$1,0,$2,$3,now(),now(),$4::text::bigint)", id, sha, base, event)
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
	ctx := WithRunnerReport(WithCallerAgentID(g.t.Context(), "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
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
	g.until("ready")
	if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", ids[2]) != "conflict" || g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", ids[1]) != "checks_failed" {
		t.Fatal("wrong change removed")
	}
	if g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
		t.Fatal("no full rerun")
	}
	g.until("watching")
	if g.tip() == g.base || g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landed'") != "3" {
		t.Fatal("mixed train not delivered")
	}
	first := g.tip()
	g.hand(g.add("second", "six", "new"))
	g.until("ready")
	g.tick()
	if g.tip() != first {
		t.Fatal("pushed through watch")
	}
	g.now = g.now.Add(3 * time.Minute)
	g.until("closed")
	g.until("watching")
	if g.tip() == first || g.one("SELECT count(*)::text FROM repo_land_leases") != "2" {
		t.Fatal("second train did not follow exactly once")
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
				g.probe = func(sha, name string) (string, string) {
					if strings.HasPrefix(name, "review:") {
						return sha, "fail"
					}
					return sha, "pass"
				}
				g.tick()
				if g.one("SELECT status FROM repo_land_requests") != "review_needed" || g.tip() != before {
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
				g.exec("UPDATE repo_merge_trains SET release_proof=NULL")
				g.tick()
				g.until("ready")
				if g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "2" {
					t.Fatal("reused missing proof")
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
				if g.one("SELECT count(*)::text FROM repo_land_leases") != "1" || g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='push'") != "1" {
					t.Fatal("dispatch was not unique")
				}
				return
			case "unknown":
				g.exec("UPDATE repo_merge_trains SET release_phase='pushing',release_until=now()-interval '1 minute'")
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
			g.now = g.now.Add(3 * time.Minute)
			g.until("closed")
			if g.tip() != tip || g.one("SELECT count(*)::text FROM repo_land_leases") != "1" {
				t.Fatal("repeated push")
			}
		})
	}
}

func TestTrainExplicitCLI(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	work, _, _, _ := siblingRepos(t)
	home := boxHome(t, s.URL)
	if code, _, errb := runCLIIn(t, home, work, "land", "--run", "r1", "--train"); code != 0 {
		t.Fatal(errb)
	}
	if len(*moves) != 1 || !(*moves)[0].Train || (*moves)[0].Change == nil || (*moves)[0].Check != nil {
		t.Fatal("missing explicit handover")
	}
	if code, _, _ := runCLIIn(t, home, work, "next", "--run", "r1", "--train"); code == 0 {
		t.Fatal("non-land handover")
	}
}
