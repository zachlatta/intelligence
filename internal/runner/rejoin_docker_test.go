package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// clientProcess is what the host client of TestAReplacedHostClientOnDocker needs, in clientProcessEnv.
type clientProcess struct {
	State, Server, Binary, Image string
	NFT                          []string
	Spec                         CreateSpec
}

const clientProcessEnv = "INTELLIGENCE_TEST_HOST_CLIENT"

// TestHostClientProcess is that host client, in a process of its own; by itself it is nothing.
func TestHostClientProcess(t *testing.T) {
	raw := os.Getenv(clientProcessEnv)
	if raw == "" {
		t.Skip("only for TestAReplacedHostClientOnDocker")
	}
	var p clientProcess
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(HostConfig{StateDir: p.State, Server: p.Server, Key: func() (string, error) { return "hk_test", nil },
		Engine: runImageEngine{image: p.Image}, Network: &netfw.Manager{NFT: p.NFT}, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Binary: p.Binary, Heartbeat: time.Hour, StopGrace: 5 * time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Create(context.Background(), p.Spec)
	t.Fatalf("not replaced: %v", err)
}

// TestAReplacedHostClientOnDocker is an update of the host client for real: its process is killed while the setup
// runs in a real container with a real Postgres, and the next one gets the create command again. The container,
// its service with its data, and the one setup go on to the check and ready. It needs what
// TestEnvironmentOnDocker needs.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestAReplacedHostClientOnDocker -v ./internal/runner
func TestAReplacedHostClientOnDocker(t *testing.T) {
	runs := []string{randomRunID(t)}
	rig := newDockerRig(t, &runs)
	_, src := repoWith(t, map[string]string{EnvironmentFile: "version: 1\nservices:\n  - name: postgres\n    image: " + rig.image + "\n" +
		"    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}\n    command: [postgres, -c, fsync=off]\n" +
		"    ready: pg_isready -h 127.0.0.1 -U postgres -d app\n    memoryMB: 256\n" +
		"env: {DATABASE_URL: \"postgresql://postgres:postgres@postgres:5432/app\"}\n" +
		"setup:\n  - psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -c 'CREATE TABLE widgets (n int)'\n" + // fails a second time
		"  - echo x >> setups; while [ ! -e go-on ]; do sleep 0.05; done\n" +
		"check: echo x >> checks; test \"$(psql \"$DATABASE_URL\" -tAc 'SELECT count(*) FROM widgets')\" = 0\n"})
	dir, err := rig.m.runDir(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "clone", "-q", "--bare", filepath.Join(filepath.Dir(src), "app.git"), filepath.Join(dir, "work", "app.git"))
	spec := CreateSpec{RunID: runs[0], Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
		Repo: "file:///work/app.git", Branch: "wf-task-1", CPUs: 2, MemoryMB: 1024, NoPaseo: true, NoRestore: true}
	fence, ok := rig.m.cfg.Network.(*netfw.Manager)
	if !ok {
		t.Fatal("no fence")
	}
	raw, err := json.Marshal(clientProcess{State: rig.state, Server: rig.m.cfg.Server, Binary: rig.m.cfg.Binary, Image: rig.runImage, NFT: fence.NFT, Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	old := exec.Command(os.Args[0], "-test.run=^TestHostClientProcess$", "-test.v")
	old.Env, old.Stdout, old.Stderr = append(os.Environ(), clientProcessEnv+"="+string(raw)), &out, &out
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- old.Wait() }()
	lines := func(name string) int {
		b, _ := os.ReadFile(filepath.Join(dir, "work", "app", name))
		return bytes.Count(b, []byte("\n"))
	}
	for deadline := time.Now().Add(2 * time.Minute); lines("setups") == 0; time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-ended:
			t.Fatalf("the first host client: %v\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = old.Process.Kill()
			t.Fatal("no setup")
		}
	}
	time.Sleep(500 * time.Millisecond)
	if err := old.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := <-ended; !errors.As(err, &exit) {
		t.Fatalf("the first host client: %v", err)
	}
	ids := func() string {
		return dockerT(t, "ps", "-q", "--no-trunc", "--filter", "label="+LabelRun+"="+runs[0])
	}
	before := ids()
	if len(strings.Fields(before)) != 2 {
		t.Fatalf("running: %q", before)
	}

	if err := rig.m.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := rig.m.Create(t.Context(), spec); done <- err }()
	time.Sleep(time.Second)
	if err := os.WriteFile(filepath.Join(dir, "work", "app", "go-on"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if after := ids(); after != before {
		t.Errorf("the containers were %q and are %q", before, after)
	}
	if lines("setups") != 1 || lines("checks") != 1 {
		t.Errorf("%d setups, %d checks", lines("setups"), lines("checks"))
	}
	if want := []string{PhaseCreating, PhaseCloning, PhaseServices, PhaseSetup, PhaseCheck, PhaseReady}; !slices.Equal(rig.server.phases(), want) {
		t.Errorf("phases %v, want %v", rig.server.phases(), want)
	}
}
