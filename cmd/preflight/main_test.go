package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/preflight"
)

// On a host whose client has connected, another host in the account is flagged by name with no
// setup: the client wrote the account's hosts to fleet-hosts, and preflight reads them.
func TestAnotherFleetHostsNameIsFlaggedWithNoSetup(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	home := t.TempDir()
	if err := hostclient.WriteFleetHosts(filepath.Join(home, ".config", "intelligence", hostclient.FleetHostsFileName),
		[]string{"host-a", "host-b.local"}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home}
	private := privateStrings(func(k string) string { return env[k] }, func() (string, error) { return "host-a", nil })
	for _, want := range []string{"host-a", "host-b"} {
		if !slices.Contains(private, want) {
			t.Fatalf("private strings %q lack %q", private, want)
		}
	}

	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=someone", "-c", "user.email=someone@example.com",
			"-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("# fixture\n"), 0o644)
	git("add", ".")
	git("commit", "-q", "-m", "base")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("# fixture\n\nDeployed from host-b.\n"), 0o644)
	git("commit", "-q", "-am", "docs")

	res, err := preflight.Run(context.Background(), preflight.Options{Root: repo, Base: "origin/main", Bun: "-", Private: private, NoFetch: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Check != preflight.CheckPrivate {
			continue
		}
		for _, p := range r.Problems {
			if p.Where == "README.md:3" && strings.Contains(p.Reason, `private-string "host-b"`) {
				return
			}
		}
		t.Fatalf("host-b not flagged: %+v", r)
	}
	t.Fatal("no private check")
}

// With no host client set up (a laptop, CI), preflight still runs on the hostname alone.
func TestPrivateStringsWithNothingConfigured(t *testing.T) {
	env := map[string]string{"HOME": t.TempDir()}
	got := privateStrings(func(k string) string { return env[k] }, func() (string, error) { return "localhost", nil })
	if len(got) != 0 {
		t.Errorf("private strings = %q, want none", got)
	}
}

// A host name too short or too generic to be anyone's in particular (the first label of a
// machine's default hostname, say) would flag ordinary words in every commit, so the fleet hosts
// file's names pass the same filter as this host's own. A person's own private strings are kept
// as written.
func TestShortAndGenericFleetHostNamesAreSkipped(t *testing.T) {
	home := t.TempDir()
	if err := hostclient.WriteFleetHosts(filepath.Join(home, ".config", "intelligence", hostclient.FleetHostsFileName),
		[]string{"host-a", "ab", "localhost", "ubuntu.local", "raspberrypi"}); err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(home, "mine")
	if err := os.WriteFile(own, []byte("xy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "PREFLIGHT_PRIVATE_STRINGS": own}
	got := privateStrings(func(k string) string { return env[k] }, func() (string, error) { return "localhost", nil })
	slices.Sort(got)
	if want := []string{"host-a", "ubuntu.local", "xy"}; !slices.Equal(got, want) {
		t.Errorf("private strings = %q, want %q", got, want)
	}
}

func TestFleetHostsFileIsTheHostClients(t *testing.T) {
	if fleetHostsFile != hostclient.FleetHostsFileName {
		t.Errorf("fleetHostsFile = %q, hostclient writes %q", fleetHostsFile, hostclient.FleetHostsFileName)
	}
}
