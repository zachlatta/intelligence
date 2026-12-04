package web

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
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

// A host's hello carries what its account's public repositories must not name: the private
// repositories its hosts report and its recent runs, proposals and sessions. The stream sends them
// again when they change (a run made since the hello). An old run, a public repository and another
// account's are not sent.
func TestHelloSendsPrivateReposAndRecentIDs(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.StreamPing = 50 * time.Millisecond })
	rep := wfReport()
	rep.Paseo.Projects = []hostclient.Project{
		{ID: "p1", Name: "example-private", Kind: "git", Directory: "/w/example-private",
			OriginURL: "https://github.com/example-org/example-private.git", Visibility: "private"},
		{ID: "p2", Name: "example-public", Kind: "git", Directory: "/w/example-public",
			OriginURL: "git" + "@github.com:example-org/example-public.git", Visibility: "public"},
		{ID: "p3", Name: "unknown", Kind: "git", Directory: "/w/unknown", OriginURL: "https://git.example.com/x/unknown.git"},
	}
	sendReport(t, h, rep)
	ctx := t.Context()
	var wf string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'Task', 1, now(), now()) RETURNING id`, h.acct.ID).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, $2, '{"trigger":"task"}', now())`, wf, h.acct.ID); err != nil {
		t.Fatal(err)
	}
	runWith := func(status, age string) string {
		t.Helper()
		var id string
		if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			VALUES ($1, $2, 1, 'host-1', 'Task', 'x', $3, now() - $4::interval, now()) RETURNING id::text`, h.acct.ID, wf, status, age).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	newRun := func(age string) string { t.Helper(); return runWith("succeeded", age) }
	recent, old := newRun("1 day"), newRun("90 days")
	// an unfinished run is sent whatever its age, queued or stalled as much as running
	stalled, queued := runWith("stalled", "90 days"), runWith("queued", "90 days")
	var proposal, session string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, status, host, created_at, expires_at, secret_slots)
		VALUES ($1, 'host:host-1', 'run', $2, 'next', 'work', 'pending', 'host-1', now(), now() + interval '7 days',
		'[{"name":"ledger/SLOT_KEY","purpose":"x"}]') RETURNING id::text`,
		h.acct.ID, wf).Scan(&proposal); err != nil {
		t.Fatal(err)
	}
	// the secret catalog's names: an ask's or launch secret's, a slot's (above), a broker entry's
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_secrets (run_id, account_id, name, source) VALUES ($1, $2, 'billing/API_KEY', 'launch')`,
		recent, h.acct.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO secret_events (account_id, kind, secret_name) VALUES ($1, 'fetch', 'vault/BROKER_TOKEN'), ($1, 'fetch', '')`,
		h.acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO grimm_sessions (account_id, host, repo, title, branch)
		VALUES ($1, 'host-1', '/w/app', 'S', 'g-s') RETURNING id::text`, h.acct.ID).Scan(&session); err != nil {
		t.Fatal(err)
	}

	b := openStream(t, h, "host-1")
	p := b.hello.Private
	if p == nil {
		t.Fatal("hello has no private strings")
	}
	if !slices.Equal(p.Repos, []string{"example-org/example-private"}) {
		t.Errorf("private repos = %q, want only example-org/example-private", p.Repos)
	}
	has := func(p *hostclient.FleetPrivate, kind, id string) bool {
		return slices.Contains(p.IDs, hostclient.RecentID{Kind: kind, ID: id})
	}
	for _, want := range []hostclient.RecentID{{Kind: "run", ID: recent}, {Kind: "proposal", ID: proposal}, {Kind: "session", ID: session},
		{Kind: "run", ID: stalled}, {Kind: "run", ID: queued}} {
		if !has(p, want.Kind, want.ID) {
			t.Errorf("hello ids %+v lack %+v", p.IDs, want)
		}
	}
	if has(p, "run", old) {
		t.Errorf("hello ids name a 90-day-old run")
	}
	if want := []string{"billing/API_KEY", "ledger/SLOT_KEY", "vault/BROKER_TOKEN"}; !slices.Equal(p.Secrets, want) {
		t.Errorf("hello secret names = %q, want %q", p.Secrets, want)
	}

	// a run made since the hello reaches the host on the stream
	later := newRun("0 seconds")
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		f, err := hostclient.ReadFrame(rctx, b.conn)
		if err != nil {
			t.Fatalf("no private_strings frame with the new run: %v", err)
		}
		if f.Type == hostclient.PrivateStringsFrame && f.Private != nil && has(f.Private, "run", later) {
			break
		}
	}

	// another account's host learns none of it
	_, otherKey, _ := otherAccount(t, h, d)
	ob, _, err := dialStream(t, serve(t, h), "other-host", otherKey)
	if err != nil {
		t.Fatal(err)
	}
	o := ob.hello.Private
	if o != nil && (len(o.Repos) > 0 || has(o, "run", recent) || len(o.Secrets) > 0) {
		t.Errorf("another account's hello = %+v", o)
	}
}
