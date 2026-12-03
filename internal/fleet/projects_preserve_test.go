package fleet

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// hostRepositories counts the repositories host_repositories lists for host-1.
func hostRepositories(t *testing.T, d dbtest.DB) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM host_repositories WHERE host = 'host-1'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A host's link to its Paseo daemon can drop for a minute while the daemon keeps running. The
// host's reports through it said "not connected" and, as a disconnected report has nothing to
// list, no projects, and the server took that as the host having no
// repositories at all: a dependent run released in that minute failed start-time validation with
// "the host has reported none yet". A disconnected report keeps the host's last projects, as it
// keeps its providers; the next connected report replaces them.
func TestADisconnectedReportKeepsTheHostsRepositories(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Now().UTC().Truncate(time.Second)
	connected := hostclient.Report{Name: "host-1", CollectedAt: now, Paseo: hostclient.PaseoStatus{Connected: true,
		Projects: []hostclient.Project{
			{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app"},
			{ID: "p2", Name: "warehouse", Kind: "git", Directory: "/w/warehouse"},
		}}}
	if err := r.Record(ctx, connected, now); err != nil {
		t.Fatal(err)
	}
	if got := hostRepositories(t, d); got != 2 {
		t.Fatalf("host_repositories = %d, want 2", got)
	}

	dropped := hostclient.Report{Name: "host-1", CollectedAt: now.Add(5 * time.Second),
		Paseo: hostclient.PaseoStatus{Error: "connecting to the Paseo daemon"}}
	if err := r.Record(ctx, dropped, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := hostRepositories(t, d); got != 2 {
		t.Fatalf("host_repositories = %d after a disconnected report, want the last 2 kept", got)
	}

	// A connected report is the whole list: one that lists one repository leaves one.
	connected.Paseo.Projects = connected.Paseo.Projects[:1]
	if err := r.Record(ctx, connected, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := hostRepositories(t, d); got != 1 {
		t.Fatalf("host_repositories = %d after a connected report of 1, want 1", got)
	}
}

// host_repositories says which repositories are private, as the hosts report them, so the
// account's private repositories are readable with SQL like the rest of its state.
func TestHostRepositoriesShowsVisibility(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	now := time.Now().UTC().Truncate(time.Second)
	rep := hostclient.Report{Name: "host-1", CollectedAt: now, Paseo: hostclient.PaseoStatus{Connected: true,
		Projects: []hostclient.Project{
			{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app", OriginURL: "https://github.com/example-org/app.git", Visibility: "private"},
			{ID: "p2", Name: "site", Kind: "git", Directory: "/w/site"},
		}}}
	if err := r.Record(ctx, rep, now); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	rows, err := d.Owner.Query(ctx, "SELECT directory, visibility FROM host_repositories WHERE host = 'host-1'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var dir, v string
		if err := rows.Scan(&dir, &v); err != nil {
			t.Fatal(err)
		}
		got[dir] = v
	}
	if got["/w/app"] != "private" || got["/w/site"] != "" {
		t.Errorf("visibility = %v, want /w/app private and /w/site unknown", got)
	}
}
