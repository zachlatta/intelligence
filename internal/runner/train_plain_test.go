package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/testcapacity"
)

// plainChecks may run as this user, and has a test line that is always free.
func plainChecks(t *testing.T) PlainTrainChecks {
	t.Helper()
	uid := os.Getuid()
	file := plainLeaseFile(t)
	return PlainTrainChecks{
		ExpectedUID: &uid,
		Env:         []string{"PATH=/usr/bin:/bin"},
		Lock: func(context.Context, string, string) (func(), []*os.File, error) {
			return func() {}, []*os.File{file}, nil
		},
	}
}

func plainLeaseFile(t *testing.T) *os.File {
	t.Helper()
	name := filepath.Join(t.TempDir(), "lease")
	if err := os.WriteFile(name, []byte("the lease\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// plainPID reads a process ID that a check wrote to name.
func plainPID(t *testing.T, name string) int {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("bad process ID %q: %v", b, err)
	}
	return pid
}

// plainAlive counts a dead process that nobody has collected yet, and one it may not signal.
func plainAlive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func TestPlainTrainChecksOutcome(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		run, result, output string
		code                int
	}{
		"pass":   {run: "echo out; echo err >&2", result: GatePass, output: "out\nerr\n"},
		"fail":   {run: "echo broken; exit 7", result: GateFail, output: "broken\n", code: 7},
		"killed": {run: "kill -9 $$", result: GateFail, code: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := GateCheck{Name: "suite", Run: tc.run, Timeout: time.Minute, Required: true, Heavy: true}
			o, err := plainChecks(t).Run(t.Context(), nil, t.TempDir(), nil, c)
			if err != nil {
				t.Fatal(err)
			}
			o.DurationMS = 0
			want := GateOutcome{Name: c.Name, Run: c.Run, Required: true, Heavy: true, Result: tc.result, ExitCode: tc.code, Output: tc.output}
			if o != want {
				t.Fatalf("got %+v, want %+v", o, want)
			}
		})
	}
}

func TestPlainTrainChecksRunsInDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	o, err := plainChecks(t).Run(t.Context(), nil, dir, nil, GateCheck{Name: "suite", Run: ": > here"})
	if err != nil || o.Result != GatePass {
		t.Fatalf("%+v %v", o, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "here")); err != nil {
		t.Fatal(err)
	}
	o, err = plainChecks(t).Run(t.Context(), nil, filepath.Join(dir, "absent"), nil, GateCheck{Name: "suite", Run: "true"})
	if err != nil || o.Result != GateError {
		t.Fatalf("a check that could not start: %+v %v", o, err)
	}
}

func TestPlainTrainChecksRefusesIncompleteCheck(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	p := plainChecks(t)
	p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
		t.Error("took the line for a refused check")
		return func() {}, []*os.File{file}, nil
	}
	if _, err := p.Run(t.Context(), nil, "", nil, GateCheck{Name: "suite", Run: "true"}); err == nil {
		t.Error("ran without a directory")
	}
	for _, command := range []string{"", " \n"} {
		if _, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: command}); err == nil {
			t.Errorf("ran the command %q", command)
		}
	}
}

// Not parallel: it changes this process's own environment.
func TestPlainTrainChecksInheritsNothing(t *testing.T) {
	t.Setenv("SUPER_UNRELATED_VAR", "from-the-host-process")
	t.Setenv(plainLineHeld, "1")
	bare := plainChecks(t)
	bare.Env = nil
	for name, p := range map[string]PlainTrainChecks{"no settings": bare, "settings": plainChecks(t)} {
		o, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{
			Name: "preflight", Run: `echo "[${SUPER_UNRELATED_VAR-unset}] [${` + plainLineHeld + `-unset}]"`,
		})
		if err != nil || o.Output != "[unset] [unset]\n" {
			t.Errorf("%s: %+v %v", name, o, err)
		}
	}
}

func TestPlainTrainChecksJoinsEnvironments(t *testing.T) {
	t.Parallel()
	p := plainChecks(t)
	p.Env = []string{"PATH=/invented/tools:/usr/bin:/bin", "HOME=/invented/home", "SHARED=host", plainLineHeld + "=1"}
	o, err := p.Run(t.Context(), nil, t.TempDir(), []string{"PATH=/usr/bin:/bin", "SHARED=call", "OWN=a=b", plainLineHeld + "=1"}, GateCheck{
		Name: "preflight", Run: `echo "$PATH $HOME $SHARED $OWN ${` + plainLineHeld + `-unset}"`,
	})
	if err != nil || o.Output != "/invented/tools:/usr/bin:/bin /invented/home call a=b unset\n" {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestPlainTrainChecksRefusesSecrets(t *testing.T) {
	t.Parallel()
	const value = "invented-value"
	dir := t.TempDir()
	for _, entry := range []string{
		"DEPLOY_TOKEN=" + value, "deploy_token=" + value, "KEY=" + value, "Signing_Key_File=" + value,
		"APP_SECRET=" + value, "mySecretName=" + value, "PGPASSWORD=" + value, "Db_Password=" + value,
		"SSH_AUTH_SOCK=" + value, "goauth=" + value, "GIT_CONFIG_KEY_0=" + value,
		value, "=" + value, "", "PLAIN=" + value + "\x00",
	} {
		host, call := plainChecks(t), plainChecks(t)
		host.Env = append(host.Env, entry)
		for where, run := range map[string]func(GateCheck) (GateOutcome, error){
			"host": func(c GateCheck) (GateOutcome, error) { return host.Run(t.Context(), nil, dir, nil, c) },
			"call": func(c GateCheck) (GateOutcome, error) { return call.Run(t.Context(), nil, dir, []string{entry}, c) },
		} {
			o, err := run(GateCheck{Name: "suite", Run: ": > ran"})
			if err == nil || o != (GateOutcome{}) {
				t.Errorf("%s: accepted %q: %+v", where, entry, o)
			} else if strings.Contains(err.Error(), value) {
				t.Errorf("%s: the refusal shows the value: %v", where, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused check ran: %v", err)
	}
	for _, path := range []string{"PATH=", "PATH=bin", "PATH=/usr/bin:", "PATH=/usr/bin::/bin", "PATH=.:/bin", "PATH=/bin:../tools"} {
		if _, err := plainCheckEnv([]string{path}, nil); err == nil {
			t.Errorf("accepted the host's %s", path)
		}
		if _, err := plainCheckEnv(nil, []string{path}); err == nil {
			t.Errorf("accepted the call's %s", path)
		}
	}
	// Only names are judged: ordinary values may hold these words.
	if _, err := plainCheckEnv([]string{"HOME=/invented/keys"}, trainCheckEnv()); err != nil {
		t.Fatal(err)
	}
}

func TestPlainTrainChecksLine(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	for name, locks := range map[string]bool{
		"preflight": false, "build": false, "lint-go": false, "suite": true, "compatibility": true, "docker": true, "test": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c := GateCheck{Name: name, Timeout: time.Minute, Run: `sleep 60 & echo $! > child; echo "${` + plainLineHeld + `-unset}"`}
			taken, released := 0, 0
			p := plainChecks(t)
			p.Lock = func(_ context.Context, at, command string) (func(), []*os.File, error) {
				taken++
				if at != dir || command != c.Run {
					t.Errorf("took the line for %q in %q", command, at)
				}
				if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
					t.Error("the check ran before it had the line")
				}
				return func() {
					released++
					if plainAlive(plainPID(t, filepath.Join(dir, "child"))) {
						t.Error("released the line while the check's child was alive")
					}
				}, []*os.File{file}, nil
			}
			o, err := p.Run(t.Context(), nil, dir, nil, c)
			times, held := 0, "unset\n"
			if locks {
				times, held = 1, "1\n"
			}
			if err != nil || o.Result != GatePass || o.Output != held || taken != times || released != times {
				t.Fatalf("%+v %v: took the line %d times, released it %d times", o, err, taken, released)
			}
		})
	}
}

func TestPlainTrainChecksReleasesLineAfterFailure(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	for name, c := range map[string]GateCheck{
		"fail":    {Name: "suite", Run: "exit 1"},
		"timeout": {Name: "suite", Run: "sleep 60", Timeout: 50 * time.Millisecond},
	} {
		released := 0
		p := plainChecks(t)
		p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
			return func() { released++ }, []*os.File{file}, nil
		}
		if o, err := p.Run(t.Context(), nil, t.TempDir(), nil, c); err != nil || o.Result == GatePass || released != 1 {
			t.Errorf("%s: %+v %v, released %d times", name, o, err, released)
		}
	}
}

func TestPlainTrainChecksLineTimeout(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	dir := t.TempDir()
	p := plainChecks(t)
	p.MaxWait = 30 * time.Millisecond
	p.Lock = func(ctx context.Context, _, _ string) (func(), []*os.File, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	c := GateCheck{Name: "suite", Run: ": > ran", Timeout: time.Minute}
	if o, err := p.Run(t.Context(), nil, dir, nil, c); !errors.Is(err, ErrTrainLine) || o != (GateOutcome{}) {
		t.Fatalf("%+v %v", o, err)
	}

	p.MaxWait = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if o, err := p.Run(ctx, nil, dir, nil, c); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTrainLine) || o != (GateOutcome{}) {
		t.Fatalf("the caller's own end: %+v %v", o, err)
	}

	broken := errors.New("invented lock failure")
	p.Lock = func(context.Context, string, string) (func(), []*os.File, error) { return nil, nil, broken }
	if _, err := p.Run(t.Context(), nil, dir, nil, c); !errors.Is(err, broken) || errors.Is(err, ErrTrainLine) {
		t.Fatalf("a broken line: %v", err)
	}
	p.Lock = func(context.Context, string, string) (func(), []*os.File, error) { return nil, []*os.File{file}, nil }
	if _, err := p.Run(t.Context(), nil, dir, nil, c); err == nil {
		t.Fatal("ran with a line that cannot be released")
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ran without the line: %v", err)
	}
}

func TestPlainTrainChecksDefaultLineWait(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	for _, wait := range []time.Duration{0, -time.Second} {
		p := plainChecks(t)
		p.MaxWait = wait
		p.Lock = func(ctx context.Context, _, _ string) (func(), []*os.File, error) {
			if at, ok := ctx.Deadline(); !ok || time.Until(at) < 50*time.Minute || time.Until(at) > time.Hour {
				t.Errorf("MaxWait %s: the wait ends at %s (%t)", wait, at, ok)
			}
			return func() {}, []*os.File{file}, nil
		}
		if o, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: "true"}); err != nil || o.Result != GatePass {
			t.Fatalf("%+v %v", o, err)
		}
	}
}

// The wait is longer than the check's whole timeout, and the check still has all of that.
func TestPlainTrainChecksLineIsOutsideTimeout(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	p := plainChecks(t)
	p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
		time.Sleep(2500 * time.Millisecond)
		return func() {}, []*os.File{file}, nil
	}
	o, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: "sleep 0.05", Timeout: 2 * time.Second})
	if err != nil || o.Result != GatePass || o.DurationMS >= 2500 {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestPlainTrainChecksTimeoutKillsGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := GateCheck{Name: "suite", Run: "sleep 60 & echo $! > child; echo started; wait", Timeout: time.Second, Required: true}
	start := time.Now()
	o, err := plainChecks(t).Run(t.Context(), nil, dir, nil, c)
	if err != nil || o.Result != GateTimeout || o.ExitCode != -1 || o.Name != c.Name || o.Run != c.Run ||
		!strings.HasPrefix(o.Output, "started\n") || !strings.Contains(o.Output, "stopped after its timeout, 1s") {
		t.Fatalf("%+v %v", o, err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("took %s", took)
	}
	if plainAlive(plainPID(t, filepath.Join(dir, "child"))) {
		t.Fatal("the check's child outlived its timeout")
	}
}

// The children hold the check's output open, or do not: neither may live on, hold up the result, or
// change it.
func TestPlainTrainChecksExitKillsGroup(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		child, end, result string
	}{
		"pass, output open":   {"sleep 60 &", "exit 0", GatePass},
		"pass, output closed": {"sleep 60 >/dev/null 2>&1 &", "exit 0", GatePass},
		"fail, output open":   {"sleep 60 &", "exit 3", GateFail},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			start := time.Now()
			o, err := plainChecks(t).Run(t.Context(), nil, dir, nil, GateCheck{
				Name: "preflight", Run: tc.child + " echo $! > child; echo finished; " + tc.end, Timeout: time.Minute,
			})
			if err != nil || o.Result != tc.result || o.Output != "finished\n" {
				t.Fatalf("%+v %v", o, err)
			}
			if took := time.Since(start); took > 30*time.Second {
				t.Fatalf("waited %s for a child", took)
			}
			if plainAlive(plainPID(t, filepath.Join(dir, "child"))) {
				t.Fatal("a child outlived the check")
			}
		})
	}
}

func TestPlainTrainChecksCancel(t *testing.T) {
	t.Parallel()
	file := plainLeaseFile(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	released := 0
	p := plainChecks(t)
	p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
		return func() { released++ }, []*os.File{file}, nil
	}
	type result struct {
		o   GateOutcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		o, err := p.Run(ctx, nil, dir, nil, GateCheck{Name: "suite", Run: "sleep 60 & echo $! > child; : > ready; wait"})
		done <- result{o, err}
	}()
	waitForFile(t, filepath.Join(dir, "ready"), 20*time.Second)
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.err, context.Canceled) || r.o != (GateOutcome{}) || released != 1 {
			t.Fatalf("%+v %v, released %d times", r.o, r.err, released)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a canceled check did not end")
	}
	if plainAlive(plainPID(t, filepath.Join(dir, "child"))) {
		t.Fatal("a child outlived the canceled check")
	}
	if _, err := p.Run(ctx, nil, dir, nil, GateCheck{Name: "suite", Run: ": > late"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a check after the end: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "late")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ran after the end: %v", err)
	}
}

func TestPlainTrainChecksBoundsOutput(t *testing.T) {
	t.Parallel()
	o, err := plainChecks(t).Run(t.Context(), nil, t.TempDir(), nil, GateCheck{
		Name: "suite", Run: "head -c 4000000 /dev/zero | tr '\\0' x; echo; echo last", Timeout: time.Minute,
	})
	if err != nil || o.Result != GatePass || len(o.Output) > maxGateOutput+len("…") || !strings.HasSuffix(o.Output, "x\nlast\n") {
		t.Fatalf("%s %v: %d bytes", o.Result, err, len(o.Output))
	}
}

func TestPlainTrainChecksRequiresRunUser(t *testing.T) {
	t.Parallel()
	uid := 1234
	for name, tc := range map[string]struct {
		expected *int
		now      int
		ok       bool
	}{
		"unknown":      {nil, 1234, false},
		"unknown root": {nil, 0, false},
		"other":        {&uid, 1235, false},
		"root":         {&uid, 0, false},
		"same":         {&uid, 1234, true},
	} {
		for _, check := range []string{"preflight", "suite"} {
			dir := t.TempDir()
			file := plainLeaseFile(t)
			taken := false
			p := plainChecks(t)
			p.ExpectedUID, p.getuid = tc.expected, func() int { return tc.now }
			p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
				taken = true
				return func() {}, []*os.File{file}, nil
			}
			o, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: check, Run: ": > ran"})
			_, ran := os.Stat(filepath.Join(dir, "ran"))
			if tc.ok {
				if err != nil || o.Result != GatePass || ran != nil {
					t.Errorf("%s, %s: %+v %v, ran: %v", name, check, o, err, ran)
				}
				continue
			}
			if !errors.Is(err, errPlainUser) || o != (GateOutcome{}) || taken || !errors.Is(ran, os.ErrNotExist) {
				t.Errorf("%s, %s: %+v %v, took the line: %t, ran: %v", name, check, o, err, taken, ran)
			}
		}
	}
}

func TestPlainTrainChecksRequiresLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := plainChecks(t)
	p.Lock = nil
	for _, name := range []string{"preflight", "build", "lint-go"} {
		refuse := func(context.Context) error { return ErrTrainStep }
		if _, err := p.Run(t.Context(), refuse, dir, nil, GateCheck{Name: name, Run: ": > ran"}); !errors.Is(err, ErrTrainStep) {
			t.Errorf("%s ignored the refusal: %v", name, err)
		}
		if o, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: name, Run: "true"}); err != nil || o.Result != GatePass {
			t.Errorf("%s: %+v %v", name, o, err)
		}
	}
	for _, name := range []string{"suite", "compatibility", "docker", "test"} {
		if o, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: name, Run: ": > ran"}); err == nil || o != (GateOutcome{}) {
			t.Errorf("%s ran without the line: %+v", name, o)
		}
	}
	for _, files := range [][]*os.File{nil, {}, {nil}} {
		released := 0
		p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
			return func() { released++ }, files, nil
		}
		if _, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: "suite", Run: ": > ran"}); err == nil || released != 1 {
			t.Errorf("a line without files %v: %v, released %d times", files, err, released)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ran without the line: %v", err)
	}
}

func TestPlainTrainChecksDeadlineBeforeTimer(t *testing.T) {
	t.Parallel()
	dir, file := t.TempDir(), plainLeaseFile(t)
	p := plainChecks(t)
	var deadline time.Time
	p.now = func() time.Time { return deadline }
	released := 0
	p.Lock = func(wait context.Context, _, _ string) (func(), []*os.File, error) {
		deadline, _ = wait.Deadline()
		if deadline.IsZero() || wait.Err() != nil {
			t.Fatal("need a deadline with cancellation pending")
		}
		return func() { released++ }, []*os.File{file}, nil
	}
	o, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: "suite", Run: ": > ran"})
	if !errors.Is(err, ErrTrainLine) || o != (GateOutcome{}) || released != 1 {
		t.Errorf("at deadline: %+v %v, released %d times", o, err, released)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the check ran: %v", err)
	}
}

func TestPlainTrainChecksTriageWithdrawal(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, `if test -n "$MARKER"; then : > "$MARKER"; fi; false`)
	g.signed("change", map[string]string{"one": "a"})
	h, _ := localTrainService(t, g, local.Rules, "green")
	b, _, err := h.Assemble(t.Context(), g.items, local.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := h.Test(t.Context(), b)
	if err != nil || proof.Failed != "suite" {
		t.Fatalf("expected failed suite: %+v %v", proof, err)
	}
	p := plainChecks(t)
	marker := filepath.Join(t.TempDir(), "started")
	p.Env = append(p.Env, "MARKER="+marker)
	file := plainLeaseFile(t)
	waiting, free := make(chan struct{}), make(chan struct{})
	released := 0
	p.Lock = func(ctx context.Context, _, _ string) (func(), []*os.File, error) {
		select {
		case <-waiting:
			return nil, nil, errors.New("unexpected second repeat")
		default:
			close(waiting)
		}
		select {
		case <-free:
			return func() { released++ }, []*os.File{file}, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	h.Isolation = p
	refusal := errors.New("withdrawn")
	h.Before = func(context.Context) error {
		select {
		case <-free:
			return refusal
		default:
			return nil
		}
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := h.Triage(t.Context(), b, proof)
		done <- err
	}()
	select {
	case <-waiting:
		close(free) // approval withdrawn while queued
	case err := <-done:
		t.Fatalf("never waited for capacity: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrTrainStep) || !errors.Is(err, refusal) || released != 1 {
		t.Errorf("triage: %v, released %d times", err, released)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("withdrawn check ran: %v", err)
	}
}

// Lock may take the line in the same moment that its time ends.
func TestPlainTrainChecksLateLine(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		callerEnds bool
		want       error
	}{
		"wait over":    {false, ErrTrainLine},
		"caller ended": {true, context.Canceled},
	} {
		dir := t.TempDir()
		file := plainLeaseFile(t)
		ctx, cancel := context.WithCancel(t.Context())
		released := 0
		p := plainChecks(t)
		p.MaxWait = 30 * time.Millisecond
		p.Lock = func(wait context.Context, _, _ string) (func(), []*os.File, error) {
			if tc.callerEnds {
				cancel()
			}
			<-wait.Done()
			return func() { released++ }, []*os.File{file}, nil
		}
		o, err := p.Run(ctx, nil, dir, nil, GateCheck{Name: "suite", Run: ": > ran"})
		cancel()
		if !errors.Is(err, tc.want) || o != (GateOutcome{}) || released != 1 {
			t.Errorf("%s: %+v %v, released %d times", name, o, err, released)
		}
		if _, err := os.Stat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the check ran: %v", name, err)
		}
	}
}

func TestPlainTrainChecksWaitsForGroup(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answers []error // to the first questions whether the group is there
		always  bool    // the last answer never changes
		ok      bool
	}{
		"slow to go":          {[]error{nil, nil, nil}, false, true},
		"an error, then gone": {[]error{syscall.EPERM, syscall.EPERM}, false, true},
		"never goes":          {[]error{nil}, true, false},
		"never says":          {[]error{syscall.EPERM}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := plainLeaseFile(t)
			asked, released := 0, 0
			p := plainChecks(t)
			if !tc.ok {
				p.grace = 50 * time.Millisecond
			}
			p.kill = func(pid int, sig syscall.Signal) error {
				if released != 0 {
					t.Error("released the line before the cleanup ended")
				}
				if sig != 0 {
					return syscall.Kill(pid, sig)
				}
				asked++
				if asked <= len(tc.answers) {
					return tc.answers[asked-1]
				}
				if tc.always {
					return tc.answers[len(tc.answers)-1]
				}
				return syscall.Kill(pid, sig)
			}
			p.Lock = func(context.Context, string, string) (func(), []*os.File, error) {
				return func() { released++ }, []*os.File{file}, nil
			}
			o, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: "true"})
			if released != 1 || asked <= len(tc.answers) {
				t.Errorf("released %d times, asked %d times", released, asked)
			}
			if tc.ok {
				if err != nil || o.Result != GatePass {
					t.Fatalf("%+v %v", o, err)
				}
				return
			}
			if !errors.Is(err, errPlainCleanup) || o != (GateOutcome{}) {
				t.Fatalf("%+v %v", o, err)
			}
			if last := tc.answers[len(tc.answers)-1]; last != nil && !errors.Is(err, last) {
				t.Fatalf("the reason is lost: %v", err)
			}
		})
	}
}

// A check that cannot be killed must not hold up the result for ever, or count as a timeout.
func TestPlainTrainChecksCannotKill(t *testing.T) {
	t.Parallel()
	p := plainChecks(t)
	p.grace = 50 * time.Millisecond
	p.kill = func(pid int, _ syscall.Signal) error {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		return syscall.EPERM
	}
	start := time.Now()
	o, err := p.Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: "sleep 60", Timeout: 50 * time.Millisecond})
	if !errors.Is(err, errPlainCleanup) || !errors.Is(err, syscall.EPERM) || o != (GateOutcome{}) || time.Since(start) > 30*time.Second {
		t.Fatalf("%+v %v after %s", o, err, time.Since(start))
	}
}

func TestPlainTrainChecksInheritsLease(t *testing.T) {
	t.Parallel()
	o, err := plainChecks(t).Run(t.Context(), nil, t.TempDir(), nil, GateCheck{Name: "suite", Run: `sh -c 'read -r line <&3; echo "$line"'`})
	if err != nil || o.Output != "the lease\n" {
		t.Fatalf("%+v %v", o, err)
	}
}

// The supervisor is this test again, in a process of its own that is killed while its check runs.
func TestPlainTrainChecksKeepsLineWithoutSupervisor(t *testing.T) {
	t.Parallel()
	const supervisor = "INTELLIGENCE_TEST_PLAIN_SUPERVISOR"
	line := func(ctx context.Context, dir string) (*testcapacity.Lease, error) {
		return testcapacity.Acquire(ctx, testcapacity.Request{Dir: dir, Slots: 1, WorkDir: dir, Command: "suite"})
	}
	if dir := os.Getenv(supervisor); dir != "" {
		p := plainChecks(t)
		p.Lock = func(ctx context.Context, _, _ string) (func(), []*os.File, error) {
			lease, err := line(ctx, dir)
			if err != nil {
				return nil, nil, err
			}
			return lease.Close, lease.Files, nil
		}
		o, err := p.Run(t.Context(), nil, dir, nil, GateCheck{Name: "suite", Run: "echo $$ > child; : > ready; sleep 60"})
		t.Fatalf("the check ended before its supervisor: %+v %v", o, err)
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	// Its temporary files too go in dir: killed, it cannot remove them itself.
	cmd.Env = append(os.Environ(), supervisor+"="+dir, "TMPDIR="+dir, "GOTMPDIR="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitForFile(t, filepath.Join(dir, "ready"), 20*time.Second)
	group := plainPID(t, filepath.Join(dir, "child"))
	t.Cleanup(func() { _ = syscall.Kill(-group, syscall.SIGKILL) })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := syscall.Kill(group, 0); err != nil {
		t.Fatalf("the check did not survive its supervisor: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if lease, err := line(ctx, dir); err == nil {
		lease.Close()
		t.Fatal("another suite got the line while the check was alive")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	lease, err := line(ctx, dir)
	if err != nil {
		t.Fatalf("the line stayed taken after the check: %v", err)
	}
	lease.Close()
}
