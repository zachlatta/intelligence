package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// A container bot's routine gate (docs/bots.md, V2 container turns: Its gates): one command, run with
// sh -c in /work/bot of a fenced container of its own, with no Paseo daemon and no agent. Its container,
// credential, network and directory are all gone when RunBotGate returns. Its credential opens
// read-only SQL, through the agent socket, and PDW, through the gateway, and nothing else.

// EnvBotGateID is the gate's id (its bot_gate_run command's) in its container, by which `intelligence
// sql` finds its route.
const EnvBotGateID = "INTELLIGENCE_BOT_GATE_ID"

const (
	botGateName       = "gate.json" // in the gate's directory: its id, for Resume to clear away what a dead host client left
	botGateTTL        = 2 * time.Minute
	botGateStartLimit = 45 * time.Second // from its credential to its command's start: the credential is short-lived
	botGateCPUs       = 1
	botGateMemoryMB   = 1024
	botGatePids       = 512
)

// GateEngine is an Engine that can run a gate's command: its two streams apart, as they come.
type GateEngine interface {
	Engine
	// ExecStreams runs argv in container as user, from dir, until ctx ends; an exit status is a
	// result, not an error.
	ExecStreams(ctx context.Context, container, user, dir string, argv []string, stdout, stderr io.Writer) (int, error)
	// EnsureImage pulls image unless the host has it.
	EnsureImage(ctx context.Context, image string) error
}

var _ GateEngine = Docker{}

// ExecStreams is `docker exec` with stdout and stderr apart. Ended by ctx, what it ran goes on until
// its container is removed.
func (d Docker) ExecStreams(ctx context.Context, container, user, dir string, argv []string, stdout, stderr io.Writer) (int, error) {
	name := d.Command
	if name == "" {
		name = "docker"
	}
	args := append([]string{"exec", "--user", user, "--workdir", dir, container}, argv...)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

func (d Docker) EnsureImage(ctx context.Context, image string) error {
	if d.HasImage(ctx, image) {
		return nil
	}
	_, err := d.cmd(ctx, "pull", "--quiet", image)
	return err
}

// BotGate comes from the server that asked for it. The host adds no access of its own to it.
type BotGate struct {
	ID      string // its bot_gate_run command's
	BotID   string
	Image   string // image@sha256:<digest>
	Command string
	Routes  []string      // the gateway token's: pdw or none
	TTL     time.Duration // the container's life at most, and that of what it holds; default and most 2 minutes
	Limit   time.Duration // the command's own time
	// Files writes the bot's files into dir, the container's /work/bot.
	Files          func(dir string) error
	Stdout, Stderr io.Writer
}

// BotGateExit is how a gate's command ended: Err is why it could not run, TimedOut that it was cut at
// its limit.
type BotGateExit struct {
	Code     int
	TimedOut bool
	Took     time.Duration
	Err      error
}

func (g BotGate) validate() error {
	switch {
	case !runIDRE.MatchString(g.ID) || !runIDRE.MatchString(g.BotID):
		return errors.New("a bot's gate needs its id and its bot's")
	case !imageRE.MatchString(g.Image):
		return errors.New("a gate container's image must be pinned by digest (image@sha256:...)")
	case strings.TrimSpace(g.Command) == "" || g.Limit <= 0:
		return errors.New("a bot's gate needs a command and a time limit")
	case len(g.Routes) > 0 && !slices.Equal(g.Routes, []string{"pdw"}):
		return errors.New("a bot's gate reaches no gateway route but pdw")
	}
	return nil
}

// RunBotGate runs g in a container of its own, which is removed, its credential revoked, before it
// returns, however it ends. An error is a gate that did not run, or whose container is still there.
func (m *Manager) RunBotGate(ctx context.Context, g BotGate) (out BotGateExit, err error) {
	if err := g.validate(); err != nil {
		return out, err
	}
	eng, ok := m.cfg.Engine.(GateEngine)
	if !ok {
		return out, errors.New("this host's container engine runs no gates")
	}
	if g.TTL <= 0 || g.TTL > botGateTTL {
		g.TTL = botGateTTL
	}
	name, err := ContainerName(g.ID, 0)
	if err != nil {
		return out, err
	}
	dir, err := m.runDir(g.ID)
	if err != nil {
		return out, err
	}
	ioDir, botDir := filepath.Join(dir, "io"), filepath.Join(dir, "work", "bot")
	if len(filepath.Join(ioDir, AgentSockName)) > 107 {
		return out, fmt.Errorf("the gate's socket path under %s is too long for a Unix socket: set a shorter HOST_RUNNER_STATE_DIR", m.cfg.StateDir)
	}
	// Before its credential, which would run out during a pull.
	if err := eng.EnsureImage(ctx, g.Image); err != nil {
		return out, fmt.Errorf("the gate's image: %w", err)
	}
	r := &run{dir: dir, st: state{RunID: g.ID, Container: name, Image: g.Image, BotID: g.BotID, Gate: true}}
	defer func() {
		if cerr := m.dropBotGate(ctx, r); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	for _, d := range []string{ioDir, botDir, filepath.Join(dir, "work", "home")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return out, err
		}
	}
	note, _ := json.Marshal(map[string]string{"gate_id": g.ID})
	if err := writeFileAtomic(filepath.Join(dir, botGateName), note, 0o600); err != nil {
		return out, err
	}
	if g.Files != nil {
		if err := g.Files(botDir); err != nil {
			return out, fmt.Errorf("the gate's files: %w", err)
		}
	}
	if err := m.startBotGate(ctx, r, g); err != nil {
		return out, err
	}
	cctx, cancel := context.WithTimeout(ctx, g.Limit)
	defer cancel()
	began := time.Now()
	out.Code, out.Err = eng.ExecStreams(cctx, name, m.cfg.User, BotWorkDir, []string{RunnerBinary, "runner", "bot-gate", "run", g.Command}, g.Stdout, g.Stderr)
	out.Took = time.Since(began)
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	out.TimedOut = cctx.Err() != nil
	return out, nil
}

// startBotGate gives r its credential, network, gateway token and agent socket, and starts its container.
func (m *Manager) startBotGate(ctx context.Context, r *run, g BotGate) error {
	ctx, cancel := context.WithTimeout(ctx, botGateStartLimit)
	defer cancel()
	if _, err := m.cfg.Network.Create(ctx, g.ID, m.cfg.Policy); err != nil {
		return fmt.Errorf("the gate's network: %w", err)
	}
	root, err := m.api.mintRoot(ctx, "/api/v2/bot-gates/"+g.ID, r.st.Container, 0, g.Image)
	if err != nil {
		return fmt.Errorf("the gate's credential: %w", err)
	}
	r.setRoot(root)
	env := map[string]string{
		EnvIO: IODir, EnvWork: WorkDir, "HOME": filepath.Join(WorkDir, "home"),
		EnvAgentSock: filepath.Join(IODir, AgentSockName),
		EnvBotID:     g.BotID, EnvBotGateID: g.ID, EnvBotDir: BotWorkDir,
	}
	if len(g.Routes) > 0 {
		tok, err := m.api.deriveRoutes(ctx, root.Token, r.st.Container, g.Routes, g.TTL)
		if err != nil {
			return fmt.Errorf("the gate's gateway token: %w", err)
		}
		b, err := json.Marshal(tok)
		if err == nil {
			err = writeFileAtomic(filepath.Join(r.dir, "io", GatewayName), b, 0o600)
		}
		if err != nil {
			return err
		}
		env[EnvPDW], env["INTELLIGENCE_GATEWAY_URL"] = "on", m.cfg.GatewayURL
	}
	if err := m.serveAgentSock(r); err != nil {
		return err
	}
	cs, err := m.containerSpec(r, env, g.TTL, botGateCPUs, botGateMemoryMB, botGatePids)
	if err != nil {
		return err
	}
	cs.Cmd = []string{"runner", "bot-gate", "wait", strconv.Itoa(int(g.TTL / time.Second))}
	if err := m.cfg.Engine.Run(ctx, cs); err != nil {
		return fmt.Errorf("the gate's container: %w", err)
	}
	return nil
}

// dropBotGate removes all there is of a gate, with ctx ended too. Only a container it cannot remove
// is an error: the server ends the credential with the command, and within two minutes in any case,
// and what else is left goes at the host client's next start (Resume).
func (m *Manager) dropBotGate(ctx context.Context, r *run) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if r.sock != nil {
		_ = r.sock.Close()
	}
	var err error
	for try := range 3 {
		if try > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if err = m.cfg.Engine.RemoveRun(ctx, r.st.RunID); err == nil {
			break
		}
	}
	if root := r.currentRoot(); root != "" {
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		rerr := m.api.revoke(rctx, root, r.st.Container, "container_exit")
		rcancel()
		var ae *APIError
		if rerr != nil && (!errors.As(rerr, &ae) || ae.Status != http.StatusUnauthorized) { // 401: it has ended already
			m.cfg.Logf("runner: gate %s: revoking its credential: %v", r.st.RunID, rerr)
		}
	}
	if err != nil {
		return fmt.Errorf("removing the gate's container: %w", err)
	}
	if err := m.cfg.Network.Remove(ctx, r.st.RunID); err != nil {
		m.cfg.Logf("runner: gate %s: removing its network: %v", r.st.RunID, err)
		return nil
	}
	if err := removeRunDir(r.dir); err != nil {
		m.cfg.Logf("runner: gate %s: removing its directory: %v", r.st.RunID, err)
	}
	return nil
}

// leftBotGate is the id of the gate whose directory dir is, "" for none.
func leftBotGate(dir string) string {
	var note struct {
		GateID string `json:"gate_id"`
	}
	b, err := os.ReadFile(filepath.Join(dir, botGateName))
	if err != nil || json.Unmarshal(b, &note) != nil || !runIDRE.MatchString(note.GateID) {
		return ""
	}
	if n, err := netfw.NamesFor(note.GateID); err != nil || n.Short != filepath.Base(dir) {
		return ""
	}
	return note.GateID
}

// mainBotGate is `intelligence runner bot-gate`, in a gate's container: wait <seconds> is its main
// process, which ends the container by itself should its host never do so, and run <command> the gate.
func mainBotGate(ctx context.Context, args []string, getenv func(string) string, environ []string, stdout, stderr io.Writer) int {
	usage := func() int {
		_, _ = fmt.Fprintln(stderr, "usage: intelligence runner bot-gate wait SECONDS | run COMMAND")
		return 2
	}
	if len(args) != 2 {
		return usage()
	}
	switch args[0] {
	case "wait":
		n, err := strconv.Atoi(args[1])
		if err != nil || n <= 0 {
			return usage()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(n) * time.Second):
		}
		return 0
	case "run":
		if environ == nil {
			environ = os.Environ()
		}
		for _, k := range []string{"HOME", EnvIO, EnvWork, EnvAgentSock, EnvBotID, EnvBotGateID, EnvBotDir, "INTELLIGENCE_GATEWAY_URL"} {
			if v := getenv(k); v != "" {
				environ = withEnv(environ, k+"="+v)
			}
		}
		c := Config{IO: getenv(EnvIO), Work: getenv(EnvWork), PDW: getenv(EnvPDW) == "on", Environ: environ}
		return c.runBotGate(ctx, args[1], getenv(EnvBotDir), stdout, stderr)
	}
	return usage()
}

func (c *Config) runBotGate(ctx context.Context, command, dir string, stdout, stderr io.Writer) int {
	addr, stop, err := c.serveRelay()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "intelligence runner bot-gate: "+Redact(err.Error()))
		return 1
	}
	defer stop()
	c.relay = addr
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, c.gateEnv(), stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	}
	_, _ = fmt.Fprintln(stderr, "intelligence runner bot-gate: "+Redact(err.Error()))
	return 1
}

// gateEnv is the environment of a gate's command: the container's, with its pdw at the relay and none
// of the gateway's own settings.
func (c *Config) gateEnv() []string {
	var env []string
	for _, kv := range c.environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(k, "PDW_") && k != "INTELLIGENCE_GATEWAY_URL" && k != EnvPDW {
			env = append(env, kv)
		}
	}
	if c.relay == "" || !c.PDW {
		return env
	}
	noProxy := loopbackNoProxy(envOf(env, "NO_PROXY"))
	return withEnv(env, append(c.pdwEnv(), "NO_PROXY="+noProxy, "no_proxy="+noProxy)...)
}
