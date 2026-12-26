package runner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseGatesDeployConfig(t *testing.T) {
	t.Parallel()
	cfg, err := ParseGatesConfig([]byte("deploy_version_url: https://app.example.com/healthz\ndeploy_timeout: 20m\ndeploy_on_failure: auto_revert\n" +
		"checks:\n  - {name: test, run: make test}\n  - {name: smoke, run: curl -fsS \"$INTELLIGENCE_DEPLOY_URL\", smoke: true, timeout: 2m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Deploy == nil || cfg.Deploy.VersionURL != "https://app.example.com/healthz" || cfg.Deploy.Timeout != 20*time.Minute ||
		cfg.Deploy.OnFailure != DeployAutoRevert || cfg.Deploy.SmokeTimeout != 2*time.Minute {
		t.Fatalf("deploy %+v", cfg.Deploy)
	}
	if len(cfg.Checks) != 2 || cfg.Checks[0].Smoke || !cfg.Checks[1].Smoke {
		t.Fatalf("checks %+v", cfg.Checks)
	}
	// The defaults: 30 minutes, report.
	cfg, err = ParseGatesConfig([]byte("deploy_version_url: http://localhost:8080/healthz\nchecks:\n  - {name: test, run: make test}\n"))
	if err != nil || cfg.Deploy == nil || cfg.Deploy.Timeout != DefaultDeployTimeout || cfg.Deploy.OnFailure != DeployReport {
		t.Fatalf("defaults: %+v %v", cfg.Deploy, err)
	}
	// No deploy keys: no verification.
	cfg, err = ParseGatesConfig([]byte("checks:\n  - {name: test, run: make test}\n"))
	if err != nil || cfg.Deploy != nil {
		t.Fatalf("no deploy: %+v %v", cfg.Deploy, err)
	}
	// The Intelligence server's own health, asked through the run's agent socket: report only.
	cfg, err = ParseGatesConfig([]byte("deploy_version_url: intelligence:healthz\ndeploy_timeout: 90m\nchecks:\n  - {name: test, run: make test}\n"))
	if err != nil || cfg.Deploy == nil || cfg.Deploy.VersionURL != SelfDeployURL || cfg.Deploy.Timeout != 90*time.Minute || cfg.Deploy.OnFailure != DeployReport {
		t.Fatalf("self: %+v %v", cfg.Deploy, err)
	}
	for _, bad := range []string{
		// No automatic revert of Intelligence itself.
		"deploy_version_url: intelligence:healthz\ndeploy_on_failure: auto_revert\nchecks:\n  - {name: test, run: make test}\n",
		// Only the one fixed target: no other path, host or form.
		"deploy_version_url: intelligence:/healthz\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: intelligence:metrics\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: intelligence://app.example.com/healthz\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: INTELLIGENCE:healthz\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: ftp://app.example.com/v\nchecks:\n  - {name: test, run: make test}\n",
		// The run reaches the deploy only through the gateway's CONNECT tunnel: plain http only on loopback.
		"deploy_version_url: http://app.example.com/v\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: https://app.example.com/v\ndeploy_on_failure: shrug\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_version_url: https://app.example.com/v\ndeploy_timeout: 9h\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_timeout: 5m\nchecks:\n  - {name: test, run: make test}\n",
		"deploy_on_failure: auto_revert\nchecks:\n  - {name: test, run: make test}\n",
		"checks:\n  - {name: test, run: make test}\n  - {name: smoke, run: 'true', smoke: true}\n",
		"deploy_version_url: https://app.example.com/v\nchecks:\n  - {name: smoke, run: 'true', smoke: true, public: true}\n",
		"deploy_version_url: https://a.example.com/v\ndeploy_version_url: https://b.example.com/v\nchecks:\n  - {name: test, run: make test}\n",
	} {
		if _, err := ParseGatesConfig([]byte(bad)); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

// A smoke check is for a deploy: neither a gate nor a land runs it.
func TestSmokeChecksDoNotRunAsGatesOrOnLand(t *testing.T) {
	t.Parallel()
	gates := "deploy_version_url: http://127.0.0.1:1/v\nchecks:\n  - {name: readme, run: test -f README.md}\n  - {name: smoke, run: 'exit 1', smoke: true}\n"
	dir, head := gateRepo(t, map[string]string{"README.md": "hi\n", GatesFile: gates})
	res, err := RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "s"))
	if err != nil || len(res.Checks) != 1 || res.Checks[0].Name != "readme" || !res.Passed() {
		t.Fatalf("gate %+v %v", res, err)
	}
	g := newLandRig(t, gates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	l := g.land(sha, "", nil)
	if l.Outcome != LandLanded || checkResults(l) != "readme:pass" {
		t.Fatalf("land %+v", l)
	}
	if l.Deploy == nil || l.Deploy.VersionURL != "http://127.0.0.1:1/v" || l.Deploy.OnFailure != DeployReport {
		t.Fatalf("the land result does not say the deploy is verified: %+v", l.Deploy)
	}
}

// deployEndpoint is a fake deploy's version endpoint: it reports whatever version holds.
type deployEndpoint struct {
	srv     *httptest.Server
	version atomic.Value // string
	polls   atomic.Int64
}

func newDeployEndpoint(t *testing.T, version string) *deployEndpoint {
	d := &deployEndpoint{}
	d.version.Store(version)
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		d.polls.Add(1)
		_, _ = fmt.Fprintf(w, `{"status":"ok","version":%q}`, d.version.Load().(string))
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func verifyGates(url, policy, smoke string) string {
	s := "deploy_version_url: " + url + "/healthz\ndeploy_on_failure: " + policy + "\nchecks:\n  - {name: readme, run: test -f README.md}\n"
	if smoke != "" {
		s += "  - {name: smoke, run: '" + smoke + "', smoke: true}\n"
	}
	return s
}

func (g *landRig) verify(sha, base string, timeout time.Duration) VerifyResult {
	g.t.Helper()
	return g.verifyAt(sha, base, timeout, nil)
}

func (g *landRig) verifyAt(sha, base string, timeout time.Duration, now func() time.Time) VerifyResult {
	g.t.Helper()
	env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
	res, err := RunVerify(context.Background(), env, g.clone, VerifyOptions{Sha: sha, Base: base, Branch: "main",
		Scratch: filepath.Join(g.t.TempDir(), "verify"), Interval: 10 * time.Millisecond, Timeout: timeout, now: now})
	if err != nil {
		g.t.Fatalf("RunVerify: %v", err)
	}
	return res
}

// A deploy endpoint that never reports the landed commit: verification waits its timeout and says
// so, with what the endpoint did report. The report policy reverts nothing. Its clock moves 100 ms
// with each poll, so 300 ms are over at the third one however slow the machine is.
func TestRunVerifyTimesOutOnADeployThatNeverReportsTheCommit(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, strings.Repeat("0", 40))
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployReport, ""))
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := g.land(sha, "", nil)
	if l.Outcome != LandLanded {
		t.Fatalf("land %+v", l)
	}
	start := time.Now()
	res := g.verifyAt(l.Landed, l.Base, 300*time.Millisecond, func() time.Time {
		return start.Add(time.Duration(dep.polls.Load()) * 100 * time.Millisecond)
	})
	if res.Outcome != VerifyTimedOut || res.Policy != DeployReport || res.Revert != "" {
		t.Fatalf("verify %+v", res)
	}
	if res.WaitedMS != 300 || res.Polls != 3 || dep.polls.Load() != 3 {
		t.Fatalf("gave up after %d ms and %d polls (the endpoint had %d), want 300 ms and 3", res.WaitedMS, res.Polls, dep.polls.Load())
	}
	if res.Seen != strings.Repeat("0", 40) || !strings.Contains(res.Detail, "never reported "+short(l.Landed)+" in 300ms (3 polls)") {
		t.Fatalf("seen %q detail %q", res.Seen, res.Detail)
	}
	if g.remoteMain() != l.Landed {
		t.Fatalf("main moved to %s", g.remoteMain())
	}
}

// The deploy reports the landed commit after a while, and the smoke checks pass: verified.
func TestRunVerifyWaitsForTheCommitThenRunsSmoke(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, "starting")
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployAutoRevert, `test "$INTELLIGENCE_DEPLOY_SHA" = "$(git rev-parse HEAD)"`))
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := g.land(sha, "", nil)
	go func() {
		time.Sleep(50 * time.Millisecond)
		dep.version.Store(l.Landed[:12])
	}()
	res := g.verify(l.Landed, l.Base, 10*time.Second)
	if res.Outcome != VerifyVerified || res.Seen != l.Landed[:12] || checkVerify(res) != "smoke:pass" || res.Revert != "" {
		t.Fatalf("verify %+v", res)
	}
}

func checkVerify(res VerifyResult) string {
	var out []string
	for _, c := range res.Checks {
		out = append(out, c.Name+":"+c.Result)
	}
	return strings.Join(out, ",")
}

// Another land deployed on top of this one before the endpoint was read: a newer commit that has
// the landed one counts.
func TestRunVerifyAcceptsADeployOfALaterCommit(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, "")
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployReport, ""))
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := g.land(sha, "", nil)
	later := g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	dep.version.Store(later)
	res := g.verify(l.Landed, l.Base, 5*time.Second)
	if res.Outcome != VerifyVerified || res.Seen != later {
		t.Fatalf("verify %+v", res)
	}
	// An unrelated commit (on the base the land rebased on, without it) does not.
	gitT(t, g.other, "checkout", "-q", "-b", "side", l.Base)
	other := g.commit(g.other, "elsewhere", map[string]string{"c.txt": "c\n"})
	gitT(t, g.other, "push", "-q", "origin", other+":refs/heads/side")
	gitT(t, g.clone, "fetch", "-q", "origin", "side")
	dep.version.Store(other)
	if res := g.verify(l.Landed, l.Base, 200*time.Millisecond); res.Outcome != VerifyTimedOut {
		t.Fatalf("an unrelated deploy verified: %+v", res)
	}
}

// With auto_revert, a failing smoke check leaves a commit that reverts the landed range, and the
// land service lands it cleanly: main's tree is back to what it was before the land.
func TestRunVerifySmokeFailureRevertsThroughTheLandService(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, "")
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployAutoRevert, `test ! -f broken.txt`))
	before := g.remoteMain()
	treeBefore := gitT(t, g.remote, "rev-parse", before+"^{tree}")
	g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	sha := g.commit(g.clone, "break it", map[string]string{"broken.txt": "x\n"})
	l := g.land(sha, "", nil)
	dep.version.Store(l.Landed)
	res := g.verify(l.Landed, l.Base, 5*time.Second)
	if res.Outcome != VerifySmokeFailed || res.Policy != DeployAutoRevert || checkVerify(res) != "smoke:fail" {
		t.Fatalf("verify %+v", res)
	}
	if !shaRE.MatchString(res.Revert) || res.Reverts != l.Base+".."+l.Landed {
		t.Fatalf("no revert commit: %+v", res)
	}
	if parent := gitT(t, g.clone, "rev-parse", res.Revert+"^"); parent != l.Landed {
		t.Fatalf("the revert's parent is %s, want the landed %s", parent, l.Landed)
	}
	if msg := gitT(t, g.clone, "log", "-1", "--format=%B", res.Revert); !strings.Contains(msg, "Revert "+short(l.Base)+".."+short(l.Landed)) ||
		!strings.Contains(msg, "break it") {
		t.Fatalf("revert message %q", msg)
	}
	// The revert lands through the land service like any commit.
	r := g.land(res.Revert, "", nil)
	if r.Outcome != LandLanded || r.Landed != g.remoteMain() || checkResults(r) != "readme:pass" {
		t.Fatalf("revert land %+v", r)
	}
	if tree := gitT(t, g.remote, "rev-parse", "main^{tree}"); tree != treeBefore {
		t.Fatalf("main's tree after the revert is %s, want %s", tree, treeBefore)
	}
	if n := gitT(t, g.remote, "rev-list", "--count", before+"..main"); n != "3" {
		t.Fatalf("main gained %s commits, want the two landed and the revert (no force)", n)
	}
}

// The report policy makes no revert commit even when the smoke check fails.
func TestRunVerifySmokeFailureReportOnly(t *testing.T) {
	t.Parallel()
	dep := newDeployEndpoint(t, "")
	g := newLandRig(t, verifyGates(dep.srv.URL, DeployReport, "exit 3"))
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	l := g.land(sha, "", nil)
	dep.version.Store(l.Landed)
	res := g.verify(l.Landed, l.Base, 5*time.Second)
	if res.Outcome != VerifySmokeFailed || res.Revert != "" || res.Checks[0].ExitCode != 3 {
		t.Fatalf("verify %+v", res)
	}
}

func TestVersionMatches(t *testing.T) {
	t.Parallel()
	sha := "0123456789abcdef0123456789abcdef01234567"
	for body, want := range map[string]string{
		`{"version":"` + sha + `"}`:               sha,
		`{"version":"0123456789ab"}`:              "0123456789ab",
		"deployed " + strings.ToUpper(sha[:9]):    sha[:9],
		`{"version":"0123456"}`:                   "0123456",
		`{"version":"abcdef0"}`:                   "",
		`{"version":"012345"}`:                    "",
		`{"build":"20261205","version":"012345"}`: "",
	} {
		if got := versionMatch(body, sha); got != want {
			t.Errorf("versionMatch(%q) = %q, want %q", body, got, want)
		}
	}
}
