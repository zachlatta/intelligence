package sshaccess

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// EnvSSHURL is where `intelligence ssh` asks for sessions: the run container's relay's /ssh
// route (http://127.0.0.1:<port>/ssh), set for every agent of a V2 run.
const EnvSSHURL = "INTELLIGENCE_SSH_URL"

// targetNameRE is an SSH target's name (ssh_targets.name's check).
var targetNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidTargetName is whether name is an SSH target's name: lower-case letters, digits, '.', '_'
// and '-', at most 63, starting with a letter or digit.
func ValidTargetName(name string) bool { return targetNameRE.MatchString(name) }

const cliUsage = `usage: intelligence ssh <target> -- <command> [args...]
       intelligence ssh <target> '<shell command>'

Runs one command on an SSH target the run's owner granted this run, through the gateway: the
container holds no key and reaches no target itself. stdin goes to the command; its stdout,
stderr and exit status come back. No pty, no forwarding, no interactive shell. The session ends
when the command exits, or when the grant ends or is revoked, which also ends the command on the
target. Only inside a V2 run's container.
`

// CLI is `intelligence ssh`. It exits with the remote command's status, 255 when the session ended
// otherwise (the reason on stderr), and 2 for a usage error.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, _ = io.WriteString(stdout, cliUsage)
		return 0
	}
	if len(args) < 2 || !ValidTargetName(args[0]) {
		_, _ = io.WriteString(stderr, cliUsage)
		return 2
	}
	target, rest := args[0], args[1:]
	dashed := rest[0] == "--"
	if dashed {
		rest = rest[1:]
	}
	var command string
	switch {
	case len(rest) == 0:
		_, _ = io.WriteString(stderr, cliUsage)
		return 2
	case len(rest) == 1 && !dashed:
		command = rest[0]
	default:
		command = QuoteArgs(rest)
	}
	base := strings.TrimRight(getenv(EnvSSHURL), "/")
	if base == "" {
		_, _ = fmt.Fprintf(stderr, "intelligence ssh: %s is not set: SSH sessions are brokered for V2 run containers only (a V1 run's agents use the host's own ssh)\n", EnvSSHURL)
		return 2
	}
	end, err := Exec(ctx, base+"/"+target, command, stdin, stdout, stderr)
	if err != nil {
		var refusal *Error
		if errors.As(err, &refusal) {
			_, _ = fmt.Fprintf(stderr, "intelligence ssh: %s: refused: %s\n", target, refusal.Error())
		} else {
			_, _ = fmt.Fprintf(stderr, "intelligence ssh: %s: %v\n", target, err)
		}
		return 255
	}
	if end.Ended == EndExit {
		return end.ExitStatus
	}
	msg := end.Message
	if msg == "" {
		msg = "the session ended (" + end.Ended + ")"
	}
	_, _ = fmt.Fprintf(stderr, "intelligence ssh: %s: %s\n", target, msg)
	return 255
}
