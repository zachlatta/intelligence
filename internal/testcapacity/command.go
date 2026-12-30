package testcapacity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `usage: testcapacity [--package] command [args...]
       testcapacity --status

Runs command under this host's test capacity: a full suite, one at a time on the host, or with
--package one package's tests, which need only one of the host-wide slots. A command that names
every package (./...) is a full suite either way. --status prints the full-suite line.`

const packageLimitEnv = "INTELLIGENCE_TEST_PACKAGE_MIB"

// Main is the testcapacity command. It returns the exit code: the command's own.
func Main(args []string, getenv func(string) string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Only the package launcher re-enters with a lease already in hand.
	if len(args) > 1 && args[0] == "--package-worker" && getenv("INTELLIGENCE_TEST_CAPACITY_HELD") == "1" {
		return packageWorker(ctx, args[1:], stderr)
	}
	dir := Dir(getenv)
	if len(args) == 1 && args[0] == "--status" {
		l, err := askServer(ctx)
		text, err := Status(dir, l, err)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stderr, text)
		return 0
	}
	single := len(args) > 0 && args[0] == "--package"
	if single {
		args = args[1:]
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	slots, err := Slots(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	single = single && !everyPackage(args)
	limit := int64(7 * 1024)
	if value := getenv(packageLimitEnv); single && value != "" {
		mib, err := strconv.ParseUint(value, 10, 63-20) // bytes must fit in int64
		if err != nil || mib == 0 {
			fmt.Fprintf(stderr, "%s must be a positive whole number of MiB\n", packageLimitEnv)
			return 2
		}
		limit = int64(mib)
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	hostname, _ := os.Hostname()
	asked := time.Now()
	lease, err := Acquire(ctx, Request{Dir: dir, Package: single, Slots: slots, Legacy: LegacyLock(getenv, hostname),
		WorkDir: realPath(wd), Command: commandWords(args), Landing: askServer, Out: stderr})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer lease.Close()
	started := time.Now()
	fmt.Fprintln(stderr, "test capacity acquired")
	// Last, so it stands under the tests' own result: a slow answer is often the line, not the tests.
	defer func() {
		fmt.Fprintf(stderr, "waited %s for test capacity, then ran for %s\n",
			started.Sub(asked).Round(100*time.Millisecond), time.Since(started).Round(100*time.Millisecond))
	}()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = lease.Files
	cmd.Env = append(os.Environ(), "INTELLIGENCE_TEST_CAPACITY_HELD=1")
	if getenv(limitedEnv) != "" {
		cmd.Env = append(cmd.Env, limitedEnv+"=")
		dir, err := goTempDir(goSetting(ctx, getenv, "GOTMPDIR"), os.TempDir(), diskDirs(getenv), inMemory)
		if err != nil {
			fmt.Fprintf(stderr, "Go's temporary files stay in memory: %v\n", err)
		} else if dir != "" {
			// Before the lease ends, so the next suite finds the room.
			defer removeGoTemp(dir, stderr)
			fmt.Fprintf(stderr, "%s is in memory: Go's temporary files go to %s\n", os.TempDir(), dir)
			cmd.Env = append(cmd.Env, "GOTMPDIR="+dir)
		}
	}
	if single {
		// Preserve filters (including go env -w settings) and give Go the
		// same parallelism through arbitrary scripts as through make.
		flags := goSetting(ctx, getenv, "GOFLAGS")
		cmd.Env = append(cmd.Env, "GOFLAGS="+strings.TrimSpace(flags+" -p=2"))
		return limitedPackage(ctx, cmd, limit, stderr)
	}
	_ = suitePriority(ctx)                                 // without it the suite only runs beside the rest
	cmd.Env = append(cmd.Env, "INTELLIGENCE_TEST_SUITE=1") // scripts/with-test-postgres: a database for all of it
	return run(ctx, cmd, stderr, nil)
}

func run(ctx context.Context, cmd *exec.Cmd, stderr io.Writer, killGroup func()) int {
	if ctx.Err() != nil {
		return 1
	}
	// The child inherits the lease too, so killing this wrapper does not admit another suite while
	// that child is still alive. No other suite is signaled.
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if killGroup == nil {
			err = <-done
		} else {
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				killGroup()
				err = <-done
			}
		}
	case err = <-done:
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	fmt.Fprintln(stderr, err)
	return 1
}

// everyPackage says whether args name every package under a directory (./...).
func everyPackage(args []string) bool {
	for _, a := range args {
		if a == "..." || strings.HasSuffix(a, "/...") {
			return true
		}
	}
	return false
}

// commandWords is args for the others in line: short, and without the settings before the command,
// which are nobody else's business.
func commandWords(args []string) string {
	for len(args) > 1 && (args[0] == "env" || strings.Contains(args[0], "=")) {
		args = args[1:]
	}
	words := strings.Join(args, " ")
	if r := []rune(words); len(r) > 80 {
		words = string(r[:77]) + "..."
	}
	return words
}
