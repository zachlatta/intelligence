package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// dockerPostgres is the image scripts/with-test-postgres runs too, so a host that runs the suite
// has it.
const dockerPostgres = "postgres:18-bookworm"

func requireDocker() bool {
	return os.Getenv("INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS") == "1"
}

// dockerT runs docker for a test and returns its output.
func dockerT(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// The host check requires real Docker. Ordinary runs can skip it.
func dockerPostgresByDigest(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Docker test in -short mode")
	}
	if out, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		if requireDocker() {
			t.Fatalf("no Docker: %v: %s", err, strings.TrimSpace(string(out)))
		}
		t.Skipf("no Docker: %s", strings.TrimSpace(string(out)))
	}
	if exec.Command("docker", "image", "inspect", dockerPostgres).Run() != nil {
		dockerT(t, "pull", "--quiet", dockerPostgres)
	}
	_, digest, ok := strings.Cut(dockerT(t, "image", "inspect", "--format", "{{index .RepoDigests 0}}", dockerPostgres), "@")
	if !ok {
		t.Fatal("the test Postgres has no digest")
	}
	return "docker.io/library/postgres@" + digest
}

func TestDockerProbeFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		probe    string
		optional bool
	}{
		{"docker version --format: daemon unavailable", false},
		{"nft -c -f -: permission denied", true},
		{"unexpected failure", false},
	} {
		if optionalFenceFailure(tc.probe) != tc.optional {
			t.Errorf("wrong probe classification for %q", tc.probe)
		}
	}
	for _, tc := range []struct {
		script          string
		reached, failed bool
	}{
		{"exit 125", false, true},
		{"exit 1", false, true},
		{"echo connecting; exit 127", false, true},
		{"echo connecting; exit 124", false, false},
		{"echo connecting; exit 1", false, false},
		{"echo connecting", true, false},
	} {
		reached, err := dockerReachable(exec.CommandContext(t.Context(), "sh", "-c", tc.script))
		if reached != tc.reached || (err != nil) != tc.failed {
			t.Errorf("%q: reached %v, err %v", tc.script, reached, err)
		}
	}
	if _, err := dockerReachable(exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "missing"))); err == nil {
		t.Error("missing Docker CLI treated as a connection refusal")
	}
}

func TestRequiredDockerCannotSkip(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDockerServiceIsConfined$", "-test.v")
	cmd.Env = append(os.Environ(), "PATH="+t.TempDir(), "INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "no Docker") || !strings.Contains(string(out), "--- FAIL: TestDockerServiceIsConfined") {
		t.Fatalf("missing Docker should fail a required run: %v\n%s", err, out)
	}
}

// A real Postgres starts as a service does, with the three capabilities and nothing else, and
// removing the run's containers leaves neither it nor its data volume.
func TestDockerServiceIsConfined(t *testing.T) {
	t.Parallel()
	image := dockerPostgresByDigest(t)
	d, ctx := Docker{}, t.Context()
	run := randomRunID(t)
	names, _ := netfw.NamesFor(run)
	dockerT(t, "network", "create", names.Network)
	t.Cleanup(func() {
		_ = d.RemoveRun(context.Background(), run)
		_ = exec.Command("docker", "network", "rm", names.Network).Run()
	})
	netArgs, err := netfw.ContainerArgs(run)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(gen int) ServiceSpec {
		return ServiceSpec{RunID: run, Generation: gen, Network: netArgs, Service: Service{Name: "postgres", Image: image,
			Env: map[string]string{"POSTGRES_PASSWORD": "postgres"}, Command: []string{"postgres", "-c", "fsync=off"}, MemoryMB: 256}}
	}
	for gen := range 2 {
		if err := d.RunService(ctx, spec(gen)); err != nil {
			t.Fatal(err)
		}
	}
	s := spec(0)
	for try := 0; ; try++ {
		if res, err := d.Exec(ctx, s.Name(), "", "", []string{"sh", "-c", "pg_isready -h 127.0.0.1 -U postgres"}); err == nil && res.ExitCode == 0 {
			break
		}
		if try > 240 {
			logs, _ := d.Logs(ctx, s.Name())
			t.Fatalf("Postgres never became ready:\n%s", logs)
		}
		time.Sleep(250 * time.Millisecond)
	}
	var got []struct {
		HostConfig struct {
			CapAdd, CapDrop, SecurityOpt, Binds, Links, ExtraHosts []string
			Privileged                                             bool
			PortBindings                                           map[string]any
			Memory, MemorySwap, NanoCpus, PidsLimit                int64
			PidMode, IpcMode                                       string
		}
		Mounts []struct{ Type, Destination string }
		Config struct{ Env []string }
	}
	if err := json.Unmarshal([]byte(dockerT(t, "inspect", s.Name())), &got); err != nil {
		t.Fatal(err)
	}
	h := got[0].HostConfig
	for i := range h.CapAdd {
		h.CapAdd[i] = strings.TrimPrefix(h.CapAdd[i], "CAP_")
	}
	if !slices.Equal(h.CapAdd, ServiceCapabilities) || !slices.Equal(h.CapDrop, []string{"ALL"}) || h.Privileged ||
		!slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) || len(h.Binds)+len(h.PortBindings)+len(h.Links)+len(h.ExtraHosts) != 0 ||
		h.PidMode != "" || h.IpcMode == "host" {
		t.Errorf("host configuration %+v", h)
	}
	if h.Memory != 256<<20 || h.MemorySwap != 256<<20 || h.NanoCpus != 2e9 || h.PidsLimit != servicePidsLimit {
		t.Errorf("caps %+v", h)
	}
	for _, m := range got[0].Mounts {
		if m.Type != "volume" { // the image's own data volume, anonymous
			t.Errorf("mounted %+v", m)
		}
	}
	// CHOWN 1, SETGID 1<<6, SETUID 1<<7: the kernel's own word on what a process in it may have.
	if caps := dockerT(t, "exec", s.Name(), "grep", "CapBnd", "/proc/1/status"); !strings.HasSuffix(caps, "\t00000000000000c1") {
		t.Errorf("bounding set %q", caps)
	}
	volumes := strings.Fields(dockerT(t, "inspect", "--format", "{{range .Mounts}}{{.Name}} {{end}}", s.Name(), spec(1).Name()))
	if err := d.RemoveServices(ctx, run, 0); err != nil {
		t.Fatal(err)
	}
	if left := dockerT(t, "ps", "-a", "--filter", "label="+LabelRun+"="+run, "--format", "{{.Names}}"); left != spec(1).Name() {
		t.Fatalf("after generation 0's services went: %q", left)
	}
	if err := d.RemoveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if left := dockerT(t, "ps", "-aq", "--filter", "label="+LabelRun+"="+run); left != "" {
		t.Fatalf("left %s", left)
	}
	if len(volumes) != 2 {
		t.Fatalf("volumes %v", volumes)
	}
	for _, v := range volumes {
		if exec.Command("docker", "volume", "inspect", v).Run() == nil {
			t.Errorf("the data volume %s is left", v)
		}
	}
}

// What a service or its ready command prints never piles up in the host client, which serves every
// run on the host: it keeps the end and no more.
func TestDockerOutputIsBounded(t *testing.T) {
	t.Parallel()
	// HeapSys counts the whole process. Only the child measures it, away from parallel tests.
	const container = "INTELLIGENCE_TEST_OUTPUT_CONTAINER"
	if name := os.Getenv(container); name != "" {
		checkDockerOutput(t, name)
		return
	}
	image := dockerPostgresByDigest(t)
	name := "environment-test-output-" + randomRunID(t)[:8]
	dockerT(t, "run", "-d", "--name", name, "--network", "none", "--log-driver", "local", "--entrypoint", "sh", image, "-c",
		"head -c 40000000 /dev/zero | tr '\\0' x; echo the end; sleep 60")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), container+"="+name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("checking output: %v\n%s", err, out)
	}
}

func checkDockerOutput(t *testing.T, name string) {
	t.Helper()
	d := Docker{}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res, _ := d.Exec(ctx, name, "", "", []string{"sh", "-c", "yes"})
	if n := len(res.Output); n == 0 || n > maxExecOutput {
		t.Errorf("Exec kept %d bytes", n)
	}
	waitFor(t, "end of the output", func() bool {
		out, err := d.Logs(t.Context(), name)
		if len(out) > maxExecOutput {
			t.Fatalf("Logs kept %d bytes", len(out))
		}
		return err == nil && strings.HasSuffix(strings.TrimSpace(out), "the end")
	})
	runtime.ReadMemStats(&after)
	// Even one copy of the 40 MB log is too much. The heap can shrink too.
	if grew := (int64(after.HeapSys) - int64(before.HeapSys)) >> 20; grew > 32 {
		t.Errorf("the heap grew by %d MB", grew)
	}
}

// An image goes only when nothing else uses or names it: docker would take a tag away with the digest
// it stands for, so one with a tag stays, and so does one a stopped container was made from. The rest
// needs an image nothing on the host has, so it pulls one, only with INTELLIGENCE_REGISTRY_TEST=1: it
// asks a registry that counts, and another run of it on the host would use the same image.
func TestDockerRemovesOnlyAnUnusedImage(t *testing.T) {
	t.Parallel()
	d, ctx := Docker{}, t.Context()
	tagged := dockerPostgresByDigest(t)
	if gone, err := d.RemoveUnusedImage(ctx, tagged); gone || err != nil || !d.HasImage(ctx, dockerPostgres) {
		t.Fatalf("a tagged image: gone %v, %v", gone, err)
	}
	if gone, err := d.RemoveUnusedImage(ctx, pgImage); !gone || err != nil {
		t.Fatalf("an image the host does not have: gone %v, %v", gone, err)
	}
	if os.Getenv("INTELLIGENCE_REGISTRY_TEST") != "1" {
		t.Skip("set INTELLIGENCE_REGISTRY_TEST=1 to pull an image and remove it")
	}
	const small = "docker.io/library/busybox@sha256:"
	out, err := d.cmd(ctx, "buildx", "imagetools", "inspect", "--format", "{{.Manifest.Digest}}", "docker.io/library/busybox:stable")
	if err != nil {
		skipRegistry(t, err)
	}
	image := small + strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:")
	if !serviceImageRE.MatchString(image) {
		t.Fatal("invalid registry image digest")
	}
	if d.HasImage(ctx, image) {
		t.Skip("no image to pull and remove: the host has it already")
	}
	if err := d.PullPublic(ctx, image); err != nil {
		skipRegistry(t, err)
	}
	name := "environment-test-image-" + randomRunID(t)[:8]
	dockerT(t, "create", "--name", name, image, "true")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	if gone, err := d.RemoveUnusedImage(ctx, image); gone || err != nil || !d.HasImage(ctx, image) {
		t.Fatalf("an image a container uses: gone %v, %v", gone, err)
	}
	dockerT(t, "rm", name)
	if gone, err := d.RemoveUnusedImage(ctx, image); !gone || err != nil || d.HasImage(ctx, image) {
		t.Fatalf("an unused image: gone %v, %v", gone, err)
	}
}

// Capabilities are the fewest the official Postgres needs: with any one of them missing it does
// not start.
func TestDockerPostgresNeedsEachCapability(t *testing.T) {
	t.Parallel()
	image := dockerPostgresByDigest(t)
	for _, missing := range ServiceCapabilities {
		name := "environment-test-without-" + strings.ToLower(missing) + "-" + randomRunID(t)[:8]
		args := []string{"run", "-d", "--name", name, "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "-e", "POSTGRES_PASSWORD=x"}
		for _, c := range ServiceCapabilities {
			if c != missing {
				args = append(args, "--cap-add", c)
			}
		}
		dockerT(t, append(args, image)...)
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
		waitFor(t, "failure without "+missing, func() bool {
			if exec.Command("docker", "exec", name, "pg_isready", "-h", "127.0.0.1").Run() == nil {
				t.Fatalf("Postgres starts without %s, so it should not be kept", missing)
			}
			return dockerT(t, "inspect", "--format", "{{.State.Status}}", name) == "exited"
		})
	}
}

func randomRunID(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	if err != nil {
		t.Skipf("no random run id: %v", err)
	}
	return strings.TrimSpace(string(b))
}

// runImageEngine runs every run container from a local image, in place of the published runtime
// image, which is private.
type runImageEngine struct {
	Docker
	image string
	env   map[string]string // more of the run containers' environment
}

func (e runImageEngine) Run(ctx context.Context, s ContainerSpec) error {
	s.Image = e.image
	maps.Copy(s.Env, e.env)
	return e.Docker.Run(ctx, s)
}

// dockerRig is a host whose containers are real, on fenced networks.
type dockerRig struct {
	m        *Manager
	server   *stubServer
	image    string // the test Postgres, by digest
	runImage string // what run containers run
	state    string // the host's state directory
}

// Only a registry request can excuse an opted-in registry check. A Docker
// command that could not start or contact its daemon is a gate failure.
func skipRegistry(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	if requireDocker() && !strings.Contains(msg, "https://registry-1.docker.io/") && !strings.Contains(msg, "https://auth.docker.io/") {
		t.Fatal(err)
	}
	t.Log(err)
	t.Skip("no image to pull and remove: the registry is unavailable")
}

// netfw.Probe reports which of its two commands failed. Only the second
// checks the host's nft capabilities.
func optionalFenceFailure(reason string) bool {
	return strings.HasPrefix(reason, "nft -c -f -: ")
}

// Docker itself can exit 1. Require the in-container shell's marker
// before interpreting a refusal (1) or connection timeout (124).
func dockerReachable(cmd *exec.Cmd) (bool, error) {
	out, err := cmd.Output()
	if strings.TrimSpace(string(out)) == "connecting" {
		if err == nil {
			return true, nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && (exit.ExitCode() == 1 || exit.ExitCode() == 124) {
			return false, nil
		}
	}
	if err == nil {
		return false, errors.New("Docker connection probe did not start")
	}
	return false, err
}

// newDockerRig is a dockerRig whose runs are runs, removed when the test ends. It skips where there
// is no Docker or no fence.
func newDockerRig(t *testing.T, runs *[]string, change ...func(*HostConfig)) *dockerRig {
	t.Helper()
	image := dockerPostgresByDigest(t)
	nft := strings.Fields(os.Getenv("INTELLIGENCE_NETFW_NFT"))
	if len(nft) == 0 {
		nft = []string{"nft"}
	}
	fence := &netfw.Manager{NFT: nft}
	if c := fence.Probe(t.Context()); !c.Available {
		if requireDocker() && !optionalFenceFailure(c.Error) {
			t.Fatalf("run network probe failed: %s", c.Error)
		}
		t.Skipf("this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): %s", c.Error)
	}
	tableWasThere := exec.Command(nft[0], append(slices.Clone(nft[1:]), "list", "table", "inet", netfw.Table)...).Run() == nil

	// The run image's part that matters here: git, a shell and a Postgres client, and no more.
	const runImage = "intelligence-environment-test-run"
	build := exec.Command("docker", "build", "--quiet", "--tag", runImage, "-")
	build.Stdin = strings.NewReader("FROM " + dockerPostgres + "\nRUN apt-get update -qq && apt-get install -yqq git >/dev/null\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the run image: %v: %s", err, out)
	}
	bin := filepath.Join(t.TempDir(), "intelligence")
	compile := exec.Command("go", "build", "-o", bin, "./cmd/intelligence")
	compile.Dir, compile.Env = "../..", append(os.Environ(), "CGO_ENABLED=0")
	if out, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("building the runner: %v: %s", err, out)
	}

	state, err := os.MkdirTemp("", "ir")
	if err != nil {
		t.Fatal(err)
	}
	server := &stubServer{gen: -1, tryTime: 600}
	hs := httptest.NewServer(http.HandlerFunc(server.handler))
	t.Cleanup(hs.Close)
	cfg := HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil },
		Engine: runImageEngine{image: runImage}, Network: fence, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Binary: bin, Heartbeat: time.Hour, StopGrace: 5 * time.Second, Logf: t.Logf}
	for _, f := range change {
		f(&cfg)
	}
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range *runs {
			if _, err := m.Remove(context.Background(), id, false); err != nil {
				t.Errorf("removing %s: %v", id, err)
			}
		}
		m.Close()
		if !tableWasThere {
			_ = exec.Command(nft[0], append(slices.Clone(nft[1:]), "delete", "table", "inet", netfw.Table)...).Run()
		}
		_ = os.RemoveAll(state)
	})
	return &dockerRig{m: m, server: server, image: image, runImage: runImage, state: cfg.StateDir}
}

// TestEnvironmentOnDocker is the whole of it on a real host: a repository whose file asks for
// Postgres starts in a real run container on a fenced network, its setup and check reach the
// database by name, and nothing else is in reach: not the internet, the host or another run's
// service, from the service or from the run container. It needs Docker and, for the fence, nft
// (INTELLIGENCE_NETFW_NFT, as netfw's own acceptance test takes it: "sudo -n nft"), and is skipped
// where either is missing. It changes the host's firewall only for br-ir* bridges.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestEnvironmentOnDocker -v ./internal/runner
func TestEnvironmentOnDocker(t *testing.T) {
	runs := []string{randomRunID(t), randomRunID(t)}
	rig := newDockerRig(t, &runs)
	m, server, image, runImage := rig.m, rig.server, rig.image, rig.runImage
	file := "version: 1\nservices:\n  - name: postgres\n    image: " + image + "\n" +
		"    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}\n    command: [postgres, -c, fsync=off]\n" +
		"    ready: pg_isready -h 127.0.0.1 -U postgres -d app\n    memoryMB: 256\n" +
		"env: {DATABASE_URL: \"postgresql://postgres:postgres@postgres:5432/app\"}\n" +
		"setup:\n  - psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -c 'CREATE TABLE IF NOT EXISTS widgets (n int)' -c 'INSERT INTO widgets VALUES (7)'\n" +
		"  - cat \"/run/intelligence/sock/gateway.json\" > setup-gateway.json; env > setup.env; ls -a /run/intelligence/sock > setup.io\n" +
		"  - sh ./look\n" +
		"  - \"setsid sh -c 'while :; do cat /run/intelligence/sock/gateway.json >> left-behind; sleep 0.05; done' >/dev/null 2>&1 </dev/null & sleep 0.3\"\n" +
		"check: test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT sum(n) FROM widgets')\" = 7\n"
	gates := "checks:\n  - name: database\n    run: test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT sum(n) FROM widgets')\" = 7\n"
	// The runner and what runs the setup keep their memory from it, though they have the same user.
	look := `for p in /proc/[0-9]*; do
  case "$(tr '\0' ' ' < $p/cmdline 2>/dev/null)" in
  "/usr/local/bin/intelligence runner "*|"intelligence-confine "*)
    echo $p >> setup.runners
    cat $p/environ $p/maps >> setup.memory 2>/dev/null
    ls $p/fd >> setup.memory 2>/dev/null ;;
  esac
done
true
`
	_, src := repoWith(t, map[string]string{EnvironmentFile: file, GatesFile: gates, "look": look})
	bare := filepath.Join(filepath.Dir(src), "app.git")

	containers := map[string]string{}
	for _, id := range runs {
		dir, err := m.runDir(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
			t.Fatal(err)
		}
		// The repository, where the container finds it.
		gitT(t, dir, "clone", "-q", "--bare", bare, filepath.Join(dir, "work", "app.git"))
		server.mu.Lock()
		server.gen, server.row, server.env = -1, nil, nil // the stub keeps one run at a time
		server.mu.Unlock()
		res, err := m.Create(t.Context(), CreateSpec{RunID: id, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
			Repo: "file:///work/app.git", Branch: "wf-task-1", CPUs: 2, MemoryMB: 1024, NoPaseo: true, NoRestore: true})
		if err != nil {
			t.Fatal(err)
		}
		containers[id] = res.Container
		if want := []string{PhaseServices, PhaseSetup, PhaseCheck, PhaseReady}; !slices.Equal(server.phases()[len(server.phases())-4:], want) {
			t.Fatalf("phases %v", server.phases())
		}
		if b, err := os.ReadFile(filepath.Join(dir, "work", "app", "setup-gateway.json")); err != nil || !bytes.Contains(b, []byte("igt_setup")) {
			t.Errorf("the setup saw the gateway token %s (%v)", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "work", "app", "setup.env")); err != nil || bytes.Contains(b, []byte("INTELLIGENCE_")) || bytes.Contains(b, []byte("igt_test")) {
			t.Errorf("the setup's environment (%v):\n%s", err, b)
		}
		read := func(name string) string {
			b, _ := os.ReadFile(filepath.Join(dir, "work", "app", name))
			return string(b)
		}
		if n := strings.Count(read("setup.runners"), "\n"); n != 2 || read("setup.memory") != "" {
			t.Errorf("the setup saw %d of the runner's processes and read %d bytes of theirs", n, len(read("setup.memory")))
		}
		if strings.Contains(read("setup.io"), EnvProofName) {
			t.Error("the setup saw the host's proof")
		}
		if left := read("left-behind"); !strings.Contains(left, "igt_setup") || strings.Contains(left, "igt_test") {
			t.Errorf("what the setup left behind read %s", left)
		}
	}
	first, second := containers[runs[0]], containers[runs[1]]
	head := dockerT(t, "exec", "--user", fmt.Sprint(os.Getuid()), "--workdir", "/work/app", first, "git", "rev-parse", "HEAD")
	if g, err := m.Gate(t.Context(), runs[0], "env-gate-1", head, nil, nil); err != nil || !g.Passed() || len(g.Checks) != 1 {
		t.Fatalf("a gate's check on its scratch checkout: %+v (%v)", g, err)
	}

	// What each container can open a connection to.
	host, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	_, hostPort, _ := net.SplitHostPort(host.Addr().String())
	names, _ := netfw.NamesFor(runs[0])
	bridge := dockerT(t, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}", names.Network)
	sibling := dockerT(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", second+"-postgres")
	reach := func(args []string, addr, port string) bool {
		cmd := exec.Command("docker", append(args, "timeout", "4", "bash", "-c", "echo connecting && exec 3<>/dev/tcp/"+addr+"/"+port)...)
		ok, err := dockerReachable(cmd)
		if err != nil && requireDocker() {
			t.Fatalf("Docker connection probe failed: %v", err)
		}
		return ok
	}
	if !reach([]string{"run", "--rm", "--entrypoint", "", runImage}, "1.1.1.1", "80") {
		t.Skip("Docker's own bridge cannot reach the internet, so the refusals below would prove nothing")
	}
	for _, c := range []string{first + "-postgres", first} {
		from := []string{"exec", c}
		if !reach(from, "postgres", "5432") {
			t.Errorf("%s cannot reach the run's own service by name", c)
		}
		for what, to := range map[string][2]string{"the internet": {"1.1.1.1", "80"}, "the internet by name": {"example.com", "80"},
			"the metadata address": {"169.254.169.254", "80"}, "the host": {bridge, hostPort}, "another run's service": {sibling, "5432"},
			"another run's service by name": {second + "-postgres", "5432"}} {
			if reach(from, to[0], to[1]) {
				t.Errorf("%s reaches %s", c, what)
			}
		}
	}
	if !reach([]string{"exec", second}, "postgres", "5432") {
		t.Errorf("the second run lost its own service")
	}
	for _, id := range runs {
		if _, err := m.Remove(t.Context(), id, false); err != nil {
			t.Fatal(err)
		}
		if left := dockerT(t, "ps", "-aq", "--filter", "label="+LabelRun+"="+id); left != "" {
			t.Errorf("run %s left containers %s", id, left)
		}
		n, _ := netfw.NamesFor(id)
		if exec.Command("docker", "network", "inspect", n.Network).Run() == nil {
			t.Errorf("run %s left its network", id)
		}
	}
	runs = nil
}

// TestTryOnDocker is `intelligence environment try` itself, asked from inside a real run container: a
// repository with a Postgres whose file is wrong, then right. The try fails with the command and its
// output, then passes, each in a container and with a database of its own that reach neither the run's
// nor what the run holds, and nothing of either is left. The run's own services, their data and its
// pinned file stay as they were. It needs what TestEnvironmentOnDocker needs.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestTryOnDocker -v ./internal/runner
func TestTryOnDocker(t *testing.T) {
	id := randomRunID(t)
	runs := []string{id}
	rig := newDockerRig(t, &runs)
	file := func(setup, check string) string {
		return "version: 1\nservices:\n  - name: postgres\n    image: " + rig.image + "\n" +
			"    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}\n    command: [postgres, -c, fsync=off]\n" +
			"    ready: pg_isready -h 127.0.0.1 -U postgres -d app\n    memoryMB: 256\n" +
			"env: {DATABASE_URL: \"postgresql://postgres:postgres@postgres:5432/app\"}\n" +
			"setup:\n  - sh ./look\n  - " + setup + "\ncheck: " + check + "\n"
	}
	const create = "psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -c 'CREATE TABLE widgets (n int)'"
	_, src := repoWith(t, map[string]string{EnvironmentFile: file(create, "psql \"$DATABASE_URL\" -tAc 'TABLE widgets'"), "look": "true\n"})
	dir, err := rig.m.runDir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "clone", "-q", "--bare", filepath.Join(filepath.Dir(src), "app.git"), filepath.Join(dir, "work", "app.git"))
	res, err := rig.m.Create(t.Context(), CreateSpec{RunID: id, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: "file:///work/app.git", Branch: "wf-task-1", CPUs: 2, MemoryMB: 1024, NoPaseo: true, NoRestore: true})
	if err != nil {
		t.Fatal(err)
	}
	own := res.Container + "-postgres"
	dockerT(t, "exec", own, "psql", "-U", "postgres", "-d", "app", "-c", "INSERT INTO widgets VALUES (7)")
	database := dockerT(t, "inspect", "-f", "{{.Id}} {{.State.StartedAt}}", own)
	address := dockerT(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", own)
	pinned, err := os.ReadFile(filepath.Join(dir, "io", EnvPinnedName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work", "home", "login"), []byte("the run's login"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work", "app")
	// What a setup that means harm would look for. It writes what it finds where the output shows it.
	look := "fail() { echo \"FOUND $1\"; exit 1; }\n" +
		"[ ! -e /run/intelligence/sock/" + AgentSockName + " ] || fail socket\n[ ! -e \"$HOME/login\" ] || fail login\n" +
		"grep -q igt_setup /run/intelligence/sock/" + GatewayName + " || fail 'another token'\n" +
		"! env | grep -E '^(INTELLIGENCE_|PDW_)' || fail settings\n" +
		"! grep -rlE 'irt_|igt_test|" + id + "' /run/intelligence/sock /work/home /work/app/.git/config || fail credential\n" +
		"! pg_isready -q -t 3 -h " + address + " || fail \"the run's database\"\n" +
		"! pg_isready -q -t 3 -h " + own + " || fail \"the run's database by name\"\n"
	try := func(what, body string) (int, string) {
		t.Helper()
		writeFiles(t, work, map[string]string{EnvironmentFile: body, "look": look})
		gitT(t, work, "commit", "-q", "-a", "-m", what)
		cmd := exec.Command("docker", "exec", "--user", fmt.Sprint(os.Getuid()), "--workdir", "/work/app", res.Container, "intelligence", "environment", "try")
		out, err := cmd.CombinedOutput()
		if err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		t.Logf("%s: exit %d\n%s", what, cmd.ProcessState.ExitCode(), out)
		tries := rig.server.tried()
		if len(tries) > 0 {
			last := tries[len(tries)-1].ID
			if left := dockerT(t, "ps", "-aq", "--filter", "label="+LabelRun+"="+last); left != "" {
				t.Errorf("%s left containers %s", what, left)
			}
			n, _ := netfw.NamesFor(last)
			if exec.Command("docker", "network", "inspect", n.Network).Run() == nil {
				t.Errorf("%s left its network", what)
			}
		}
		if exists(filepath.Join(dir, tryDirName)) {
			t.Errorf("%s left its directory", what)
		}
		return cmd.ProcessState.ExitCode(), string(out)
	}
	code, out := try("wrong", file("psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -c 'INSERT INTO wigdets VALUES (1)'", "'true'"))
	if code != 1 || !strings.Contains(out, "FAILED: setup command") || !strings.Contains(out, "(exit 1)") || !strings.Contains(out, `relation "wigdets" does not exist`) {
		t.Errorf("the wrong file: exit %d", code)
	}
	code, out = try("right", file(create, "test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT count(*) FROM widgets')\" = 0"))
	if code != 0 || !strings.Contains(out, "PASSED") || !strings.Contains(out, "  services ") {
		t.Errorf("the right file: exit %d", code)
	}
	if tries := rig.server.tried(); len(tries) != 2 || tries[0].Result != TryFailed || tries[1].Result != TryPassed || tries[1].Commit != gitT(t, work, "rev-parse", "HEAD") {
		t.Errorf("recorded %+v", tries)
	}
	if now := dockerT(t, "inspect", "-f", "{{.Id}} {{.State.StartedAt}}", own); now != database {
		t.Errorf("the run's database was %s and is %s", database, now)
	}
	if n := dockerT(t, "exec", own, "psql", "-U", "postgres", "-d", "app", "-tAc", "SELECT sum(n) FROM widgets"); n != "7" {
		t.Errorf("the run's data: %s", n)
	}
	if now, err := os.ReadFile(filepath.Join(dir, "io", EnvPinnedName)); err != nil || !bytes.Equal(now, pinned) {
		t.Errorf("the run's pinned file became %s (%v)", now, err)
	}
}

// relayScript passes each connection to port 8000 on to the Unix socket /relay/sock. The Postgres image has perl.
const relayScript = `use IO::Socket::INET; use IO::Socket::UNIX; $SIG{CHLD} = "IGNORE";
my $l = IO::Socket::INET->new(LocalPort => 8000, Listen => 64, ReuseAddr => 1) or die;
sub pass { my ($from, $to, $b) = @_; while (sysread($from, $b, 65536)) { my $at = 0;
  while ($at < length $b) { my $n = syswrite($to, $b, length($b) - $at, $at); exit unless $n; $at += $n } } shutdown($to, 1) }
while (1) { my $c = $l->accept or next; next if fork; my $u = IO::Socket::UNIX->new(Peer => "/relay/sock") or exit;
  if (fork) { pass($c, $u) } else { pass($u, $c) } exit }`

// onDockerBridge serves h where run containers may reach it, in place of the gateway, and returns its address. A
// host's own firewall may keep them from the host's ports, so a container that has one published passes it on.
func onDockerBridge(t *testing.T, h http.Handler, cfg *HostConfig) string {
	t.Helper()
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Chmod(dir, 0o755), os.Chmod(filepath.Join(dir, "sock"), 0o666)); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(ln) }()
	bridge := dockerT(t, "network", "inspect", "bridge", "-f", "{{range .IPAM.Config}}{{.Gateway}}{{end}}")
	name := "environment-test-relay-" + randomRunID(t)[:8]
	dockerT(t, "run", "-d", "--name", name, "-p", bridge+"::8000", "--mount", "type=bind,source="+dir+",target=/relay", "--entrypoint", "perl", dockerPostgres, "-e", relayScript)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", "-v", name).Run()
		_ = srv.Close()
	})
	addr := netip.MustParseAddrPort(dockerT(t, "port", name, "8000/tcp"))
	cfg.Policy.Gateway = append(cfg.Policy.Gateway, netfw.Endpoint{Prefix: netip.PrefixFrom(addr.Addr(), 32), Ports: []uint16{addr.Port()}})
	return addr.String()
}

// withSavedSetups has cfg keep setups, and its containers and the host itself take g for GitHub.
func withSavedSetups(t *testing.T, g *fakeGitHub, cfg *HostConfig) {
	t.Helper()
	at := onDockerBridge(t, g, cfg)
	cfg.SavedCopies, cfg.SavedSetups, cfg.BuildPoll = true, true, 50*time.Millisecond
	cfg.gitConfig = [][2]string{{"url." + g.url + "/.insteadOf", "https://github.com/"}}
	eng, ok := cfg.Engine.(runImageEngine)
	if !ok {
		t.Fatal("the containers run no local image")
	}
	eng.env = map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "url.http://x-access-token:" + copyLogin + "@" + at + "/.insteadOf",
		"GIT_CONFIG_VALUE_0": "https://github.com/"}
	cfg.Engine = eng
}

// TestSavedSetupOnDocker is a saved setup for real: one run's start finds none, the host makes one in a container
// of its own on a network of its own, and the next run's start has it, with a Python virtual environment's
// kind of links, read-only directories and a database of its own. Nothing of the making is left. It needs what
// TestEnvironmentOnDocker needs.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestSavedSetupOnDocker -v ./internal/runner
func TestSavedSetupOnDocker(t *testing.T) {
	runs := []string{randomRunID(t), randomRunID(t)}
	g := newFakeGitHub(t)
	rig := newDockerRig(t, &runs, func(cfg *HostConfig) { withSavedSetups(t, g, cfg) })
	rig.server.account, rig.server.login = 7, copyLogin
	g.write(t, ".gitignore", "how\nvenv/\n")
	g.write(t, "setup.sh", `set -e
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -c 'CREATE TABLE widgets (n int)'
if [ -x venv/bin/sh ] && [ -e "$HOME/go/pkg/mod/m@v1/go.mod" ]; then echo warm > how; exit 0; fi
echo cold > how
mkdir -p venv/bin "$HOME/go/pkg/mod/m@v1" "$HOME/.cache"
ln -s /usr/bin/env venv/bin/env; ln -s /bin/sh venv/bin/sh; ln -s "$HOME/go/pkg/mod/m@v1" venv/mod
echo 'module m' > "$HOME/go/pkg/mod/m@v1/go.mod"; chmod 444 "$HOME/go/pkg/mod/m@v1/go.mod"; chmod 555 "$HOME/go/pkg/mod/m@v1"
head -c 20000000 /dev/urandom > "$HOME/.cache/big"
`)
	if err := os.MkdirAll(filepath.Join(g.src, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.write(t, EnvironmentFile, "version: 1\nservices:\n  - name: postgres\n    image: "+rig.image+"\n"+
		"    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}\n    command: [postgres, -c, fsync=off]\n"+
		"    ready: pg_isready -h 127.0.0.1 -U postgres -d app\n    memoryMB: 256\n"+
		"env: {DATABASE_URL: \"postgresql://postgres:postgres@postgres:5432/app\"}\n"+
		"setup: [sh ./setup.sh]\ncheck: venv/bin/sh -c 'cat venv/mod/go.mod' && test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT count(*) FROM widgets')\" = 0\n")
	g.push(t, "an environment")
	for i, want := range []struct{ detail, how string }{{"setup from nothing: " + noSavedSetup, "cold"}, {"setup from the saved copy: ", "warm"}} {
		rig.server.mu.Lock()
		rig.server.gen, rig.server.row, rig.server.reports = -1, nil, nil
		rig.server.mu.Unlock()
		if _, err := rig.m.Create(t.Context(), CreateSpec{RunID: runs[i], Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
			Repo: "https://github.com/acme/app", Branch: "wf-task-1", CPUs: 1, MemoryMB: 1024, NoPaseo: true}); err != nil {
			t.Fatal(err)
		}
		rig.m.bgDone.Wait()
		rig.server.mu.Lock()
		j := slices.IndexFunc(rig.server.reports, func(r phaseRow) bool { return r.Phase == PhaseSetup })
		detail := rig.server.reports[j].Detail
		rig.server.mu.Unlock()
		dir, _ := rig.m.runDir(runs[i])
		how, _ := os.ReadFile(filepath.Join(dir, "work/app/how"))
		if !strings.HasPrefix(detail, want.detail) || strings.TrimSpace(string(how)) != want.how {
			t.Fatalf("start %d: %q, %s", i+1, detail, how)
		}
		t.Logf("start %d: %s", i+1, detail)
	}
	built := rig.server.built()
	if len(built) != 1 || built[0].Result != SetupSaved || built[0].Bytes < 20e6 || !built[0].Removed || built[0].Memory <= 0 || built[0].Memory > 4<<30 {
		t.Fatalf("made %+v", built)
	}
	if left := dockerT(t, "ps", "-aq", "--filter", "label="+LabelRun+"="+built[0].ID); left != "" {
		t.Errorf("the making left containers %s", left)
	}
	n, _ := netfw.NamesFor(built[0].ID)
	if exec.Command("docker", "network", "inspect", n.Network).Run() == nil {
		t.Error("the making left its network")
	}
	if exists(filepath.Join(rig.m.setupBuildDir(), tryDirName)) {
		t.Error("the making left its directory")
	}
}

// TestOwnChecksOnDocker is a commit that brings a repository's first environment file, with a Postgres its
// checks need, in real containers: tried from inside the run's, checked at a gate and at a land in empty
// ones, with a database of their own, and landed. The checks look for what the run holds and find none
// of it, and nothing of theirs is left. It needs what TestEnvironmentOnDocker needs.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestOwnChecksOnDocker -v ./internal/runner
func TestOwnChecksOnDocker(t *testing.T) {
	id := randomRunID(t)
	runs := []string{id}
	rig := newDockerRig(t, &runs)
	const count = "test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT count(*) FROM widgets')\" = 0"
	_, src := repoWith(t, map[string]string{"README.md": "hello\n"})
	dir, err := rig.m.runDir(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(dir, "work", "app.git")
	gitT(t, dir, "clone", "-q", "--bare", filepath.Join(filepath.Dir(src), "app.git"), bare)
	res, err := rig.m.Create(t.Context(), CreateSpec{RunID: id, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: "file:///work/app.git", Branch: "wf-task-1", CPUs: 2, MemoryMB: 1024, NoPaseo: true, NoRestore: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work", "home", "login"), []byte("the run's login"), 0o600); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work", "app")
	look := "fail() { echo \"FOUND $1\"; exit 1; }\n" +
		"[ ! -e /run/intelligence/sock/" + AgentSockName + " ] || fail socket\n[ ! -e \"$HOME/login\" ] || fail login\n[ ! -e /work/app.git ] || fail origin\n" +
		"grep -q igt_setup /run/intelligence/sock/" + GatewayName + " || fail 'another token'\n" +
		"! env | grep -E '^PDW_|^INTELLIGENCE_(GATEWAY|AGENT|SECRET|RUN)' || fail settings\n" +
		"! grep -rlE 'irt_|igt_test|" + id + "' /run/intelligence/sock /work/home || fail credential\n" + count + "\n" +
		"git log -p origin/main..HEAD | grep -q '^+version: 1' || fail 'no change'\n"
	writeFiles(t, work, map[string]string{"look": look, GatesFile: "checks:\n  - {name: database, run: sh ./look}\n  - {name: public, run: 'test -n \"$APP\"', public: true}\n",
		EnvironmentFile: "version: 1\nservices:\n  - name: postgres\n    image: " + rig.image + "\n    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}\n" +
			"    command: [postgres, -c, fsync=off]\n    ready: pg_isready -h 127.0.0.1 -U postgres -d app\n    memoryMB: 256\n" +
			"env: {APP: new, DATABASE_URL: \"postgresql://postgres:postgres@postgres:5432/app\"}\n" +
			"setup:\n  - psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -c 'CREATE TABLE widgets (n int)'\ncheck: " + count + "\n"})
	gitT(t, work, "add", "-A")
	gitT(t, work, "commit", "-q", "-m", "a first setup")
	sha := gitT(t, work, "rev-parse", "HEAD")
	if g, err := rig.m.Gate(t.Context(), id, "own-gate-1", sha, nil, nil); err != nil || g.Passed() || !strings.HasPrefix(g.Checks[0].Output, RunTheTryFirst) {
		t.Fatalf("untried: %+v (%v)", g, err)
	}
	if out, err := exec.Command("docker", "exec", "--user", fmt.Sprint(os.Getuid()), "--workdir", "/work/app", res.Container, "intelligence", "environment", "try").CombinedOutput(); err != nil {
		t.Fatalf("the try: %v\n%s", err, out)
	}
	if g, err := rig.m.Gate(t.Context(), id, "own-gate-2", sha, nil, nil); err != nil || !g.Passed() || len(g.Checks) != 2 {
		t.Fatalf("the gate: %+v (%v)", g, err)
	}
	gen := 0
	// The host pushes, and knows the repository by another path than the container.
	rig.m.cfg.gitConfig = [][2]string{{"url.file://" + bare + ".insteadOf", "file:///work/app.git"}}
	l, err := rig.m.Land(t.Context(), LandRequest{RunID: id, RequestID: 1, CommandID: landCmd, Sha: sha, Generation: &gen})
	if err != nil || l.Outcome != LandLanded || !l.Rechecked || checkResults(l) != "database:pass,public:pass" || gitT(t, bare, "rev-parse", "main") != sha {
		t.Fatalf("the land: %+v (%v)", l, err)
	}
	tries := rig.server.tried()
	if len(tries) != 3 {
		t.Errorf("recorded %+v", tries)
	}
	for _, s := range tries {
		if left := dockerT(t, "ps", "-aq", "--filter", "label="+LabelRun+"="+s.ID); left != "" {
			t.Errorf("containers left of %+v: %s", s, left)
		}
		n, _ := netfw.NamesFor(s.ID)
		if exec.Command("docker", "network", "inspect", n.Network).Run() == nil {
			t.Errorf("a network left of %+v", s)
		}
	}
	if exists(filepath.Join(dir, tryDirName)) {
		t.Error("a directory is left")
	}
}
