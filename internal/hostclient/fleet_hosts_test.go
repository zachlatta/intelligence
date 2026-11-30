package hostclient

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The hello's account hosts land in the fleet hosts file, where preflight reads them as private
// strings, so another host's name is caught with no setup on this one.
func TestLinkWritesTheAccountsHostsFromTheHello(t *testing.T) {
	s := newStreamServer(t)
	s.hosts = []string{"host-a", "host-b.local"}
	file := filepath.Join(t.TempDir(), "intelligence", FleetHostsFileName)
	l := &Link{Server: s.srv.URL, Token: "tok", Host: "host", RetryEvery: 20 * time.Millisecond, AckTimeout: 300 * time.Millisecond,
		FleetHostsFile: file}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go l.Run(ctx)
	connected(t, l)
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		lines[line] = true
	}
	for _, want := range []string{"host-a", "host-b.local", "host-b"} {
		if !lines[want] {
			t.Errorf("fleet hosts file lacks %q:\n%s", want, b)
		}
	}
}

// A server that sends no hosts (an older one) leaves the last list alone rather than emptying it.
func TestWriteFleetHostsKeepsTheLastListWhenTheServerSendsNone(t *testing.T) {
	file := filepath.Join(t.TempDir(), FleetHostsFileName)
	if err := WriteFleetHosts(file, []string{"host-a"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteFleetHosts(file, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); !strings.Contains(string(b), "\nhost-a\n") {
		t.Errorf("file = %q, want host-a kept", b)
	}
}
