package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A land from the host's side with nothing left out: the runner makes the commit ready in the container's
// directories, and the host checks and pushes it. The repositories are throwaway ones.

type pushRig struct {
	*landHost
	g     *landRig
	c     *Config // the container's runner
	clone string
	// edit, for tests, changes what the runner left before the host reads it.
	edit func(out string, res *LandResult)
	// ready is called with each try made ready.
	ready func(try int)
	tries int
}

func newPushRig(t *testing.T, gates string) *pushRig {
	t.Helper()
	return pushRigOn(t, newLandRig(t, gates), "")
}

// pushRigOn lands to g's repository from the checkout clone, "" for a new one.
func pushRigOn(t *testing.T, g *landRig, clone string) *pushRig {
	t.Helper()
	p := &pushRig{landHost: newLandHost(t, "file://"+g.remote), g: g}
	p.cfg.landPush, p.cfg.landWait = nil, func(int) time.Duration { return 0 }
	p.restart(t)
	work := filepath.Join(p.dir, "work")
	p.c = &Config{Repo: "file://" + g.remote, Work: work, IO: filepath.Join(p.dir, "io"), Environ: g.env(), GitName: "Run", GitEmail: "run@example.com"}
	p.clone = filepath.Join(work, "app")
	if clone == "" {
		gitT(t, work, "clone", "-q", g.remote, p.clone)
	} else if err := os.Symlink(clone, p.clone); err != nil {
		t.Fatal(err)
	}
	p.eng.exec = func(ctx context.Context, argv []string, out string) (ExecResult, error) {
		return p.runner(ctx, argv, out), nil
	}
	return p
}

func (p *pushRig) runner(ctx context.Context, argv []string, out string) ExecResult {
	c := *p.c
	i := slices.Index(argv, "runner")
	for _, kv := range argv[:i] {
		if strings.Contains(kv, "=") {
			c.Environ = withEnv(c.Environ, kv)
		}
	}
	sha, attested, _, offer, ok := landArgs(argv[i+2:])
	if !ok || !offer {
		return ExecResult{ExitCode: 2, Output: "the host asked for another land"}
	}
	res, err := mainLand(ctx, &c, sha, attested, out, offer)
	if err != nil {
		return ExecResult{ExitCode: 1, Output: err.Error()}
	}
	if p.edit != nil {
		p.edit(out, &res)
		writeLand(p.g.t, out, res)
	}
	if p.tries++; p.ready != nil {
		p.ready(p.tries)
	}
	return ExecResult{}
}

func (p *pushRig) req(sha string) LandRequest {
	q := landReq(landCmd)
	q.Repo, q.Sha, q.Attested = "", sha, ""
	return q
}

func (p *pushRig) land(t *testing.T, q LandRequest) LandResult {
	t.Helper()
	res, err := p.m.Land(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	if why := LandEvidenceProblem(res); why != "" {
		t.Errorf("the result is no evidence: %s: %+v", why, res)
	}
	left, _ := os.ReadDir(filepath.Join(p.dir, "io"))
	for _, e := range left {
		t.Errorf("left in the container's io directory: %s", e.Name())
	}
	dirs, _ := filepath.Glob(filepath.Join(p.dir, "land", "push-*"))
	if len(dirs) > 0 {
		t.Errorf("left beside the receipts: %v", dirs)
	}
	return res
}

func TestHostPushesWhatTheRunnerMadeReady(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n", "sub/.gitattributes": "*.txt text\n"})
	base := p.g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	mark := hookMarks(t, p.clone)
	otherRepository(t, p.g, p.clone)
	q := p.req(sha)
	q.Approval = &LandApproval{Sha: sha}
	res := p.land(t, q)
	if res.Outcome != LandLanded || !res.Pushed || res.Base != base || res.Landed != p.g.remoteMain() || res.Range != base+".."+res.Landed ||
		res.Files != 2 || res.Attempts != 1 || !res.Rechecked || checkResults(res) != "readme:pass,public:pass" || res.Check == nil {
		t.Fatalf("land %+v (main %s)", res, p.g.remoteMain())
	}
	if ran, err := os.ReadFile(mark); err == nil {
		t.Fatalf("hooks of the checkout ran: %s", ran)
	}
	gitT(t, p.g.remote, "fsck", "--strict", "--connectivity-only")
	again := p.req(sha)
	again.RequestID, again.CommandID = 8, landCmd2
	if res := p.land(t, again); res.Outcome != LandEquivalent {
		t.Fatalf("landed again: %+v", res)
	}
	third := p.req(res.Landed)
	third.RequestID, third.CommandID = 9, landCmd2
	if res := p.land(t, third); res.Outcome != LandAlreadyLanded || res.Landed != third.Sha {
		t.Fatalf("a commit main has: %+v", res)
	}
}

// A branch that moves after the commit is ready has it made ready again, up to the limit.
func TestHostLandsAgainWhenTheBaseMoved(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	p.ready = func(try int) {
		if try < 3 {
			p.g.moveMain("move", map[string]string{"m.txt": strings.Repeat("m\n", try)})
		}
	}
	res := p.land(t, p.req(sha))
	if res.Outcome != LandLanded || res.Attempts != 3 || res.Landed != p.g.remoteMain() {
		t.Fatalf("land %+v", res)
	}
	if len(res.Earlier) != 4 || res.Earlier[0].Try != 1 || res.Earlier[2].Try != 2 || res.Earlier[2].Verdict != GatePass {
		t.Fatalf("lost checks from ready offers: %+v", res.Earlier)
	}

	p = newPushRig(t, landGates)
	sha = p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	p.ready = func(try int) { p.g.moveMain("move", map[string]string{"m.txt": strings.Repeat("m\n", try)}) }
	res = p.land(t, p.req(sha))
	if res.Outcome != LandPushFailed || res.Attempts != DefaultLandTries || res.Pushed || !strings.Contains(res.Detail, "moved before each") {
		t.Fatalf("a branch that keeps moving: %+v", res)
	}
}

// Work goes on after a land that was rebased: the checkout has the first commit as it was, main has it as it
// landed, and the next land is of the second alone.
func TestHostLandsWhatFollowsARebasedLand(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "first", map[string]string{"a.txt": "one\n"})
	p.g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	if res := p.land(t, p.req(sha)); res.Outcome != LandLanded || res.Landed == sha {
		t.Fatalf("the first: %+v", res)
	}
	q := p.req(p.g.commit(p.clone, "second", map[string]string{"a.txt": "two\n"}))
	q.RequestID, q.CommandID = 8, landCmd2
	if res := p.land(t, q); res.Outcome != LandLanded || res.Files != 1 || gitT(t, p.g.remote, "show", "main:a.txt") != "two" {
		t.Fatalf("the second: %+v", res)
	}
}

// What the container says is no reason to push: the host looks at the commits.
func TestHostPushesNothingItCannotConfirm(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit    func(t *testing.T, p *pushRig, sha string) func(string, *LandResult)
		approve bool
		outcome string
		detail  string
	}{
		"another branch": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Branch = "release" }
		}, false, LandNotRun, "this land is to main"},
		"a claimed push": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) {
				r.Outcome, r.Pushed, r.Range = LandLanded, true, r.Base+".."+r.Landed
			}
		}, false, LandNotRun, "only the host pushes"},
		"a claimed earlier land": {func(_ *testing.T, _ *pushRig, sha string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Outcome, r.Landed = LandAlreadyLanded, sha }
		}, false, LandNotRun, "does not have"},
		"no outcome of a check": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Checks = r.Checks[:1] }
		}, false, LandNotRun, "public has no outcome"},
		"no recheck": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) {
				r.Rechecked, r.RecheckSkipped, r.Checks = false, "the tree is the one whose checks passed", r.Checks[1:]
			}
		}, false, LandNotRun, "did not run"},
		"a failed check": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Checks[0].Result = GateFail }
		}, false, LandNotRun, "did not pass"},
		"no commits": {func(t *testing.T, _ *pushRig, _ string) func(string, *LandResult) {
			return func(out string, _ *LandResult) {
				if err := os.Remove(filepath.Join(out, landHistoryName)); err != nil {
					t.Error(err)
				}
			}
		}, false, LandNotRun, landHistoryName},
		"another commit": {otherCommit, false, LandNotRun, "differ in a.txt"},
		"two outcomes of one check": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Checks = append(r.Checks, r.Checks[0]) }
		}, false, LandNotRun, "readme has 2 outcomes"},
		"a pass that is none": {func(*testing.T, *pushRig, string) func(string, *LandResult) {
			return func(_ string, r *LandResult) { r.Checks[1].ExitCode = 3 }
		}, false, LandNotRun, "could not be recorded"},
		"another commit than the approved one": {otherCommit, true, LandPatchChanged, "a.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPushRig(t, landGates)
			sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
			main := p.g.moveMain("add b", map[string]string{"b.txt": "b\n"})
			p.edit = tc.edit(t, p, sha)
			q := p.req(sha)
			if tc.approve {
				q.Approval = &LandApproval{Sha: sha}
			}
			res := p.land(t, q)
			if res.Outcome != tc.outcome || !strings.Contains(res.Detail, tc.detail) || res.Pushed {
				t.Errorf("land %+v, want %s: %s", res, tc.outcome, tc.detail)
			}
			if now := p.g.remoteMain(); now != main {
				t.Errorf("main moved to %s", short(now))
			}
		})
	}
}

// otherCommit offers an edit of the commit in its place, packed as the runner packs one.
func otherCommit(t *testing.T, p *pushRig, sha string) func(string, *LandResult) {
	return func(out string, r *LandResult) {
		gitT(t, p.clone, "checkout", "-q", "--detach", r.Base)
		gitT(t, p.clone, "cherry-pick", sha)
		p.g.write(p.clone, map[string]string{"a.txt": "other\n"})
		gitT(t, p.clone, "commit", "-q", "-a", "--amend", "--no-edit")
		r.Landed = gitT(t, p.clone, "rev-parse", "HEAD")
		p.repack(t, out, r, sha)
	}
}

// A setup file is landed only as it was tried and shown, whatever the container compared it with.
func TestHostChecksTheSetupFileItself(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "setup", map[string]string{EnvironmentFile: "version: 1\nsetup:\n  run: [\"true\"]\n"})
	main := p.g.remoteMain()
	run := p.eng.exec
	p.eng.exec = func(ctx context.Context, argv []string, out string) (ExecResult, error) {
		// The container's runner is told that any version may land.
		return run(ctx, slices.Insert(slices.Clone(argv), slices.Index(argv, "runner"), LandEnvironmentEnv+"="+landAnyEnvironment), out)
	}
	res := p.land(t, p.req(sha))
	if res.Outcome != LandNotRun || !strings.Contains(res.Detail, RunTheTryFirst) || p.g.remoteMain() != main {
		t.Fatalf("land %+v", res)
	}
}

func TestHostLandRetryObservationsOverARestart(t *testing.T) {
	t.Parallel()
	g, approved, env, runs := raceRig(t, "1")
	p := pushRigOn(t, g, g.clone)
	p.c.Environ = env
	q := p.req(approved)
	q.Approval = &LandApproval{Sha: approved}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	p.cfg.landWait = func(int) time.Duration {
		stop() // after recording the retry, before launching it
		return time.Minute
	}
	p.restart(t)
	key := testKey("example.org/demo/TestRead")
	p.edit = func(_ string, l *LandResult) {
		c := &l.Checks[0]
		c.Tests = &checkReport{State: "complete", Tests: []TestResult{{Key: key, Result: c.Result}}}
		c.Output = "private-value"
		// The host alone assigns try numbers.
		l.Earlier = CheckHistory{GateOutcome{Name: "suite", Result: GatePass}.Evidence(1)}
	}
	if _, err := p.m.Land(ctx, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopping between tries: %v", err)
	}
	// Snapshot the actual pushing receipt before the host replaces it.
	path := landRecordPath(filepath.Join(p.dir, "land"), q.RequestID)
	if err := os.Symlink(path, filepath.Join(g.remote, "current-receipt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.remote, "hooks", "pre-receive"), []byte("#!/bin/sh\ncp current-receipt pushing-receipt\n"), 0700); err != nil {
		t.Fatal(err)
	}
	q.Redelivery = true
	for _, replay := range []bool{false, true} {
		p.restart(t)
		res := p.land(t, q)
		if res.Outcome != LandLanded || res.Attempts != 2 || runs() != 2 || res.Receipt.Replayed != replay {
			t.Fatalf("land after restart: %+v", res)
		}
		if len(res.Earlier) != 2 || res.Earlier[0].Try != 1 || res.Earlier[0].Verdict != GateFail ||
			!slices.Equal(res.Earlier[0].Tests, []TestResult{{Key: key, Result: GateFail}}) ||
			res.Checks[0].Tests == nil || !slices.Equal(res.Checks[0].Tests.Tests, []TestResult{{Key: key, Result: GatePass}}) {
			t.Fatalf("retry evidence: %+v", res.Earlier)
		}
		b, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(b), "private-value") {
			t.Fatal("expected a receipt without check output", err)
		}
	}
	snapshot := filepath.Join(g.remote, "pushing-receipt")
	rec, err := readLandRecord(snapshot)
	if err != nil || rec.State != landPushing || rec.Try != 2 || len(rec.Earlier) != 2 || rec.Earlier[0].Verdict != GateFail {
		t.Fatalf("pushing receipt lost the first try: %+v %v", rec, err)
	}
	if err := writeLandRecord(path, rec); err != nil {
		t.Fatal(err)
	}
	p.restart(t)
	for range 2 {
		res := p.land(t, q)
		if res.Outcome != LandUncertain || res.Attempts != 2 || res.Candidate != rec.Landed || len(res.Earlier) != 2 ||
			!slices.Equal(res.Earlier[0].Tests, []TestResult{{Key: key, Result: GateFail}}) || runs() != 2 {
			t.Fatalf("recovered push: %+v", res)
		}
	}
}

func TestLandHistoryIsNotPushEvidence(t *testing.T) {
	t.Parallel()
	history := CheckHistory{GateOutcome{Name: "suite", Result: GatePass}.Evidence(1)}
	for _, tries := range []int{0, 2} {
		l := LandResult{Outcome: LandNotRun, Attempts: tries, Earlier: history, Base: landBase, Sha: landSha, Protocol: LandProtocol}
		if why := LandEvidenceProblem(l); why != "" {
			t.Fatal(why)
		}
		got := olderAnswer(l)
		if got.Outcome != LandUncertain || got.Attempts != tries || got.Base != "" || got.Candidate != "" ||
			len(got.Earlier) != 1 || LandEvidenceProblem(got) != "" {
			t.Fatalf("older answer: %+v", got)
		}
	}
}

// A host client that stops takes the land up where it was: a commit made ready is pushed once, and one
// whose push may have been sent is not pushed again.
func TestHostLandOverARestart(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	ctx, stop := context.WithCancel(t.Context())
	p.ready = func(int) { stop() }
	q := p.req(sha)
	if res, err := p.m.Land(ctx, q); !errors.Is(err, context.Canceled) {
		t.Fatalf("a stopped host client: %+v %v", res, err)
	}
	before := p.g.remoteMain()
	p.ready = nil
	p.restart(t)
	q.Redelivery = true
	res := p.land(t, q)
	if res.Outcome != LandLanded || res.Landed != p.g.remoteMain() || res.Base != before || p.tries != 1 {
		t.Fatalf("taken up: %+v (made ready %d times)", res, p.tries)
	}

	path := filepath.Join(p.dir, "land", "7.json")
	rec, err := readLandRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLandRecord(path, landRecord{Binding: rec.Binding, State: landPushing, StartedAt: rec.StartedAt, Offer: true, Try: 1, Base: before, Landed: res.Landed}); err != nil {
		t.Fatal(err)
	}
	p.restart(t)
	main := p.g.remoteMain()
	for range 2 {
		if res := p.land(t, q); res.Outcome != LandUncertain || res.InFlight || !strings.Contains(res.Detail, "may have pushed") {
			t.Fatalf("a push nobody saw the end of: %+v", res)
		}
	}
	if p.tries != 1 || p.g.remoteMain() != main {
		t.Fatal("it ran again")
	}
}

// A container that started before hosts pushed has a runner that knows no such land.
func TestHostGivesAnOlderContainerItsRunner(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	p.cfg.Binary = filepath.Join(t.TempDir(), "host-binary")
	if err := os.WriteFile(p.cfg.Binary, []byte("this host's runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.restart(t)
	run, older := p.eng.exec, 0
	p.eng.exec = func(ctx context.Context, argv []string, out string) (ExecResult, error) {
		i := slices.Index(argv, "runner")
		if argv[i-1] == "intelligence" {
			older++
			return ExecResult{ExitCode: 2, Output: "usage: intelligence runner land --sha COMMIT_ID [--attested COMMIT_ID] --out ABSOLUTE_DIR"}, nil
		}
		if b, err := os.ReadFile(filepath.Join(out, landRunnerName)); err != nil || string(b) != "this host's runner" ||
			argv[i-1] != filepath.Join(IODir, "land-"+landCmd, landRunnerName) {
			t.Errorf("ran %v (%q %v)", argv, b, err)
		}
		return run(ctx, argv, out)
	}
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	if res := p.land(t, p.req(sha)); res.Outcome != LandLanded || older != 1 || p.g.remoteMain() != sha {
		t.Fatalf("land %+v (%d)", res, older)
	}
}

// throughGateway puts the rig's repository on record behind a gateway that serves it with h. The login has to
// be the push's, and nowhere in the run's directory.
func (p *pushRig) throughGateway(t *testing.T, h http.Handler) {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("run:igt_landtoken")); r.Header.Get("Authorization") != want {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		if at := holds(t, "igt_landtoken", p.dir); len(at) > 0 {
			t.Errorf("the push's login is in %v", at)
		}
		r.URL.Path = strings.Replace(r.URL.Path, "/git/acme/app.git", "/"+filepath.Base(p.g.remote), 1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(gw.Close)
	_, port, _ := strings.Cut(strings.TrimPrefix(gw.URL, "http://"), ":")
	p.cfg.GatewayURL, p.cfg.Hosts = "http://gateway.example.com:"+port, []string{"gateway.example.com:127.0.0.1"}
	st := state0("https://github.com/acme/app")
	st.Base = "main"
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(p.dir, "run.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	p.restart(t)
}

// The push goes through the gateway, at the address the containers have for it, with a login that no
// directory or command of the container ever has.
func TestHostPushesThroughTheGateway(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates)
	var pushes atomic.Int32
	p.throughGateway(t, p.g.overHTTP(func(w http.ResponseWriter, arrive func() *httptest.ResponseRecorder) {
		pushes.Add(1)
		passOn(w, arrive())
	}))
	run := p.eng.exec
	p.eng.exec = func(ctx context.Context, argv []string, out string) (ExecResult, error) {
		if p.tokens.Load() != 0 {
			t.Error("the push's login was made before there was anything to push")
		}
		return run(ctx, argv, out)
	}
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n"})
	p.g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	res := p.land(t, p.req(sha))
	if res.Outcome != LandLanded || res.Landed != p.g.remoteMain() || pushes.Load() != 1 || p.tokens.Load() != 1 {
		t.Fatalf("land %+v (%d pushes, %d logins)", res, pushes.Load(), p.tokens.Load())
	}
}

// The runner has only the files it needed of a repository cloned without them, and so has the host.
func TestHostPushesFromACloneWithoutEveryFile(t *testing.T) {
	t.Parallel()
	p := newPushRig(t, landGates+"rebase_recheck: disjoint\n")
	p.g.moveMain("old", map[string]string{"old.txt": "one\n", ".gitattributes": "log.txt merge=union\n", "log.txt": "start\n"})
	p.g.moveMain("newer", map[string]string{"old.txt": "two\n"})
	gitT(t, p.g.remote, "config", "uploadpack.allowFilter", "true")
	gitT(t, p.g.remote, "config", "uploadpack.allowAnySHA1InWant", "true")
	p.clone = filepath.Join(p.c.Work, "app")
	if err := os.RemoveAll(p.clone); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", "--filter=blob:none", "file://"+p.g.remote, p.clone).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	sha := p.g.commit(p.clone, "add a", map[string]string{"a.txt": "a\n", "log.txt": "start\nours\n"})
	p.g.moveMain("rename", map[string]string{"moved.txt": "two\n", "log.txt": "start\ntheirs\n"})
	q := p.req(sha)
	res := p.land(t, q)
	if res.Outcome != LandLanded || res.Files != 2 || res.Landed != p.g.remoteMain() {
		t.Fatalf("land %+v", res)
	}
	gitT(t, p.g.remote, "fsck", "--strict")
}
