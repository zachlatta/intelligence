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

// The hello's private repositories and recent ids land in their files, where the commit hooks and
// preflight read them, and a private_strings frame replaces them while the stream is up (a run made
// since the hello). A hello with none, from an older server, keeps the last.
func TestLinkWritesPrivateReposAndRecentIDs(t *testing.T) {
	s := newStreamServer(t)
	s.priv = &FleetPrivate{Repos: []string{"example-org/example-private"},
		IDs:     []RecentID{{Kind: "run", ID: "a1b2c3d4-e5f6-4a0b-8c9d-0e1f2a3b4c5d"}},
		Secrets: []string{"billing/API_KEY", "bad\nname"}}
	dir := filepath.Join(t.TempDir(), "intelligence")
	repos, ids := filepath.Join(dir, PrivateReposFileName), filepath.Join(dir, RecentIDsFileName)
	secrets := filepath.Join(dir, SecretNamesFileName)
	l := &Link{Server: s.srv.URL, Token: "tok", Host: "host", RetryEvery: 20 * time.Millisecond, AckTimeout: 300 * time.Millisecond,
		PrivateReposFile: repos, RecentIDsFile: ids, SecretNamesFile: secrets}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go l.Run(ctx)
	connected(t, l)
	has := func(file, want string) bool {
		b, _ := os.ReadFile(file)
		return strings.Contains(string(b), "\n"+want+"\n")
	}
	if !has(repos, "example-org/example-private") {
		t.Errorf("private repos file lacks the repository")
	}
	if !has(ids, "run a1b2c3d4-e5f6-4a0b-8c9d-0e1f2a3b4c5d") {
		t.Errorf("recent ids file lacks the run")
	}
	if !has(secrets, "billing/API_KEY") {
		t.Errorf("secret names file lacks the name")
	}
	if b, _ := os.ReadFile(secrets); strings.Contains(string(b), "bad") {
		t.Errorf("secret names file holds a name with a newline:\n%s", b)
	}
	s.push(Frame{Type: PrivateStringsFrame, Private: &FleetPrivate{Repos: []string{"example-org/example-private"},
		IDs: []RecentID{{Kind: "proposal", ID: "b2c3d4e5-f6a7-4b1c-9d0e-1f2a3b4c5d6e"}}}})
	deadline := time.Now().Add(5 * time.Second)
	for !has(ids, "proposal b2c3d4e5-f6a7-4b1c-9d0e-1f2a3b4c5d6e") {
		if time.Now().After(deadline) {
			t.Fatal("private_strings frame not written")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := WritePrivate(PrivateFiles{Repos: repos, IDs: ids, Secrets: secrets}, nil); err != nil {
		t.Fatal(err)
	}
	if !has(repos, "example-org/example-private") || !has(secrets, "billing/API_KEY") {
		t.Errorf("a hello with none emptied the private files")
	}
}
