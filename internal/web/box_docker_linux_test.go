package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

func TestPersonalBoxOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, _ := botDockerTools(t, fence)
	g, ch := newPDWRigWith(t, func(cfg *runner.HostConfig) {
		cfg.Engine, cfg.Network, cfg.Binary = runner.Docker{}, fence, bin
	}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	acct := g.h.acct.ID
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw"}); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	_, digest, _ := strings.Cut(image, "@")
	ownerExec(t, g.d, "DELETE FROM runtime_images")
	publishTestImage(t, g.d, digest)
	ownerExec(t, g.d, "UPDATE runtime_images SET image_ref=$1", image)
	host := openStream(t, g.h, "host-a")
	ownerExec(t, g.d, "UPDATE hosts SET box_ready_at=now(),online_since=now()-interval '1 hour',last_seen=now(),lifecycle='ready'")
	api := func(path string, in, out any) {
		t.Helper()
		body, _ := json.Marshal(in)
		r := call(t, g.h, http.MethodPost, "/api/boxes"+path, string(body), hostJSON(g.key))
		if r.Code/100 != 2 {
			t.Fatalf("%s returned %d", path, r.Code)
		}
		if out != nil {
			if err := json.Unmarshal(r.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var b box.Status
	api("", boxwire.Action{Request: uuid.NewString()}, &b)
	if b.Phase != "starting" {
		t.Fatalf("phase %s: %s", b.Phase, b.Reason)
	}
	h := g.m.PersonalBoxes()
	defer h.Close()
	var jobs []boxwire.Assignment
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 {
		t.Fatal("no assignment")
	}
	a := jobs[0]
	removed := false
	defer func() {
		if removed {
			return
		}
		if _, err := h.Stop(t.Context(), a); err != nil {
			t.Error(err)
		}
	}()
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := h.WaitReady(ctx, a); err != nil {
		t.Fatal(err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 1, Phase: "running"}, nil)
	first, _ := runner.ContainerName(a.ID, 1)
	activity := filepath.Join(g.cfg.StateDir, "boxes", a.ID, "1", "io", "activity")
	waitActivity := func(want string) {
		t.Helper()
		for until := time.Now().Add(15 * time.Second); time.Now().Before(until); {
			if data, err := os.ReadFile(activity); err == nil && string(data) == want {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		info, _ := docker(ctx, "exec", first, "ps", "-eo", "pid,ppid,comm")
		t.Fatalf("guest never reported %s: %s", want, info)
	}
	waitActivity("idle")
	if _, err := docker(ctx, "exec", "-d", first, "sleep", "8"); err != nil {
		t.Fatal(err)
	}
	waitActivity("busy")
	waitActivity("idle")
	var ticket boxwire.Ticket
	api("/"+b.ID+"/exec", boxwire.Action{Generation: 1, Args: []string{"bash", "-ec", `test "$PASEO_HOME" = /work/.paseo
 test ! -e /run/intelligence/sock/gateway.json
 for tool in claude codex agy paseo; do command -v "$tool" >/dev/null; done
 curl -fsS -H "Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN" -H 'Content-Type: application/json' -d '{"name":"start-here","format":"markdown"}' "$PDW_API_URL/api/tools/skills__skill_read" | grep -q 'Start here'
 echo saved > /work/file
 echo ready`}}, &ticket)
	ws, err := boxwire.Dial(ctx, g.cfg.Server, g.key, ticket.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	f, err := host.ReadFrame(ctx)
	if err != nil || f.Box == nil {
		t.Fatalf("control %v", err)
	}
	go h.Display(ctx, *f.Box)
	var result string
	for {
		p, err := boxwire.Receive(ctx, ws, true)
		if err != nil {
			t.Fatal(err)
		}
		if p[1] == boxwire.Exit {
			if boxwire.Code(p) != 0 || !strings.Contains(result, "ready") {
				t.Fatalf("exec failed %d", boxwire.Code(p))
			}
			break
		}
		if p[1] == boxwire.Output {
			result += string(p[2:])
		}
	}
	api("/"+b.ID+"/stop", boxwire.Action{Generation: 1}, nil)
	hash, err := h.Stop(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 1, Phase: "stopped", Manifest: hash}, nil)
	if g.count("SELECT count(*) FROM run_credentials WHERE shell_id IS NOT NULL AND revoked_at IS NULL") != 0 {
		t.Error("credential survived stop")
	}
	api("/"+b.ID+"/resume", boxwire.Action{Generation: 1}, nil)
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 || jobs[0].Generation != 2 || jobs[0].Session == a.Session {
		t.Fatal("no fresh generation")
	}
	a = jobs[0]
	if err := h.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := h.WaitReady(ctx, a); err != nil {
		t.Fatal(err)
	}
	name, _ := runner.ContainerName(a.ID, 2)
	out, err := docker(ctx, "exec", name, "cat", "/work/file")
	if err != nil || strings.TrimSpace(out) != "saved" {
		t.Fatal("disk not preserved")
	}

	api("/report", boxwire.Report{ID: b.ID, Generation: 2, Phase: "running"}, nil)
	if _, err := docker(ctx, "exec", name, "sh", "-ec", "mkdir -p /work/go/pkg/mod/x; touch /work/go/pkg/mod/x/go.mod; chmod 444 /work/go/pkg/mod/x/go.mod; chmod 555 /work/go/pkg/mod/x"); err != nil {
		t.Fatal(err)
	}
	api("/"+b.ID+"/stop", boxwire.Action{Generation: 2}, nil)
	hash, err = h.Stop(ctx, a)
	if err != nil || hash == "" {
		t.Fatalf("stop: %v", err)
	}
	api("/report", boxwire.Report{ID: b.ID, Generation: 2, Phase: "stopped", Manifest: hash}, nil)
	path := "/" + b.ID + "/remove"
	if r := call(t, g.h, http.MethodPost, "/api/boxes"+path, `{"Generation":2}`, hostJSON(g.key)); r.Code != 409 {
		t.Fatal("unconfirmed discard")
	}
	api(path, boxwire.Action{Generation: 2, Manifest: hash}, nil)
	if g.count("SELECT count(*) FROM box_bookings WHERE host='host-a'") != 1 {
		t.Fatal("released booking before discard")
	}
	api("/sync", struct{}{}, &jobs)
	if len(jobs) != 1 || jobs[0].Phase != "removing" {
		t.Fatalf("no discard assignment")
	}
	h.Reconcile(ctx, jobs[0])
	if g.count("SELECT count(*) FROM box_bookings WHERE host='host-a'") != 0 {
		t.Fatal("discard retained booking")
	}
	removed = true
}
