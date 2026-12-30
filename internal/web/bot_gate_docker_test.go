package web

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// What a run of TestBotGateOnDocker by hand may set (docs/runtime-and-security.md, Docker tests).
const (
	gateImageEnv     = "INTELLIGENCE_BOT_GATE_IMAGE"      // a runtime image by digest, in place of gateImage
	gateBinaryEnv    = "INTELLIGENCE_BOT_GATE_BINARY"     // the intelligence binary to mount; default: built from this checkout
	gateFullLimitEnv = "INTELLIGENCE_BOT_GATE_FULL_LIMIT" // 1: the timeout case waits for the host's own 30 seconds
)

// gateImage is a published runtime image. The registry is private: a host with no login to it skips.
const gateImage = "ghcr.io/zachlatta/intelligence-runtime@sha256:8c350ae5821c12611a385bf4ad68a180d10d2813a60a6ea99d54dc17171416fb"

// seenDocker is Docker that says how each gate's container is as its command starts, so that finding
// none afterwards means something.
type seenDocker struct {
	runner.Docker
	mu   sync.Mutex
	seen map[string]string // container → "<running> <image> <network>"
}

func (d *seenDocker) ExecStreams(ctx context.Context, container, user, dir string, argv []string, stdout, stderr io.Writer) (int, error) {
	out, err := docker(ctx, "inspect", "--format", "{{.State.Running}} {{.Config.Image}} {{.HostConfig.NetworkMode}}", container)
	if err != nil {
		out += err.Error()
	}
	d.mu.Lock()
	d.seen[container] = out
	d.mu.Unlock()
	return d.Docker.ExecStreams(ctx, container, user, dir, argv, stdout, stderr)
}

// shortGates cuts a gate's command at limit, not at the host's 30 seconds.
type shortGates struct {
	*runner.Manager
	limit time.Duration
}

func (s shortGates) RunBotGate(ctx context.Context, g runner.BotGate) (runner.BotGateExit, error) {
	g.Limit = s.limit
	return s.Manager.RunBotGate(ctx, g)
}

// requireGateDocker is the image and the fence for gates on this host's real Docker. It skips where
// one is missing; make test-host, which requires the test, takes only two reasons for that (testgate).
func requireGateDocker(t *testing.T) (image string, fence *netfw.Manager) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Docker test in -short mode")
	}
	missing := func(optional bool, format string, args ...any) {
		t.Helper()
		if !optional && os.Getenv("INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS") == "1" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	if out, err := docker(t.Context(), "version", "--format", "{{.Server.Version}}"); err != nil {
		missing(false, "no Docker: %v: %s", err, out)
	}
	fence = &netfw.Manager{NFT: strings.Fields(os.Getenv("INTELLIGENCE_NETFW_NFT"))}
	if len(fence.NFT) == 0 {
		fence.NFT = []string{"nft"}
	}
	if c := fence.Probe(t.Context()); !c.Available {
		missing(strings.HasPrefix(c.Error, "nft -c -f -: "), "this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): %s", c.Error)
	}
	if image = os.Getenv(gateImageEnv); image == "" {
		image = gateImage
	}
	if image != gateImage {
		t.Logf("NOT the published runtime image: this run proves the gate on %s (%s)", image, gateImageEnv)
	}
	if err := (runner.Docker{}).EnsureImage(t.Context(), image); err != nil {
		refused := strings.Contains(err.Error(), "unauthorized") || strings.Contains(err.Error(), "denied")
		missing(refused, "this host may not pull the runtime image (%s): %v", gateImageEnv, err)
	}
	return image, fence
}

// publishGateway serves h where a fenced container can reach it, and at a second port, other, which
// only an unfenced one can. A host's firewall may let containers reach the host from Docker's default
// bridge alone, so a container there takes the connections, at two published ports, and passes them on.
func publishGateway(t *testing.T, image string, h http.Handler) (at netip.AddrPort, other string) {
	t.Helper()
	addr, err := docker(t.Context(), "network", "inspect", "--format", "{{(index .IPAM.Config 0).Gateway}}", "bridge")
	if err != nil {
		t.Fatalf("Docker's address: %v: %s", err, addr)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		t.Fatal(err)
	}
	s := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}}
	s.Start()
	t.Cleanup(s.Close)
	const pass = `import asyncio, sys
async def copy(r, w):
	try:
		while b := await r.read(65536):
			w.write(b)
			await w.drain()
	except OSError:
		pass
	finally:
		w.close()
async def serve(r, w):
	try:
		ur, uw = await asyncio.open_connection(sys.argv[1], sys.argv[2])
	except OSError:
		return w.close()
	await asyncio.gather(copy(r, uw), copy(ur, w))
async def main():
	await asyncio.gather(*[(await asyncio.start_server(serve, "0.0.0.0", p)).serve_forever() for p in (8443, 8444)])
asyncio.run(main())`
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	name := "bot-gate-test-gateway-" + rand.Text()[:12]
	t.Cleanup(func() { _, _ = docker(context.Background(), "rm", "-f", name) })
	if out, err := docker(t.Context(), "run", "-d", "--rm", "--name", name, "--publish", addr+"::8443", "--publish", addr+"::8444",
		"--entrypoint", "timeout", image, "10m", "python3", "-c", pass, addr, port); err != nil { // it ends by itself, should this test not
		t.Fatalf("the gateway's container: %v: %s", err, out)
	}
	published := func(port string) string {
		out, err := docker(t.Context(), "port", name, port)
		if err != nil {
			t.Fatalf("the gateway's port: %v: %s", err, out)
		}
		return out
	}
	other = published("8444")
	client := &http.Client{Transport: &http.Transport{}, Timeout: time.Second}
	for try := 0; ; try++ { // it answers at the port the fence must refuse
		resp, err := client.Get("http://" + other + "/")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		if try == 50 {
			t.Fatalf("the gateway's container does not answer: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return netip.MustParseAddrPort(published("8443")), other
}

// A container bot's routine gate on real Docker: the runtime image with this checkout's intelligence
// binary, on a fenced network, against the test server, the real gateway routes and broker, and a
// stand-in PDW. The two cases run at once. Afterwards nothing of either gate is left, and the host
// itself has revoked its credential: the gate's command stays running here, since its end would too.
//
// Its Manager only ever removes what has its own gates' random ids, and its state is a directory of
// its own, so it touches nothing of a live host client's. One that starts meanwhile writes this
// test's network rules again as they are, and no more.
func TestBotGateOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, nft := botDockerTools(t, fence)
	testBotGate(t, image, fence, bin, nft)
}

func botDockerTools(t *testing.T, fence *netfw.Manager) (string, func(...string) (string, error)) {
	t.Helper()
	nft := func(args ...string) (string, error) {
		out, err := exec.Command(fence.NFT[0], append(slices.Clone(fence.NFT[1:]), args...)...).CombinedOutput()
		return string(out), err
	}
	if _, err := nft("list", "table", "inet", netfw.Table); err != nil { // not this host's own: gone with the test
		t.Cleanup(func() {
			if out, err := nft("list", "table", "inet", netfw.Table); err == nil && !strings.Contains(out, "chain run_") {
				_, _ = nft("delete", "table", "inet", netfw.Table)
			}
		})
	}
	bin := os.Getenv(gateBinaryEnv)
	if bin == "" {
		bin = filepath.Join(t.TempDir(), "intelligence")
		build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/intelligence")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("building the runner: %v: %s", err, out)
		}
	}
	return bin, nft
}

func testBotGate(t *testing.T, image string, fence *netfw.Manager, bin string, nft func(...string) (string, error)) {
	pdw := pdwCLI()
	if pdw == "" {
		t.Log("no pdw CLI here: a curl stand-in makes its call")
	}

	var mu sync.Mutex
	var firstPDW time.Time
	var other string // the gateway's address with a port that the fence does not allow
	eng := &seenDocker{seen: map[string]string{}}
	g, ch := newPDWRigWith(t, func(c *runner.HostConfig) {
		to, err := url.Parse(c.GatewayURL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(to)
		var at netip.AddrPort
		at, other = publishGateway(t, image, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if firstPDW.IsZero() && strings.HasPrefix(r.URL.Path, "/pdw/") {
				firstPDW = time.Now()
			}
			mu.Unlock()
			proxy.ServeHTTP(w, r)
		}))
		c.GatewayURL = "http://" + at.String()
		c.Policy = netfw.Policy{Gateway: []netfw.Endpoint{{Prefix: netip.PrefixFrom(at.Addr(), at.Addr().BitLen()), Ports: []uint16{at.Port()}}}}
		c.Engine, c.Network, c.Binary = eng, fence, bin
		tools := filepath.Join(c.ToolsDir, "bin")
		cli := []byte("#!/bin/sh\nexec curl -sf -H \"Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN\" -H 'Content-Type: application/json' -d \"$6\" \"$PDW_API_URL/api/tools/$2\"\n")
		if pdw != "" {
			if cli, err = os.ReadFile(pdw); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(tools, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tools, "pdw"), cli, 0o755); err != nil {
			t.Fatal(err)
		}
	}, nil)
	ctx, acct := t.Context(), g.h.acct.ID
	_, digest, _ := strings.Cut(image, "@")
	publishTestImage(t, g.d, digest)
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/bots", `{"slug":"alpha","name":"Alpha","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","runtime":"container"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}

	bots := t.TempDir() // never this user's own bots' directories
	gate := func(t *testing.T, limit time.Duration, script string) (string, hostclient.BotGateResult) {
		t.Helper()
		var id, bot string
		if err := g.d.Owner.QueryRow(t.Context(), `INSERT INTO commands (host, kind, args, status, created_at, expires_at)
			SELECT 'host-a', 'bot_gate_run', jsonb_build_object('botId', id, 'container', '{}'::jsonb), 'running', now(), now() + interval '5 minutes'
			FROM bots WHERE slug = 'alpha' RETURNING id::text, args->>'botId'`).Scan(&id, &bot); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { // for a gate that failed to clean up after itself, once that has been reported
			_ = eng.RemoveRun(context.Background(), id)
			_ = fence.Remove(context.Background(), id)
		})
		const file = hostclient.BotSkillsDir + "/watch/check.sh"
		args, err := json.Marshal(hostclient.BotGateRunArgs{BotID: bot, Command: "sh " + file, Files: []hostclient.BotFile{{Path: file, Content: script}},
			Container: &hostclient.BotContainerSpec{Image: image, Routes: []string{"pdw"}, TTLSeconds: 120}})
		if err != nil {
			t.Fatal(err)
		}
		w := &hostclient.Watcher{BotsDir: bots, RunContainers: g.m}
		if limit > 0 {
			w.RunContainers = shortGates{g.m, limit}
		}
		res, err := w.Execute(t.Context(), hostclient.Command{ID: id, Kind: hostclient.BotGateRunKind, Args: args})
		if err != nil || res.Gate == nil {
			t.Fatalf("the gate did not run: %+v (%v)", res, err)
		}
		t.Logf("gate %s: exit %d, wake %v, summary %q, error %q, command took %d ms", id, res.Gate.ExitCode, res.Gate.WakeAgent, res.Gate.Summary, res.Gate.Error, res.Gate.DurationMs)
		return id, *res.Gate
	}
	gone := func(t *testing.T, id string) {
		t.Helper()
		names, err := netfw.NamesFor(id)
		if err != nil {
			t.Fatal(err)
		}
		eng.mu.Lock()
		seen := eng.seen[names.Network+"-g0"]
		eng.mu.Unlock()
		if seen != "true "+image+" "+names.Network {
			t.Errorf("as its command started, the container was %q", seen)
		}
		for what, args := range map[string][]string{
			"container": {"ps", "-aq", "--filter", "label=" + runner.LabelRun + "=" + id},
			"network":   {"network", "ls", "-q", "--filter", "label=" + netfw.LabelRun + "=" + id},
		} {
			if out, err := docker(t.Context(), args...); err != nil || out != "" {
				t.Errorf("left a %s: %q (%v)", what, out, err)
			}
		}
		if rules, err := nft("list", "table", "inet", netfw.Table); err != nil || strings.Contains(rules, names.Short) {
			t.Errorf("left network rules (%v)", err) // not the table: it has the host's other runs too
		}
		if _, err := os.Lstat(filepath.Join(g.state, names.Short)); !os.IsNotExist(err) {
			t.Errorf("left its directory (%v)", err)
		}
		// The host's own revoke: the command's end gives run_ended.
		var minted, revoked int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE revoked_at IS NOT NULL AND revoke_reason = 'container_exit')
			FROM run_credentials WHERE gate_command_id = $1`, id).Scan(&minted, &revoked); err != nil || minted != 1 || revoked != 1 {
			t.Errorf("%d credentials, %d revoked by the host (%v)", minted, revoked, err)
		}
		if !t.Failed() {
			t.Log("left no container, network, network rule or directory; run_credentials.revoked_at is set by the host's revoke")
		}
	}

	t.Run("normal", func(t *testing.T) {
		t.Parallel()
		id, res := gate(t, 0, `set -e
intelligence sql --json 'SELECT slug FROM bot_status'
pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'
code=0; curl -s -o /dev/null --max-time 5 http://`+other+`/ || code=$?
echo "another port: curl $code"
echo '{"wakeAgent":false,"summary":"ok"}'
`)
		if !res.OK() || res.WakeAgent || res.Summary != "ok" || !strings.Contains(res.Stdout, `"alpha"`) || !strings.Contains(res.Stdout, "End of start-here.") {
			t.Errorf("gate = %+v", res)
		}
		if !strings.Contains(res.Stdout, "another port: curl 7\n") { // refused at once: the fence
			t.Errorf("the fence did not refuse the gateway's other port: %s", res.Stdout)
		}
		if got := ch.pdw.answered(); !slices.Equal(got, []string{"skills__skill_read " + secretbroker.PDWBotChildPrefix + id}) {
			t.Errorf("PDW answered %v", got)
		}
		var minted time.Time
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT created_at FROM run_credentials WHERE gate_command_id = $1`, id).Scan(&minted); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		t.Logf("from its credential to its first PDW call: %d ms (the broker refuses one after 60000 ms)", firstPDW.Sub(minted).Milliseconds())
		mu.Unlock()
		gone(t, id)
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		limit, set := 30*time.Second, time.Duration(0)
		if os.Getenv(gateFullLimitEnv) != "1" {
			limit, set = 2*time.Second, 2*time.Second
		}
		id, res := gate(t, set, `echo '{"wakeAgent":true,"summary":"too early"}'
sleep 40
`)
		if took := time.Duration(res.DurationMs) * time.Millisecond; res.OK() || res.WakeAgent || !strings.Contains(res.Error, "timed out") ||
			!strings.Contains(res.Stdout, "too early") || took < limit || took > limit+5*time.Second {
			t.Errorf("gate = %+v, want it cut at %s", res, limit)
		}
		gone(t, id)
	})
}
