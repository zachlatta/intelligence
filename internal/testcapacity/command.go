package testcapacity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

const usage = `usage: testcapacity [--package] command [args...]
       testcapacity --status

Runs command under this host's test capacity: a full suite, one at a time on the host, or with
--package one package's tests, which need only one of the two slots. A command that names every
package (./...) is a full suite either way. --status prints the full-suite line.`

// Main is the testcapacity command. It returns the exit code: the command's own.
func Main(args []string, getenv func(string) string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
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
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	hostname, _ := os.Hostname()
	lease, err := Acquire(ctx, Request{Dir: dir, Package: single && !everyPackage(args), Legacy: LegacyLock(getenv, hostname),
		WorkDir: realPath(wd), Command: commandWords(args), Landing: askServer, Out: stderr})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer lease.Close()
	fmt.Fprintln(stderr, "test capacity acquired")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = lease.Files
	cmd.Env = append(os.Environ(), "INTELLIGENCE_TEST_CAPACITY_HELD=1")
	// The child inherits the lease too, so killing this wrapper does not admit another suite while
	// that child is still alive. No other suite is signaled.
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		err = <-done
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
