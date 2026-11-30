package web

import (
	"slices"
	"testing"
)

// A host's hello names every host in its account, by fleet name and machine hostname, so
// preflight on that host can keep the others' names out of a public repository with no setup.
// Another account's hosts are not its to know.
func TestHelloNamesTheAccountsHosts(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport()) // host-1, machine hostname host-1
	rep := wfReport()
	rep.Name, rep.Paseo.Hostname = "host-2", "host-b.local"
	sendReport(t, h, rep)
	otherAccount(t, h, d) // other-host, in another account

	got := openStream(t, h, "host-1").hello.Hosts
	for _, want := range []string{"host-1", "host-2", "host-b.local"} {
		if !slices.Contains(got, want) {
			t.Errorf("hello hosts %q lack %q", got, want)
		}
	}
	if slices.Contains(got, "other-host") {
		t.Errorf("hello hosts %q name another account's host", got)
	}
}
