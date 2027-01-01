package runner

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestBoxHostRelay(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	h := g.m.Boxes()
	defer h.Close()
	a := boxwire.Assignment{ID: testShell, Session: testRun, Generation: 1, Image: shellImage + strings.Repeat("1", 64), Providers: []string{"claude", "codex"}, Phase: "starting"}
	ctx := t.Context()
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	name, _ := ContainerName(a.ID, 1)
	spec := g.eng.spec(name)
	if spec.Cmd[1] != "box" || spec.Env[EnvAgentSock] != "" {
		t.Fatalf("wrong entrypoint")
	}
	dir := spec.Mounts[1].Source
	if _, err := os.Stat(filepath.Join(dir, GatewayName)); !os.IsNotExist(err) {
		t.Fatal("gateway token on guest mount")
	}
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", filepath.Join(dir, "relay.sock"))
	}}}
	resp, err := client.Get("http://example.invalid/pdw/api/tools")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "{}" {
		t.Errorf("relay status %d", resp.StatusCode)
	}
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if g.called("/api/v2/shells/"+testRun+"/credentials") != 1 {
		t.Fatal("duplicate start")
	}
}

func TestBoxOwnerBoundaries(t *testing.T) {
	t.Parallel()
	g := newShellRig(t)
	h := g.m.Boxes()
	defer h.Close()
	a := boxwire.Assignment{ID: testShell, RunID: testRun, Generation: 1, CPUs: 1, MemoryMB: 512, Image: shellImage + strings.Repeat("1", 64), Providers: []string{"claude", "codex"}, Phase: "starting"}
	ctx := t.Context()
	mixed := a
	mixed.Session = testRun
	if h.Start(ctx, mixed) == nil {
		t.Fatal("mixed credentials")
	}
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if g.called("/api/v2/runs/"+testRun+"/credentials") != 1 || g.called("/api/v2/shells") != 0 {
		t.Fatal("wrong root")
	}
	name, _ := ContainerName(a.ID, 1)
	spec := g.eng.spec(name)
	if spec.CPUs != 1 || spec.MemoryMB != 512 {
		t.Fatal("wrong admission")
	}
	if len(h.phoneSources()) != 0 {
		t.Fatal("workflow exposed to phone")
	}
	personal := a
	personal.RunID = ""
	personal.Session = testRun
	if err := h.Start(ctx, personal); err == nil {
		t.Fatal("personal rejoin")
	}
	if _, err := h.Stop(ctx, personal); err == nil {
		t.Fatal("personal stop")
	}
	if _, err := h.Exec(ctx, personal, "term", []string{"true"}, io.Discard, io.Discard); err == nil {
		t.Fatal("personal workflow exec")
	}
	if _, err := h.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
}
