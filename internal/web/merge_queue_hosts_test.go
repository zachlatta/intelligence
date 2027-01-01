package web

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// private is a field of a struct of another package. The server has no way to be given release authority:
// no setting, constructor or route makes one, so a test that needs it writes the engine's own fields.
func private(v reflect.Value, name string) reflect.Value {
	f := v.FieldByName(name)
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
}

// releaseHost is the release service of one host, over a real stream. It works on a repository of its own
// disk in place of the forge's.
type releaseHost struct {
	mu      sync.Mutex
	host    runner.TrainHost
	target  runner.TrainTarget
	heads   map[string]string
	builds  map[string]runner.TrainBuild // by the id the server has, the build as it is here
	ops     []string
	kept    [][]string
	testing chan struct{} // closed as a test starts
	hold    chan struct{} // a test waits for it
}

func (s *releaseHost) did(op string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.ops {
		if o == op {
			n++
		}
	}
	return n
}

func (s *releaseHost) ExecuteTrain(ctx context.Context, c hostclient.Command, a hostclient.TrainArgs) (hostclient.TrainResult, error) {
	var r hostclient.TrainResult
	s.mu.Lock()
	op := a.Op
	if a.Inspect != nil {
		op = a.Inspect.Kind
	}
	s.ops = append(s.ops, op)
	s.mu.Unlock()
	switch a.Op {
	case "inspect":
		v := hostclient.TrainObservation{Result: "pass", At: time.Now().UTC()}
		switch a.Inspect.Kind {
		case "member":
			v.Head = s.heads[a.Inspect.RunID]
		case "current":
			head, err := s.host.Current(ctx)
			if err != nil {
				return r, err
			}
			v.Head = head
		case "check":
			v.Head = a.Inspect.Head
		case "clean":
			s.mu.Lock()
			s.kept = append(s.kept, a.Inspect.Keep)
			s.mu.Unlock()
		}
		r.Observation = &v
	case "assemble":
		b, err := s.host.Assemble(ctx, a.Items)
		if err != nil {
			return r, err
		}
		seen := b
		seen.Remote, seen.Checkout = s.target.Repo, fmt.Sprintf("%x", sha256.Sum256([]byte(b.Checkout)))
		s.mu.Lock()
		s.builds[seen.Checkout] = b
		s.mu.Unlock()
		r.Build = &seen
		r.Plan = &runner.PlanResult{Base: b.Train.Base, Mode: runner.QueueLand, Trains: []runner.PlannedTrain{b.Train}, Out: b.Out}
	case "test":
		s.mu.Lock()
		b, ok := s.builds[a.Build.Checkout]
		s.mu.Unlock()
		if !ok {
			return r, errors.New("another host's release")
		}
		if s.testing != nil {
			close(s.testing)
			select {
			case <-s.hold:
			case <-ctx.Done():
				return r, ctx.Err()
			}
		}
		p, err := s.host.Test(ctx, b)
		if err != nil {
			return r, err
		}
		p.Checkout = a.Build.Checkout
		r.Proof = &p
	default:
		return r, errors.New("not in this test")
	}
	return r, nil
}

// branchBroker is a secret broker that always finds the branch at tip, with rules that fit.
type branchBroker struct {
	workflow.ReleaseBroker
	tip string
}

func (b branchBroker) ReleaseBranch(context.Context, secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
	return secretbroker.ReleaseBranch{OK: true, Tip: b.tip, Bypass: secretbroker.ReleaseBypassNever}, nil
}

// takeoverRig is a server whose engine may release one repository from host-1 or host-2, with a V2 run on
// host-3 that has a signed change, and the hosts' own clients on TLS streams.
type takeoverRig struct {
	t       *testing.T
	d       dbtest.DB
	wf      *workflow.Engine
	srv     *httptest.Server
	key     ed25519.PublicKey
	target  runner.TrainTarget
	hosts   map[string]*releaseHost
	stop    map[string]func()
	run     string
	base    string
	passing *sync.WaitGroup // what the engine does outside a pass
	active  *sync.Map       // the releases it is at
	h       http.Handler
}

func (g *takeoverRig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (g *takeoverRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.d.Owner.Exec(g.t.Context(), q, args...); err != nil {
		g.t.Fatalf("%s: %v", q, err)
	}
}

// connect starts name's client, as the release service or only as the host of the run's checkout.
func (g *takeoverRig) connect(name string) {
	g.t.Helper()
	daemon := paseotest.New(g.t, "tok")
	target := g.target
	target.Host = name
	ctx, cancel := context.WithCancel(g.t.Context())
	c := &hostclient.Client{Name: name, Version: "v", Settle: 10 * time.Millisecond, Logf: func(string, ...any) {},
		Watcher: &hostclient.Watcher{RetryEvery: 20 * time.Millisecond, Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), Token: "tok", ClientID: "test"})
		}, Train: &hostclient.TrainEndpoint{Target: target, ServerKey: g.key, Member: name == "host-3", Executor: g.hosts[name]}},
		Link: &hostclient.Link{Server: g.srv.URL, Host: name, RetryEvery: 20 * time.Millisecond, Token: keyOf(g.t, g.h, name), HTTP: g.srv.Client()}}
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	g.stop[name] = func() { cancel(); <-done }
	g.t.Cleanup(g.stop[name])
	g.until(name+" is online", func() bool {
		return g.one("SELECT count(*)::text FROM host_status WHERE name = $1 AND available AND client_version = 'v'", name) == "1"
	})
}

func (g *takeoverRig) until(what string, ok func() bool) {
	g.t.Helper()
	for end := time.Now().Add(40 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			g.t.Fatalf("%s: never.\nreleases: %s\nrequests: %s", what,
				g.one("SELECT coalesce(string_agg(host||' '||release_phase||': '||why, '; ' ORDER BY created_at), '') FROM repo_merge_trains WHERE release_phase IS NOT NULL"),
				g.one("SELECT coalesce(string_agg(status||': '||detail, '; '), '') FROM repo_land_requests"))
		}
	}
}

func (g *takeoverRig) tick() {
	g.t.Helper()
	if err := g.wf.ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	g.idle()
}

// idle waits until the engine is at no release. A finished command starts it on one at any time, from the
// host's stream, so its WaitGroup cannot be waited for here.
func (g *takeoverRig) idle() {
	g.t.Helper()
	for end := time.Now().Add(40 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		busy := false
		g.active.Range(func(any, any) bool { busy = true; return false })
		if !busy {
			return
		}
		if time.Now().After(end) {
			g.t.Fatal("the engine is still at a release")
		}
	}
}

func newTakeoverRig(t *testing.T) *takeoverRig {
	t.Helper()
	h, d := dbServer(t)
	ensureChanges(h)
	app := h.(*testServer).srv
	g := &takeoverRig{t: t, d: d, h: h, wf: app.wf, hosts: map[string]*releaseHost{}, stop: map[string]func(){}, passing: new(sync.WaitGroup), active: new(sync.Map)}
	g.srv = httptest.NewTLSServer(h)
	t.Cleanup(g.srv.Close)
	rules := runner.ReleaseRules{Branch: "stable", Lane: "shared", Watch: "2m", MigrationOrder: "timestamp", Migrations: []string{"schema/"},
		Schema: []string{"models/"}, Ancestors: []string{}, Conditional: map[string]string{}, CI: []string{"checks"}, Preflight: "test -f file", Suite: "test -f change", Docker: "test -f file",
		Compatibility: "test -f file", Health: "app", BotStart: "job", Post: []string{"smoke"}}
	seed, remote := t.TempDir(), filepath.Join(t.TempDir(), "app.git")
	policy, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "init", "-qb", "stable")
	e2eGit(t, seed, "config", "user.name", "Builder")
	e2eGit(t, seed, "config", "user.email", "builder@example.com")
	writeIn(t, seed, runner.ReleaseFile, string(policy))
	writeIn(t, seed, runner.QueueFile, "mode land\n")
	writeIn(t, seed, "file", "base")
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-qm", "initial")
	e2eGit(t, filepath.Dir(remote), "clone", "-q", "--bare", seed, remote)
	for _, key := range []string{"receive.denyDeletes", "receive.denyNonFastForwards"} {
		e2eGit(t, remote, "config", key, "true")
	}
	g.base = strings.TrimSpace(e2eGit(t, remote, "rev-parse", "stable"))
	g.wf.ReleaseBroker = branchBroker{tip: g.base}
	writeIn(t, seed, "change", "new")
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-qm", "change")
	sha := strings.TrimSpace(e2eGit(t, seed, "rev-parse", "HEAD"))
	bundle, err := runner.ChangeBundle(t.Context(), os.Environ(), seed, g.base, sha, runner.MaxChangeBundle)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := runner.PatchIDs(t.Context(), os.Environ(), seed, g.base, sha)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "bundle")
	if err := os.WriteFile(file, bundle, 0o600); err != nil {
		t.Fatal(err)
	}

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	g.key = pub
	account := g.one("SELECT id::text FROM accounts ORDER BY id LIMIT 1")
	g.target = runner.TrainTarget{Account: 1, Repo: queueRepo, Host: "host-1", Version: "v", Branch: "stable", Lane: "shared", GitHubRepoID: 1, Authority: "binding", PolicyDigest: runner.TrainDigest(rules)}
	if _, err := fmt.Sscan(account, &g.target.Account); err != nil {
		t.Fatal(err)
	}
	heads := map[string]string{}
	server := map[string]runner.TrainHost{} // what the server knows of each host
	for _, name := range []string{"host-1", "host-2", "host-3"} {
		target := g.target
		target.Host = name
		g.hosts[name] = &releaseHost{target: target, heads: heads, builds: map[string]runner.TrainBuild{},
			host: runner.TrainHost{Dir: t.TempDir(), Remote: remote, Name: name, Rules: rules, Bundle: func(context.Context, string) (string, error) { return file, nil }}}
		server[name] = runner.TrainHost{Remote: queueRepo, Name: name, Rules: rules}
		g.connect(name)
	}

	wf := g.one(`INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES($1::text::bigint,'task',1,now(),now()) RETURNING id::text`, account)
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,1,$2::text::bigint,'{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',now())`, wf, account)
	g.exec("INSERT INTO repo_queue_settings(account_id,repo,mode,file_mode) VALUES($1::text::bigint,$2,'land','land')", account, queueRepo)
	g.run = g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,created_at,updated_at,orchestrator_id)
		VALUES($1::text::bigint,$2,1,'host-3','A change','in','running',1,$3,'container',now(),now(),'operator') RETURNING id::text`, account, wf, "https://"+queueRepo)
	heads[g.run] = sha
	g.exec("INSERT INTO containers(kind,current,run_id,account_id,host,container_id,generation,status) VALUES('run',true,$1,$2::text::bigint,'host-3','c',1,'ready')", g.run, account)
	event := g.one(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,$2::text::bigint,now(),'signoff_approved',0,'') RETURNING id::text`, g.run, account)
	g.exec(`INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id,patch) VALUES($1::text::bigint,$2,0,$3,$4,now(),now(),$5::text::bigint,$6)`,
		account, g.run, sha, g.base, event, patch)
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,$2::text::bigint,now(),'next',0,1,'')", g.run, account)
	g.exec(`INSERT INTO run_artifacts(checkpoint_id,account_id,run_id,kind,reason,host,container_id,generation,head,base_commit,object_key,bytes,sha256,uploaded_at,expires_at)
		VALUES(gen_random_uuid(),$1::text::bigint,$2,'bundle','next','host-3','c',1,$3,$4,'objects/change',$5,$6,now(),now()+interval '1 day')`,
		account, g.run, sha, g.base, len(bundle), fmt.Sprintf("%x", sha256.Sum256(bundle)))

	signer := func(name string, member bool) *fleet.TrainSigner {
		target := g.target
		target.Host = name
		return &fleet.TrainSigner{Target: target, Key: key, Member: member}
	}
	lifetime, cancel := context.WithCancel(t.Context())
	trains := private(reflect.ValueOf(g.wf).Elem(), "trains")
	a := reflect.New(trains.Type().Elem()).Elem()
	sampling := reflect.New(private(a, "sampling").Type().Elem())
	private(a, "sampling").Set(sampling)
	g.passing = private(sampling.Elem(), "passes").Addr().Interface().(*sync.WaitGroup)
	g.active = private(sampling.Elem(), "active").Addr().Interface().(*sync.Map)
	private(a, "workers").Set(reflect.ValueOf(new(sync.WaitGroup)))
	private(a, "lifetime").Set(reflect.ValueOf(&lifetime).Elem())
	since := time.Now().Add(-time.Minute).UTC()
	private(a, "since").Set(reflect.ValueOf(since))
	private(a, "binding").SetString("a setup")
	private(a, "policy").SetString("its rules")
	private(a, "walled").SetBool(true)
	g.confirm(since)
	private(a, "signer").Set(reflect.ValueOf(signer("host-1", false)))
	private(a, "host").Set(reflect.ValueOf(server["host-1"]))
	private(a, "members").Set(reflect.ValueOf(map[string]*fleet.TrainSigner{"host-3": signer("host-3", true)}))
	others := private(a, "others")
	other := reflect.New(others.Type().Elem()).Elem()
	private(other, "host").Set(reflect.ValueOf(server["host-2"]))
	private(other, "signer").Set(reflect.ValueOf(signer("host-2", false)))
	others.Set(reflect.Append(others, other))
	k := reflect.New(trains.Type().Key()).Elem()
	private(k, "account").SetInt(g.target.Account)
	private(k, "repo").SetString(queueRepo)
	trains.Set(reflect.MakeMap(trains.Type()))
	trains.SetMapIndex(k, a)
	t.Cleanup(func() { cancel(); g.idle() })
	return g
}

// confirm has the owner's confirmation of the setup stand, for the settings as they are.
func (g *takeoverRig) confirm(at time.Time) {
	g.t.Helper()
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		g.t.Fatal(err)
	}
	var write time.Time
	if err := g.d.Owner.QueryRow(g.t.Context(), "SELECT updated_at FROM repo_queue_settings WHERE repo = $1", queueRepo).Scan(&write); err != nil {
		g.t.Fatal(err)
	}
	plain, err := json.Marshal(map[string]any{"account": g.target.Account, "repo": queueRepo, "sessionId": "a session", "confirmedAt": at, "write": write,
		"binding": "a setup", "policy": "its rules"})
	if err != nil {
		g.t.Fatal(err)
	}
	seal, err := box.Seal(plain, fmt.Sprintf("repo_queue_settings:land:%d:%s", g.target.Account, queueRepo))
	if err != nil {
		g.t.Fatal(err)
	}
	g.exec(`UPDATE repo_queue_settings SET land_confirmed_at = $2, land_confirmed_write = updated_at, land_binding = 'a setup', land_policy = 'its rules', land_seal = $3 WHERE repo = $1`, queueRepo, at, seal)
	g.wf.SecretBox = box
}

// TestReleaseTakeover: a release's host goes away in the middle of its tests. Nothing happens while it may
// come back; then the other capable host assembles and tests the whole release again, with the change's
// handover as it was. What the first host does when it is back counts for nothing.
func TestReleaseTakeover(t *testing.T) {
	t.Parallel()
	g := newTakeoverRig(t)
	first, second := g.hosts["host-1"], g.hosts["host-2"]
	first.testing, first.hold = make(chan struct{}), make(chan struct{})
	ctx := workflow.WithRunnerReport(workflow.WithCallerAgentID(t.Context(), "operator"), workflow.RunnerReport{Head: g.hosts["host-3"].heads[g.run], HasDelivery: true})
	if _, err := g.wf.MoveRun(ctx, "host-3", g.run, workflow.Move{Move: "land", Train: true}); err != nil {
		t.Fatal(err)
	}
	handover := g.one("SELECT id::text||handover::text FROM repo_land_requests")
	g.until("the first host tests", func() bool {
		g.tick()
		select {
		case <-first.testing:
			return true
		default:
			return false
		}
	})
	const hosts = "SELECT string_agg(host||' '||release_phase, ', ' ORDER BY created_at, id) FROM repo_merge_trains WHERE release_phase IS NOT NULL"

	g.stop["host-1"]()
	g.until("the first host is gone", func() bool {
		return g.one("SELECT count(*)::text FROM host_status WHERE name='host-1' AND online") == "0"
	})
	for range 2 {
		g.tick()
	}
	if got := g.one(hosts); got != "host-1 checking" || second.did("assemble") != 0 {
		t.Fatalf("another host started over at once: %s", got)
	}

	g.exec("UPDATE hosts SET last_seen=now()-interval '6 minutes' WHERE name='host-1'")
	g.until("the second host has tested it", func() bool {
		g.tick()
		return g.one("SELECT count(*)::text FROM repo_merge_trains WHERE host='host-2' AND release_proof->>'Host'='host-2'") == "1"
	})
	if got := g.one(hosts); !strings.HasPrefix(got, "host-1 restarted, host-2 ") || second.did("assemble") != 1 || second.did("test") != 1 {
		t.Fatalf("not taken over once: %s, %v", got, second.ops)
	}
	if got := g.one("SELECT string_agg(DISTINCT t.host, ',') FROM repo_merge_train_steps s JOIN repo_merge_trains t ON t.id=s.train_id WHERE s.kind='suite' AND s.ok"); got != "host-2" {
		t.Fatalf("the suite passed on %s", got)
	}
	if got := g.one("SELECT id::text||handover::text FROM repo_land_requests WHERE status='landing'"); got != handover {
		t.Fatal("the change lost its handover")
	}
	if why := g.one("SELECT why FROM repo_merge_trains WHERE host='host-1' AND release_phase IS NOT NULL"); !strings.Contains(why, "host is gone") {
		t.Fatalf("no reason a person can read: %q", why)
	}

	// The first host comes back. Its release is over: it may clean up, and nothing else.
	first.mu.Lock()
	before := slices.Clone(first.ops)
	first.testing = nil
	first.mu.Unlock()
	g.connect("host-1")
	for range 3 {
		g.tick()
	}
	if got := g.one("SELECT count(*)::text FROM repo_merge_trains WHERE host='host-1' AND state='releasing'"); got != "0" {
		t.Fatal("the lost host took the release back")
	}
	first.mu.Lock()
	defer first.mu.Unlock()
	for _, op := range first.ops[len(before):] {
		if op == "assemble" || op == "push" {
			t.Fatalf("the lost host went on with %s", op)
		}
	}
}

// TestReleaseHostsClean: each host is asked over its stream to remove old checkouts, and told which to keep.
func TestReleaseHostsClean(t *testing.T) {
	t.Parallel()
	g := newTakeoverRig(t)
	keep := strings.Repeat("a", 64)
	g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at)
		VALUES($1,$2,'land','releasing','host-2','stopped','shared',jsonb_build_object('Checkout',$3::text),now())`, g.target.Account, queueRepo, keep)
	g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at,ended_at)
		VALUES($1,$2,'land','failed','host-2','blocked','shared',jsonb_build_object('Checkout',$3::text),now(),now())`, g.target.Account, queueRepo, strings.Repeat("b", 64))
	for range 3 { // the later passes are too soon to ask again
		g.tick()
		g.passing.Wait() // nothing but this loop starts work here
	}
	for name, want := range map[string][]string{"host-1": nil, "host-2": {keep}} {
		host := g.hosts[name]
		host.mu.Lock()
		got := slices.Clone(host.kept)
		host.mu.Unlock()
		if len(got) != 1 || !slices.Equal(got[0], want) {
			t.Errorf("%s was told to keep %v, want one message with %v", name, got, want)
		}
	}
}

// TestReleaseStaysOnceSent: a release whose push may have gone out never moves to another host, however long
// its own is away: it keeps its lease, and nothing is sent again.
func TestReleaseStaysOnceSent(t *testing.T) {
	t.Parallel()
	g := newTakeoverRig(t)
	g.stop["host-1"]()
	g.exec("UPDATE hosts SET last_seen=now()-interval '1 day' WHERE name='host-1'")
	id := g.one(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at)
		VALUES($1,$2,'land','releasing','host-1','pushing','shared','{}',now()) RETURNING id::text`, g.target.Account, queueRepo)
	g.exec(`INSERT INTO repo_land_leases(account_id,repo,train_id,acquired_at,expires_at,release_lane) VALUES($1,$2,$3,now(),now()+interval '1 hour','shared')`, g.target.Account, queueRepo, id)
	for _, phase := range []string{"pushing", "uncertain", "deploying", "watching", "stopped"} {
		g.exec("UPDATE repo_merge_trains SET release_phase=$2 WHERE id=$1", id, phase)
		g.tick()
		if got := g.one("SELECT string_agg(host||' '||release_phase,',') FROM repo_merge_trains WHERE release_phase IS NOT NULL"); got != "host-1 "+phase {
			t.Fatalf("%s became %s", phase, got)
		}
	}
	if g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" || g.hosts["host-2"].did("push") != 0 {
		t.Fatal("the release lost its lease, or was sent again")
	}
}
