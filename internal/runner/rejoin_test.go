package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dyingClient is a host client that can be gone from one instruction to the next, as one is that replaces itself
// with an update: none of its cleanup runs, and it asks nothing of anyone again.
type dyingClient struct {
	dead atomic.Bool
	// at ends it at the first request it is true for, before the server has it, or after with answered.
	at       func(path, body string) bool
	answered bool
}

func (c *dyingClient) end() {
	c.dead.Store(true)
	runtime.Goexit()
}

func (c *dyingClient) now() time.Time {
	if c.dead.Load() {
		runtime.Goexit()
	}
	return time.Now()
}

func (c *dyingClient) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.dead.Load() {
		runtime.Goexit()
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	hit := c.at != nil && c.at(r.URL.Path, string(body))
	if hit && !c.answered {
		c.end()
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if hit {
		c.end()
	}
	return resp, err
}

// begin starts spec under c, and returns what waits for that client's end.
func (rig *startRig) begin(t *testing.T, c *dyingClient, spec CreateSpec) (gone func()) {
	t.Helper()
	cfg := rig.cfg
	rig.cfg.Now, rig.cfg.Client = c.now, &http.Client{Transport: c}
	rig.restart(t)
	rig.cfg = cfg
	m, done := rig.m, make(chan struct{})
	go func() {
		defer close(done)
		res, err := m.Create(context.Background(), spec)
		t.Errorf("the host client was not replaced: %+v, %v", res, err)
	}()
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the host client goes on")
		}
	}
}

// replaced is the updated host client: a new one that picks up what runs.
func (rig *startRig) replaced(t *testing.T) {
	t.Helper()
	rig.restart(t)
	if err := rig.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type created struct {
	res CreateResult
	err error
}

// replay is the create command sent again.
func (rig *startRig) replay(t *testing.T, spec CreateSpec) <-chan created {
	t.Helper()
	out := make(chan created, 1)
	m, ctx := rig.m, t.Context()
	go func() {
		res, err := m.Create(ctx, spec)
		out <- created{res, err}
	}()
	return out
}

func (rig *startRig) lines(name string) int {
	b, _ := os.ReadFile(rig.work(name))
	return bytes.Count(b, []byte("\n"))
}

func (rig *startRig) put(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(rig.work(name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// countingFile's setup and check each leave a line as they start and as they end, and wait for a file between.
func countingFile() string {
	return "version: 1\nservices: [{name: postgres, image: " + pgImage + ", ready: pg_isready}]\n" +
		"setup:\n  - echo x >> setups; cp \"$TEST_IO/" + GatewayName + "\" setup-gateway; while [ ! -e go-on ]; do sleep 0.02; done; echo x >> setups-done\n" +
		"check: echo x >> checks; while [ ! -e go-check ]; do sleep 0.02; done; test -e setups-done\n"
}

func newCountingRig(t *testing.T) (*startRig, *serviceEngine, CreateSpec) {
	t.Helper()
	rig, eng := newServiceRig(t)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: countingFile()})
	eng.ready[containerOf(0)+"-postgres"] = 1
	return rig, eng, envSpec(repo, 0)
}

// containers is how many run containers were made.
func (e *serviceEngine) containers() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.ran)
}

// A host client that updates itself while a run's setup runs, and gets the create command again, goes on with
// that setup: one container, one setup, one check, and each phase reported once.
func TestAReplacedHostClientGoesOnWithTheSetup(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	rig.replaced(t)
	out := rig.replay(t, spec)
	time.Sleep(time.Second) // it has the command by now
	if got := rig.gatewayToken(t); got != "igt_setup" {
		t.Errorf("the setup's token after the update is %q", got)
	}
	if code := rig.sockAnswer(t); code != http.StatusForbidden {
		t.Errorf("the agent socket answers %d during the setup", code)
	}
	rig.put(t, "go-on")
	rig.put(t, "go-check")
	got := <-out
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.res.Container != containerOf(0) || !shaRE.MatchString(got.res.Head) || got.res.Branch != spec.Branch {
		t.Errorf("the result: %+v", got.res)
	}
	if n, s, d, k := eng.containers(), rig.lines("setups"), rig.lines("setups-done"), rig.lines("checks"); n != 1 || s != 1 || d != 1 || k != 1 {
		t.Errorf("%d containers, %d setups begun, %d ended, %d checks: want one of each", n, s, d, k)
	}
	if want := []string{PhaseCreating, PhaseCloning, PhaseServices, PhaseSetup, PhaseCheck, PhaseReady}; !slices.Equal(rig.srv.phases(), want) {
		t.Errorf("phases %v, want %v", rig.srv.phases(), want)
	}
	if n := strings.Count(strings.Join(eng.events(), "\n"), "run "+containerOf(0)+"-postgres"); n != 1 {
		t.Errorf("its service was started %d times", n)
	}
	if got := rig.gatewayToken(t); got != "igt_test" {
		t.Errorf("the ready container's token is %q", got)
	}
	if code := rig.sockAnswer(t); code != http.StatusOK {
		t.Errorf("the ready container's agent socket answers %d", code)
	}
	if left := rig.srv.revokedTokens(); len(left) != 0 {
		t.Errorf("revoked %v", left)
	}
	if exists(filepath.Join(rig.dir, "io", EnvProofName)) {
		t.Error("the host's proof is in the container's reach")
	}
}

// interrupted is a start whose host client was replaced while its setup ran, before the command came again.
func interrupted(t *testing.T) (*startRig, *serviceEngine, CreateSpec) {
	t.Helper()
	rig, eng, spec := newCountingRig(t)
	c := &dyingClient{}
	gone := rig.begin(t, c, spec)
	waitFor(t, "recorded setup", func() bool {
		r, err := rig.m.load(startRun)
		return err == nil && r.st.Start != nil && r.st.Start.Reported == PhaseSetup && rig.lines("setups") == 1
	})
	c.dead.Store(true)
	gone()
	return rig, eng, spec
}

func await(t *testing.T, out <-chan created) created {
	t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(40 * time.Second):
		t.Fatal("the start does not end")
		return created{}
	}
}

// Wherever the host client is replaced once the environment is being made ready, the one setup and check are the
// only ones, no login is in their reach, and the run has its own once they are over.
func TestAHostClientReplacedAtAnyPointOfTheSetup(t *testing.T) {
	t.Parallel()
	phase := func(name string) func(string, string) bool {
		return func(path, body string) bool {
			return strings.HasSuffix(path, "/container") && strings.Contains(body, `"phase":"`+name+`"`)
		}
	}
	token := func(setup bool) func(string, string) bool {
		var isolated atomic.Bool
		return func(path, body string) bool {
			if !strings.HasSuffix(path, "/gateway-tokens") {
				return false
			}
			if strings.Contains(body, SetupRoute) {
				isolated.Store(true)
				return setup
			}
			return !setup && isolated.Load()
		}
	}
	for name, c := range map[string]*dyingClient{
		"before services are reported":      {at: phase(PhaseServices)},
		"after services are reported":       {at: phase(PhaseServices), answered: true},
		"before the setup's token is there": {at: token(true)},
		"before setup is reported":          {at: phase(PhaseSetup)},
		"after setup is reported":           {at: phase(PhaseSetup), answered: true},
		"before check is reported":          {at: phase(PhaseCheck)},
		"after check is reported":           {at: phase(PhaseCheck), answered: true},
		"as the logins come back":           {at: token(false)},
		"before ready is reported":          {at: phase(PhaseReady)},
		"after ready is reported":           {at: phase(PhaseReady), answered: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, eng, spec := newCountingRig(t)
			gone := rig.begin(t, c, spec)
			go func() { // the setup and check end by themselves, whoever looks
				for range 2000 {
					if exists(filepath.Join(rig.dir, "work", "app", ".git")) {
						_ = os.WriteFile(rig.work("go-on"), nil, 0o600)
						_ = os.WriteFile(rig.work("go-check"), nil, 0o600)
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			gone()
			rig.replaced(t)
			if got := await(t, rig.replay(t, spec)); got.err != nil {
				t.Fatal(got.err)
			}
			if n, s, k := eng.containers(), rig.lines("setups"), rig.lines("checks"); n != 1 || s != 1 || k != 1 {
				t.Errorf("%d containers, %d setups, %d checks: want one of each", n, s, k)
			}
			if b, _ := os.ReadFile(rig.work("setup-gateway")); !strings.Contains(string(b), "igt_setup") {
				t.Errorf("the setup saw %s", b)
			}
			if got := rig.gatewayToken(t); got != "igt_test" {
				t.Errorf("the ready container's token is %q", got)
			}
			if code := rig.sockAnswer(t); code != http.StatusOK {
				t.Errorf("its agent socket answers %d", code)
			}
			if got := rig.srv.current().Phase; got != PhaseReady {
				t.Errorf("the server has %s", got)
			}
		})
	}
}

// A host client replaced while it started the services makes them again: nothing has used them yet.
func TestAHostClientReplacedAsServicesStart(t *testing.T) {
	t.Parallel()
	rig, eng, spec := newCountingRig(t)
	c := &dyingClient{}
	var once atomic.Bool
	eng.onRun = func() {
		if !once.Swap(true) {
			eng.startEngine.mu.Lock()
			eng.running[containerOf(0)+"-postgres"] = true // Docker made it
			eng.startEngine.mu.Unlock()
			c.end()
		}
	}
	rig.begin(t, c, spec)()
	rig.replaced(t)
	out := rig.replay(t, spec)
	waitFor(t, "setup", func() bool { return rig.lines("setups") == 1 })
	rig.put(t, "go-on")
	rig.put(t, "go-check")
	if got := await(t, out); got.err != nil {
		t.Fatal(got.err)
	}
	if want := []string{"pull " + pgImage, "remove services g0", "run " + containerOf(0) + "-postgres"}; !slices.Equal(eng.events()[:3], want) {
		t.Errorf("the engine was asked %q", eng.events())
	}
	if eng.containers() != 1 || rig.lines("setups") != 1 {
		t.Errorf("%d containers, %d setups", eng.containers(), rig.lines("setups"))
	}
}

// Two updates during one setup, with a server that does not answer at once, change nothing either.
func TestASecondUpdateDuringTheSameSetup(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	second := &dyingClient{}
	cfg := rig.cfg
	rig.cfg.Now, rig.cfg.Client = second.now, &http.Client{Transport: second}
	rig.replaced(t)
	rig.cfg = cfg
	rig.replay(t, spec)
	waitFor(t, "the second client", func() bool { _, ok := rig.m.newerStarted(startRun, -1); return ok })
	time.Sleep(300 * time.Millisecond)
	second.dead.Store(true)

	rig.replaced(t)
	var refused atomic.Int32
	rig.m.cfg.Client = nil
	rig.m.api.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/heartbeat") && refused.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	out := rig.replay(t, spec)
	rig.put(t, "go-on")
	rig.put(t, "go-check")
	if got := await(t, out); got.err != nil {
		t.Fatal(got.err)
	}
	if eng.containers() != 1 || rig.lines("setups") != 1 || rig.lines("checks") != 1 || refused.Load() != 2 {
		t.Errorf("%d containers, %d setups, %d checks, %d heartbeats", eng.containers(), rig.lines("setups"), rig.lines("checks"), refused.Load())
	}
}

// What does not say plainly where the start is, or that it is this one, starts again from nothing, and is ready
// only after a whole setup and check of its own.
func TestAStartWithNothingToGoOnWithBeginsAgain(t *testing.T) {
	t.Parallel()
	change := func(rig *startRig, f func(*state)) {
		r, err := rig.m.load(startRun)
		if err == nil {
			f(&r.st)
			_ = rig.m.save(r)
		}
	}
	for name, spoil := range map[string]func(rig *startRig, eng *serviceEngine, spec *CreateSpec){
		"a record from an older host client": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) { change(rig, func(s *state) { s.Start = nil }) },
		"no proof": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			change(rig, func(s *state) { s.Start.Proof = "" })
		},
		"no start time": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			change(rig, func(s *state) { s.Start.Began = time.Time{} })
		},
		"a failed record": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) { change(rig, func(s *state) { s.Failed = true }) },
		"no environment": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			change(rig, func(s *state) { s.Environment = nil })
		},
		"another run's record": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			change(rig, func(s *state) { s.RunID = strings.Replace(startRun, "beef", "feed", 1) })
		},
		"a truncated record": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			b, _ := os.ReadFile(filepath.Join(rig.dir, "run.json"))
			_ = os.WriteFile(filepath.Join(rig.dir, "run.json"), b[:len(b)/2], 0o600)
		},
		"no record": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			_ = os.Remove(filepath.Join(rig.dir, "run.json"))
		},
		"no status": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			_ = os.Remove(filepath.Join(rig.dir, "io", StatusName))
		},
		"a truncated status": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			_ = os.WriteFile(filepath.Join(rig.dir, "io", StatusName), []byte(`{"phase":"rea`), 0o600)
		},
		"a container that is gone": func(_ *startRig, eng *serviceEngine, _ *CreateSpec) {
			_ = eng.Stop(context.Background(), containerOf(0), 0)
		},
		"another image": func(_ *startRig, _ *serviceEngine, spec *CreateSpec) {
			spec.Image = strings.Replace(spec.Image, "1111", "2222", 1)
		},
		"a newer generation": func(_ *startRig, eng *serviceEngine, spec *CreateSpec) {
			spec.Generation = 1
			eng.mu.Lock()
			eng.ready[containerOf(1)+"-postgres"] = 1
			eng.mu.Unlock()
		},
		"a revoked credential": func(rig *startRig, _ *serviceEngine, _ *CreateSpec) {
			change(rig, func(s *state) { s.Root = "irt_revoked" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, eng, spec := interrupted(t)
			spoil(rig, eng, &spec)
			rig.restart(t)
			if name != "another run's record" { // the stub server keeps the environment of one run at a time
				_ = rig.m.Resume(t.Context())
			}
			rig.m.api.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get(runTokenHeader) == "irt_revoked" {
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			out := rig.replay(t, spec)
			waitFor(t, "a second setup", func() bool { return rig.lines("setups") == 2 })
			if rig.lines("setups-done") != 0 || rig.srv.current().Phase == PhaseReady {
				t.Error("ready before its setup")
			}
			rig.put(t, "go-on")
			rig.put(t, "go-check")
			if got := await(t, out); got.err != nil {
				t.Fatal(got.err)
			}
			if eng.containers() != 2 || rig.lines("setups-done") != 1 || rig.lines("checks") != 1 {
				t.Errorf("%d containers, %d setups ended, %d checks", eng.containers(), rig.lines("setups-done"), rig.lines("checks"))
			}
		})
	}
}

// The create command of a generation the server has replaced goes on with nothing, and leaves what is there alone.
func TestAStaleReplayGoesOnWithNothing(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	rig.replaced(t)
	rig.srv.mu.Lock()
	rig.srv.gen = 1
	rig.srv.mu.Unlock()
	rig.m.api.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/heartbeat") { // a newer credential revoked it
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	got := await(t, rig.replay(t, spec))
	if got.err == nil || !strings.Contains(got.err.Error(), "newer container generation") {
		t.Fatalf("the replay: %+v", got)
	}
	if eng.containers() != 1 || rig.gatewayToken(t) != "igt_setup" || rig.sockGoesOn() {
		t.Error("the stale replay did something")
	}
}

// sockGoesOn says whether anything serves the run's agent socket.
func (rig *startRig) sockGoesOn() bool {
	rig.m.mu.Lock()
	defer rig.m.mu.Unlock()
	return rig.m.runs[startRun] != nil
}

// A setup that failed while no host client looked has failed: the start says so, once, as it would have.
func TestASetupThatFailedUnwatchedFailsTheStart(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"setup", "check"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			rig, eng := newServiceRig(t)
			file := "version: 1\nsetup:\n  - echo x >> setups; while [ ! -e go-on ]; do sleep 0.02; done; exit 7\n"
			if what == "check" {
				file = "version: 1\nsetup: [echo x >> setups]\ncheck: while [ ! -e go-on ]; do sleep 0.02; done; exit 7\n"
			}
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: file})
			spec := envSpec(repo, 0)
			c := &dyingClient{}
			gone := rig.begin(t, c, spec)
			waitFor(t, what, func() bool { return slices.Contains(rig.srv.phases(), what) && rig.lines("setups") == 1 })
			time.Sleep(300 * time.Millisecond)
			c.dead.Store(true)
			gone()
			rig.put(t, "go-on")
			waitFor(t, "failure", func() bool {
				s, err := ReadStatus(filepath.Join(rig.dir, "io"))
				return err == nil && s.Phase == PhaseFailed
			})
			_ = eng.startEngine.Stop(t.Context(), containerOf(0), 0) // its runner has exited
			rig.replaced(t)
			got := await(t, rig.replay(t, spec))
			if got.err == nil || !IsEnvironmentFailure(got.err.Error()) || !strings.Contains(got.err.Error(), "failed (exit 7)") || !strings.HasSuffix(got.err.Error(), environmentRecovery) {
				t.Fatalf("the start: %+v", got)
			}
			if eng.containers() != 1 || rig.lines("setups") != 1 || rig.srv.current().Phase != PhaseFailed || len(rig.srv.revokedTokens()) != 1 {
				t.Errorf("%d containers, %d setups, %+v, revoked %v", eng.containers(), rig.lines("setups"), rig.srv.current(), rig.srv.revokedTokens())
			}
			if left := eng.left(); len(left) != 0 {
				t.Errorf("left %v", left)
			}
		})
	}
}

// A setup that says it is over while no host client looks gets no login for it.
func TestASetupCannotSayItIsOverToTheNextHostClient(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{PhaseStarting, PhaseReady} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			rig, _, spec := interrupted(t)
			b := []byte(`{"phase":"` + phase + `","run_id":"` + startRun + `"}`)
			for name, body := range map[string][]byte{StatusName: b, EnvDoneName: []byte("guess")} {
				if err := os.WriteFile(filepath.Join(rig.dir, "io", name), body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rig.replaced(t)
			got := await(t, rig.replay(t, spec))
			if got.err == nil || !strings.Contains(got.err.Error(), "still running") {
				t.Fatalf("the start: %+v", got)
			}
		})
	}
}

// A run removed around the update is gone, and its start with it.
func TestARemovalEndsARejoinedStart(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before the replay", "after it"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			rig, eng, spec := interrupted(t)
			rig.replaced(t)
			var out <-chan created
			if when == "after it" {
				out = rig.replay(t, spec)
				waitFor(t, "rejoin", func() bool { _, ok := rig.m.newerStarted(startRun, -1); return ok })
			}
			if _, err := rig.m.Remove(t.Context(), startRun, false); err != nil {
				t.Fatal(err)
			}
			if when == "before the replay" {
				out = rig.replay(t, spec)
			}
			if got := await(t, out); got.err == nil || !strings.Contains(got.err.Error(), errRunRemoved.Error()) {
				t.Fatalf("the start: %+v", got)
			}
			if left := eng.left(); len(left) != 0 || eng.containers() != 1 || exists(rig.dir) || len(rig.nw.left()) != 0 {
				t.Errorf("left %v, %v", left, rig.nw.left())
			}
		})
	}
}

// The time a start may take runs on across the update, and a command that ends takes its start with it.
func TestARejoinedStartHasNoNewTime(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"its time", "its command"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			rig, eng, spec := interrupted(t)
			ctx, want := t.Context(), "was not ready within"
			if how == "its time" {
				r, err := rig.m.load(startRun)
				if err != nil {
					t.Fatal(err)
				}
				r.st.Start.Began = time.Now().Add(-rig.m.cfg.ReadyTimeout - rig.m.startAllowance(r))
				if err := rig.m.save(r); err != nil {
					t.Fatal(err)
				}
			} else {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
				want = context.DeadlineExceeded.Error()
			}
			rig.replaced(t)
			_, err := rig.m.Create(ctx, spec)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("the start: %v", err)
			}
			if left := eng.left(); len(left) != 0 || eng.containers() != 1 || rig.srv.current().Phase != PhaseFailed {
				t.Errorf("left %v, %+v", left, rig.srv.current())
			}
		})
	}
}

// A saved setup the run was given is still known for one after an update: when it does not serve, the start goes
// on from nothing with new services, as ever.
func TestAReplacedHostClientKnowsTheSavedSetup(t *testing.T) {
	t.Parallel()
	for _, serves := range []bool{true, false} {
		t.Run(map[bool]string{true: "it serves", false: "it does not"}[serves], func(t *testing.T) {
			t.Parallel()
			wait := filepath.Join(t.TempDir(), "wait")
			setup := "if [ -e \"$HOME/.cache/tool\" ]; then echo x >> \"$TEST_IO/warm\"; while [ -e " + wait + " ]; do sleep 0.02; done; "
			if !serves {
				setup += "exit 4; "
			}
			g := newSetupRig(t, map[string]string{"setup.sh": setup + "fi\n" + cacheSetup,
				EnvironmentFile: strings.Replace(setupYAML, "setup:", "services: [{name: db, image: "+pgImage+"}]\nsetup:", 1)})
			g.start(t)
			if len(g.setups(t)) != 1 {
				t.Fatalf("no saved setup: %+v", g.srv.built())
			}
			if err := os.WriteFile(wait, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			run := copyRun(g.n)
			g.n++
			g.srv.mu.Lock()
			g.srv.gen, g.srv.row = -1, nil
			g.srv.mu.Unlock()
			dir, _ := g.m.runDir(run)
			before := g.eng.containers()
			c := &dyingClient{}
			gone := g.startRig.begin(t, c, g.spec(run, 0))
			waitFor(t, "setup from the copy", func() bool {
				r, err := g.m.load(run)
				return err == nil && r.st.Start != nil && r.st.Start.Reported == PhaseSetup && exists(filepath.Join(dir, "io", "warm"))
			})
			c.dead.Store(true)
			gone()
			g.replaced(t)
			out := g.replay(t, g.spec(run, 0))
			time.Sleep(300 * time.Millisecond)
			if err := os.Remove(wait); err != nil {
				t.Fatal(err)
			}
			if got := await(t, out); got.err != nil {
				t.Fatal(got.err)
			}
			d := g.setupDetails(run)
			want := 2
			if !serves {
				want = 4
			}
			if len(d) != want || !strings.HasPrefix(d[1], "setup from the saved copy: ") || (!serves && (d[2] != "again, from nothing" || !strings.Contains(d[3], "did not serve"))) {
				t.Errorf("it said %q", d)
			}
			how, _ := os.ReadFile(filepath.Join(dir, "work", "app", "how"))
			if wantHow := map[bool]string{true: "warm", false: "cold"}[serves]; strings.TrimSpace(string(how)) != wantHow || g.eng.containers() != before+1 {
				t.Errorf("%s, %d containers", how, g.eng.containers()-before)
			}
		})
	}
}

// A run whose booking has no room any more is not gone on with: its start ends, for the scheduler to place again.
func TestARejoinedStartWithNoRoomEnds(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	rig.srv.mu.Lock()
	rig.srv.env["no_room"] = "the host is full"
	rig.srv.mu.Unlock()
	rig.restart(t)
	if err := rig.m.Resume(t.Context()); err == nil {
		t.Error("adopted without room")
	}
	got := await(t, rig.replay(t, spec))
	if got.err == nil || !strings.HasPrefix(got.err.Error(), NoServiceRoom) {
		t.Fatalf("the start: %+v", got)
	}
	if left := eng.left(); len(left) != 0 || eng.containers() != 1 || rig.srv.current().Phase != PhaseFailed {
		t.Errorf("left %v, %+v", left, rig.srv.current())
	}
}

// Only the client before is taken over from: the same command twice in one host client replaces the container, so
// two of its starts never lead one runner.
func TestAHostClientDoesNotRejoinItsOwnStart(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	rig.replaced(t)
	out := rig.replay(t, spec)
	rig.put(t, "go-on")
	rig.put(t, "go-check")
	if got := await(t, out); got.err != nil {
		t.Fatal(got.err)
	}
	if got := await(t, rig.replay(t, spec)); got.err != nil {
		t.Fatal(got.err)
	}
	if eng.containers() != 2 || rig.lines("setups") != 2 {
		t.Errorf("%d containers, %d setups", eng.containers(), rig.lines("setups"))
	}
}

// silent makes the server take the takeover's first question and never answer it. asked is closed once it has it.
func (rig *startRig) silent() (asked chan struct{}) {
	asked = make(chan struct{})
	var once atomic.Bool
	rig.m.api.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/heartbeat") {
			return http.DefaultTransport.RoundTrip(r)
		}
		if !once.Swap(true) {
			close(asked)
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	return asked
}

// A removal does not wait for a server that never answers the takeover: it ends the asking, then the run. One of an
// older generation leaves the takeover be.
func TestARemovalDoesNotWaitForATakeover(t *testing.T) {
	t.Parallel()
	gen := 1
	for name, remove := range map[string]func(context.Context, *Manager) error{
		"a removal": func(ctx context.Context, m *Manager) error { _, err := m.Remove(ctx, startRun, false); return err },
		"a removal command": func(ctx context.Context, m *Manager) error {
			_, err := m.RemoveCommand(ctx, RemoveRequest{RunID: startRun, CommandID: "11111111-2222-4333-8444-555555555555"})
			return err
		},
		"one of this generation": func(ctx context.Context, m *Manager) error {
			g := 0
			_, err := m.RemoveCommand(ctx, RemoveRequest{RunID: startRun, ContainerID: containerOf(0), Generation: &g, Abandoned: true})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, eng, spec := interrupted(t)
			rig.replaced(t)
			asked := rig.silent()
			out := rig.replay(t, spec)
			<-asked
			done := make(chan error, 1)
			go func() { done <- remove(t.Context(), rig.m) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the removal waits for the takeover")
			}
			if got := await(t, out); got.err == nil || !strings.Contains(got.err.Error(), errRunRemoved.Error()) {
				t.Fatalf("the start: %+v", got)
			}
			if left := eng.left(); len(left) != 0 || eng.containers() != 1 {
				t.Errorf("left %v, %d containers", left, eng.containers())
			}
		})
	}
	t.Run("one of an older generation", func(t *testing.T) {
		t.Parallel()
		m := &Manager{}
		m.noteAsked(startRun, gen)
		asked := m.removalAsked(startRun)
		m.lockForRemoval(startRun, gen-1)()
		select {
		case <-asked:
			t.Fatal("it ends the newer generation's takeover")
		default:
		}
		m.lockForRemoval(startRun, gen)()
		<-asked
	})
}

// A takeover that ends because the server never answers leaves the container and its setup alone, and the next
// replay goes on with them, also when each answer takes its time.
func TestATakeoverWithNoAnswerLeavesTheSetupForTheNext(t *testing.T) {
	t.Parallel()
	rig, eng, spec := interrupted(t)
	rig.replaced(t)
	rig.silent()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := rig.m.Create(ctx, spec); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the start: %v", err)
	}
	if on, err := eng.Running(t.Context(), containerOf(0)); err != nil || !on || rig.srv.current().Phase != PhaseSetup {
		t.Fatalf("running %v, %v, %+v", on, err, rig.srv.current())
	}
	rig.m.api.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		time.Sleep(300 * time.Millisecond)
		return http.DefaultTransport.RoundTrip(r)
	})}
	out := rig.replay(t, spec)
	rig.put(t, "go-on")
	rig.put(t, "go-check")
	if got := await(t, out); got.err != nil {
		t.Fatal(got.err)
	}
	if eng.containers() != 1 || rig.lines("setups") != 1 || rig.lines("checks") != 1 {
		t.Errorf("%d containers, %d setups, %d checks", eng.containers(), rig.lines("setups"), rig.lines("checks"))
	}
}
