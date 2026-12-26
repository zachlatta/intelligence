package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// SecretCLIUsage is `intelligence secret`'s help.
const SecretCLIUsage = `usage: intelligence secret <get|env|dir> ...

Agents on a workflow run's host fetch the secrets Zach stored for the run, with the host's key:

  env --run <id> VAR=<name> [VAR=<name>]... -- <command> [args]...
                                            run command with each value in its environment (preferred)
  get --run <id> --to-file <file> <name>    write the value to a new 0600 file, replacing any file
                                            there whole (never through a symlink or a hard link)
  get --run <id> <name>                     print the value to a pipe (refused when stdout is a terminal);
                                            not for agents: an agent's shell output is its transcript
  dir                                       print the run container's private secret directory

In a V2 run container, <file> is a file name: the file goes in the run's private secret directory
(` + "`intelligence secret dir`" + `, $INTELLIGENCE_SECRET_DIR): 0700, in memory, outside the checkout, HOME
and the io directory, and gone when the container ends (a restart included: fetch it again). Any
other place is refused before the secret is fetched. On a V1 host <file> is a path: keep it out of
any checkout, and delete it when done.

<name> is the secret's name as asked (case-insensitive) or its id. Each fetch is recorded on the
run (who, when, which), never the value. Never print, log or paste a value. A command or file you
give a value to can copy it: give it only to the command that needs it.
`

var envVarRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// StdoutIsTerminal reports whether w is a terminal (a character device).
func StdoutIsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// SecretCLI is `intelligence secret`. isTerminal says whether stdout is a terminal.
func SecretCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client, isTerminal func(io.Writer) bool) int {
	return SecretCLIWith(ctx, SecretCLIOptions{}, args, getenv, stdin, stdout, stderr, client, isTerminal)
}

// SecretCLIWith is SecretCLI with test hooks (SecretCLIOptions): tests stand in a directory for the
// container's tmpfs, which statfs would reject.
func SecretCLIWith(ctx context.Context, opts SecretCLIOptions, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client, isTerminal func(io.Writer) bool) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, SecretCLIUsage)
		return 2
	}
	if len(args) == 0 || (args[0] != "get" && args[0] != "env" && args[0] != "dir") {
		return usage(errors.New("want get, env or dir"))
	}
	sub := args[0]
	if sub == "dir" {
		if len(args) > 1 {
			return usage(errors.New("dir takes no arguments"))
		}
		if !inRunContainer(getenv) {
			fmt.Fprintln(stderr, "there is a private secret directory only in a V2 run container; on this host, give --to-file a path outside any checkout, or use `intelligence secret env`")
			return 1
		}
		dir, err := privateSecretDir(getenv, opts)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, dir)
		return 0
	}
	fs := flag.NewFlagSet("secret "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := fs.String("run", "", "")
	toFile := fs.String("to-file", "", "")
	rest := args[1:]
	var command []string
	if sub == "env" {
		for i, a := range rest {
			if a == "--" {
				command = rest[i+1:]
				rest = rest[:i]
				break
			}
		}
	}
	// flags and positionals in any order, as `intelligence workflow` takes them
	var pos []string
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		rest = fs.Args()
		if len(rest) > 0 {
			pos = append(pos, rest[0])
			rest = rest[1:]
		}
	}
	if *run == "" {
		return usage(errors.New("--run is required"))
	}
	if own := strings.TrimSpace(getenv(runner.EnvRunID)); inRunContainer(getenv) && own != "" && *run != own {
		fmt.Fprintf(stderr, "this container is run %s's: its agents fetch only that run's secrets, not run %s's\n", own, *run)
		return 1
	}
	fetch := func(name string) (string, error) {
		return fetchSecret(ctx, getenv, client, *run, name)
	}
	switch sub {
	case "get":
		if len(pos) != 1 {
			return usage(errors.New("get takes one secret name (quote a name with spaces)"))
		}
		if *toFile == "" && isTerminal(stdout) {
			fmt.Fprintln(stderr, "refusing to print a secret to a terminal: pipe it into the command that needs it, or use --to-file <path> or `intelligence secret env`")
			return 1
		}
		target := ""
		if *toFile != "" {
			var err error
			if target, err = secretFileTarget(getenv, opts, *toFile); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if fi, err := os.Lstat(target); err == nil && !fi.Mode().IsRegular() {
				fmt.Fprintln(stderr, notRegular(target))
				return 1
			}
		}
		v, err := fetch(pos[0])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if target == "" {
			_, err = io.WriteString(stdout, v)
		} else {
			err = writeSecretFile(target, v)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if target != "" {
			fmt.Fprintf(stderr, "wrote %s (0600)\n", target)
		}
		return 0
	default: // env
		if *toFile != "" {
			return usage(errors.New("env takes no --to-file"))
		}
		if len(command) == 0 {
			return usage(errors.New("env needs -- <command>"))
		}
		if len(pos) == 0 {
			return usage(errors.New("env needs at least one VAR=<name>"))
		}
		env := os.Environ()
		for _, b := range pos {
			k, name, ok := strings.Cut(b, "=")
			if !ok || !envVarRe.MatchString(k) || strings.TrimSpace(name) == "" {
				return usage(fmt.Errorf("%q is not VAR=<secret name>", b))
			}
			v, err := fetch(name)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			env = append(env, k+"="+v)
		}
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, stdin, stdout, stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return exit.ExitCode()
			}
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
}

// fetchSecret asks the server for one secret of run, with this host's key.
func fetchSecret(ctx context.Context, getenv func(string) string, client *http.Client, run, name string) (string, error) {
	server, key, err := hostConfig(getenv)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{"name": name})
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/workflow-runs/"+run+"/secrets/fetch", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	if agent := strings.TrimSpace(getenv("PASEO_AGENT_ID")); agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	resp, err := HostClient(getenv, client).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Message string `json:"message"`
		Value   string `json:"value"`
	}
	_ = json.Unmarshal(b, &out)
	if resp.StatusCode/100 != 2 {
		if out.Message == "" {
			out.Message = resp.Status
		}
		return "", fmt.Errorf("%s (%s)", out.Message, resp.Status)
	}
	return out.Value, nil
}
