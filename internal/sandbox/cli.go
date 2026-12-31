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
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/botguard"
	"github.com/zachlatta/intelligence/internal/promptcache"
)

// CLI implements `intelligence sandbox <subcommand>`.
// client is the host's client gateway (ClientRoute) and leased its LeasedRun, each nil for none.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client ClientRoute, leased LeasedRun) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stderr, `usage: intelligence sandbox <command> [args]

commands:
  exec -- <binary> [args...]    Paseo provider-command wrapper: runs the provider CLI on the host
  cleanup                       removes the Docker sandbox containers and state old sessions left`)
		return 0
	}
	switch args[0] {
	case "exec":
		return cliExec(args[1:], stderr, client, leased)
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

// LeasedRun runs a CLI that cannot follow its leased login's token by itself (agylease.Run) and
// returns its exit code. ran is false for any other, which cliExec starts as usual; note says why one
// that should have been run was not.
type LeasedRun func(env, args []string) (code int, note string, ran bool)

// cliExec runs the provider CLI in place of this process, with its broker login's credentials
// ready (PrepareCredentials), pointed at the gateway when the host routes it (execPlan). A CLI
// leased takes runs under this process instead.
func cliExec(args []string, stderr io.Writer, client ClientRoute, leased LeasedRun) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence sandbox exec -- <binary> [args...]")
		return 2
	}
	env, args, notes, err := execPlan(os.Environ(), args, time.Now(), DialRelay, LeaseWait, client)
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
	if exe, err := os.Executable(); err == nil {
		args = guardCodex(env, args, exe)
	}
	if leased != nil {
		code, note, ran := leased(env, args)
		if ran {
			return code
		}
		if note != "" {
			fmt.Fprintf(stderr, "sandbox exec: %s\n", note)
		}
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

// guardCodex is args with the reminder on outside changes (internal/botguard), for the Codex of a bot's own turn. The other
// programs read theirs from the bot's folder (hostclient, installBotGuard).
func guardCodex(env, args []string, exe string) []string {
	if envValue(env, botguard.TurnEnv) == "" || filepath.Base(args[0]) != "codex" {
		return args
	}
	return botguard.CodexArgs(args, exe)
}

// execPlan is the env and args the provider CLI runs with. An agent bound to a broker login waits
// out the boot race for its lease (failing loudly if it never comes) and loses anything that would
// run it on another credential (PrepareCredentials). An agent in a workflow run's workspace whose
// provider the host's gateway token allows is pointed at the gateway relay when the host client's
// note says so (RouteRunAgent). Every other agent (Zach's own, a schedule's, a run's agy, or a
// run's agent whose relay is gone) goes through the host's client gateway when it is set up
// (client), Claude with the short prompt cache when it works in one burst (burstAgent), a bot's agy
// with its model calls on the relay (routeBotAgy); one it declines keeps what the relay gave it, or
// the host's own login. notes are what the wrapper reports on stderr without failing: a note it
// could not read, or why an agent starts on the host's own login.
func execPlan(env, args []string, now time.Time, dial func(string) error, leaseWait time.Duration, client ClientRoute) (outEnv, outArgs, notes []string, err error) {
	env, err = PrepareCredentials(env, leaseWait)
	if err != nil {
		return nil, nil, nil, err
	}
	var ra RunAgents
	if home := envValue(env, "HOME"); home != "" {
		var rerr error
		if ra, rerr = ReadRunAgents(RunAgentsPath(home)); rerr != nil {
			notes = append(notes, fmt.Sprintf("run-agents note: %v; starting on this host's own login", rerr))
		}
	}
	relayEnv, relayArgs, note, how := routeRunAgent(env, args, ra, now, dial)
	if how == relayProvider {
		return relayEnv, relayArgs, notes, nil
	}
	if client != nil && len(args) > 0 {
		cEnv := env
		if filepath.Base(args[0]) == "claude" && burstAgent(env, ra) {
			cEnv = promptcache.Default(env, promptcache.Short) // else the client gateway's own default
		}
		cEnv, cArgs, cNote, routed := client(cEnv, args)
		if routed {
			if bin := filepath.Base(args[0]); how == relayTunnel && (bin == "agy" || bin == "antigravity") && slices.Contains(ra.BotProviders, "antigravity") {
				if id := botRoute(env, ra); id != "" {
					cEnv = routeBotAgy(cEnv, ra.Relay, id)
				}
			}
			if cNote != "" {
				return cEnv, cArgs, []string{cNote}, nil
			}
			return cEnv, cArgs, nil, nil
		}
		if cNote != "" {
			notes = append(notes, cNote)
		}
	}
	if note != "" {
		notes = append(notes, note)
	}
	return relayEnv, relayArgs, notes, nil
}
