package web

import (
	"context"
	"html"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestQueueReleaseStatusSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := newPushRig(t)
	reader, err := g.h.store.SQLReader(ctx, g.h.acct)
	if err != nil {
		t.Fatal(err)
	}
	type need struct{ Who, Message, Code string }
	check := func(gate string, signing, ready, mismatch bool, codes string) {
		t.Helper()
		var mode, token, reason string
		var active, draining, confirmed, canConfirm, signs, differs, fresh bool
		var needs []need
		var notices []string
		err := reader.QueryRow(ctx, `SELECT effective_mode, active, draining, confirmed, can_confirm, confirm_token,
			requirements_json, notices_json, signing_host_ready, rules_mismatch, rules_mismatch_reason,
			observed_at >= now() - interval '2 minutes' FROM merge_queue_release_status WHERE repository=$1`, queueRepo).
			Scan(&mode, &active, &draining, &confirmed, &canConfirm, &token, &needs, &notices, &signs, &differs, &reason, &fresh)
		if err != nil {
			t.Fatal(err)
		}
		if !fresh || mode != gate || active != (gate == "land") || draining != (gate == "draining") || confirmed != active ||
			canConfirm != ready || signs != signing || differs != mismatch || (reason != "") != differs {
			t.Fatalf("mode %s active %v draining %v confirmed %v ready %v signing %v mismatch %v %q fresh %v", mode, active, draining, confirmed, canConfirm, signs, differs, reason, fresh)
		}
		page := html.UnescapeString(get(t, g.h, "/queue/releases", nil).Body.String())
		if strings.Contains(page, "Releases on") != active || strings.Contains(page, "Finishing a release") != draining ||
			strings.Contains(page, `data-binding="`) != canConfirm || canConfirm && (token == "" || !strings.Contains(page, `data-binding="`+token+`"`)) {
			t.Fatal("release badge or confirmation disagrees with SQL")
		}
		var got []string
		for _, n := range needs {
			got = append(got, n.Code)
			if n.Message == "" || n.Who == "" || !strings.Contains(page, n.Message) {
				t.Fatalf("missing requirement %+v", n)
			}
		}
		if strings.Join(got, " ") != codes || len(queueNeedRe.FindAllString(page, -1)) != len(needs) {
			t.Fatalf("requirements %v, want %s", needs, codes)
		}
		for _, n := range notices {
			if !strings.Contains(page, n) {
				t.Fatalf("missing notice %q", n)
			}
		}
	}
	// The server started with the release binding, before the fixture created the queue.
	if g.one("SELECT (confirm_token <> '' AND NOT active AND NOT can_confirm)::text FROM merge_queue_release_status") != "true" {
		t.Fatal("no initial observation for the configured repository")
	}
	// A restart with incomplete settings must replace the previous server's observation.
	newServer(t, g.d, g.d.Owner, "v", func(c *Config) { c.Releases = ReleaseConfig{Missing: []string{"RELEASE_BRANCH"}} })
	check("off", false, false, false, "server_setup")
	if !strings.Contains(get(t, g.h, "/queue/releases", nil).Body.String(), "RELEASE_BRANCH") {
		t.Fatal("missing setting not shown")
	}
	var differ atomic.Bool
	g.wf.ReleaseSetup.RulesDiffer = func(context.Context, string) bool { return differ.Load() }
	refresh := func() {
		t.Helper()
		if err := g.wf.ReconcileMergeQueue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	check("off", false, false, false, "no_host check_login confirm")
	rep := wfReport()
	rep.Version = "v"
	stream := sendReport(t, g.h, rep)
	check("off", false, false, false, "proxy check_login confirm")
	rep.Version = "old"
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	check("off", false, false, false, "no_host check_login confirm")
	g.host()
	g.until("signing stream observed", func() bool { return g.one("SELECT signing_host_ready::text FROM merge_queue_release_status") == "true" })
	check("off", true, false, false, "check_login confirm")
	g.checkLogin()
	check("off", true, true, false, "confirm")
	if g.one("SELECT (login_check_matches AND login_check_fresh)::text FROM merge_queue_release_status") != "true" ||
		!strings.Contains(get(t, g.h, "/queue/releases", nil).Body.String(), "contents (write)") {
		t.Fatal("missing login check")
	}
	differ.Store(true)
	// An ordinary page read must not consult the changed callback or publish a new observation.
	check("off", true, true, false, "confirm")
	refresh()
	check("off", true, false, true, "rules_differ confirm")
	differ.Store(false)
	refresh()
	check("off", true, true, false, "confirm")
	g.turnOn()
	check("land", true, false, false, "")
	if rec := g.browser("/api/queue/stop", `{"repo":"`+queueRepo+`","why":"maintenance"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	if g.one("SELECT (confirmed AND NOT active AND NOT can_confirm)::text FROM merge_queue_release_status") != "true" ||
		!strings.Contains(get(t, g.h, "/queue/releases", nil).Body.String(), "Landing is confirmed already") {
		t.Fatal("a stop must preserve the confirmation")
	}
	if rec := g.browser("/api/queue/start", `{"repo":"`+queueRepo+`"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	check("land", true, false, false, "")
	checkOtherQueueAccount(t, g, refresh)
	g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at)
		VALUES($1,$2,'land','releasing','host-1','pushing','shared','{}',now())`, g.settings.Account, queueRepo)
	g.mode("off")
	check("draining", true, true, false, "confirm")
	g.stopHost()
	g.until("disconnect observed", func() bool {
		return g.one("SELECT signing_host_ready::text FROM merge_queue_release_status WHERE account_id=$1", g.settings.Account) == "false"
	})
	check("draining", false, false, false, "no_host confirm")
}

func checkOtherQueueAccount(t *testing.T, g *pushRig, refresh func()) {
	t.Helper()
	ctx := t.Context()
	other := extraAccountFor(t, g.h, "second")
	second, err := g.h.store.SQLReader(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := second.QueryRow(ctx, `SELECT count(*) FROM merge_queue_release_status`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("other account sees %d rows: %v", count, err)
	}
	// A caller-controlled setting cannot select another account's observation.
	tx, err := second.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.account_id', $1::bigint::text, true)`, g.settings.Account); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM merge_queue_release_status`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("changed setting exposes %d rows: %v", count, err)
	}
	g.exec("INSERT INTO repo_queue_settings(account_id,repo,mode,file_mode) VALUES($1,$2,'land','land')", other.ID, queueRepo)
	refresh()
	if err := second.QueryRow(ctx, `SELECT count(*) FROM merge_queue_release_status WHERE account_id=$1 AND NOT active AND confirm_token=''`, other.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("second account's status: %d, %v", count, err)
	}
	res := call(t, anon(g.h), http.MethodGet, "/queue/releases", "", nil, sessionFor(t, g.h.store, other))
	if res.Code != 200 || !strings.Contains(res.Body.String(), "server_setup") || strings.Contains(res.Body.String(), "Releases on") || strings.Contains(res.Body.String(), workflow.NoticeNoWall) {
		t.Fatal("other account sees the wrong status")
	}
	g.exec("DELETE FROM repo_queue_settings WHERE account_id=$1", other.ID)
	refresh()
	if err := second.QueryRow(ctx, `SELECT count(*) FROM merge_queue_release_status`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("removed queue still has %d observations: %v", count, err)
	}
}

func TestQueueLoginExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
	g := newPushRig(t, func(c *Config) { c.Now = clock.Now })
	g.wf.ReleaseSetup.Signs = func(context.Context, workflow.RowQuerier, string) (bool, error) { return true, nil }
	rep := wfReport()
	rep.Version = "v"
	sendReport(t, g.h, rep)
	reader, err := g.h.store.SQLReader(ctx, g.h.acct)
	if err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		t.Helper()
		if err := g.wf.RefreshReleaseStatuses(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(age time.Duration, savedReady, on bool) {
		t.Helper()
		var checked time.Time
		var matches, fresh, active, confirmed, ready bool
		err := reader.QueryRow(ctx, `SELECT s.land_checked_at, o.login_check_matches,
			$2::timestamptz BETWEEN s.land_checked_at AND s.land_checked_at + interval '10 minutes',
			o.active, o.confirmed, o.can_confirm
			FROM merge_queue_release_status o JOIN repo_queue_settings s
			ON (o.account_id, o.repository) = (s.account_id, s.repo)
			WHERE o.repository=$1 AND o.observed_at >= now() - interval '2 minutes'`, queueRepo, clock.Now()).
			Scan(&checked, &matches, &fresh, &active, &confirmed, &ready)
		if err != nil || clock.Now().Sub(checked) != age || !matches || fresh != (age <= 10*time.Minute) ||
			active != on || confirmed != on || ready != savedReady {
			t.Fatalf("age %s: SQL checked %v matches %v fresh %v active %v confirmed %v ready %v: %v", age, checked, matches, fresh, active, confirmed, ready, err)
		}
		page := get(t, g.h, "/queue/releases", nil).Body.String()
		for part, want := range map[string]bool{
			"Releases on":      on,
			"Not checked yet.": false,
			"contents (write)": true,
			"Checked " + string(localTime(checked, "minute")): true,
			`name="password"`:         ready && fresh,
			`data-binding="`:          ready && fresh,
			`data-need="check_login"`: !on && !fresh,
			"The release login has not been checked in the last 10 minutes.": !on && !fresh,
			"Check expired": !on && !fresh,
		} {
			if n := strings.Count(page, part); (n > 0) != want || n > 1 {
				t.Errorf("age %s, confirmed %v: %q appears %d times, want visible %v", age, on, part, n, want)
			}
		}
	}
	if !g.checkLogin().OK {
		t.Fatal("login check failed")
	}
	clock.Add(9*time.Minute + 50*time.Second)
	refresh()
	check(9*time.Minute+50*time.Second, true, false)
	clock.Add(10 * time.Second)
	check(10*time.Minute, true, false)
	clock.Add(5 * time.Second) // The same observation is still recent, but the login has expired.
	check(10*time.Minute+5*time.Second, true, false)
	refresh()
	check(10*time.Minute+5*time.Second, false, false)
	clock.Add(-10*time.Minute - 5*time.Second) // The test broker checks grants against wall time.
	g.turnOn()
	clock.Add(11 * time.Minute)
	refresh()
	check(11*time.Minute, false, true)
}

func TestQueueMissingAndStaleReleaseStatus(t *testing.T) {
	t.Parallel()
	g := newPushRig(t)
	g.wf.ReleaseSetup.Signs = func(context.Context, workflow.RowQuerier, string) (bool, error) { return true, nil }
	rep := wfReport()
	rep.Version = "v"
	sendReport(t, g.h, rep)
	g.checkLogin()
	token := g.formToken()
	assertUnknown := func(want string) {
		t.Helper()
		page := get(t, g.h, "/queue/releases", nil).Body.String()
		for _, part := range []string{want, `data-act="stop"`, `data-act="mode-off"`, `data-act="mode-shadow"`} {
			if !strings.Contains(page, part) {
				t.Fatalf("missing %q", part)
			}
		}
		for _, part := range []string{"Releases on", token, `data-binding=`, `name="password"`, "contents (write)"} {
			if strings.Contains(page, part) {
				t.Error("unknown status exposed a release or login decision")
			}
		}
	}
	if !strings.Contains(get(t, g.h, "/queue/releases", nil).Body.String(), token) {
		t.Fatal("expected a fresh confirmation form")
	}
	g.exec("UPDATE merge_queue_release_status SET observed_at=now()-interval '3 minutes'")
	assertUnknown("Release status is out of date")
	// Authorization must ignore a missing observation in either direction.
	g.exec("DELETE FROM merge_queue_release_status")
	assertUnknown("Release status has not been refreshed yet")
	if g.one("SELECT count(*)::text FROM merge_queue_release_status") != "0" {
		t.Fatal("GET wrote a status")
	}
	if rec := g.browser("/api/queue/settings", landBody(testPassword, token)); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	g.exec(`INSERT INTO repo_merge_trains(account_id,repo,mode,state,host,release_phase,release_lane,release_build,created_at,release_until)
		VALUES($1,$2,'land','releasing','host-1','uncertain','shared','{}',now(),now()-interval '20 minutes')`, g.settings.Account, queueRepo)
	g.exec("UPDATE merge_queue_release_status SET observed_at=now()-interval '3 minutes'")
	assertUnknown("Release status is out of date")
	if !strings.Contains(get(t, g.h, "/queue/releases", nil).Body.String(), `data-act="resolve"`) {
		t.Fatal("stale observation hid a stuck release")
	}
	if gate, err := g.wf.ReleaseGate(t.Context(), g.settings.Account, queueRepo); err != nil || gate != workflow.ReleasesLand {
		t.Fatal(gate, err)
	}
	g.exec("DELETE FROM repo_merge_trains WHERE state='releasing'")
	g.mode("off")
	g.exec("UPDATE merge_queue_release_status SET effective_mode='land'")
	if gate, err := g.wf.ReleaseGate(t.Context(), g.settings.Account, queueRepo); err != nil || gate != workflow.ReleasesOff {
		t.Fatal(gate, err)
	}
}
