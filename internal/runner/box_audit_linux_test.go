package runner

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestBoxTerminalCapacity(t *testing.T) {
	t.Parallel()
	pool := terminalPool{ctx: t.Context(), dir: t.TempDir(), sessions: map[string]*boxTerminal{}}
	// Leave just one free slot. None of the live sessions can be evicted.
	for i := range 127 {
		pool.sessions[string(rune(256+i))] = new(boxTerminal)
	}
	for _, id := range []string{"first", "second"} {
		a, b := net.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); pool.serve(b) }()
		if err := a.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(boxwire.Request{ID: id, Args: []string{"true"}})
		if err != nil {
			t.Fatal(err)
		}
		if err = boxwire.Write(a, boxwire.Frame(boxwire.Open, body)); err != nil {
			t.Fatal(err)
		}
		p, err := boxwire.Read(a)
		if err != nil || p[1] != boxwire.Exit || boxwire.Code(p) != 0 {
			t.Fatalf("%s command blocked after previous exit: %v %v", id, p, err)
		}
		a.Close()
		<-done
	}
}

func TestBoxStaleStop(t *testing.T) {
	t.Parallel()
	h := newShellRig(t).m.PersonalBoxes()
	defer h.Close()
	root := h.root(testShell)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := claimBoxDisk(root, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Stop(t.Context(), boxwire.Assignment{ID: testShell, Generation: 1, Fresh: true}); err == nil {
		t.Fatal("stale stop")
	}
	if _, err := os.Stat(filepath.Join(root, "work")); !os.IsNotExist(err) {
		t.Error("stale stop created an empty workspace")
	}
}

func TestBoxDiscardCleanup(t *testing.T) {
	t.Parallel()
	h := newShellRig(t).m.PersonalBoxes()
	defer h.Close()
	root := h.root(testShell)
	work := filepath.Join(root, "work")
	ioDir := filepath.Join(root, "1", "io")
	for _, dir := range []string{work, ioDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := claimBoxDisk(root, 1); err != nil {
		t.Fatal(err)
	}
	hash, err := boxManifest(work)
	if err != nil {
		t.Fatal(err)
	}
	a := boxwire.Assignment{ID: testShell, Generation: 1, Manifest: hash, Fresh: true}
	if _, err := h.remove(a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ioDir); !os.IsNotExist(err) {
		t.Error("discard retained guest I/O")
	}
	if _, err := h.Stop(t.Context(), a); err == nil {
		t.Error("stop after discard")
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Error("delayed stop recreated discarded workspace")
	}
}
