package web

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The V2 rehearsal: one V2 run, and three more that end other ways, through the real runtime image
// on this host's Docker, with this checkout's runner in the containers, a real Paseo daemon in each
// and a throwaway bare repository as origin. Only the gateway is played, by a sidecar on each run's
// network (the test binary itself, TestV2RehearsalFakeGateway), which answers only tokens marked
// live and logs what reached it. Nothing here reaches a live server, gateway, credential or host
// network fence: the rig's server is a test database, and each run network is a plain Docker
// bridge with no netfw rules (netfw has its own acceptance test).
//
//	INTELLIGENCE_V2_REHEARSAL_IMAGE=<runtime image ref> CGO_ENABLED=0 \
//	  go test -run '^TestV2Rehearsal$' -v -timeout 30m ./internal/web
//
// INTELLIGENCE_V2_REHEARSAL_BINARY names another intelligence binary for the containers (an older
// release, to see what it got wrong); by default the test builds this checkout's.
const (
	rehearsalImageEnv  = "INTELLIGENCE_V2_REHEARSAL_IMAGE"
	rehearsalBinaryEnv = "INTELLIGENCE_V2_REHEARSAL_BINARY"
	fakeGatewayDirEnv  = "INTELLIGENCE_REHEARSAL_FAKEGW_DIR"
)

// TestV2RehearsalFakeGateway is the rehearsal's gateway, run by the rehearsal in a container on a
// run's network; anywhere else it skips. Its directory holds live (one token per line), release
// (present: streams finish) and seen.log (kind, path and token of every request, in order).
func TestV2RehearsalFakeGateway(t *testing.T) {
	t.Parallel()
	dir := os.Getenv(fakeGatewayDirEnv)
	if dir == "" {
		t.Skip("the rehearsal's gateway sidecar only")
	}
	var mu sync.Mutex
	seen := func(kind, path, tok string) bool {
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(filepath.Join(dir, "seen.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%s\t%s\t%s\n", kind, path, tok)
			_ = f.Close()
		}
		b, _ := os.ReadFile(filepath.Join(dir, "live"))
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" && l == tok {
				return true
			}
		}
		return false
	}
	token := func(h string) string {
		if user, pass, ok := (&http.Request{Header: http.Header{"Authorization": {h}}}).BasicAuth(); ok {
			if strings.HasPrefix(pass, "igt_") {
				return pass
			}
			return user
		}
		tok := strings.TrimPrefix(h, "Bearer ")
		if _, after, ok := strings.Cut(tok, ":"); ok && strings.HasPrefix(after, "igt_") {
			return after
		}
		return tok
	}
	go func() {
		ln, err := net.Listen("tcp", ":3128")
		if err != nil {
			panic(err)
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				if !seen("CONNECT", req.RequestURI, token(req.Header.Get("Proxy-Authorization"))) {
					_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
			}()
		}
	}()
	err := http.ListenAndServe(":8443", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !seen(r.Method, r.URL.Path, token(r.Header.Get("Authorization"))) {
			http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"revoked"}}`, http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/stream") {
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			for {
				if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			_, _ = io.WriteString(w, "last\n")
			return
		}
		_, _ = io.WriteString(w, "ok "+r.URL.Path)
	}))
	t.Fatal(err)
}

// rehearsalEngine is Docker with the rehearsal's image in place of the published one the server
// names, and the throwaway origin mounted at its own path (a file:// origin).
type rehearsalEngine struct {
	runner.Docker
	image, origin string
}

func (e rehearsalEngine) Run(ctx context.Context, s runner.ContainerSpec) error {
	s.Image = e.image
	s.Mounts = append(s.Mounts, runner.Mount{Source: e.origin, Target: e.origin})
	return e.Docker.Run(ctx, s)
}

// rehearsalNetwork gives each run a plain Docker bridge named as netfw names it, with the fake
// gateway on it as "gateway", and no host firewall rules at all.
type rehearsalNetwork struct {
	t                 *testing.T
	image, bin, state string
	user              string
}

func docker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (n rehearsalNetwork) Create(ctx context.Context, runID string, _ netfw.Policy) (netfw.Network, error) {
	names, err := netfw.NamesFor(runID)
	if err != nil {
		return netfw.Network{}, err
	}
	_ = n.Remove(ctx, runID)
	if out, err := docker(ctx, "network", "create", "--label", "intelligence.rehearsal=1", names.Network); err != nil {
		return netfw.Network{}, fmt.Errorf("network: %v: %s", err, out)
	}
	if out, err := docker(ctx, "run", "-d", "--name", names.Network+"-gw", "--label", "intelligence.rehearsal=1", "--network", names.Network,
		"--network-alias", "gateway", "--user", n.user, "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--mount", "type=bind,source="+n.bin+",target=/fakegw,readonly", "--mount", "type=bind,source="+n.state+",target=/gw",
		"-e", fakeGatewayDirEnv+"=/gw", "--entrypoint", "/fakegw", n.image,
		"-test.run", "^TestV2RehearsalFakeGateway$", "-test.timeout", "0"); err != nil {
		return netfw.Network{}, fmt.Errorf("gateway: %v: %s", err, out)
	}
	return netfw.Network{RunID: runID}, nil
}

func (n rehearsalNetwork) Remove(ctx context.Context, runID string) error {
	names, err := netfw.NamesFor(runID)
	if err != nil {
		return err
	}
	_, _ = docker(ctx, "rm", "-f", names.Network+"-gw")
	_, _ = docker(ctx, "network", "rm", names.Network)
	return nil
}

// rehearsal is the rig and what the rehearsal checks against: the gateway's state, the host's
// live state before it started.
type rehearsal struct {
	*v2Rig
	gw    string // the fake gateway's directory
	image string
	live  liveState
}

// liveState is what of this host's live V2 setup the rehearsal must leave alone.
type liveState struct {
	containers, networks string
	config               string // the host runner's and gateway's configuration (not state the live host client writes as it works)
	nft                  string // the live run fence's sha256 ("" when unreadable)
}

func readLiveState(t *testing.T) liveState {
	t.Helper()
	ctx := t.Context()
	var s liveState
	s.containers, _ = docker(ctx, "ps", "-a", "--filter", "label!=intelligence.rehearsal", "--format", "{{.Names}} {{.Status}}")
	s.containers = stripRehearsal(s.containers)
	s.networks, _ = docker(ctx, "network", "ls", "--filter", "label!=intelligence.rehearsal", "--format", "{{.Name}}")
	home, _ := os.UserHomeDir()
	if out, err := exec.CommandContext(ctx, "sh", "-c", `cd "$1"/.config/intelligence && cat runner.env gateway.env gateway-ca.crt client-gateway.json client-gateway-ca.crt ghcr-pull.token runtime-image-rebuild.env 2>/dev/null | sha256sum`, "sh", home).Output(); err == nil {
		s.config = strings.Fields(string(out) + " -")[0]
	}
	if out, err := exec.CommandContext(ctx, "sudo", "-n", "nft", "list", "table", "inet", "intelligence_runner").Output(); err == nil {
		s.nft = fmt.Sprintf("%x", sha256.Sum256(out))
	}
	return s
}

// stripRehearsal drops the rehearsal's own run containers (ir-...-gN, labelled by run, not by
// the rehearsal) and their uptimes, so only other containers compare.
func stripRehearsal(ps string) string {
	var keep []string
	for _, l := range strings.Split(ps, "\n") {
		name, _, _ := strings.Cut(l, " ")
		if l == "" || strings.HasPrefix(name, "ir-") {
			continue
		}
		keep = append(keep, name)
	}
	return strings.Join(keep, "\n")
}

func newRehearsal(t *testing.T) *rehearsal {
	t.Helper()
	img := os.Getenv(rehearsalImageEnv)
	if img == "" {
		t.Skip("set " + rehearsalImageEnv + " to a runtime image to rehearse V2 on this host's Docker")
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	ctx := t.Context()
	if out, err := docker(ctx, "image", "inspect", img); err != nil {
		t.Fatalf("the runtime image %s: %v: %s", img, err, out)
	}
	scratch := t.TempDir()
	bin := os.Getenv(rehearsalBinaryEnv)
	if bin == "" {
		bin = filepath.Join(scratch, "intelligence")
		build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, "../../cmd/intelligence")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("building the runner: %v: %s", err, out)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gw := filepath.Join(scratch, "gateway")
	if err := os.MkdirAll(gw, 0o700); err != nil {
		t.Fatal(err)
	}
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	r := &rehearsal{gw: gw, image: img, live: readLiveState(t)}
	r.v2Rig = newV2RigWith(t, func(c *runner.HostConfig, bare string) {
		c.Engine = rehearsalEngine{image: img, origin: bare}
		c.Network = rehearsalNetwork{t: t, image: img, bin: self, state: gw, user: user}
		c.Binary = bin
		c.GatewayURL, c.GatewayProxy = "http://gateway:8443", "gateway:3128"
		c.GitName, c.GitEmail = "", "" // the host names no identity
		c.ReadyTimeout, c.StopGrace = 3*time.Minute, 15*time.Second
		if pdw, err := exec.LookPath("pdw"); err == nil {
			tools := filepath.Join(scratch, "tools")
			if err := os.MkdirAll(filepath.Join(tools, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(pdw)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tools, "bin", "pdw"), b, 0o755); err != nil {
				t.Fatal(err)
			}
			c.ToolsDir = tools
		} else {
			c.ToolsDir = ""
		}
	})
	t.Cleanup(func() {
		ctx := context.Background()
		out, _ := docker(ctx, "ps", "-aq", "--filter", "label=intelligence.rehearsal")
		for _, id := range strings.Fields(out) {
			_, _ = docker(ctx, "rm", "-f", id)
		}
		out, _ = docker(ctx, "network", "ls", "-q", "--filter", "label=intelligence.rehearsal")
		for _, id := range strings.Fields(out) {
			_, _ = docker(ctx, "network", "rm", id)
		}
	})
	return r
}

// setLive makes the fake gateway answer exactly toks.
func (r *rehearsal) setLive(toks ...string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.gw, "live"), []byte(strings.Join(toks, "\n")+"\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

type gatewayHit struct{ kind, path, token string }

// hits is what reached the fake gateway, from line from on.
func (r *rehearsal) hits(from int) []gatewayHit {
	r.t.Helper()
	b, _ := os.ReadFile(filepath.Join(r.gw, "seen.log"))
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	var out []gatewayHit
	for i, l := range lines {
		if i < from || l == "" {
			continue
		}
		f := strings.SplitN(l, "\t", 3)
		if len(f) == 3 {
			out = append(out, gatewayHit{f[0], f[1], f[2]})
		}
	}
	return out
}

func (r *rehearsal) hitCount() int { return len(r.hits(0)) }

// runDir is where the host keeps run's state and its container's /work and io mounts, named by the
// first 12 hex digits of its id, as the runner names it.
func (r *rehearsal) runDir(run string) string {
	return filepath.Join(r.state, strings.ReplaceAll(run, "-", "")[:12])
}

// runState is run's run.json: its container, generation and run credential.
func (r *rehearsal) runState(run string) (container, root string, gen int) {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.runDir(run), "run.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	var st struct {
		Container  string `json:"container"`
		Root       string `json:"root"`
		Generation int    `json:"generation"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		r.t.Fatal(err)
	}
	return st.Container, st.Root, st.Generation
}

// exec runs a shell command in run's container as the run user, from its checkout.
func (r *rehearsal) exec(run, script string) (string, int) {
	r.t.Helper()
	container, _, _ := r.runState(run)
	res, err := runner.Docker{}.Exec(r.t.Context(), container, strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid()), "/work/app", []string{"sh", "-c", script})
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.TrimSpace(res.Output), res.ExitCode
}

// gatewayFile is run's io/gateway.json token, as the host wrote it.
func (r *rehearsal) gatewayFile(run string) runner.GatewayToken {
	r.t.Helper()
	var g runner.GatewayToken
	b, err := os.ReadFile(filepath.Join(r.runDir(run), "io", runner.GatewayName))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &g); err != nil {
		r.t.Fatal(err)
	}
	return g
}

// writeGatewayFile replaces run's io/gateway.json atomically with b, as the host's renewal does.
func (r *rehearsal) writeGatewayFile(run string, b []byte) {
	r.t.Helper()
	dir := filepath.Join(r.runDir(run), "io")
	tmp := filepath.Join(dir, ".tmp-rehearsal")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, runner.GatewayName)); err != nil {
		r.t.Fatal(err)
	}
}

// renewGateway is the host's renewal of run's gateway token: a new token derived from its run
// credential replaces io/gateway.json atomically, and the old one is revoked. It returns both.
func (r *rehearsal) renewGateway(run string) (old, renewed string) {
	r.t.Helper()
	container, root, _ := r.runState(run)
	old = r.gatewayFile(run).Token
	body, _ := json.Marshal(map[string]any{"container_id": container, "providers": []string{"claude", "codex", "antigravity"},
		"routes": []string{"pdw", "git"}})
	rec := call(r.t, anon(r.h), http.MethodPost, "/api/v2/run-credentials/gateway-tokens", string(body),
		map[string]string{"Authorization": "Bearer " + r.key, "X-Intelligence-Run-Token": root})
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		r.t.Fatalf("deriving a gateway token: %d %s", rec.Code, runner.Redact(rec.Body.String()))
	}
	var g runner.GatewayToken
	if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil || !strings.HasPrefix(g.Token, "igt_") {
		r.t.Fatalf("no gateway token: %v", err)
	}
	b, _ := json.Marshal(g)
	r.writeGatewayFile(run, b)
	sum := sha256.Sum256([]byte(old))
	var id string
	if err := r.d.Owner.QueryRow(r.t.Context(), `SELECT id::text FROM derived_credentials WHERE token_hash = $1`, sum[:]).Scan(&id); err != nil {
		r.t.Fatalf("the old gateway token: %v", err)
	}
	if rec := call(r.t, r.h, http.MethodPost, "/api/gateway-tokens/"+id+"/revoke", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		r.t.Fatalf("revoking the old gateway token: %d %s", rec.Code, rec.Body)
	}
	return old, g.Token
}

// paseoCLI runs the container's own paseo CLI against its daemon.
func (r *rehearsal) paseoCLI(run string, args ...string) string {
	r.t.Helper()
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	out, code := r.exec(run, "paseo --home /work/.paseo "+strings.Join(q, " "))
	if code != 0 {
		r.t.Fatalf("paseo %v: exit %d: %s", args, code, runner.Redact(out))
	}
	return out
}

// terminal opens a Paseo terminal in run's daemon and returns its id.
func (r *rehearsal) terminal(run, name string) string {
	r.t.Helper()
	out := r.paseoCLI(run, "terminal", "create", "--cwd", "/work/app", "--name", name, "--json")
	var term struct {
		ID string `json:"id"`
	}
	if i := strings.Index(out, "{"); i >= 0 {
		_ = json.Unmarshal([]byte(out[i:]), &term)
	}
	if term.ID == "" {
		r.t.Fatalf("terminal create: %s", out)
	}
	return term.ID
}

// typeIn types line into a terminal and presses Enter.
func (r *rehearsal) typeIn(run, term, line string) {
	r.t.Helper()
	r.paseoCLI(run, "terminal", "send-keys", "--literal", term, line+"\n")
}

// waitFile waits for a file in run's work directory to hold want.
func (r *rehearsal) waitFile(run, name, want string, within time.Duration) string {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for {
		b, _ := os.ReadFile(filepath.Join(r.runDir(run), "work", name))
		if strings.Contains(string(b), want) {
			return string(b)
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("%s never held %q: %q", name, want, runner.Redact(string(b)))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// probeScript is what an agent's shell in the container runs to reach every gateway route the
// way the CLIs do, with whatever its environment gives it, and the real CLIs present.
const probeScript = `#!/bin/sh
# probe <name>: one request per gateway route, the way the agent CLIs make them, with this shell's env.
out=/work/probe-$1.out
{
echo "anthropic $(curl -sS -o /dev/null -w '%{http_code}' -X POST "$ANTHROPIC_BASE_URL/v1/messages" -H "Authorization: Bearer $INTELLIGENCE_RUN_TOKEN" -d '{}')"
echo "codex $(curl -sS -o /dev/null -w '%{http_code}' -X POST "$INTELLIGENCE_GATEWAY_URL/openai/backend-api/codex/responses" -H "Authorization: Bearer $INTELLIGENCE_RUN_TOKEN" -d '{}')"
echo "agy $(curl -sS -o /dev/null -w '%{http_code}' "$CLOUD_CODE_URL/v1internal:loadCodeAssist" -H "Authorization: Bearer $INTELLIGENCE_RUN_TOKEN")"
echo "pdw-route $(curl -sS -o /dev/null -w '%{http_code}' "$PDW_API_URL/v1/whoami" -H "Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN")"
echo "connect $(curl -sS -o /dev/null -w '%{http_code}' --max-time 5 https://cloudcode-pa.googleapis.com/ 2>/dev/null)"
if command -v pdw >/dev/null; then timeout 20 pdw list >/dev/null 2>&1; echo "pdw-cli $?"; fi
timeout 25 claude -p hi >/dev/null 2>&1; echo "claude-cli $?"
timeout 25 codex exec --skip-git-repo-check hi >/dev/null 2>&1; echo "codex-cli $?"
echo done
} >"$out" 2>&1
`

// TestV2Rehearsal is the combined rehearsal (above).
func TestV2Rehearsal(t *testing.T) {
	t.Parallel()
	r := newRehearsal(t)
	ctx := t.Context()
	logf := func(format string, args ...any) { t.Logf("REHEARSAL: "+format, args...) }

	// The origin: a gate check on main.
	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", r.repo, seed)
	if err := os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte("checks:\n  - {name: readme, run: test -f README.md}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")

	// A model group whose active login is spent and whose other login the host holds.
	token := r.quotaGroup(map[string]int{"one": 100, "two": 10}, "one")
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: r.repo})
	d.PDW = "read"
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Have a fresh reviewer check it."},
		{ID: "second", Kind: workflow.KindStep, Title: "Polish it", Instructions: "Polish it with {{" + token + "}}."},
		{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land it", Instructions: "Land it."},
	}
	wf := r.workflow("Rehearsal", d)
	run := r.start(wf, "Add a feature")
	r.pass()
	if kinds := r.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("starting, host-a ran %v", kinds)
	}
	status, _, _ := r.run(run)
	container, root0, gen := r.runState(run)
	var orch string
	if err := r.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" || status != workflow.Running {
		t.Fatalf("the run is %s with orchestrator %q (%v)", status, orch, err)
	}
	logf("A. run started: container %s generation %d on image %s, orchestrator %s in its own Paseo daemon", container, gen, r.image, orch)

	// a. Scoped access.
	r.setLive(r.gatewayFile(run).Token)
	inspect, _ := docker(ctx, "inspect", container)
	for _, bad := range []string{"irt_", "igt_"} {
		if strings.Contains(strings.ReplaceAll(inspect, runner.RelayPlaceholder, ""), bad) {
			t.Errorf("a. the container's spec holds %q", bad)
		}
	}
	mounts, _ := docker(ctx, "inspect", "-f", "{{json .Mounts}}", container)
	if strings.Contains(mounts, "docker.sock") || strings.Contains(mounts, "/var/run/docker") {
		t.Errorf("a. the container mounts the Docker socket: %s", mounts)
	}
	// What an agent's shell gets: a Paseo terminal's environment is its daemon's.
	probeTerm := r.terminal(run, "env")
	r.typeIn(run, probeTerm, `env | grep -E '^(INTELLIGENCE_RUN_TOKEN|PDW_SECRET_TOKEN|PDW_API_URL|INTELLIGENCE_GATEWAY_URL|ANTHROPIC_BASE_URL|HTTPS_PROXY|NO_PROXY)=' | sort > /work/env.out; echo end >> /work/env.out`)
	envOut := r.waitFile(run, "env.out", "end", 30*time.Second)
	gwTok := r.gatewayFile(run).Token
	switch {
	case strings.Contains(envOut, gwTok):
		t.Errorf("a. an agent's environment holds the run's gateway token")
	case !strings.Contains(envOut, "INTELLIGENCE_RUN_TOKEN="+runner.RelayPlaceholder):
		t.Errorf("a. an agent's environment is not on the relay's placeholder: %s", runner.Redact(envOut))
	default:
		logf("a. scoped access: the container's spec holds no irt_/igt_ token and no Docker socket; an agent's shell holds only %s (%s); the token is io/gateway.json (%s…, expires %s)",
			runner.RelayPlaceholder, strings.Join(strings.Fields(strings.ReplaceAll(envOut, "\nend", "")), " "), gwTok[:8], r.gatewayFile(run).ExpiresAt.Format(time.RFC3339))
	}
	relayURL := ""
	for _, l := range strings.Split(envOut, "\n") {
		if v, ok := strings.CutPrefix(l, "INTELLIGENCE_GATEWAY_URL="); ok {
			relayURL = v
		}
	}

	// b. A fresh clone: commit and rebase with no identity from the host.
	before := r.remoteGit("rev-parse", "main")
	out, code := r.exec(run, `git var GIT_COMMITTER_IDENT | cut -d'>' -f1; echo feature > feature.txt && git add feature.txt && git commit -qm 'Add the feature' && echo committed`)
	if code != 0 || !strings.Contains(out, runner.DefaultGitName+" <"+runner.DefaultGitEmail) || !strings.Contains(out, "committed") {
		t.Errorf("b. git commit in the container with no host identity: exit %d: %s", code, out)
	} else {
		logf("b. fresh clone: git commit in the container as %q with HOST_RUNNER_GIT_NAME/EMAIL unset", strings.Split(out, "\n")[0])
	}
	e2eGit(t, seed, "pull", "-q", "--rebase", "origin", "main")
	if err := os.WriteFile(filepath.Join(seed, "CHANGELOG.md"), []byte("main moved on\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "main moves on")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")
	out, code = r.exec(run, `git fetch -q origin 2>/dev/null && git rebase -q origin/main 2>/dev/null && git log -1 --format='%an <%ae>|%cn <%ce>|%s'`)
	if code != 0 || out != runner.DefaultGitName+" <"+runner.DefaultGitEmail+">|"+runner.DefaultGitName+" <"+runner.DefaultGitEmail+">|Add the feature" {
		t.Errorf("b. git rebase in the container: exit %d: %s", code, out)
	} else {
		logf("b. git rebase onto main (moved from %s) in the container: %s", before[:12], out)
	}

	// c. Gateway token rotation across open and new Paseo terminals.
	if err := os.WriteFile(filepath.Join(r.runDir(run), "work", "probe.sh"), []byte(probeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	open := r.terminal(run, "open")
	// The stream runs in the open terminal's background, so the same shell probes after the rotation.
	r.typeIn(run, open, `(curl -sS -N -X POST "$ANTHROPIC_BASE_URL/v1/stream" -H "Authorization: Bearer $INTELLIGENCE_RUN_TOKEN" > /work/stream.out 2>&1; echo "exit $?" >> /work/stream.out) &`)
	r.waitFile(run, "stream.out", "first", 30*time.Second)
	mark := r.hitCount()
	old, renewed := r.renewGateway(run)
	r.setLive(renewed) // the gateway refuses the old one from here on
	fresh := r.terminal(run, "fresh")
	r.typeIn(run, open, "sh /work/probe.sh open")
	r.typeIn(run, fresh, "sh /work/probe.sh fresh")
	for _, name := range []string{"open", "fresh"} {
		res := r.waitFile(run, "probe-"+name+".out", "done", 3*time.Minute)
		for _, want := range []string{"anthropic 200", "codex 200", "agy 200", "pdw-route 200"} {
			if !strings.Contains(res, want) {
				t.Errorf("c. the %s terminal after rotation lacks %q:\n%s", name, want, res)
			}
		}
		logf("c. %s terminal after rotation: %s", name, strings.Join(strings.Fields(res), " "))
	}
	if err := os.WriteFile(filepath.Join(r.gw, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if s := r.waitFile(run, "stream.out", "exit", 30*time.Second); s != "first\nlast\nexit 0\n" {
		t.Errorf("c. the stream in flight across the rotation: %q", s)
	} else {
		logf("c. a stream started before the rotation finished across it: %q", s)
	}
	kinds := map[string]int{}
	for _, h := range r.hits(mark) {
		switch h.token {
		case old:
			t.Errorf("c. %s %s reached the gateway with the revoked token", h.kind, h.path)
		case renewed:
			key := h.kind + " " + strings.SplitN(strings.TrimPrefix(h.path, "/"), "/", 2)[0]
			if h.kind == "CONNECT" {
				key = "CONNECT " + h.path
			}
			kinds[key]++
		default:
			t.Errorf("c. %s %s reached the gateway with another token (%.8s)", h.kind, h.path, h.token)
		}
	}
	logf("c. after the rotation the gateway saw only the renewed token: %v", kinds)
	for _, want := range []string{"POST anthropic", "POST openai", "GET google", "GET pdw", "CONNECT cloudcode-pa.googleapis.com:443"} {
		if kinds[want] == 0 {
			t.Errorf("c. nothing reached %s with the renewed token", want)
		}
	}
	// Missing, expired or malformed: nothing goes upstream.
	good, _ := json.Marshal(runner.GatewayToken{Token: renewed, ExpiresAt: time.Now().Add(time.Hour)})
	expired, _ := json.Marshal(runner.GatewayToken{Token: renewed, ExpiresAt: time.Now().Add(-time.Minute)})
	for _, c := range []struct {
		name string
		body []byte
	}{{"missing", nil}, {"expired", expired}, {"malformed", []byte(`{"token":"sk-ant-not-ours"}`)}, {"empty", []byte(`{}`)}} {
		if c.body == nil {
			_ = os.Remove(filepath.Join(r.runDir(run), "io", runner.GatewayName))
		} else {
			r.writeGatewayFile(run, c.body)
		}
		n := r.hitCount()
		out, _ := r.exec(run, `curl -sS -o /dev/null -w '%{http_code}' -X POST '`+relayURL+`/anthropic/v1/messages' -d '{}'`)
		if out != "503" || r.hitCount() != n {
			t.Errorf("c. a %s token: %s, %d requests reached the gateway", c.name, out, r.hitCount()-n)
		} else {
			logf("c. a %s gateway token: the relay answered %s and nothing reached the gateway", c.name, out)
		}
	}
	// A token the gateway revoked, in io/gateway.json: the gateway refuses it.
	r.writeGatewayFile(run, jsonOf(runner.GatewayToken{Token: old, ExpiresAt: time.Now().Add(time.Hour)}))
	if out, _ := r.exec(run, `curl -sS -o /dev/null -w '%{http_code}' -X POST '`+relayURL+`/anthropic/v1/messages' -d '{}'`); out != "401" {
		t.Errorf("c. a revoked token in io/gateway.json: %s, want the gateway's 401", out)
	} else {
		logf("c. a revoked token in io/gateway.json reaches the gateway, which refuses it: %s", out)
	}
	r.writeGatewayFile(run, good)

	// Out of the work step to the gate: a fresh reviewer, never the orchestrator, records the review.
	if msg := r.sockOK(run, orch, `{"move":"next","summary":"built"}`); !strings.Contains(msg, "review") {
		t.Fatalf("entering the gate: %s", msg)
	}
	r.deliver() // the build's checkpoint and the gate's checks, in the container
	var checks string
	if err := r.d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(check_name || '=' || result || ' (' || source || ')', ','), '') FROM gate_attestations WHERE run_id = $1 AND kind = 'check'`, run).Scan(&checks); err != nil || checks == "" {
		t.Errorf("f. the gate's checks: %q %v", checks, err)
	}
	if code, msg := r.sockMove(run, orch, `{"move":"review","verdict":"pass","summary":"mine"}`); code != http.StatusForbidden {
		t.Errorf("f. the orchestrator reviewed: %d %s", code, msg)
	}
	pc, err := r.m.Paseo(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	reviewer, err := pc.CreateAgent(ctx, paseo.CreateAgent{Cwd: "/work/app", Provider: "claude", Mode: "bypassPermissions", Title: "Reviewer",
		Labels: map[string]string{"paseo.parent-agent-id": orch, "intelligence.run": run}})
	if err != nil {
		t.Fatalf("a fresh reviewer in the container: %v", err)
	}
	r.sockOK(run, reviewer.ID, `{"move":"review","verdict":"pass","summary":"It does what was asked."}`)
	logf("f. gate: the runner's checks in the container (%s), the orchestrator's own review refused (403), fresh reviewer %s's pass recorded", checks, reviewer.ID)
	// An untracked edit the checkpoint keeps.
	if err := os.WriteFile(filepath.Join(r.runDir(run), "work", "app", "notes.txt"), []byte("not committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.sockOK(run, orch, `{"move":"next","summary":"reviewed"}`)
	r.deliver()
	reviewed, _ := r.exec(run, "git rev-parse HEAD")
	if _, _, step := r.run(run); step != 2 {
		t.Fatalf("after the gate the run is at step %d", step)
	}
	if n := countRows(t, r.d, `SELECT count(*) FROM commands WHERE kind = 'switch_login'`); n != 0 {
		t.Errorf("e. a V2 run queued %d switch_login on its host", n)
	}

	// d. Restart and restore on a non-initial step.
	if _, err := r.m.Remove(ctx, run, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'stalled', error = 'Stalled: rehearsal' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, r.h, http.MethodPost, "/api/workflow-runs/"+run+"/resume", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	r.pass()
	if kinds := r.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("restoring, host-a ran %v", kinds)
	}
	container1, root1, gen1 := r.runState(run)
	r.setLive(r.gatewayFile(run).Token)
	head1, _ := r.exec(run, "git rev-parse HEAD")
	notes, _ := r.exec(run, "cat notes.txt")
	prompt := r.orchestratorPrompt(run)
	var orch1 string
	_ = r.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch1)
	rec := call(t, anon(r.h), http.MethodPost, "/api/v2/run-credentials/heartbeat", `{"container_id":"`+container+`"}`,
		map[string]string{"Authorization": "Bearer " + r.key, "X-Intelligence-Run-Token": root0})
	switch {
	case gen1 != gen+1 || head1 != reviewed || notes != "not committed":
		t.Errorf("d. restored generation %d at %s with notes %q, want generation %d at %s", gen1, head1, notes, gen+1, reviewed)
	case rec.Code/100 == 2:
		t.Errorf("d. generation %d's run credential still works: %d", gen, rec.Code)
	case !strings.Contains(prompt, "Step 3 of 4: Polish it") || strings.Contains(prompt, "{{"+token+"}}"):
		t.Errorf("d. the restored orchestrator's prompt does not start at step 3 with its model filled")
	default:
		logf("d. restore: generation %d (%s) restored HEAD %s and the untracked edit; generation %d's credential is refused (%d); new orchestrator %s starts at %q with %s filled",
			gen1, container1, head1[:12], gen, rec.Code, orch1, "Step 3 of 4: Polish it", token)
	}
	_ = root1

	// e. Model quota: the wait holds through a gateway outage, and quota's return resumes the
	// orchestrator in the ready container, once.
	open1 := countRows(t, r.d, `SELECT count(*) FROM workflow_model_waits WHERE run_id = $1 AND resolved_at IS NULL`, run)
	if _, err := r.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'waiting_gateway' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if err := r.h.srv.wf.ReconcileModelWaits(ctx); err != nil {
		t.Fatal(err)
	}
	kept := countRows(t, r.d, `SELECT count(*) FROM workflow_model_waits WHERE run_id = $1 AND resolved_at IS NULL`, run)
	if _, err := r.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Owner.Exec(ctx, `UPDATE usage_readings SET used_pct = 10, last_observed = now() WHERE provider = 'claude' AND account = 'one'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.h.srv.wf.ReconcileModelWaits(ctx); err != nil {
			t.Fatal(err)
		}
	}
	resumes := countRows(t, r.d, `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1 AND args->>'text' LIKE '%eligible model is available%'`, run)
	delivered := r.deliver()
	switches := countRows(t, r.d, `SELECT count(*) FROM commands WHERE kind = 'switch_login'`)
	if open1 != 1 || kept != 1 || resumes != 1 || strings.Join(delivered, ",") != "send_message" || switches != 0 {
		t.Errorf("e. quota: wait %d, kept through waiting_gateway %d, resumes %d, delivered %v, switch_login %d", open1, kept, resumes, delivered, switches)
	} else {
		logf("e. quota: the wait opened at restore was kept through waiting_gateway, one resume went to orchestrator %s in the ready container (delivered: %v), no switch_login", orch1, delivered)
	}

	// f. Land on the disposable origin through the land service, then g. collect on done.
	r.sockOK(run, orch1, `{"move":"next","summary":"polished"}`)
	r.deliver()
	r.sockOK(run, orch1, `{"move":"land"}`)
	r.deliverUntil("the run landed", func() bool { return r.landStatuses()["landed"] == 1 })
	landed := r.remoteGit("log", "-1", "--format=%s|%an <%ae>", "main")
	if landed != "Add the feature|"+runner.DefaultGitName+" <"+runner.DefaultGitEmail+">" {
		t.Errorf("f. origin's main after the land: %s", landed)
	} else {
		logf("f. land service: origin's main is now %s (%s)", r.remoteGit("rev-parse", "--short=12", "main"), landed)
	}
	r.sockOK(run, orch1, `{"move":"next","summary":"landed"}`)
	r.endAndCollect(run, "done", logf)

	// g. The other ends: cancel, fail, and a container that stopped before its removal.
	for _, end := range []string{"cancel", "fail", "stopped"} {
		run := r.start(r.workflow("Rehearsal "+end, v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: r.repo})), "End it by "+end)
		r.pass()
		if kinds := r.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
			t.Fatalf("%s: starting, host-a ran %v", end, kinds)
		}
		if out, code := r.exec(run, `echo work > work.txt && git add work.txt && git commit -qm work && echo pending > pending.txt && echo ok`); code != 0 {
			t.Fatalf("%s: %s", end, out)
		}
		switch end {
		case "cancel":
			if rec := call(t, r.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
				t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
			}
		case "fail":
			r.move(run, `{"move":"fail","why":"rehearsing a failure"}`)
		case "stopped":
			container, _, _ := r.runState(run)
			if out, err := docker(ctx, "stop", "-t", "30", container); err != nil {
				t.Fatalf("stopping %s: %v %s", container, err, out)
			}
			r.move(run, `{"move":"fail","why":"its container stopped"}`)
		}
		r.endAndCollect(run, end, logf)
	}

	// h. Live state untouched.
	after := readLiveState(t)
	switch {
	case after.containers != r.live.containers:
		t.Errorf("h. this host's other containers changed:\nbefore %s\nafter  %s", r.live.containers, after.containers)
	case after.networks != r.live.networks:
		t.Errorf("h. this host's networks changed:\nbefore %s\nafter  %s", r.live.networks, after.networks)
	case after.config != r.live.config:
		t.Errorf("h. this host's runner configuration changed")
	case after.nft != r.live.nft:
		t.Errorf("h. this host's live run fence (nft inet intelligence_runner) changed")
	default:
		logf("h. live state: this host's other containers, Docker networks, runner configuration (sha256 %.12s) and live run fence (sha256 %.12s) are as before; the rig's server is a test database and its gateway a sidecar",
			after.config, after.nft)
	}
}

func jsonOf(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// sockOK is sockMove that must succeed.
func (r *rehearsal) sockOK(run, agent, body string) string {
	r.t.Helper()
	code, msg := r.sockMove(run, agent, body)
	if code != http.StatusOK {
		r.t.Fatalf("%s %s: %d %s", agent, body, code, msg)
	}
	return msg
}

// endAndCollect delivers run's removal after it ended (end) and checks its last checkpoint kept
// its final commit and its uncommitted work, with its credentials revoked when it ended.
func (r *rehearsal) endAndCollect(run, end string, logf func(string, ...any)) {
	r.t.Helper()
	status, _, _ := r.run(run)
	roots, gw := r.liveCredentials(run)
	head, _ := r.exec(run, "git rev-parse HEAD")
	if end == "stopped" {
		head = e2eGit(r.t, filepath.Join(r.runDir(run), "work", "app"), "rev-parse", "HEAD")
	}
	kinds := r.deliver()
	got, files := r.collected(run)
	var phase string
	_ = r.d.Owner.QueryRow(r.t.Context(), `SELECT phase FROM run_containers WHERE run_id = $1`, run).Scan(&phase)
	// After a land, HEAD is on origin's main already: its checkpoint needs no bundle.
	want := "bundle,diff"
	if end == "done" {
		want = "diff"
	}
	if !strings.Contains(strings.Join(kinds, ","), hostclient.RunContainerRemoveKind) || roots != 0 || gw != 0 || got != head ||
		strings.Join(files, ",") != want || phase != "removed" {
		r.t.Errorf("g. %s: run %s, live roots %d and gateway tokens %d at the end, host ran %v, collected %q %v (want %s), phase %s",
			end, status, roots, gw, kinds, got, files, head, phase)
		return
	}
	logf("g. %s: run %s; its credentials were revoked at the end (live roots %d, gateway tokens %d); the removal kept HEAD %s with %s; container %s",
		end, status, roots, gw, head[:12], strings.Join(files, " and "), phase)
}
