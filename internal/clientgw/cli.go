package clientgw

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const usage = `usage: intelligence client <command> [args]

Points this host's interactive Claude Code, Codex and Antigravity (agy), and T3 Code's
instances, at the Agent API gateway with a client gateway token minted on the account page.
Their own logins are never changed: off, or with the gateway down, they start on this host's own
login.

commands:
  install --token-file <path> --gateway https://<gateway>:<port> [--gateway-ca <cert>]
          [--providers claude,codex,antigravity] [--proxy <host>:<port>]
                       install a client gateway token (0600; a replaced one is kept as .prev)
                       and, for agy, the gateway CA's certificate
  exec -- <claude|codex|agy> [args...]
                       run the CLI through the gateway (or on its own login, saying why)
  shim [--dir <dir>]   write claude-, codex- and agy-via-intelligence (and named/agy) for T3 Code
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
			fmt.Fprintln(stdout, "client gateway off: new Claude Code, Codex and agy sessions start on this host's own login")
		} else {
			fmt.Fprintln(stdout, "client gateway on: new Claude Code, Codex and agy sessions go through the gateway")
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
	providers := fs.String("providers", strings.Join(Providers, ","), "the providers to route, comma-separated: claude, codex, antigravity (agy) (the token must allow each)")
	caFile := fs.String("gateway-ca", "", "the gateway CA's certificate (PEM, no key), which agy needs; kept from an earlier install when unset")
	proxy := fs.String("proxy", "", "the gateway's CONNECT port, <host>:<port> (default the gateway's host, port 3128)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *tokenFile == "" || *gateway == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: intelligence client install --token-file <path> --gateway https://<gateway>:<port> [--gateway-ca <cert>] [--providers claude,codex,antigravity] [--proxy <host>:<port>]")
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
		if p == "agy" {
			p = "antigravity"
		}
		if !slices.Contains(Providers, p) {
			fmt.Fprintf(stderr, "client install: provider %q: want claude, codex or antigravity\n", p)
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
	if *proxy != "" {
		if h, port, err := net.SplitHostPort(*proxy); err != nil || h == "" || port == "" {
			fmt.Fprintf(stderr, "client install: --proxy %q: want <host>:<port>\n", *proxy)
			return 2
		}
	}
	caSubject := ""
	if *caFile != "" {
		// checked before anything is written, so a refused CA leaves the setup as it was
		data, err := os.ReadFile(*caFile)
		if err == nil {
			_, err = checkCA(data)
		}
		if err != nil {
			fmt.Fprintf(stderr, "client install: --gateway-ca: %v\n", err)
			return 2
		}
	}
	if err := InstallToken(*tokenFile, TokenPath(home)); err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 1
	}
	if *caFile != "" {
		var err error
		if caSubject, err = InstallCA(*caFile, CAPath(home)); err != nil {
			fmt.Fprintf(stderr, "client install: --gateway-ca: %v\n", err)
			return 1
		}
	}
	cfg, err := ReadConfig(ConfigPath(home))
	if err != nil {
		fmt.Fprintf(stderr, "client install: %v\n", err)
		return 1
	}
	cfg.GatewayURL, cfg.Providers, cfg.UpdatedAt = gw, ps, time.Now().UTC()
	if caSubject != "" {
		cfg.GatewayCA = CAPath(home)
	}
	if *proxy != "" {
		cfg.Proxy = *proxy
	}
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
	if caSubject != "" {
		fmt.Fprintf(stdout, "installed gateway CA %q for agy\n", caSubject)
	} else if slices.Contains(ps, "antigravity") && cfg.GatewayCA == "" {
		fmt.Fprintln(stdout, "agy stays on this host's own login until a gateway CA is installed (--gateway-ca)")
	}
	return 0
}

func cliExec(args []string, home string, stderr io.Writer, probe func(string) error) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: intelligence client exec -- <claude|codex|agy> [args...]")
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
	env, routed, note, o := RouteWithOverlay(os.Environ(), args, cfg, tok, probe)
	if o != nil {
		if err := BuildOverlay(o, tok, time.Now()); err != nil {
			// what the switch off gives: the host's own login, the gateway's endpoint removed
			off := cfg
			off.Off = true
			env, routed, _, _ = RouteWithOverlay(os.Environ(), args, off, tok, probe)
			note = fmt.Sprintf("agy's overlay: %v: starting %s on this host's own login", err, filepath.Base(args[0]))
		}
		for _, n := range o.Notes {
			fmt.Fprintf(stderr, "client exec: %s\n", n)
		}
	}
	args = routed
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
	for _, name := range CLIs {
		p, err := lookPathOutside(name, getenv("PATH"), *dir)
		if err != nil {
			fmt.Fprintf(stderr, "client shim: %s not found on PATH; skipped\n", name)
			continue
		}
		clis[name] = p
	}
	if len(clis) == 0 {
		fmt.Fprintln(stderr, "client shim: none of claude, codex and agy is on PATH")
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
		fmt.Fprintln(stdout, "client gateway: not set up (Claude Code, Codex and agy use this host's own login)")
		return 0
	}
	state := "on"
	if cfg.Off {
		state = "off (clients use this host's own login)"
	}
	fmt.Fprintf(stdout, "client gateway: %s\ngateway: %s\nproviders: %s\n", state, cfg.GatewayURL, strings.Join(cfg.Providers, ", "))
	switch data, err := os.ReadFile(cfg.GatewayCA); {
	case cfg.GatewayCA == "":
		fmt.Fprintln(stdout, "gateway CA: none (agy uses this host's own login)")
	case err != nil:
		fmt.Fprintf(stdout, "gateway CA: %v\n", err)
	default:
		if subject, err := checkCA(data); err != nil {
			fmt.Fprintf(stdout, "gateway CA: %s: %v\n", cfg.GatewayCA, err)
		} else {
			fmt.Fprintf(stdout, "gateway CA: %s (%s)\n", cfg.GatewayCA, subject)
		}
	}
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
