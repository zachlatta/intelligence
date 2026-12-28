package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

const releaseHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock { return &testClock{at: time.Now().UTC()} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type releaseCheck = func(context.Context, string, string) (TrainObservation, error)

// wantCheck wants name's answer to be want, "" for none.
func wantCheck(t *testing.T, check releaseCheck, name, want string) {
	t.Helper()
	v, err := check(t.Context(), releaseHead, name)
	if (err != nil) != (want == "") || v.Result != want {
		t.Fatalf("%s: %q, %v; want %q", name, v.Result, err, want)
	}
	if err == nil && (v.Head != releaseHead || v.At.IsZero()) {
		t.Fatalf("%s: %+v is not about the commit", name, v)
	}
}

func TestReleaseChecksCI(t *testing.T) {
	t.Parallel()
	var calls, status atomic.Int64
	var body atomic.Value
	status.Store(http.StatusOK)
	answer := func(runs ...checkRun) {
		for i := range runs {
			runs[i].HeadSHA = releaseHead
		}
		b, err := json.Marshal(map[string]any{"total_count": len(runs), "check_runs": runs})
		if err != nil {
			t.Fatal(err)
		}
		body.Store(b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/app/commits/"+releaseHead+"/check-runs" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("asked %s %s with %v", r.Method, r.URL, r.Header)
		}
		if s := int(status.Load()); s != http.StatusOK {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(s)
			return
		}
		b, _ := body.Load().([]byte)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	clock := newTestClock()
	check := ReleaseChecks(ReleaseCheckOptions{Repo: "github.com/acme/app", API: srv.URL, HTTP: srv.Client(), Now: clock.now})

	answer(checkRun{Name: "test", Status: "in_progress"}, checkRun{Name: "lint", Status: "completed", Conclusion: "success"})
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() { _, _ = check(t.Context(), releaseHead, "ci:test") })
	}
	group.Wait()
	wantCheck(t, check, "ci:test", "waiting")
	wantCheck(t, check, "ci:lint", "pass")
	wantCheck(t, check, "ci:", "waiting")
	wantCheck(t, check, "ci:absent", "waiting")
	clock.add(time.Minute)
	wantCheck(t, check, "ci:test", "waiting")
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d calls within a minute, want 1", n)
	}

	answer(checkRun{Name: "test", Status: "completed", Conclusion: "success"}, checkRun{Name: "lint", Status: "completed", Conclusion: "failure"},
		checkRun{Name: "docs", Status: "completed", Conclusion: "skipped"}, checkRun{Name: "old", Status: "completed", Conclusion: "cancelled"})
	clock.add(ciEvery)
	wantCheck(t, check, "ci:test", "pass")
	wantCheck(t, check, "ci:lint", "fail")
	wantCheck(t, check, "ci:docs", "waiting") // skipped proves nothing
	wantCheck(t, check, "ci:old", "waiting")
	wantCheck(t, check, "ci:", "fail")

	// GitHub has had enough: there is no answer, and it is left alone as long as it says.
	before := calls.Load()
	status.Store(http.StatusForbidden)
	clock.add(ciEvery)
	wantCheck(t, check, "ci:test", "")
	status.Store(http.StatusOK)
	clock.add(9 * time.Minute)
	wantCheck(t, check, "ci:test", "")
	if n := calls.Load() - before; n != 1 {
		t.Fatalf("%d calls while limited, want 1", n)
	}
	clock.add(time.Minute)
	wantCheck(t, check, "ci:test", "pass")
}

// A pass from before the last answer that GitHub gave is none later, when a poll comes between the time an
// answer stands and the next try.
func TestReleaseChecksCIAge(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []checkRun{{Name: "test", HeadSHA: releaseHead, Status: "completed", Conclusion: "success"}}})
	}))
	t.Cleanup(srv.Close)
	clock := newTestClock()
	check := ReleaseChecks(ReleaseCheckOptions{Repo: "github.com/acme/app", API: srv.URL, HTTP: srv.Client(), Now: clock.now})
	after := func(d time.Duration, want string, asked int64) {
		t.Helper()
		clock.add(d)
		wantCheck(t, check, "ci:test", want)
		if n := calls.Load(); n != asked {
			t.Fatalf("%d calls, want %d", n, asked)
		}
	}
	after(0, "pass", 1)
	after(60*time.Second, "pass", 1)
	after(40*time.Second, "pass", 2) // 100 seconds on, only a new answer passes
	down.Store(true)
	after(70*time.Second, "pass", 2)
	after(30*time.Second, "", 3) // 100 seconds after the last good one
	after(15*time.Second, "", 3)
	after(100*time.Second, "", 3) // the next try waits longer
	down.Store(false)
	after(5*time.Second, "pass", 4)
}

// Many commits asked for at once do not make GitHub be asked about one of them again too soon.
func TestReleaseChecksCIManyHeads(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		head := strings.Split(r.URL.Path, "/")[5]
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []checkRun{{Name: "test", HeadSHA: head, Status: "completed", Conclusion: "success"}}})
	}))
	t.Cleanup(srv.Close)
	clock := newTestClock()
	check := ReleaseChecks(ReleaseCheckOptions{Repo: "github.com/acme/app", API: srv.URL, HTTP: srv.Client(), Now: clock.now})
	head := func(n int) string { return fmt.Sprintf("%040x", n) }
	for n := range maxReleaseHeads {
		if v, err := check(t.Context(), head(n), "ci:test"); err != nil || v.Result != "pass" {
			t.Fatalf("commit %d: %+v %v", n, v, err)
		}
	}
	if _, err := check(t.Context(), head(maxReleaseHeads), "ci:test"); err == nil {
		t.Fatal("one more was answered, for which another must have gone")
	}
	if _, err := check(t.Context(), head(0), "ci:test"); err != nil || calls.Load() != maxReleaseHeads {
		t.Fatalf("%d calls for %d commits: %v", calls.Load(), maxReleaseHeads, err)
	}
	clock.add(ciEvery)
	if v, err := check(t.Context(), head(maxReleaseHeads), "ci:test"); err != nil || v.Result != "pass" {
		t.Fatalf("no room though every answer is old: %+v %v", v, err)
	}
}

// A list that is cut short, or of another commit, is no answer.
func TestReleaseChecksCIWholeList(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		total, pages int
		sha, want    string
	}{
		"two pages":      {2, 2, releaseHead, "pass"},
		"cut short":      {3, 2, releaseHead, ""},
		"another commit": {1, 1, strings.Repeat("b", 40), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var page int
				if _, err := fmt.Sscan(r.URL.Query().Get("page"), &page); err != nil {
					t.Error(err)
				}
				runs := []checkRun{}
				if page <= tc.pages {
					runs = append(runs, checkRun{Name: "test", HeadSHA: tc.sha, Status: "completed", Conclusion: "success"})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"total_count": tc.total, "check_runs": runs})
			}))
			t.Cleanup(srv.Close)
			wantCheck(t, ReleaseChecks(ReleaseCheckOptions{Repo: "github.com/acme/app", API: srv.URL, HTTP: srv.Client()}), "ci:test", tc.want)
		})
	}
}

// deployment is an address that answers with body.
func deployment(t *testing.T, body string) (string, *atomic.Value, *atomic.Int64) {
	t.Helper()
	var said atomic.Value
	var status atomic.Int64
	said.Store(body)
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		s, _ := said.Load().(string)
		_, _ = w.Write([]byte(s))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &said, &status
}

func TestReleaseChecksHealth(t *testing.T) {
	t.Parallel()
	u, said, status := deployment(t, strings.Repeat("b", 40))
	check := ReleaseChecks(ReleaseCheckOptions{Health: map[string]string{"app": u}})
	wantCheck(t, check, "health:app", "waiting") // the version before it
	for body, want := range map[string]string{
		`{"status":"ok","version":"` + releaseHead + `"}`:       "pass",
		`{"status":"degraded","version":"` + releaseHead + `"}`: "waiting",
		"version " + releaseHead[:7]:                            "pass",
		"version " + releaseHead[:6]:                            "waiting",
		"":                                                      "waiting",
		"version " + releaseHead + " after " + strings.Repeat("b", 40):                 "waiting",
		`{"version":"` + strings.Repeat("b", 40) + `","wanted":"` + releaseHead + `"}`: "waiting",
		`{"wanted":"` + releaseHead + `"}`:                                             "waiting",
		`{"version":"` + releaseHead:                                                   "waiting",
	} {
		said.Store(body)
		wantCheck(t, check, "health:app", want)
		wantCheck(t, check, "health:"+u, want)
	}
	said.Store(releaseHead)
	status.Store(http.StatusServiceUnavailable)
	wantCheck(t, check, "health:app", "waiting")
	for _, name := range []string{"health:unknown", "health:", "health:file:///etc/hosts", "health:intelligence:healthz", "health", "other:x", "smoke:", "post:x"} {
		wantCheck(t, check, name, "")
	}
	if _, err := check(t.Context(), "main", "health:app"); err == nil {
		t.Fatal("a name that is no commit was answered")
	}
}

// The server's own health has to say all of it: healthy, its database too, and the version.
func TestReleaseChecksSelfHealth(t *testing.T) {
	t.Parallel()
	u, said, _ := deployment(t, "")
	check := ReleaseChecks(ReleaseCheckOptions{Health: map[string]string{"intelligence:healthz": u}})
	other := strings.Repeat("b", 40)
	for body, want := range map[string]string{
		`{"status":"ok","database":"ok","version":"` + releaseHead + `"}`:                     "pass",
		`{"status":"ok","database":"ok","version":"` + releaseHead[:12] + `"}`:                "pass",
		`{"status":"ok","database":"ok","version":"` + other + `","x":"` + releaseHead + `"}`: "waiting",
		`{"database":"ok","version":"` + releaseHead + `"}`:                                   "waiting",
		`{"status":"ok","version":"` + releaseHead + `"}`:                                     "waiting",
		`{"status":"ok","database":"down","version":"` + releaseHead + `"}`:                   "waiting",
		`{"status":"ok","database":"ok"}`:                                                     "waiting",
		releaseHead:                                                                           "waiting",
	} {
		said.Store(body)
		wantCheck(t, check, "health:intelligence:healthz", want)
	}
}

// Call after creating the checkout directory. The test cancels its context
// before cleanup, then joins all commands before removing the directory.
func testCommandChecks(t *testing.T, o ReleaseCheckOptions) (releaseCheck, func()) {
	t.Helper()
	o.Lifetime = t.Context()
	c := newReleaseChecks(o)
	wait := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			c.workers.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("release commands did not finish")
		}
	}
	t.Cleanup(wait)
	return c.check, wait
}

// After a rollback nothing that was found out about the commit counts: its checks wait, and start over
// when it is back.
func TestReleaseChecksRollback(t *testing.T) {
	t.Parallel()
	u, said, _ := deployment(t, releaseHead)
	dir := t.TempDir()
	check, wait := testCommandChecks(t, ReleaseCheckOptions{Health: map[string]string{"app": u},
		Checkout: func(context.Context, string) (string, func(), error) { return dir, nil, nil }})
	until := func(want string) {
		t.Helper()
		wantCheck(t, check, "post:test ! -e bad", "waiting")
		wait()
		wantCheck(t, check, "post:test ! -e bad", want)
	}
	wantCheck(t, check, "health:app", "pass")
	until("pass")
	said.Store(strings.Repeat("b", 40))
	wantCheck(t, check, "health:app", "waiting")
	wantCheck(t, check, "post:test ! -e bad", "waiting")
	if err := os.WriteFile(filepath.Join(dir, "bad"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	said.Store(releaseHead)
	wantCheck(t, check, "health:app", "pass")
	until("fail")
}

// A fixed name with no command here, and a smoke check with no name, never get as far as a checkout.
func TestReleaseChecksReservedNames(t *testing.T) {
	t.Parallel()
	u, _, _ := deployment(t, releaseHead)
	var checkouts atomic.Int64
	check, wait := testCommandChecks(t, ReleaseCheckOptions{Health: map[string]string{"app": u}, Commands: map[string]string{"loop": "intelligence:other"},
		Checkout: func(context.Context, string) (string, func(), error) {
			checkouts.Add(1)
			return "", nil, errors.New("asked for")
		}})
	wantCheck(t, check, "health:app", "pass")
	for _, name := range []string{"post:intelligence:version", "post: intelligence:version", "post:\tIntelligence:version", "post:loop",
		"smoke:intelligence:version", "smoke:site:intelligence:version", "smoke:site: intelligence:version", "smoke: site:\n intelligence:version",
		"smoke:true", "smoke:test ! -e a:b", "smoke:site:", "post: "} {
		wantCheck(t, check, name, "")
	}
	wait()
	if n := checkouts.Load(); n != 0 {
		t.Fatalf("%d checkouts for commands that are none", n)
	}
}

func TestReleaseChecksCleanup(t *testing.T) {
	t.Parallel()
	u, said, _ := deployment(t, releaseHead)
	var returned atomic.Int64
	t.Cleanup(func() {
		if n := returned.Load(); n != 2 {
			t.Errorf("returned %d checkouts before cleanup, want both", n)
		}
	})
	check, _ := testCommandChecks(t, ReleaseCheckOptions{Health: map[string]string{"app": u},
		Checkout: func(ctx context.Context, _ string) (string, func(), error) {
			<-ctx.Done()
			return "", func() { returned.Add(1) }, ctx.Err()
		}})

	// Rollback forgets a running command. Redeployment starts another under the same key.
	wantCheck(t, check, "health:app", "pass")
	for range 2 {
		wantCheck(t, check, "post:true", "waiting")
	}
	said.Store("bad version")
	wantCheck(t, check, "health:app", "waiting")
	said.Store(releaseHead)
	wantCheck(t, check, "health:app", "pass")
	wantCheck(t, check, "post:true", "waiting")
}

func TestReleaseChecksCommands(t *testing.T) {
	t.Parallel()
	u, _, _ := deployment(t, `{"status":"ok","database":"ok","version":"`+releaseHead+`"}`)
	clock := newTestClock()
	dir := t.TempDir()
	var done atomic.Int64
	check, wait := testCommandChecks(t, ReleaseCheckOptions{Health: map[string]string{"intelligence:healthz": u}, Now: clock.now, Timeout: 3 * time.Second,
		Commands: map[string]string{"smoke": "echo run >> runs", "intelligence:version": "exit 0"},
		Env:      []string{"GREETING=hello", "API_TOKEN=x", "SIGNING_KEY=x", "my_password=x", "OAUTH_ID=x", "CLIENT_SECRET=x"},
		Checkout: func(_ context.Context, head string) (string, func(), error) {
			if head != releaseHead {
				return "", nil, errors.New("another commit")
			}
			return dir, func() { done.Add(1) }, nil
		}})
	wantCheck(t, check, "post:smoke", "waiting")
	wait()
	if _, err := os.Stat(filepath.Join(dir, "runs")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want no runs before deployment, stat returned %v", err)
	}
	wantCheck(t, check, "health:intelligence:healthz", "pass")
	commands := map[string]string{
		"post:smoke":                      "pass",
		"post:intelligence:version":       "pass",
		"post:exit 3":                     "fail",
		"smoke:site:exit 0":               "pass",
		"smoke:site:exit 1":               "fail",
		"smoke:site:intelligence:version": "pass", // it has a command here
		"post:sleep 30":                   "fail", // it had its time
		`post:test "$INTELLIGENCE_DEPLOY_SHA $INTELLIGENCE_DEPLOY_URL $GREETING" = "` + releaseHead + " " + u + ` hello"`: "pass",
		`post:! env | grep -Eiq 'token|key|password|oauth|secret|^HOME='`:                                                 "pass",
	}
	for name, want := range commands {
		wantCheck(t, check, name, "waiting")
		wait()
		if v, err := check(t.Context(), releaseHead, name); err != nil || v.Result != want {
			t.Errorf("%s: %s, %v, want %s", name, v.Result, err, want)
		}
	}
	runs := func() int {
		b, err := os.ReadFile(filepath.Join(dir, "runs"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "run")
	}
	for range 3 {
		wantCheck(t, check, "post:smoke", "pass")
	}
	if n := runs(); n != 1 {
		t.Fatalf("ran %d times within a minute", n)
	}
	clock.add(releaseCommandEvery)
	wantCheck(t, check, "post:smoke", "pass") // the last answer, as it runs again
	wait()
	if n := runs(); n != 2 {
		t.Fatalf("ran %d times, want 2", n)
	}
	if v, err := check(t.Context(), releaseHead, "post:smoke"); err != nil || v.Result != "pass" || !v.At.Equal(clock.now()) {
		t.Fatalf("second run: %+v, %v", v, err)
	}
	clock.add(releaseCommandStands + time.Second)
	wantCheck(t, check, "post:smoke", "waiting") // the last answer is too old to give again
	wait()
	if n := runs(); n != 3 {
		t.Fatalf("ran %d times after expiry, want 3", n)
	}
	if n, want := done.Load(), int64(len(commands)+2); n != want {
		t.Fatalf("returned %d checkouts, want %d", n, want)
	}
}

func TestReleaseMemberWorktree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	worktreeGit(t, dir, "init", "-q")
	worktreeGit(t, dir, "config", "user.name", "Builder")
	worktreeGit(t, dir, "config", "user.email", "builder@example.com")
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(name string) string {
		t.Helper()
		write(name)
		worktreeGit(t, dir, "add", ".")
		worktreeGit(t, dir, "commit", "-qm", name)
		return worktreeGit(t, dir, "rev-parse", "HEAD")
	}
	member := ReleaseMember(ReleaseMemberOptions{Dir: func(_ context.Context, workspace string) (string, error) {
		if workspace != "w" {
			return "", errors.New("no such workspace")
		}
		return dir, nil
	}})
	want := func(head, result string) {
		t.Helper()
		v, err := member(t.Context(), "run", "w", 0)
		if err != nil || v.Head != head || v.Result != result || v.At.IsZero() {
			t.Fatalf("got %+v, %v; want %s at %s", v, err, result, head)
		}
	}
	if _, err := member(t.Context(), "run", "w", 0); err == nil {
		t.Fatal("a checkout with no commit was answered")
	}
	signed := commit("one")
	want(signed, "pass")
	write("new")
	want(signed, "fail")
	other := commit("new") // the server sees that this is not the signed commit
	want(other, "pass")
	for _, bad := range []struct {
		workspace  string
		generation int
	}{{"other", 0}, {"w", 1}, {"", 0}, {"", 1}} {
		if _, err := member(t.Context(), "run", bad.workspace, bad.generation); err == nil {
			t.Errorf("answered for %+v", bad)
		}
	}
}

func TestReleaseMemberContainer(t *testing.T) {
	t.Parallel()
	generation, moved, dirty, code := 2, false, "", 0
	asked := 0
	member := ReleaseMember(ReleaseMemberOptions{Repo: "github.com/acme/app",
		Generation: func(run string) (int, bool) { return generation, run == "run" },
		Exec: func(_ context.Context, run string, argv []string) (runner.ExecResult, error) {
			line := strings.Join(argv, " ")
			if run != "run" || !strings.HasPrefix(line, "git ") || !strings.Contains(line, " -C app ") {
				t.Errorf("ran %q for %s", line, run)
			}
			asked++
			if strings.Contains(line, " status ") {
				if moved {
					generation++
				}
				return runner.ExecResult{Output: dirty, ExitCode: code}, nil
			}
			return runner.ExecResult{Output: releaseHead + "\n"}, nil
		}})
	if v, err := member(t.Context(), "run", "", 2); err != nil || v.Head != releaseHead || v.Result != "pass" {
		t.Fatalf("got %+v, %v", v, err)
	}
	dirty = "?? new\n"
	if v, err := member(t.Context(), "run", "", 2); err != nil || v.Head != releaseHead || v.Result != "fail" {
		t.Fatalf("got %+v, %v", v, err)
	}
	dirty, asked = "", 0
	if _, err := member(t.Context(), "run", "", 1); err == nil || asked != 0 {
		t.Fatal("asked another generation's container")
	}
	if _, err := member(t.Context(), "other", "", 2); err == nil {
		t.Fatal("answered for a run that is not here")
	}
	code = 1
	if _, err := member(t.Context(), "run", "", 2); err == nil {
		t.Fatal("answered though git failed")
	}
	code, moved = 0, true
	if _, err := member(t.Context(), "run", "", 2); err == nil {
		t.Fatal("answered though the container was replaced in between")
	}
}

// TestTrainFailureLine: only a test or a triage waits in the host's test line.
func TestTrainFailureLine(t *testing.T) {
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000000001"
	for op, ok := range map[string]bool{"test": true, "triage": true, "assemble": false, "push": false, "inspect": false} {
		arg := TrainArgs{Op: op, Epoch: id}
		raw, err := json.Marshal(CommandResult{Train: &TrainResult{CommandID: id, RequestDigest: arg.Digest(), Failure: "line"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeTrainResult(raw, id, arg); (err == nil) != ok {
			t.Errorf("%s: %v", op, err)
		}
	}
	for _, c := range []struct {
		err  error
		want string
	}{{fmt.Errorf("suite: %w", runner.ErrTrainLine), "line"}, {runner.ErrTrainTimedOut, "over"}, {errors.New("other"), ""}, {nil, ""}} {
		if got := checkFailure(c.err, "over"); got != c.want {
			t.Errorf("%v is %q, want %q", c.err, got, c.want)
		}
	}
}
