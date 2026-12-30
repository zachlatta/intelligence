package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// The host's side of a land: receipts, replays, overlapping deliveries and cleanup. Synthetic
// fixtures only: a fake engine whose Exec stands in for `runner land` in the container.

const (
	landHostRun = "0123abcd-0000-4000-8000-00000000a001"
	landCmd     = "0123abcd-0000-4000-8000-00000000c001"
	landCmd2    = "0123abcd-0000-4000-8000-00000000c002"
)

// landEngine runs `intelligence runner land` through exec, with the out directory as the host
// sees it.
type landEngine struct {
	startEngine
	io    string
	execs atomic.Int32
	exec  func(ctx context.Context, argv []string, out string) (ExecResult, error)
}

func (e *landEngine) Exec(ctx context.Context, _, _, _ string, argv []string) (ExecResult, error) {
	if len(argv) >= 4 && argv[0] == "sh" && argv[1] == "-c" {
		switch argv[3] {
		case attemptArg0Alive:
			return ExecResult{ExitCode: 0, Output: "dead\n"}, nil
		case attemptArg0Signal:
			return ExecResult{}, nil
		case attemptArg0Launch:
			if len(argv) < 7 {
				return ExecResult{ExitCode: 2, Output: "bad launch argv"}, nil
			}
			out := filepath.Join(e.io, strings.TrimPrefix(argv[4], IODir+"/"))
			inner := argv[6:]
			e.execs.Add(1)
			res, err := e.exec(ctx, inner, out)
			if err != nil {
				return ExecResult{}, err
			}
			_ = os.MkdirAll(out, 0o700)
			_ = os.WriteFile(filepath.Join(out, attemptPIDFile), []byte("42\n"), 0o600)
			_ = os.WriteFile(filepath.Join(out, attemptLogFile), []byte(res.Output), 0o600)
			_ = os.WriteFile(filepath.Join(out, attemptExitFile), []byte(fmt.Sprintf("%d\n", res.ExitCode)), 0o600)
			return ExecResult{}, nil
		}
	}
	if res, ok := ownNothing(argv, noEnvironmentFile); ok {
		return res, nil
	}
	e.execs.Add(1)
	out := ""
	for i, a := range argv {
		if a == "--out" && i+1 < len(argv) {
			out = filepath.Join(e.io, strings.TrimPrefix(argv[i+1], IODir+"/"))
		}
	}
	return e.exec(ctx, argv, out)
}

type landHost struct {
	m      *Manager
	eng    *landEngine
	dir    string // the run's directory
	state  string
	tokens *atomic.Int32
	cfg    HostConfig
}

// newLandHost is a host with one run container (generation 3) on repo.
func newLandHost(t *testing.T, repo string) *landHost {
	t.Helper()
	var tokens atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
			tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_landtoken", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "il")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	n, err := netfw.NamesFor(landHostRun)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, n.Short)
	for _, d := range []string{"io", "work"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st := state0(repo)
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	eng := &landEngine{startEngine: startEngine{up: map[int]bool{}, running: map[string]bool{}}, io: filepath.Join(dir, "io")}
	cfg := HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil },
		Engine: eng, Network: &startNetwork{}, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Heartbeat: time.Hour, StopGrace: time.Second, Logf: t.Logf}
	// The push itself: land_push_test.go. Each counts as a use of the push's login.
	cfg.landPush = func(_ context.Context, _ LandRequest, offer LandResult) (LandResult, bool, error) {
		tokens.Add(1)
		res := pushedResult()
		res.Checks = offer.Checks
		return res, false, nil
	}
	h := &landHost{eng: eng, dir: dir, state: state, tokens: &tokens, cfg: cfg}
	h.restart(t)
	return h
}

func state0(repo string) state {
	return state{RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: repo, Branch: "wf-1", Root: "irt_x"}
}

// restart is a new host client on the same state directory: it remembers only what is on disk.
func (h *landHost) restart(t *testing.T) {
	t.Helper()
	m, err := NewManager(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	h.m = m
}

func writeLand(t *testing.T, out string, res LandResult) {
	t.Helper()
	b, _ := json.Marshal(res)
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, LandResultName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

var (
	landSha   = strings.Repeat("a", 40)
	landBase  = strings.Repeat("b", 40)
	landPushd = strings.Repeat("c", 40)
)

func pushedResult() LandResult {
	return LandResult{Outcome: LandLanded, Sha: landSha, Base: landBase, Landed: landPushd, Range: landBase + ".." + landPushd, Files: 2,
		Attempts: 1, Rechecked: true, Checks: []GateOutcome{{Name: "test", Result: GatePass, Required: true, Output: "all good"}},
		Protocol: LandProtocol, Branch: "main", Pushed: true, Deploy: &DeployConfig{VersionURL: "https://deploy.example.com/v"}}
}

// readyResult is what the container says of the commit that pushedResult pushed.
func readyResult() LandResult {
	r := pushedResult()
	r.Outcome, r.Pushed, r.Range, r.Files, r.Deploy = LandReady, false, "", 0, nil
	return r
}

func landReq(cmd string) LandRequest {
	g := 3
	return LandRequest{RunID: landHostRun, Sha: landSha, Attested: landSha, RequestID: 7, CommandID: cmd, Generation: &g,
		Repo: "https://github.com/acme/app"}
}

// A delivered land runs once and keeps a receipt outside the container's directories; a delivery
// again, after a host client restart too, gets the recorded result back: nothing runs, no new push
// token is minted, and the receipt binds it to the request, command, run, generation, repository,
// branch, commit and attestation.
func TestLandReplayReportsTheReceiptAndRunsNothing(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, argv []string, out string) (ExecResult, error) {
		if argv[0] != "env" || !strings.HasPrefix(argv[1], LandDeadlineEnv+"=") {
			t.Errorf("argv %v carries no deadline", argv)
		}
		writeLand(t, out, readyResult())
		return ExecResult{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	first, err := h.m.Land(ctx, landReq(landCmd))
	if err != nil || first.Outcome != LandLanded || !first.Pushed {
		t.Fatalf("first: %+v %v", first, err)
	}
	want := LandReceipt{RequestID: 7, CommandID: landCmd, RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: "https://github.com/acme/app",
		Branch: "main", Sha: landSha, Attested: landSha, Settled: true}
	if first.Receipt == nil || *first.Receipt != want {
		t.Fatalf("receipt %+v, want %+v", first.Receipt, want)
	}
	if first.Checks[0].Output != "all good" {
		t.Fatalf("the first answer lost its check output: %+v", first.Checks)
	}
	// The receipt is in the run's directory, not its io or work, and holds no credential or log.
	b, err := os.ReadFile(filepath.Join(h.dir, "land", "7.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "igt_") || strings.Contains(string(b), "all good") {
		t.Fatalf("the receipt keeps a credential or output: %s", b)
	}
	for _, d := range []string{"io", "work"} {
		_ = filepath.WalkDir(filepath.Join(h.dir, d), func(p string, _ os.DirEntry, _ error) error {
			if strings.Contains(p, "land-7") || strings.HasSuffix(p, LandTokenName) {
				t.Errorf("left in the container's directories: %s", p)
			}
			return nil
		})
	}

	h.restart(t)
	again, err := h.m.Land(ctx, landReq(landCmd))
	if err != nil || again.Outcome != LandLanded || again.Landed != landPushd || again.Range != first.Range || again.Deploy == nil {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if again.Receipt == nil || !again.Receipt.Replayed || again.Receipt.CommandID != landCmd {
		t.Fatalf("replay receipt %+v", again.Receipt)
	}
	if n := h.eng.execs.Load(); n != 1 {
		t.Fatalf("%d execs, want 1", n)
	}
	if n := h.tokens.Load(); n != 1 {
		t.Fatalf("%d land tokens minted, want 1", n)
	}
}

// Two deliveries at once (two host clients, or a stream that came back): one runs, the other waits
// on the request's lock and reports the same result.
func TestLandOverlappingDeliveriesRunOnce(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "file:///srv/app.git")
	release := make(chan struct{})
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		<-release
		writeLand(t, out, readyResult())
		return ExecResult{}, nil
	}
	other, err := NewManager(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	var wg sync.WaitGroup
	results := make([]LandResult, 2)
	for i, m := range []*Manager{h.m, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := landReq(landCmd)
			q.Repo = "file:///srv/app.git"
			results[i], _ = m.Land(t.Context(), q)
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := h.eng.execs.Load(); n != 1 {
		t.Fatalf("%d execs, want 1", n)
	}
	for i, r := range results {
		if r.Outcome != LandLanded || r.Landed != landPushd || r.Range != landBase+".."+landPushd {
			t.Fatalf("delivery %d: %+v", i, r)
		}
	}
	if results[0].Receipt.Replayed == results[1].Receipt.Replayed {
		t.Fatalf("both deliveries say replayed=%v", results[0].Receipt.Replayed)
	}
}

// A host client that stopped mid-land (before or after the push: it cannot know which) leaves a
// started receipt. The next delivery runs nothing, mints no token, and reports the land uncertain
// and possibly still in flight; and so does every delivery after it.
func TestLandInterruptedDeliveryIsUncertain(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	if err := os.MkdirAll(filepath.Join(h.dir, "land"), 0o700); err != nil {
		t.Fatal(err)
	}
	b := LandReceipt{RequestID: 7, CommandID: landCmd, RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: "https://github.com/acme/app",
		Sha: landSha, Attested: landSha}
	if err := writeLandRecord(landRecordPath(filepath.Join(h.dir, "land"), 7), landRecord{Binding: b, State: landStarted, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// What the stopped delivery left in the container's io directory: its push token.
	stale := filepath.Join(h.dir, "io", "land-7-"+landSha)
	_ = os.MkdirAll(stale, 0o700)
	_ = os.WriteFile(filepath.Join(stale, LandTokenName), []byte(`{"token":"igt_old"}`), 0o600)
	h.eng.exec = func(context.Context, []string, string) (ExecResult, error) {
		t.Error("an interrupted land ran again")
		return ExecResult{}, nil
	}
	for range 2 {
		res, err := h.m.Land(t.Context(), landReq(landCmd))
		if err != nil || res.Outcome != LandUncertain || !res.InFlight || res.Pushed || !strings.Contains(res.Detail, "may have pushed") {
			t.Fatalf("land: %+v %v", res, err)
		}
		if res.Receipt == nil || res.Receipt.RequestID != 7 {
			t.Fatalf("receipt %+v", res.Receipt)
		}
	}
	if h.tokens.Load() != 0 {
		t.Fatal("a land token was minted for an interrupted land")
	}
	if _, err := os.Stat(filepath.Join(stale, LandTokenName)); !os.IsNotExist(err) {
		t.Fatalf("the stopped delivery's token is still in the container's io directory: %v", err)
	}
}

// A land that ends in the container without a commit made ready pushed nothing, however it ended (killed, a
// result that is none): only the host pushes, and had not started to. It is the last word on every delivery.
func TestLandExecFailuresAfterTheStart(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		return ExecResult{ExitCode: 137, Output: "killed"}, nil
	}
	res, err := h.m.Land(t.Context(), landReq(landCmd))
	if err != nil || res.Outcome != LandNotRun || !res.Receipt.Settled || !strings.Contains(res.Detail, "killed") {
		t.Fatalf("killed land: %+v %v", res, err)
	}
	q := landReq(landCmd2)
	q.RequestID = 8
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, LandResult{Outcome: LandNotRun, Sha: landSha, Protocol: LandProtocol, Detail: "fetching main: no route"})
		return ExecResult{ExitCode: 1, Output: "intelligence runner land: fetching main: no route"}, nil
	}
	res, err = h.m.Land(t.Context(), q)
	if err != nil || res.Outcome != LandNotRun || !strings.Contains(res.Detail, "no route") {
		t.Fatalf("not run: %+v %v", res, err)
	}
	// A runner that could not record its full result: exit 1, a compact uncertain record.
	q = landReq(landCmd2)
	q.RequestID = 9
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, LandResult{Outcome: LandUncertain, Sha: landSha, Protocol: LandProtocol, Detail: "could not record its result"})
		return ExecResult{ExitCode: 1, Output: "intelligence runner land: file too large"}, nil
	}
	if res, err := h.m.Land(t.Context(), q); err != nil || res.Outcome != LandNotRun || res.Pushed {
		t.Fatalf("unrecorded land: %+v %v", res, err)
	}
	// One that contradicts itself.
	q.RequestID = 10
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, LandResult{Outcome: LandConflict, Sha: landSha, Protocol: LandProtocol, Attempts: 1, Pushed: true})
		return ExecResult{}, nil
	}
	if res, err := h.m.Land(t.Context(), q); err != nil || res.Outcome != LandNotRun || res.Pushed {
		t.Fatalf("a result that contradicts itself: %+v %v", res, err)
	}
	entries, _ := os.ReadDir(filepath.Join(h.dir, "io"))
	if len(entries) != 0 {
		t.Fatalf("left in io: %v", entries)
	}
}

// A land bound to another container generation or repository than the host's runs nothing; a
// receipt bound to another command or commit, or one the host cannot read, runs nothing either and
// is uncertain.
func TestLandWrongBindingAndMalformedReceipts(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(context.Context, []string, string) (ExecResult, error) {
		t.Error("ran a land it should not have")
		return ExecResult{}, nil
	}
	stale := landReq(landCmd)
	g := 2
	stale.Generation = &g
	if res, err := h.m.Land(t.Context(), stale); err != nil || res.Outcome != LandNotRun || !strings.Contains(res.Detail, "generation") {
		t.Fatalf("stale generation: %+v %v", res, err)
	}
	other := landReq(landCmd)
	other.Repo = "https://github.com/acme/other"
	if res, err := h.m.Land(t.Context(), other); err != nil || res.Outcome != LandNotRun {
		t.Fatalf("other repository: %+v %v", res, err)
	}
	dir := filepath.Join(h.dir, "land")
	_ = os.MkdirAll(dir, 0o700)
	b := LandReceipt{RequestID: 7, CommandID: landCmd2, RunID: landHostRun, Container: "ir-x-g3", Generation: 3, Repo: "https://github.com/acme/app",
		Sha: landSha, Attested: landSha}
	done := pushedResult()
	if err := writeLandRecord(landRecordPath(dir, 7), landRecord{Binding: b, State: landFinished, StartedAt: time.Now(), Result: &done}); err != nil {
		t.Fatal(err)
	}
	if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandUncertain || res.Pushed {
		t.Fatalf("another command's receipt: %+v %v", res, err)
	}
	if err := os.WriteFile(landRecordPath(dir, 7), []byte(`{"version":1,"state":"finished"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || res.Outcome != LandUncertain || !strings.Contains(res.Detail, "cannot be read") {
		t.Fatalf("malformed receipt: %+v %v", res, err)
	}
	if h.tokens.Load() != 0 {
		t.Fatal("minted a land token for a land that did not run")
	}
}

// A result the host cannot take as a land is never reported landed: an older runner's landed
// result with base equal to landed (the duplicate delivery's), a landed result with no push or no
// range, or one for another commit.
func TestLandResultsThatAreNotLands(t *testing.T) {
	t.Parallel()
	old := LandResult{Outcome: LandLanded, Sha: landSha, Base: landBase, Landed: landBase, Attempts: 2}
	if r := checkLandResult(old); r.Outcome != LandUncertain {
		t.Fatalf("older runner's empty land: %+v", r)
	}
	oldPushed := LandResult{Outcome: LandLanded, Sha: landSha, Base: landBase, Landed: landPushd, Range: landBase + ".." + landPushd, Attempts: 1}
	if r := checkLandResult(oldPushed); r.Outcome != LandLanded || !r.Pushed {
		t.Fatalf("older runner's complete land: %+v", r)
	}
	noPush := pushedResult()
	noPush.Pushed = false
	if r := checkLandResult(noPush); r.Outcome != LandUncertain {
		t.Fatalf("landed with no push: %+v", r)
	}
	noRange := pushedResult()
	noRange.Range = ""
	if r := checkLandResult(noRange); r.Outcome != LandUncertain {
		t.Fatalf("landed with no range: %+v", r)
	}
	tip := pushedResult()
	tip.Landed = tip.Base
	if r := checkLandResult(tip); r.Outcome != LandUncertain {
		t.Fatalf("landed on its base: %+v", r)
	}
	h := newLandHost(t, "file:///srv/app.git")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		r := pushedResult()
		r.Sha = landBase
		writeLand(t, out, r)
		return ExecResult{}, nil
	}
	q := landReq(landCmd)
	q.Repo = ""
	if res, err := h.m.Land(t.Context(), q); err != nil || res.Outcome != LandNotRun {
		t.Fatalf("another commit's result: %+v %v", res, err)
	}
}

// A valid rebased push, as a current host reports a redelivery of it.
func validRedelivered() LandResult {
	l := pushedResult()
	l.Receipt = &LandReceipt{RequestID: 7, CommandID: landCmd, RunID: landHostRun, Generation: 3, Repo: "https://github.com/acme/app", Branch: "main",
		Sha: landSha, Attested: landSha, Replayed: true}
	return l
}

// Contradictory current-protocol evidence is never a land, one mutation at a time; valid optional
// failures, recheck skips (with public checks) and older runners' complete lands are.
func TestLandEvidenceProblems(t *testing.T) {
	t.Parallel()
	if why := LandEvidenceProblem(validRedelivered()); why != "" {
		t.Fatalf("a valid land: %s", why)
	}
	for name, mutate := range map[string]func(*LandResult){
		"receipt branch differs":         func(l *LandResult) { l.Receipt.Branch = "release" },
		"rechecked with no checks":       func(l *LandResult) { l.Checks = nil },
		"required check failed":          func(l *LandResult) { l.Checks[0].Result, l.Checks[0].ExitCode = GateFail, 1 },
		"passing check exited 1":         func(l *LandResult) { l.Checks[0].ExitCode = 1 },
		"rechecked and skipped":          func(l *LandResult) { l.RecheckSkipped = "the tree is attested" },
		"no attempt":                     func(l *LandResult) { l.Attempts = 0 },
		"finished but in flight":         func(l *LandResult) { l.InFlight = true },
		"no recheck and no reason":       func(l *LandResult) { l.Rechecked, l.Checks = false, nil },
		"rechecked, every check skipped": func(l *LandResult) { l.Checks[0].Required, l.Checks[0].Result = false, GateSkipped },
	} {
		l := validRedelivered()
		mutate(&l)
		if why := LandEvidenceProblem(l); why == "" {
			t.Errorf("%s: taken as evidence", name)
		}
		if r := checkLandResult(l); r.Outcome != LandUncertain {
			t.Errorf("%s: the host reports %s", name, r.Outcome)
		}
	}
	optional := validRedelivered()
	optional.Checks = append(optional.Checks, GateOutcome{Name: "lint", Result: GateFail, ExitCode: 1})
	skipped := validRedelivered()
	skipped.Rechecked, skipped.RecheckSkipped = false, "the tree is the one whose checks passed"
	skipped.Checks = []GateOutcome{{Name: "public", Result: GatePass, Required: true}}
	optionalOnly := validRedelivered()
	optionalOnly.Checks = []GateOutcome{{Name: "lint", Result: GateFail, ExitCode: 1}}
	for name, l := range map[string]LandResult{"optional failure": optional, "recheck skipped, public check": skipped,
		"optional-only recheck": optionalOnly} {
		if why := LandEvidenceProblem(l); why != "" {
			t.Errorf("%s: %s", name, why)
		}
		if r := checkLandResult(l); r.Outcome != LandLanded {
			t.Errorf("%s: the host reports %+v", name, r)
		}
	}
}

// A redelivery to a host that lost its state since the first delivery pushed: the run's record
// gone, its container replaced by another generation, or only the private receipt gone. Each is
// uncertain: never not run, never a second exec, never a new push token. A first delivery in the
// same states is not run, and a redelivery with its receipt intact replays it.
func TestLandRedeliveryAfterLostStateIsUncertain(t *testing.T) {
	t.Parallel()
	for _, lose := range []string{"run record", "generation", "receipt"} {
		t.Run(lose, func(t *testing.T) {
			h := newLandHost(t, "https://github.com/acme/app")
			h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
				writeLand(t, out, readyResult())
				return ExecResult{}, nil
			}
			if first, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || first.Outcome != LandLanded {
				t.Fatalf("first delivery: %+v %v", first, err)
			}
			h.restart(t)
			switch lose {
			case "run record":
				if err := os.Remove(filepath.Join(h.dir, "run.json")); err != nil {
					t.Fatal(err)
				}
			case "generation":
				st := state0("https://github.com/acme/app")
				st.Generation, st.Container = 4, "ir-x-g4"
				b, _ := json.Marshal(st)
				if err := os.WriteFile(filepath.Join(h.dir, "run.json"), b, 0o600); err != nil {
					t.Fatal(err)
				}
			case "receipt":
				if err := os.Remove(filepath.Join(h.dir, "land", "7.json")); err != nil {
					t.Fatal(err)
				}
			}
			q := landReq(landCmd)
			q.Redelivery = true
			res, err := h.m.Land(t.Context(), q)
			if err != nil || res.Outcome != LandUncertain || res.Pushed || res.Receipt == nil || res.Receipt.Replayed {
				t.Fatalf("redelivery: %+v %v", res, err)
			}
			if n := h.eng.execs.Load(); n != 1 {
				t.Fatalf("%d execs, want the first delivery's only", n)
			}
			if n := h.tokens.Load(); n != 1 {
				t.Fatalf("%d land tokens, want the first delivery's only", n)
			}
		})
	}
}

// The controls: a first delivery to a host whose container is another generation is not run; a
// redelivery whose receipt is intact replays the recorded land.
func TestLandRedeliveryControls(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, readyResult())
		return ExecResult{}, nil
	}
	q := landReq(landCmd)
	g := 2
	q.Generation = &g
	if res, err := h.m.Land(t.Context(), q); err != nil || res.Outcome != LandNotRun {
		t.Fatalf("first delivery, other generation: %+v %v", res, err)
	}
	if _, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	again := landReq(landCmd)
	again.Redelivery = true
	res, err := h.m.Land(t.Context(), again)
	if err != nil || res.Outcome != LandLanded || res.Receipt == nil || !res.Receipt.Replayed || h.eng.execs.Load() != 1 {
		t.Fatalf("intact replay: %+v %v (execs %d)", res, err, h.eng.execs.Load())
	}
}

// damageReceipt changes one field of a finished receipt's result on disk; with redigest, it also
// seals the damage with a valid digest, as damage the digest cannot catch would look.
func damageReceipt(t *testing.T, path string, redigest bool, damage func(res map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	damage(rec["result"].(map[string]any))
	b, _ = json.Marshal(rec)
	if redigest {
		var typed landRecord
		if err := json.Unmarshal(b, &typed); err != nil {
			t.Fatal(err)
		}
		typed.Digest = landRecordDigest(typed)
		b, _ = json.Marshal(typed)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

var receiptDamage = map[string]func(map[string]any){
	"branch":        func(r map[string]any) { r["branch"] = "other" },
	"null check":    func(r map[string]any) { r["checks"].([]any)[0] = nil },
	"checks_failed": func(r map[string]any) { r["outcome"] = LandChecksFailed },
	"files -1":      func(r map[string]any) { r["files"] = -1 },
}

// A finished receipt damaged in one field is never trusted on replay: whether its digest catches
// the damage or the damage is sealed with a valid digest, the replay is uncertain, runs nothing and
// mints no token. An intact receipt replays its land.
func TestLandDamagedReceiptIsUncertain(t *testing.T) {
	t.Parallel()
	for name, damage := range receiptDamage {
		for _, redigest := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/redigest=%v", name, redigest), func(t *testing.T) {
				h := newLandHost(t, "https://github.com/acme/app")
				h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
					writeLand(t, out, readyResult())
					return ExecResult{}, nil
				}
				if first, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil || first.Outcome != LandLanded {
					t.Fatalf("first: %+v %v", first, err)
				}
				damageReceipt(t, filepath.Join(h.dir, "land", "7.json"), redigest, damage)
				h.restart(t)
				q := landReq(landCmd)
				q.Redelivery = true
				res, err := h.m.Land(t.Context(), q)
				if err != nil || res.Outcome != LandUncertain || res.Pushed || res.Files != 0 || res.Landed != "" {
					t.Fatalf("replay: %+v %v", res, err)
				}
				if h.eng.execs.Load() != 1 || h.tokens.Load() != 1 {
					t.Fatalf("execs %d, tokens %d", h.eng.execs.Load(), h.tokens.Load())
				}
			})
		}
	}
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, _ []string, out string) (ExecResult, error) {
		writeLand(t, out, readyResult())
		return ExecResult{}, nil
	}
	if _, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	res, err := h.m.Land(t.Context(), landReq(landCmd))
	if err != nil || res.Outcome != LandLanded || !res.Receipt.Replayed || res.Receipt.Branch != "main" || LandEvidenceProblem(res) != "" {
		t.Fatalf("intact replay: %+v %v", res, err)
	}
}

// Inconsistent current-protocol evidence, whatever the receipt says.
func TestLandEvidenceRejectsInconsistentFields(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*LandResult){
		"checks_failed that pushed": func(l *LandResult) { l.Outcome = LandChecksFailed },
		"push_failed with a range": func(l *LandResult) {
			l.Outcome, l.Pushed, l.Landed, l.Files, l.Deploy = LandPushFailed, false, "", 0, nil
		},
		"not_run with a landed commit": func(l *LandResult) {
			l.Outcome, l.Pushed, l.Range, l.Files, l.Deploy = LandNotRun, false, "", 0, nil
		},
		"negative files":    func(l *LandResult) { l.Files = -1 },
		"negative attempts": func(l *LandResult) { l.Attempts = -1 },
		"invalid branch":    func(l *LandResult) { l.Branch, l.Receipt.Branch = "a..b", "a..b" },
		"null check":        func(l *LandResult) { l.Checks = append(l.Checks, GateOutcome{}) },
		"unknown result":    func(l *LandResult) { l.Checks[0].Result = "maybe" },
	} {
		l := validRedelivered()
		mutate(&l)
		if why := LandEvidenceProblem(l); why == "" {
			t.Errorf("%s: taken as evidence", name)
		}
	}
}
