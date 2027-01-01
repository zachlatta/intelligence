//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func TestBoxProviderActivity(t *testing.T) {
	t.Parallel()
	// Model the guest PID namespace independently of processes on the test host.
	home, proc := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(home, "paseo.pid"), `{"pid":10}`)
	writeFile(t, filepath.Join(home, "worker-owner-endpoint.json"), `{"supervisorPid":10,"pid":11}`)
	for _, pid := range []int{1, os.Getpid(), 10, 11} {
		if err := os.MkdirAll(filepath.Join(proc, strconv.Itoa(pid)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pool := terminalPool{daemonHome: home}
	check := func(name string, want bool, agents ...paseo.Agent) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			report := pool.activity(proc)
			if got := boxAgentsBusy(report, agents); got != want {
				t.Errorf("busy = %v, want %v, report %q", got, want, report)
			}
		})
	}
	codex := paseo.Agent{ID: "one", Provider: "codex", Status: "idle"}
	check("no provider", false, codex)
	check("unknown status", true, paseo.Agent{ID: "new", Status: "unknown"})
	check("initializing", true, paseo.Agent{ID: "new", Status: "initializing"})
	check("closed", false, paseo.Agent{ID: "old", Status: "closed"})
	child := func(pid, parent, command, id string) {
		dir := filepath.Join(proc, pid)
		writeFile(t, filepath.Join(dir, "stat"), pid+" (worker) S "+parent+" 1 1 0 -1")
		writeFile(t, filepath.Join(dir, "cmdline"), command+"\x00")
		writeFile(t, filepath.Join(dir, "environ"), "PASEO_AGENT_ID="+id+"\x00")
	}
	child("20", "11", "codex\x00app-server", "one")
	check("idle codex", false, codex)
	child("12", "11", "node\x00-e\x00Process launcher helper is not ready; pruneDeadDetachedGroups", "")
	child("20", "12", "codex\x00app-server", "one")
	check("idle codex via launcher", false, codex)
	child("20", "12", "sleep\x0060", "one")
	check("launcher job", true, codex)
	child("20", "12", "codex\x00app-server", "one")
	check("missing agent", true)
	check("different agent", true, paseo.Agent{ID: "two", Provider: "codex", Status: "idle"})
	check("different provider", true, paseo.Agent{ID: "one", Provider: "claude", Status: "idle"})
	for _, status := range []string{"running", "initializing", "closed", "unknown"} {
		a := codex
		a.Status = status
		check("provider "+status, true, a)
	}
	waiting := codex
	waiting.BackgroundWork.Count = 1
	check("background work", true, waiting)
	waiting = codex
	waiting.PendingPermissions = []paseo.Permission{{}}
	check("permission", true, waiting)
	check("other running agent", true, codex, paseo.Agent{ID: "other", Status: "running"})
	child("20", "11", "codex\x00exec", "one")
	check("other command", true, codex)
	child("20", "1", "codex\x00app-server", "one")
	check("detached app server", true, codex)
	child("20", "11", "codex\x00app-server", "")
	check("missing identity", true, codex)
	child("20", "11", "codex\x00app-server", "one")
	claude := paseo.Agent{ID: "two", Provider: "claude", Status: "idle"}
	child("21", "12", "claude\x00--input-format\x00stream-json", "two")
	check("two idle providers", false, codex, claude)
	child("22", "12", "codex\x00app-server", "one")
	check("duplicate provider", true, codex, claude)
	child("22", "20", "sleep\x0060", "one")
	check("inherited identity", true, codex, claude)
	child("22", "21", "codex\x00app-server", "one")
	check("nested provider", true, codex, claude)
	child("22", "1", "sleep\x0060", "one")
	check("orphan job", true, codex, claude)
	writeFile(t, filepath.Join(proc, "22", "stat"), "")
	check("unreadable process", true, codex, claude)
	if err := os.Rename(filepath.Join(proc, "22"), filepath.Join(home, "exited")); err != nil {
		t.Fatal(err)
	}
	check("jobs finished", false, codex, claude)
	writeFile(t, filepath.Join(home, "worker-owner-endpoint.json"), "{")
	check("unknown worker", true, codex, claude)
	for _, report := range []string{"", "null", "{}", "{"} {
		if !boxAgentsBusy(report, []paseo.Agent{codex}) {
			t.Errorf("invalid report %q counted idle", report)
		}
	}
}
