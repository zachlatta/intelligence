// Package sandbox is what is left of the per-session Docker sandboxes: the `intelligence sandbox
// exec` provider wrapper, which hosts set up with `setup-paseo` still name as a Paseo provider's
// command and which now runs the provider CLI directly, and the cleanup of the sandbox containers
// and state those sessions left on a host.
package sandbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// CLI implements `intelligence sandbox <subcommand>`.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stderr, `usage: intelligence sandbox <command> [args]

commands:
  exec -- <binary> [args...]    Paseo provider-command wrapper: runs the provider CLI on the host
  cleanup                       removes the Docker sandbox containers and state old sessions left`)
		return 0
	}
	switch args[0] {
	case "exec":
		return cliExec(args[1:], stderr)
	case "cleanup":
		n, err := Cleanup(ctx, OSRun, getenv("HOME"))
		if err != nil {
			fmt.Fprintf(stderr, "sandbox cleanup: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "removed %d sandbox container(s)\n", n)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown sandbox command %q\n", args[0])
		return 2
	}
}

// cliExec runs the provider CLI in place of this process, with its broker login's credentials
// ready (PrepareCredentials).
func cliExec(args []string, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence sandbox exec -- <binary> [args...]")
		return 2
	}
	env, args, notes, err := execPlan(os.Environ(), args, time.Now(), DialRelay, LeaseWait)
	for _, n := range notes {
		fmt.Fprintf(stderr, "sandbox exec: %s\n", n)
	}
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: %v\n", err)
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence sandbox exec -- <binary> [args...]")
		return 2
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: %v\n", err)
		return 127
	}
	err = syscall.Exec(path, args, env)
	fmt.Fprintf(stderr, "sandbox exec: %s: %v\n", path, err)
	return 126
}

// execPlan is the env and args the provider CLI runs with. An agent bound to a broker login waits
// out the boot race for its lease (failing loudly if it never comes) and loses anything that would
// run it on another credential (PrepareCredentials); an agent in a workflow run's workspace is
// pointed at the gateway relay when the host client's note says so (RouteRunAgent). notes are
// what the wrapper reports on stderr without failing: a note it could not read, or why a run's
// agent starts on the host's own login.
func execPlan(env, args []string, now time.Time, dial func(string) error, leaseWait time.Duration) (outEnv, outArgs, notes []string, err error) {
	env, err = PrepareCredentials(env, leaseWait)
	if err != nil {
		return nil, nil, nil, err
	}
	home := envValue(env, "HOME")
	if home == "" {
		return env, args, nil, nil
	}
	ra, rerr := ReadRunAgents(RunAgentsPath(home))
	if rerr != nil {
		return env, args, []string{fmt.Sprintf("run-agents note: %v; starting on this host's own login", rerr)}, nil
	}
	env, args, note := RouteRunAgent(env, args, ra, now, dial)
	if note != "" {
		notes = append(notes, note)
	}
	return env, args, notes, nil
}
