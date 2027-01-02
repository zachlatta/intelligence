package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/runner"
)

const shellUsage = `usage: intelligence shell --local [--repo <owner>/<repo>] [--secret <name>]...

Opens a shell in a new, idle V2 container on this host, and removes the container when the shell ends.
Claude Code, Codex and Antigravity are ready in it, through the gateway, with the image's tools and git.
No login or key is in the container.

Read-only PDW and proxy secrets need your yes for each shell, unless they are granted to the account or
the repository with no approval. The shell opens at once and says what waits. You approve or deny it on
the Shells page (/shells) of Intelligence, signed in. A yes is for that shell alone and ends with it. A
no stands until you open another. PDW is asked for in every shell, when the account has it.

  --repo   check this GitHub repository out and start in it: <owner>/<repo>, its URL, or its name alone
           when this account's hosts report only one with it. Without it the shell starts in an empty home.

  --secret ask for this proxy secret of the account (/proxy-secrets), by its name, as the shell opens;
           repeatable. Using one asks for it too. Call it at $INTELLIGENCE_SECRETS_URL/<name>/<path>,
           with each / in the name as %2F. Its value never enters the container.

Everything in the container goes when the shell ends, commits that nobody pushed included, and a shell
cannot push. Input that is not a terminal is run as a script: echo 'make test' | intelligence shell --local --repo <owner>/<repo>
It exits with the shell's own status.
`

// shellHost opens a shell on this host (runner.Manager.Shell); tests replace it.
type shellHost func(ctx context.Context, spec runner.ShellSpec) (int, error)

// runShell is `intelligence shell`. It returns the exit code.
func runShell(ctx context.Context, args []string, getenv func(string) string, stdin, stdout, stderr *os.File, open shellHost) int {
	if open == nil {
		if len(args) == 0 || args[0] != "--local" {
			return remoteShell(ctx, args, getenv, stdin, stdout, stderr)
		}
		args = args[1:]
	}
	fs := flag.NewFlagSet("shell", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	repo := fs.String("repo", "", "")
	var secrets []string
	fs.Func("secret", "", func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("want a secret's name")
		}
		secrets = append(secrets, strings.TrimSpace(v))
		return nil
	})
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, _ = fmt.Fprint(stdout, shellUsage)
		return 0
	case err == nil && fs.NArg() > 0:
		err = fmt.Errorf("unexpected argument %q", fs.Arg(0))
	case err == nil && strings.TrimSpace(*repo) == "" && repoGiven(fs):
		err = errors.New("--repo is empty")
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "intelligence shell: %v\n\n%s", err, shellUsage)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "intelligence shell: %v\n", err)
		return 1
	}
	if getenv(runner.EnvAgentSock) != "" {
		return fail(errors.New("this is already a V2 container: open shells from the host itself"))
	}
	if open == nil {
		if open, err = shellManager(getenv); err != nil {
			return fail(err)
		}
	}

	in, inTTY := termios(stdin)
	_, outTTY := termios(stdout)
	spec := runner.ShellSpec{Repo: *repo, Secrets: secrets, TTY: inTTY && outTTY, Stdin: stdin, Stdout: stdout, Stderr: stderr}
	for _, k := range []string{"TERM", "COLORTERM"} {
		if v := getenv(k); v != "" && spec.TTY {
			spec.Env = append(spec.Env, k+"="+v)
		}
	}
	// A terminal that closes, or a reader of the output that goes away, ends the shell, never the cleanup.
	pipes := make(chan os.Signal, 1)
	signal.Notify(pipes, syscall.SIGPIPE)
	defer signal.Stop(pipes)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	// Apart from main's own context, which an interrupt ends without saying which it was.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	go func() {
		select {
		case s := <-sigs:
			cancel(caughtSignal{s.(syscall.Signal)})
		case <-ctx.Done():
		}
	}()
	if spec.TTY {
		_, _ = fmt.Fprintln(stderr, "Opening a shell in a new container. Everything in it goes when you exit.")
	}
	code, err := open(ctx, spec)
	if inTTY {
		// The client that had it in raw mode may have been killed.
		_ = unix.IoctlSetTermios(int(stdin.Fd()), setTermios, in)
	}
	var caught caughtSignal
	if errors.As(context.Cause(ctx), &caught) {
		code = 128 + int(caught.Signal)
		if errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "cleaning up") {
			return code // cut off as asked, with nothing left
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "intelligence shell: %v\n", err)
		if code <= 0 {
			code = 1
		}
	}
	return code
}

type caughtSignal struct{ syscall.Signal }

func (c caughtSignal) Error() string { return "caught " + c.String() }

func repoGiven(fs *flag.FlagSet) bool {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "repo" })
	return given
}

// termios is f's terminal settings, and whether it is a terminal.
func termios(f *os.File) (*unix.Termios, bool) {
	t, err := unix.IoctlGetTermios(int(f.Fd()), getTermios)
	return t, err == nil
}

// runnerEnvFiles are where a host's HOST_RUNNER_ settings may be, in ~/.config/intelligence: the host
// client's own settings, and a file for them alone, which wins. Its service reads them; a terminal has not.
var runnerEnvFiles = []string{"host.env", "runner.env"}

// withRunnerEnv is getenv with what it lacks read from home's runnerEnvFiles.
func withRunnerEnv(getenv func(string) string, home string) func(string) string {
	file := map[string]string{}
	for _, name := range runnerEnvFiles {
		b, err := os.ReadFile(filepath.Join(home, ".config", "intelligence", name))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(k, "#") {
				file[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}
	return func(k string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return file[k]
	}
}

// shellManager opens shells with this host's run container settings and key.
func shellManager(getenv func(string) string) (shellHost, error) {
	env := withDevboxNames(withRunnerEnv(getenv, getenv("HOME")))
	r, err := hostRunnerConfig(env, os.Executable)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("this host runs no V2 containers (HOST_RUNNER is not on: see docs/configuration-and-deploy.md)")
	}
	server, key, err := cli.HostConfig(getenv)
	if err != nil {
		return nil, err
	}
	cfg := r.managerConfig()
	cfg.Server, cfg.Key = server, func() (string, error) { return key, nil }
	cfg.SavedCopies, cfg.SavedSetups = false, false // the host client's, which alone looks after them
	return func(ctx context.Context, spec runner.ShellSpec) (int, error) {
		m, err := runner.NewManager(cfg)
		if err != nil {
			return -1, err
		}
		defer m.Close()
		return m.Shell(ctx, spec)
	}, nil
}
