package workflow

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	noContainers = "Container runs land the ordinary way while release checks run without a wall."
	noOtherHosts = "Runs from this host land the ordinary way while release checks run without a wall."
)

// addOn is add for a run on host, which the rig gets if it is new.
func (g *releaseRig) addOn(host, name string) string {
	g.t.Helper()
	g.exec(`INSERT INTO hosts (stream_id,name,client_version,last_seen,connected,projects) SELECT gen_random_uuid(),$1,'current',now(),true,projects FROM hosts WHERE name='builder'
 AND NOT EXISTS (SELECT 1 FROM hosts WHERE name=$1)`, host)
	id := g.add("first", name, "new")
	g.exec("UPDATE workflow_runs SET host=$2 WHERE id=$1", id, host)
	g.exec("UPDATE repo_change_bundles SET host=$2 WHERE run_id=$1", id, host)
	return id
}

// refusal is what the run on host is told when it hands its change over, "" when it is taken.
func (g *releaseRig) refusal(host, id string) string {
	g.t.Helper()
	ctx := WithRunnerReport(WithCallerAgentID(g.t.Context(), "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
	_, err := g.engine().MoveRun(ctx, host, id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}})
	var no *Refusal
	if err != nil && !errors.As(err, &no) {
		g.t.Fatal(err)
	}
	if no == nil {
		return ""
	}
	return no.Msg
}

func (g *releaseRig) allow(a QueueActor, hosts map[string][]string) error {
	return g.engine().SetQueue(g.t.Context(), a, QueueSettingsChange{Repo: g.k.repo, UnwalledHostAllowlist: &hosts})
}

// While the checks run without a wall, a release host tests only its own runs' changes, and those of the
// hosts that the owner named for it.
func TestUnwalledChecksTakeOnlySomeRuns(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.a.walled = false
	if got := g.refusal("builder", g.add("container", "box", "new")); got != noContainers {
		t.Errorf("a container run: %q", got)
	}
	other := g.addOn("run-b", "other")
	if got := g.refusal("run-b", other); got != noOtherHosts {
		t.Errorf("a host that nobody named: %q", got)
	}
	if err := g.allow(releaseOwner(), map[string][]string{"run-b": {"builder"}}); err != nil {
		t.Fatal(err)
	}
	if got := g.refusal("run-b", other); got != noOtherHosts {
		t.Errorf("the wrong way round: %q", got)
	}
	if g.one("SELECT count(*)::text FROM repo_land_requests") != "0" {
		t.Fatal("a refused change is queued")
	}
	if got := g.refusal("builder", g.add("first", "own", "new")); got != "" {
		t.Errorf("the release host's own run: %q", got)
	}
	if err := g.allow(releaseOwner(), map[string][]string{"builder": {"run-b"}}); err != nil {
		t.Fatal(err)
	}
	if got := g.refusal("run-b", other); got != "" {
		t.Errorf("a named host: %q", got)
	}
	// It is for this one release host: the other way, the same two hosts are refused.
	back := g.add("first", "back", "new")
	// The second host must belong to this account to reach the allowlist check.
	g.exec("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('run-b',1,'synthetic-b',now())")
	g.a.host.Name = "run-b"
	if got := g.refusal("builder", back); got != noOtherHosts {
		t.Errorf("the reverse: %q", got)
	}
	// With a wall, any run's change is taken.
	g.a.host.Name, g.a.walled = "builder", true
	if got := g.refusal("builder", g.add("container", "walled", "new")); got != "" {
		t.Errorf("behind a wall: %q", got)
	}
}

// The release's host may not be the one that the change was handed to, so it is looked at again there.
func TestUnwalledChecksLookAgain(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.a.walled = false
	if err := g.allow(releaseOwner(), map[string][]string{"builder": {"run-b"}}); err != nil {
		t.Fatal(err)
	}
	if got := g.refusal("run-b", g.addOn("run-b", "other")); got != "" {
		t.Fatal(got)
	}
	g.exec("UPDATE repo_queue_settings SET unwalled_host_allowlist='{}'")
	for range 3 {
		g.tick()
	}
	if got := g.one("SELECT status||': '||detail FROM repo_land_requests"); got != landCanceled+": "+noOtherHosts || g.tip() != g.base ||
		g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='suite'") != "0" {
		t.Fatal("tested a change that it may not: ", got)
	}
}

func TestOnlyTheOwnerNamesHosts(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	const list = "SELECT unwalled_host_allowlist::text FROM repo_queue_settings"
	if got := g.one(list); got != "{}" {
		t.Fatalf("it starts as %s", got)
	}
	named := map[string][]string{" builder ": {"run-c", "run-b ", "run-b", "builder"}, "run-b": {}}
	for who, a := range map[string]QueueActor{"a bot": {Account: 1, Username: "owner", BotID: "helper", SessionID: "x"}, "no session": {Account: 1, Username: "owner"}} {
		var no *Refusal
		if err := g.allow(a, named); !errors.As(err, &no) || g.one(list) != "{}" {
			t.Errorf("%s: %v", who, err)
		}
	}
	for _, hosts := range []map[string][]string{{"": {"run-b"}}, {"builder": {""}}, {"builder": {"a b"}}, {"../x": {"run-b"}}} {
		if g.allow(releaseOwner(), hosts) == nil {
			t.Errorf("took %v", hosts)
		}
	}
	since := g.one("SELECT land_confirmed_at::text FROM repo_queue_settings")
	g.now = g.now.Add(time.Minute)
	if err := g.allow(releaseOwner(), named); err != nil {
		t.Fatal(err)
	}
	if got := g.one(list); got != `{"builder": ["run-b", "run-c"]}` {
		t.Errorf("kept %s", got)
	}
	if g.gate(g.engine()) != ReleasesLand || g.one("SELECT land_confirmed_at::text FROM repo_queue_settings") != since {
		t.Error("naming hosts turned landing off, or on anew")
	}
	none := []string{}
	if err := g.engine().SetQueue(t.Context(), releaseOwner(), QueueSettingsChange{Repo: g.k.repo, StopBotSlugs: &none}); err != nil || g.one(list) == "{}" {
		t.Error("saving the bots lost the hosts", err)
	}
	if err := g.allow(releaseOwner(), map[string][]string{}); err != nil || g.one(list) != "{}" {
		t.Error("they cannot be taken off", err)
	}
}

// A triage runs the changes' code again: not that of one whose approval is gone.
func TestTriageRechecksApprovals(t *testing.T) {
	t.Parallel()
	deny := func(g *releaseRig, id string) {
		g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", id)
	}
	const status = "SELECT status FROM repo_land_requests WHERE run_id=$1"
	t.Run("before the first", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "test ! -f bad")
		good, bad := g.add("first", "good", "new"), g.add("second", "bad", "new")
		g.hand(good)
		g.hand(bad)
		g.until("triage")
		deny(g, bad)
		g.tick()
		if got := g.one(status, bad); got != landCanceled {
			t.Fatalf("the withdrawn change is %s", got)
		}
		g.until("watching")
		if n := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind IN ('triage','no_verdict')"); n != "0" {
			t.Fatalf("%s triages ran it again", n)
		}
		if g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "good", "bad") != "good" {
			t.Fatal("the other change did not land alone")
		}
	})
	t.Run("before a repeat", func(t *testing.T) {
		t.Parallel()
		s := newSignedRig(t, 0)
		s.tested(s.built(), true)
		c, _ := s.next("triage")
		if err := s.e.reg.UpdateCommand(s.ctx, "builder", hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed}, s.e.Now()); err != nil {
			t.Fatal(err)
		}
		s.pass()
		deny(s.releaseRig, s.second)
		s.after(30 * time.Second)
		if _, arg := s.next("assemble"); len(arg.Items) != 1 || arg.Items[0].RunID != s.first {
			t.Fatalf("assembles %+v", arg.Items)
		}
		if n := s.one("SELECT count(*)::text FROM commands WHERE args->>'op'='triage'"); n != "1" || s.one(status, s.second) != landCanceled {
			t.Fatalf("%s triages, and the withdrawn change is %s", n, s.one(status, s.second))
		}
	})
}

// sent is the command for op as it goes to the host, not signed yet.
func (s *signedRig) sent(op string) fleet.Command {
	s.t.Helper()
	for range 200 {
		s.pass()
		if id := s.one("SELECT coalesce((SELECT id::text FROM commands WHERE status='sent' AND args->>'op'=$1 ORDER BY created_at DESC LIMIT 1),'')", op); id != "" {
			c, err := s.e.reg.Command(s.ctx, id)
			if err != nil {
				s.t.Fatal(err)
			}
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.t.Fatalf("no %s was sent", op)
	return fleet.Command{}
}

func (s *signedRig) sign(c fleet.Command) error {
	wire := c.Wire()
	wire.ServerTime = s.e.Now()
	return s.e.SignTrain(s.ctx, c, &wire)
}

// A change that is withdrawn once its command is queued is not run: not when the command goes out or is sent
// again, and not by the next check of a triage that runs already.
func TestWithdrawnChangeRunsNoMore(t *testing.T) {
	t.Parallel()
	for _, tc := range [][2]string{{"assemble", "denied"}, {"test", "taken out"}, {"triage", "denied"}, {"triage", "taken out"}} {
		op, how := tc[0], tc[1]
		t.Run(op+"/"+how, func(t *testing.T) {
			t.Parallel()
			s := newSignedRig(t, 0)
			switch op {
			case "test":
				s.built()
			case "triage":
				s.tested(s.built(), true)
			}
			c := s.sent(op)
			arg, err := hostclient.DecodeTrainArgs(c.Args)
			if err != nil {
				t.Fatal(err)
			}
			step := func(host string, claim hostclient.TrainClaim) error {
				return s.e.CheckTrainStep(s.ctx, 1, host, c.ID, claim)
			}
			mine := hostclient.TrainClaim{Digest: arg.Digest()}
			// A wait that ends by itself is not a withdrawal. It hides none, either: the run waits to the end.
			s.exec("UPDATE workflow_runs SET status=$2 WHERE id=$1", s.second, WaitingQuota)
			if err := s.sign(c); err != nil {
				t.Fatal("refused for a wait", err)
			}
			if err := step("builder", mine); (err == nil) != (op == "triage") {
				t.Fatalf("a step of a %s: %v", op, err)
			}
			if step("other", mine) == nil || step("builder", hostclient.TrainClaim{Digest: "x"}) == nil {
				t.Fatal("another host, or another command, may go on")
			}
			if how == "denied" {
				s.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", s.second)
			} else {
				s.exec(`INSERT INTO repo_queue_items(account_id,run_id,repo,removed_at,updated_at) VALUES(1,$1,$2,now(),now())
					ON CONFLICT (run_id) DO UPDATE SET removed_at=now()`, s.second, s.k.repo)
			}
			if s.sign(c) == nil {
				t.Fatal("the command went out")
			}
			if step("builder", mine) == nil {
				t.Fatal("the next check may start")
			}
			// The release does not wait for that command to end.
			for range 3 {
				s.pass()
			}
			if got := s.one("SELECT status FROM repo_land_requests WHERE run_id=$1", s.second); got != landCanceled {
				t.Fatalf("the withdrawn change is %s", got)
			}
			if s.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", arg.TrainID) != "restarted" || s.one("SELECT status FROM repo_land_requests WHERE run_id=$1", s.first) != "landing" {
				t.Fatal("the other change does not go on without it")
			}
		})
	}
}

// The worker asks before each check of a triage, and starts none after a no.
func TestTriageAsksBeforeEachCheck(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	g := releaseFixture(t, "echo x >> "+ran+"; test ! -f bad")
	g.hand(g.add("first", "bad", "new"))
	g.until("triage")
	var build, proof []byte
	if err := g.p.QueryRow(t.Context(), "SELECT release_build, release_proof FROM repo_merge_trains WHERE release_phase='triage'").Scan(&build, &proof); err != nil {
		t.Fatal(err)
	}
	var b runner.TrainBuild
	var p runner.TrainProof
	if json.Unmarshal(build, &b) != nil || json.Unmarshal(proof, &p) != nil {
		t.Fatal("no build")
	}
	count := func() int {
		data, err := os.ReadFile(ran)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "x")
	}
	before, asked, host := count(), 0, g.a.host
	host.Before = func(context.Context) error {
		if asked++; asked > 1 {
			return errors.New("withdrawn")
		}
		return nil
	}
	if _, _, err := host.Triage(t.Context(), b, p); !errors.Is(err, runner.ErrTrainStep) || asked != 2 || count() != before+1 {
		t.Fatalf("asked %d times, ran %d: %v", asked, count()-before, err)
	}
}

// A queue whose settings said land before there were confirmations stays as it was: nothing turns it on.
func TestLandFromBeforeConfirmationsStaysOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := dbtest.NewBeforeMigration(t, "_merge_queue_land_confirmation.sql")
	for _, q := range []string{"INSERT INTO accounts (id,username,password_hash,role_name) VALUES (1,'owner','x','reader') ON CONFLICT DO NOTHING",
		"INSERT INTO repo_queue_settings(account_id,repo,mode,file_mode) VALUES(1,'github.com/acme/app','land','land')"} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var row string
	if err := d.Owner.QueryRow(ctx, `SELECT mode||' '||file_mode||' '||num_nonnulls(land_confirmed_at,land_confirmed_write,land_binding,land_policy,land_seal,land_check,land_checked_at)||' '||unwalled_host_allowlist::text
		FROM repo_queue_settings`).Scan(&row); err != nil || row != "land land 0 {}" {
		t.Fatalf("%q %v", row, err)
	}
	e := NewEngine(d.Owner, nil)
	e.Version, e.SecretBox = "v1", releaseBox(t)
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared"}
	target := runner.TrainTarget{Account: 1, Repo: "github.com/acme/app", Host: "builder", Version: "v1", Branch: "main", Lane: "shared", GitHubRepoID: 7, Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}
	if err := e.BindReleases(t.Context(), ReleaseSettings{Account: 1, Repo: target.Repo, Branch: "main", AppID: "42", Rules: rules,
		Hosts: []ReleaseHost{{Name: "builder", Signer: &fleet.TrainSigner{Target: target, Key: key}}}}); err != nil {
		t.Fatal(err)
	}
	if gate, err := e.ReleaseGate(ctx, 1, target.Repo); err != nil || gate != ReleasesOff {
		t.Fatalf("the gate is %s: %v", gate, err)
	}
	if a, _ := e.binding(queueRepo{1, target.Repo}); a.walled {
		t.Error("checks count as walled though nobody said so")
	}
	// An owner's save of something else does not turn it on either.
	hosts := map[string][]string{"builder": {"run-b"}}
	if err := e.SetQueue(ctx, releaseOwner(), QueueSettingsChange{Repo: target.Repo, UnwalledHostAllowlist: &hosts}); err != nil {
		t.Fatal(err)
	}
	if gate, err := e.ReleaseGate(ctx, 1, target.Repo); err != nil || gate != ReleasesOff {
		t.Fatalf("after a save the gate is %s: %v", gate, err)
	}
	var said string
	if err := d.Owner.QueryRow(ctx, "SELECT text FROM repo_queue_events WHERE kind='settings'").Scan(&said); err != nil {
		t.Fatal(err)
	}
	var kept QueueSettingsChange
	if json.Unmarshal([]byte(said), &kept) != nil || kept.UnwalledHostAllowlist == nil || len((*kept.UnwalledHostAllowlist)["builder"]) != 1 {
		t.Errorf("the record says %s", said)
	}
}
