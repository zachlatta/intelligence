package sandbox

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// CLI implements `intelligence sandbox <subcommand>`.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stderr, `usage: intelligence sandbox <command> [args]

commands:
  exec -- <binary> [args...]    Paseo provider-command wrapper (runs in sandbox if cwd is sandboxed, else host)
  probe                         print Docker sandbox capability as JSON
  list                          list active sandboxes on this host
  setup-paseo [--provider P]    configure ~/.paseo/config.json to use intelligence sandbox exec`)
		return 0
	}
	var paseoCfg string
	if ph := getenv("HOST_PASEO_HOME"); ph != "" {
		paseoCfg = filepath.Join(ph, "config.json")
	}
	mgr := &Manager{
		StateDir:        getenv("HOST_SANDBOX_STATE_DIR"),
		PaseoConfigPath: paseoCfg,
		DefaultImage:    getenv("HOST_SANDBOX_IMAGE"),
		AuthProxyURL:    getenv("HOST_SANDBOX_ANTHROPIC_BASE_URL"),
	}
	switch args[0] {
	case "exec":
		return cliExec(ctx, mgr, args[1:], stdin, stdout, stderr)
	case "probe":
		capability := mgr.Probe(ctx)
		b, _ := json.MarshalIndent(capability, "", "  ")
		fmt.Fprintln(stdout, string(b))
		if !capability.Available {
			return 1
		}
		return 0
	case "list":
		list, err := mgr.List()
		if err != nil {
			fmt.Fprintf(stderr, "sandbox list: %v\n", err)
			return 1
		}
		if list == nil {
			list = []Meta{}
		}
		b, _ := json.MarshalIndent(list, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return 0
	case "setup-paseo":
		return cliSetupPaseo(args[1:], getenv, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown sandbox command %q\n", args[0])
		return 2
	}
}

func cliExec(ctx context.Context, mgr *Manager, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence sandbox exec -- <binary> [args...]")
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: getwd: %v\n", err)
		return 1
	}
	binary, binArgs := args[0], args[1:]
	// an agent bound to a broker login: wait out the boot race for its lease, fail loudly if it
	// never comes, and drop anything that would run it on another credential
	env, err := PrepareCredentials(os.Environ(), LeaseWait)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: %v\n", err)
		return 1
	}
	for _, k := range OverrideEnv {
		if envValue(env, k) == "" {
			_ = os.Unsetenv(k) // the host path runs with this process's environment
		}
	}
	// Fast path: when cwd is not in a sandbox, execve directly into the host binary with zero overhead.
	if _, ok, err := mgr.LookupByCwd(cwd); err == nil && !ok {
		if path, lerr := exec.LookPath(binary); lerr == nil {
			_ = syscall.Exec(path, append([]string{binary}, binArgs...), env)
		}
	}
	code, err := mgr.Exec(ctx, cwd, binary, binArgs, env, stdin, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox exec: %v\n", err)
	}
	return code
}

func cliSetupPaseo(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup-paseo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, _ := os.UserHomeDir()
	defaultCfg := filepath.Join(home, ".paseo", "config.json")
	if ph := getenv("HOST_PASEO_HOME"); ph != "" {
		defaultCfg = filepath.Join(ph, "config.json")
	}
	cfgPath := fs.String("config", defaultCfg, "path to Paseo config.json")
	provider := fs.String("provider", "claude", "Paseo provider id to wrap")
	bin := fs.String("bin", "intelligence", "intelligence binary path or name")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := SetupPaseoConfig(*cfgPath, *bin, *provider); err != nil {
		fmt.Fprintf(stderr, "sandbox setup-paseo: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Configured %s: agents.providers.%s.command = [%q, \"sandbox\", \"exec\", \"--\", %q]\n",
		*cfgPath, *provider, *bin, *provider)
	return 0
}
