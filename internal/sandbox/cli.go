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
	// an agent bound to a broker login: wait out the boot race for its lease, fail loudly if it
	// never comes, and drop anything that would run it on another credential
	env, err := PrepareCredentials(os.Environ(), LeaseWait)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: %v\n", err)
		return 1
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
