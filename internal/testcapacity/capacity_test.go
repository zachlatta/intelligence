package testcapacity

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// acquire takes a single package's lease in dir with a fixed 2-slot cap; waiting is called with each report of the wait.
func acquire(ctx context.Context, dir string, waiting func()) (*Lease, error) {
	return Acquire(ctx, Request{Dir: dir, Package: true, Slots: 2, Out: reports(waiting)})
}

type reports func()

func (r reports) Write(b []byte) (int, error) {
	if r != nil {
		r()
	}
	return len(b), nil
}

func TestCapacityIsSharedAndReleased(t *testing.T) {
	synctest.Test(t, testCapacityIsSharedAndReleased)
}

func testCapacityIsSharedAndReleased(t *testing.T) {
	dir := t.TempDir()
	first, err := acquire(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := acquire(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{}, 1)
	acquired := make(chan *Lease, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		f, err := acquire(ctx, dir, func() {
			select {
			case waited <- struct{}{}:
			default:
			}
		})
		if err == nil {
			acquired <- f
		}
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		t.Fatal("no visible waiting state")
	}
	select {
	case f := <-acquired:
		f.Close()
		t.Fatal("third suite admitted")
	default:
	}
	second.Close()
	select {
	case f := <-acquired:
		f.Close()
	case <-ctx.Done():
		t.Fatal("released lease not reused")
	}
	// A second caller using an absolute path shares the same host-local lock files.
	abs, _ := filepath.Abs(dir)
	second, err = acquire(ctx, abs, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	canceled, stop := context.WithCancel(ctx)
	stop()
	if f, err := acquire(canceled, dir, nil); err == nil {
		f.Close()
		t.Fatal("canceled waiter acquired capacity")
	}
}

func TestLeaseSurvivesWrapperExitAndReleasesAfterChildExit(t *testing.T) {
	dir := t.TempDir()
	first, err := acquire(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	lease, err := acquire(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestLeaseChild$")
	child.Env = append(os.Environ(), "TEST_CAPACITY_CHILD=1")
	child.ExtraFiles = lease.Files
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatal("child failed to inherit lease")
	}
	lease.Close() // the wrapper can exit without releasing its child's lease
	ctx, cancel := context.WithCancel(t.Context())
	waited := false
	if f, err := acquire(ctx, dir, func() { waited = true; cancel() }); err == nil {
		f.Close()
		t.Fatal("lease lost while child alive")
	}
	cancel()
	if !waited {
		t.Fatal("child's inherited lease did not produce the waiting state")
	}
	child.Process.Kill()
	child.Wait()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	f, err := acquire(ctx, dir, nil)
	if err != nil {
		t.Fatal("crashed child leaked lease:", err)
	}
	f.Close()
}

func TestLeaseChild(t *testing.T) {
	if os.Getenv("TEST_CAPACITY_CHILD") != "1" {
		return
	}
	f := os.NewFile(3, "lease")
	if _, err := f.Stat(); err != nil {
		os.Exit(2)
	}
	os.Stdout.WriteString("ready\n")
	var b [1]byte
	os.Stdin.Read(b[:])
	os.Exit(0)
}

// The lease is host-wide in /var/lock. A V2 run container's root is read-only and its own cgroup
// bounds its suites, so there the lease lives in the container's /tmp; an explicit directory wins.
func TestDir(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{}, "/var/lock"},
		{map[string]string{"INTELLIGENCE_RUNNER_IO": "/run/intelligence/sock"}, os.TempDir()},
		{map[string]string{"INTELLIGENCE_TEST_CAPACITY_DIR": "/srv/lock"}, "/srv/lock"},
		{map[string]string{"INTELLIGENCE_TEST_CAPACITY_DIR": "/srv/lock", "INTELLIGENCE_RUNNER_IO": "/run/intelligence/sock"}, "/srv/lock"},
	} {
		if got := Dir(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("Dir(%v) = %q, want %q", c.env, got, c.want)
		}
	}
}
