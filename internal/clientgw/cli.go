package clientgw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const usage = `usage: intelligence client <command> [args]

Points this host's interactive Claude Code and Codex (and T3 Code's instances) at the Agent API
gateway with a client gateway token minted on the account page. Their own logins are never
changed: off, or with the gateway down, they start on this host's own login.

commands:
  install --token-file <path> --gateway https://<gateway>:<port> [--providers claude,codex]
                       install a client gateway token (0600; a replaced one is kept as .prev)
  exec -- <claude|codex> [args...]
                       run the CLI through the gateway (or on its own login, saying why)
  shim [--dir <dir>]   write claude-via-intelligence and codex-via-intelligence for T3 Code
  off                  send every client back to this host's own login (the rollback)
  on                   route clients through the gateway again
  status               the setup, the token's fingerprint and whether the gateway answers`

// CLI implements `intelligence client <command>`. probe checks the gateway (Probe in production).
func CLI(_ context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, probe func(string) error) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stderr, usage)
		return 0
	}
	home := getenv("HOME")
	if home == "" {
		fmt.Fprintln(stderr, "client: HOME is not set")
		return 1
	}
	switch args[0] {
	case "install":
		return cliInstall(args[1:], home, stdout, stderr)
	case "exec":
		return cliExec(args[1:], home, stderr, probe)
	case "shim":
		return cliShim(args[1:], home, getenv, stdout, stderr)
	case "on", "off":
		cfg, err := ReadConfig(ConfigPath(home))
		if err != nil {
			fmt.Fprintf(stderr, "client %s: %v\n", args[0], err)
			return 1
		}
		if cfg.GatewayURL == "" {
			fmt.Fprintln(stderr, "client: not set up; run `intelligence client install` first")
			return 1
		}
		cfg.Off = args[0] == "off"
		cfg.UpdatedAt = time.Now().UTC()
		if err := WriteConfig(ConfigPath(home), cfg); err != nil {
			fmt.Fprintf(stderr, "client %s: %v\n", args[0], err)
			return 1
		}
		if cfg.Off {
			fmt.Fprintln(stdout, "client gateway off: new Claude Code and Codex sessions start on this host's own login")
		} else {
			fmt.Fprintln(stdout, "client gateway on: new Claude Code and Codex sessions go through the gateway")
		}
		return 0
	case "status":
		return cliStatus(home, stdout, probe)
	default:
		fmt.Fprintf(stderr, "unknown client command %q\n%s\n", args[0], usage)
		return 2
	}
}

func cliInstall(args []string, home string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("client install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tokenFile := fs.String("token-file", "", "a file holding the igt_ client gateway token (never pass the token itself)")
	gateway := fs.String("gateway", "", "the gateway's HTTP port, https://<gateway>:<port>")
	providers := fs.String("providers", "claude,codex", "the CLIs to route, comma-separated (the token must allow each)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tokenFile == "" || *gateway == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: intelligence client install --token-file <path> --gateway https://<gateway>:<port> [--providers claude,codex]")
		return 2
	}
	gw, err := ParseGatewayURL(*gateway)
	if err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 2
	}
	var ps []string
	for p := range strings.SplitSeq(*providers, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !slices.Contains(Providers, p) {
			fmt.Fprintf(stderr, "client install: provider %q: want claude or codex\n", p)
			return 2
		}
		if !slices.Contains(ps, p) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		fmt.Fprintln(stderr, "client install: --providers names none")
		return 2
	}
	if err := InstallToken(*tokenFile, TokenPath(home)); err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 1
	}
	cfg, err := ReadConfig(ConfigPath(home))
	if err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 1
	}
	cfg.GatewayURL, cfg.Providers, cfg.UpdatedAt = gw, ps, time.Now().UTC()
	if err := WriteConfig(ConfigPath(home), cfg); err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 1
	}
	tok, _ := ReadToken(TokenPath(home))
	state := "on"
	if cfg.Off {
		state = "off (run `intelligence client on` to use it)"
	}
	fmt.Fprintf(stdout, "installed client gateway token %s for %s via %s; the client gateway is %s\n",
		Fingerprint(tok), strings.Join(ps, ", "), gw, state)
	return 0
}

func cliExec(args []string, home string, stderr io.Writer, probe func(string) error) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence client exec -- <claude|codex> [args...]")
		return 2
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "client exec: %v\n", err)
		return 127
	}
	cfg, cerr := ReadConfig(ConfigPath(home))
	if cerr != nil {
		fmt.Fprintf(stderr, "client exec: %v; starting on this host's own login\n", cerr)
	}
	tok := ""
	if cerr == nil && !cfg.Off && cfg.GatewayURL != "" {
		if t, err := ReadToken(TokenPath(home)); err == nil {
			tok = t
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "client exec: %v\n", err)
		}
	}
	env, args, note := Route(os.Environ(), args, cfg, tok, probe)
	if note != "" {
		fmt.Fprintf(stderr, "client exec: %s\n", note)
	}
	err = syscall.Exec(path, args, env)
	fmt.Fprintf(stderr, "client exec: %s: %v\n", path, err)
	return 126
}

func cliShim(args []string, home string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("client shim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", filepath.Join(home, ".local", "share", "intelligence", "client-shims"), "where to write the shims")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		fmt.Fprintf(stderr, "client shim: %v\n", err)
		return 1
	}
	clis := map[string]string{}
	for _, name := range Providers {
		p, err := lookPathOutside(name, getenv("PATH"), *dir)
		if err != nil {
			fmt.Fprintf(stderr, "client shim: %s not found on PATH; skipped\n", name)
			continue
		}
		clis[name] = p
	}
	if len(clis) == 0 {
		fmt.Fprintln(stderr, "client shim: neither claude nor codex is on PATH")
		return 1
	}
	paths, err := WriteShims(*dir, self, clis)
	if err != nil {
		fmt.Fprintf(stderr, "client shim: %v\n", err)
		return 1
	}
	for _, p := range paths {
		fmt.Fprintln(stdout, p)
	}
	return 0
}

// lookPathOutside finds name on path as an absolute path, skipping skip (the shims' own directory).
func lookPathOutside(name, path, skip string) (string, error) {
	for _, d := range filepath.SplitList(path) {
		if d == "" || !filepath.IsAbs(d) || filepath.Clean(d) == filepath.Clean(skip) {
			continue
		}
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}

func cliStatus(home string, stdout io.Writer, probe func(string) error) int {
	cfg, err := ReadConfig(ConfigPath(home))
	if err != nil {
		fmt.Fprintf(stdout, "config: %v\n", err)
		return 1
	}
	if cfg.GatewayURL == "" {
		fmt.Fprintln(stdout, "client gateway: not set up (Claude Code and Codex use this host's own login)")
		return 0
	}
	state := "on"
	if cfg.Off {
		state = "off (clients use this host's own login)"
	}
	fmt.Fprintf(stdout, "client gateway: %s\ngateway: %s\nproviders: %s\n", state, cfg.GatewayURL, strings.Join(cfg.Providers, ", "))
	for _, p := range []string{TokenPath(home), TokenPath(home) + ".prev"} {
		tok, err := ReadToken(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			fmt.Fprintf(stdout, "%s: none\n", p)
		case err != nil:
			fmt.Fprintf(stdout, "%s: %v\n", p, err)
		default:
			fmt.Fprintf(stdout, "%s: token fingerprint %s\n", p, Fingerprint(tok))
		}
	}
	if err := probe(cfg.GatewayURL); err != nil {
		fmt.Fprintf(stdout, "gateway health: %v\n", err)
	} else {
		fmt.Fprintln(stdout, "gateway health: ok")
	}
	return 0
}
