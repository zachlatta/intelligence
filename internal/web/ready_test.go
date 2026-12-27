package web

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/lead"
)

// The proxy sends requests to the server that leads, and only that one does the background work. One
// that has not led yet is healthy all the same, so a deploy accepts it; one that has left is not.
func TestReadyIsTheServerThatLeads(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	leads := lead.New(d.Owner)
	worked := make(chan struct{})
	h := New(Config{DB: d.Owner, Readonly: d.Readonly, Version: "abc1234", Lead: leads,
		Work: []func(context.Context){func(ctx context.Context) { close(worked); <-ctx.Done() }}})
	want := func(path string, code int, status string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != code || !strings.Contains(rec.Body.String(), `"`+status+`"`) {
			t.Errorf("%s = %d %s, want %d %s", path, rec.Code, rec.Body, code, status)
		}
	}
	want("/readyz", 503, "standby")
	want("/healthz", 200, "ok")
	select {
	case <-worked:
		t.Fatal("it works before it leads")
	default:
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go leads.Run(ctx)
	select {
	case <-worked:
	case <-time.After(10 * time.Second):
		t.Fatal("it leads and does not work")
	}
	want("/readyz", 200, "leading")
	want("/healthz", 200, "ok")
	stop()
	leads.Handover()
	want("/readyz", 503, "left")
	want("/healthz", 503, "left")
}

// Two servers overlap in a deploy. The one that waits sees none of the hosts' streams, so it must not
// replace what the one that leads observed of releases; it says what it sees once it leads.
func TestReleaseStatusIsTheLeadersToWrite(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'land')", fixtureFor(t, d).acct.ID, queueRepo)
	exec(`INSERT INTO merge_queue_release_status (account_id, repository, effective_mode, confirmed, can_confirm, confirm_token, requirements_json, notices_json,
		signing_host_ready, rules_mismatch, rules_mismatch_reason, login_check_matches, login_check_fresh, observed_at)
		SELECT account_id, repo, 'off', false, false, '', '[]', '[]', true, false, '', false, false, now() FROM repo_queue_settings`)
	signs := func() (is bool) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), "SELECT signing_host_ready FROM merge_queue_release_status").Scan(&is); err != nil {
			t.Fatal(err)
		}
		return is
	}
	leads := lead.New(d.Owner)
	New(Config{DB: d.Owner, Readonly: d.Readonly, Version: "abc1234", Lead: leads})
	if !signs() {
		t.Fatal("a server that does not lead replaced the leader's observation")
	}
	ctx, stop := context.WithCancel(context.Background())
	defer func() { stop(); leads.Handover() }()
	go leads.Run(ctx)
	for end := time.Now().Add(10 * time.Second); signs(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it leads and observed nothing")
		}
	}
}

func TestReadyWithoutALead(t *testing.T) {
	t.Parallel()
	h, _ := dbServerVersion(t, "abc1234")
	if rec := get(t, h, "/readyz", nil); rec.Code != 200 {
		t.Errorf("/readyz = %d %s", rec.Code, rec.Body)
	}
}
