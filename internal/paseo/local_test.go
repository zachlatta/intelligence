package paseo_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func writeHome(t *testing.T, home, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// shortDir is a directory whose paths fit a Unix socket's 107 bytes.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pso")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// Paseo 0.22 and later publish an owner socket in paseo.pid (ownerEndpoint) and no longer write
// the local credential: a connection on that socket is the owner's, with no credential.
func TestLocalTargetUsesTheOwnerSocket(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, "paseo.pid", `{"pid": 1, "listen": "0.0.0.0:6767", "ownerEndpoint": "/run/user/1000/paseo/owner-0123456789abcdef.sock", "serverId": "srv_x"}`)
	tgt, err := LocalTarget(home, "intelligence-host")
	if err != nil {
		t.Fatal(err)
	}
	if tgt.Socket != "/run/user/1000/paseo/owner-0123456789abcdef.sock" || tgt.URL != "ws://localhost/ws" || tgt.Token != "" || tgt.ClientID != "intelligence-host" {
		t.Errorf("target = %+v, want the owner socket with no credential", tgt)
	}

	// a local credential left from an older daemon is not used: 0.22's TCP listener refuses it
	writeHome(t, home, "local-credential", token+"\n")
	if tgt, err := LocalTarget(home, "x"); err != nil || tgt.Socket == "" || tgt.Token != "" {
		t.Errorf("with a stale credential: target = %+v, err = %v", tgt, err)
	}

	// a daemon with no TCP listener at all is still reachable
	writeHome(t, home, "paseo.pid", `{"pid": 1, "listen": null, "ownerEndpoint": "/tmp/paseo-1000/owner-0123456789abcdef.sock"}`)
	if tgt, err := LocalTarget(home, "x"); err != nil || tgt.Socket != "/tmp/paseo-1000/owner-0123456789abcdef.sock" {
		t.Errorf("with no listen: target = %+v, err = %v", tgt, err)
	}

	// Windows named pipes are not Unix sockets
	writeHome(t, home, "paseo.pid", `{"pid": 1, "listen": "127.0.0.1:6767", "ownerEndpoint": "\\\\.\\pipe\\paseo-owner-00"}`)
	if _, err := LocalTarget(home, "x"); err == nil || !strings.Contains(err.Error(), "owner endpoint") {
		t.Errorf("a named pipe owner endpoint: err = %v", err)
	}
}

// A daemon before 0.22 has no owner socket: its TCP listener takes the local credential.
func TestLocalTargetFallsBackToTheLocalCredential(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, "paseo.pid", `{"pid": 1, "listen": "127.0.0.1:6767", "serverId": "srv_x"}`)
	if _, err := LocalTarget(home, "x"); err == nil || !strings.Contains(err.Error(), "local credential") || !strings.Contains(err.Error(), "owner endpoint") {
		t.Errorf("neither an owner endpoint nor a credential: err = %v", err)
	}
	writeHome(t, home, "local-credential", token+"\n")
	tgt, err := LocalTarget(home, "x")
	if err != nil {
		t.Fatal(err)
	}
	if tgt.Socket != "" || tgt.URL != "ws://127.0.0.1:6767/ws" || tgt.Token != token {
		t.Errorf("target = %+v", tgt)
	}
}

// An in-place upgrade from 0.21 keeps the old supervisor, which leaves ownerEndpoint out of
// paseo.pid; the 0.22 worker it runs publishes its socket in worker-owner-endpoint.json instead.
// The record counts only for that supervisor and server, while its worker runs.
func TestLocalTargetReadsTheWorkerOwnerEndpointUnderAnOldSupervisor(t *testing.T) {
	t.Parallel()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Skip("no true:", err)
	}
	me := os.Getpid()
	bootID := ""
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		bootID = strings.TrimSpace(string(b))
	}
	record := func(pid, supervisor int, server, boot string) string {
		r := map[string]any{"pid": pid, "supervisorPid": supervisor, "serverId": server,
			"ownerEndpoint": "/tmp/paseo-1000/owner-fedcba9876543210.sock", "startedAt": "2026-12-19T14:08:55.677Z"}
		if boot != "" {
			r["bootId"] = boot
		}
		b, _ := json.Marshal(r)
		return string(b)
	}
	for _, tc := range []struct {
		name, record string
		want         bool
	}{
		{"its worker runs", record(me, 4242, "srv_x", bootID), true},
		{"no boot id", record(me, 4242, "srv_x", ""), true},
		{"another supervisor's", record(me, 4243, "srv_x", bootID), false},
		{"another server's", record(me, 4242, "srv_y", bootID), false},
		{"its worker is gone", record(gone.Process.Pid, 4242, "srv_x", bootID), false},
		{"not a record", `{"pid": "x"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeHome(t, home, "paseo.pid", `{"pid": 4242, "listen": "0.0.0.0:6767", "serverId": "srv_x"}`)
			writeHome(t, home, "local-credential", token)
			writeHome(t, home, "worker-owner-endpoint.json", tc.record)
			tgt, err := LocalTarget(home, "x")
			if err != nil {
				t.Fatal(err)
			}
			if got := tgt.Socket == "/tmp/paseo-1000/owner-fedcba9876543210.sock" && tgt.Token == ""; got != tc.want {
				t.Errorf("target = %+v, want the worker's socket: %v", tgt, tc.want)
			}
		})
	}
	if bootID != "" {
		home := t.TempDir()
		writeHome(t, home, "paseo.pid", `{"pid": 4242, "listen": "0.0.0.0:6767", "serverId": "srv_x"}`)
		writeHome(t, home, "local-credential", token)
		writeHome(t, home, "worker-owner-endpoint.json", record(me, 4242, "srv_x", "another-boot"))
		if tgt, _ := LocalTarget(home, "x"); tgt.Socket != "" {
			t.Errorf("a record from another boot was used: %+v", tgt)
		}
	}
}

// End to end against a daemon that, like Paseo 0.22, admits the owner only on its owner socket.
func TestDialTheOwnerSocketFromPaseoPid(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.RefuseLocalCredential()
	sock := filepath.Join(shortDir(t), "owner.sock")
	f.ServeOwnerSocket(sock)
	u, err := url.Parse(f.URL())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	writeHome(t, home, "paseo.pid", fmt.Sprintf(`{"pid": 1, "listen": %q, "ownerEndpoint": %q, "serverId": "srv_test"}`, u.Host, sock))
	writeHome(t, home, "local-credential", token) // left behind by an older daemon

	tgt, err := LocalTarget(home, "intelligence-host")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx5(t), tgt)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.DaemonStatus(ctx5(t)); err != nil {
		t.Fatalf("a request over the owner socket: %v", err)
	}
	hellos := f.Hellos()
	if len(hellos) != 1 {
		t.Fatalf("hellos = %d", len(hellos))
	}
	if _, ok := hellos[0]["auth"]; ok {
		t.Errorf("the hello on the owner socket sent a credential: %v", hellos[0]["auth"])
	}

	// the TCP listener refuses the local credential, as 0.22's does: that is why it is not used
	if _, err := Dial(ctx5(t), Target{URL: f.URL(), Token: token, ClientID: "x"}); err == nil {
		t.Errorf("the fake's TCP listener took the local credential")
	}
}
