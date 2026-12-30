package web

import (
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestQueueShowsReleases: /queue says of each release its phase, why it waits or stopped, its changes, its
// steps and the stop, whose control is not among the ones that reorder changes.
func TestQueueShowsReleases(t *testing.T) {
	t.Parallel()
	for phase, want := range map[string]struct {
		badge, says string
		stop        bool // the release has the control
	}{
		"checking":  {"Testing", "testing on release worker", true},
		"ready":     {"Ready to send", "waiting for second review", true},
		"uncertain": {"Not known if it landed", "no proof that the exact tip landed", true},
		"watching":  {"Watching the deployment", "", true},
		"stopped":   {"Stopped", "failed deployment check: post:smoke", false},
		"blocked":   {"Failed", "second full check failed: suite", false},
		"closed":    {"Landed", "watch passed", false},
	} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			change := webtest.SeedReleases(t, d, h.(*testServer).acct.ID, phase)
			page := get(t, h, "/queue/releases", nil).Body.String()
			card := regexp.MustCompile(`(?s)<section class="card" data-release=.*?</section>`).FindString(page)
			if card == "" {
				t.Fatal("no release is shown")
			}
			for _, part := range []string{want.badge, want.says, change, "make preflight", "make test", "Full suite", "a1a1a1a", "builder"} {
				if !strings.Contains(html.UnescapeString(card), part) {
					t.Errorf("the release does not say %q", part)
				}
			}
			if got := strings.Contains(card, `data-act="stop"`) && strings.Contains(card, `data-queue="`+webtest.ReleaseRepo+`"`); got != want.stop {
				t.Errorf("the release has a stop: %v, want %v", got, want.stop)
			}
			for _, act := range []string{"first", "remove", "undo"} {
				if strings.Contains(card, `data-act="`+act+`"`) {
					t.Errorf("the release has the control %s, which reorders the line", act)
				}
			}
			switch phase {
			case "stopped", "blocked":
				if !strings.Contains(page, "Stopped by land service") {
					t.Error("who stopped the queue is not said")
				}
			default:
				if !strings.Contains(page, "This release is full. Waiting for the next release.") {
					t.Error("a change that waits for a release does not say why")
				}
			}
		})
	}
}

// queueAs is /queue as it is drawn with releases as status says, unescaped.
func queueAs(t *testing.T, d dbtest.DB, status workflow.ReleaseStatus) string {
	t.Helper()
	webtest.SeedReleaseStatus(t, d, status)
	page, err := readMergeQueue(t.Context(), d.Owner, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := renderMergeQueue(&b, page); err != nil {
		t.Fatal(err)
	}
	return html.UnescapeString(b.String())
}

var (
	queueHeadRe  = regexp.MustCompile(`(?s)<section class="card" data-queue=.*?</div>`)
	queueBadgeRe = regexp.MustCompile(`<span class="badge[^>]*>([^<]*)</span>`)
)

// queueBadge is what the badges by the first repository's name say.
func queueBadge(t *testing.T, page string) string {
	t.Helper()
	var says []string
	for _, m := range queueBadgeRe.FindAllStringSubmatch(queueHeadRe.FindString(page), -1) {
		says = append(says, m[1])
	}
	if len(says) == 0 {
		t.Fatal("the queue has no badge")
	}
	return strings.Join(says, ", ")
}

// TestQueueSaysWhetherItIsOn: whether releases are on is what the server's gate says, not the stored mode,
// nor whether there ever was a release: past ones stay on the page after they are turned off, and there
// are none at first.
func TestQueueSaysWhetherItIsOn(t *testing.T) {
	t.Parallel()
	const pushes, plansOnly, before = "tested together, pushed as one release", "tests and pushes nothing", "from before"
	const chosen, watched = "Land is chosen, but releases are not on", "already sent is still watched"
	for name, tc := range map[string]struct {
		seed, mode string
		gate       workflow.ReleaseGate
		badge      string
		says       []string
		not        []string
	}{
		"off, one ended":         {"closed", "off", workflow.ReleasesOff, "Off", []string{"turned off here", before}, []string{pushes, plansOnly, chosen}},
		"shadow, one ended":      {"closed", "shadow", workflow.ReleasesOff, "Shadow mode", []string{plansOnly, before}, []string{pushes, chosen}},
		"off, one watched":       {"watching", "off", workflow.ReleasesDraining, "Finishing a release", []string{watched}, []string{pushes, plansOnly, before, chosen}},
		"on, none yet":           {"planned", "land", workflow.ReleasesLand, "Releases on", []string{pushes}, []string{plansOnly, before, chosen}},
		"on, one ended":          {"closed", "land", workflow.ReleasesLand, "Releases on", []string{pushes}, []string{plansOnly, before, chosen}},
		"stored land, not bound": {"planned", "land", workflow.ReleasesOff, "Shadow mode", []string{plansOnly, chosen}, []string{pushes}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, tc.seed)
			file := tc.mode
			if file == "off" {
				file = "land"
			}
			if _, err := d.Owner.Exec(t.Context(), "UPDATE repo_queue_settings SET mode=$1, file_mode=$2", tc.mode, file); err != nil {
				t.Fatal(err)
			}
			page := queueAs(t, d, workflow.ReleaseStatus{Gate: tc.gate})
			if badge := queueBadge(t, page); badge != tc.badge {
				t.Errorf("the badge says %q, want %q", badge, tc.badge)
			}
			for _, part := range tc.says {
				if !strings.Contains(page, part) {
					t.Errorf("the page does not say %q", part)
				}
			}
			for _, part := range tc.not {
				if strings.Contains(page, part) {
					t.Errorf("the page says %q", part)
				}
			}
			if shown := strings.Contains(page, "data-release"); shown != (tc.seed != "planned") {
				t.Errorf("a release is shown: %v", shown)
			}
		})
	}
}

// TestQueuePlanIsNoRelease: a plan says it is one, and nothing of a release shows.
func TestQueuePlanIsNoRelease(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	change := webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "planned")
	if err := h.(*testServer).srv.wf.RefreshReleaseStatuses(t.Context()); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/queue/releases", nil).Body.String()
	for _, part := range []string{`<span class="badge">Planned</span>`, change, "tests and pushes nothing"} {
		if !strings.Contains(page, part) {
			t.Errorf("the plan does not say %q", part)
		}
	}
	if strings.Contains(page, "data-release") {
		t.Error("a plan shows as a release")
	}
}

// A server with nothing to release with never claims releases, whatever mode is stored, and says why.
func TestQueueWithNothingBoundClaimsNoReleases(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "planned")
	webtest.Exec(t, d, "UPDATE repo_queue_settings SET mode='land', file_mode='land'")
	if err := h.(*testServer).srv.wf.RefreshReleaseStatuses(t.Context()); err != nil {
		t.Fatal(err)
	}
	page := html.UnescapeString(get(t, h, "/queue/releases", nil).Body.String())
	if badge := queueBadge(t, page); badge != "Shadow mode" {
		t.Errorf("the badge says %q", badge)
	}
	for _, part := range []string{"What is still missing for land", `data-need="server_setup"`, "Land cannot be turned on yet"} {
		if !strings.Contains(page, part) {
			t.Errorf("the page does not say %q", part)
		}
	}
	if strings.Contains(page, `name="password"`) {
		t.Error("the page asks for the password")
	}
}

// A stop does not hide that a release already sent is still watched.
func TestStoppedQueueStillSaysItsGate(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "watching")
	webtest.Exec(t, d, "UPDATE repo_queue_settings SET stopped=true, stopped_at=now(), stopped_by='account:owner'")
	page := queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesDraining, Binding: "b1"})
	if badge := queueBadge(t, page); badge != "Stopped, Finishing a release" {
		t.Errorf("the badges say %q", badge)
	}
	for _, part := range []string{"Stopped by account:owner", "already sent is still watched"} {
		if !strings.Contains(page, part) {
			t.Errorf("the page does not say %q", part)
		}
	}
}

// A release that was closed by hand, its deployment not seen, does not show a watch that passed.
func TestQueueSaysWhenNobodyWatchedADeployment(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "closed")
	card := func() string {
		return regexp.MustCompile(`(?s)<section class="card" data-release=.*?</section>`).
			FindString(queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesOff}))
	}
	const passed, watched = "its deployment passed the watch", "✓ Watch"
	if got := card(); !strings.Contains(got, passed) || !strings.Contains(got, watched) {
		t.Errorf("a watch that passed does not show: %s", got)
	}
	webtest.Exec(t, d, "UPDATE repo_land_requests SET status='failed' WHERE train_id IS NOT NULL")
	webtest.Exec(t, d, "UPDATE repo_queue_settings SET stopped=true, stopped_at=now(), stopped_by='land service', file_mode='none'")
	got := card()
	for part, want := range map[string]bool{"Landed, not checked": true, "Check the deployment yourself": true, "✓ Send": true, "○ Deploy": true, "○ Watch": true,
		passed: false, watched: false, "badge green": false, "aria-current": false} {
		if strings.Contains(got, part) != want {
			t.Errorf("the release has %q: %v, want %v", part, !want, want)
		}
	}
}

// A release that may hold the lane is on the page though its repository has no queue file any more, or
// comes after more repositories than the page lists.
func TestQueueNeverHidesAnActiveRelease(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	account := h.(*testServer).acct.ID
	webtest.SeedReleases(t, d, account, "uncertain")
	webtest.Exec(t, d, "UPDATE repo_merge_trains SET release_until=now() - interval '20 minutes'")
	webtest.Exec(t, d, `INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, 'github.com/aaaa/no-file', 'shadow', 'none')`, account)
	webtest.Exec(t, d, `INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode)
		SELECT $1, 'github.com/aaaa/app-' || lpad(n::text, 2, '0'), 'shadow', 'shadow' FROM generate_series(1, 51) n`, account)
	for _, file := range []string{"land", "none"} {
		webtest.Exec(t, d, "UPDATE repo_queue_settings SET file_mode=$1 WHERE repo=$2", file, webtest.ReleaseRepo)
		page := queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesDraining})
		if !strings.Contains(page, `<section class="card" data-queue="`+webtest.ReleaseRepo+`"`) || !strings.Contains(page, `data-act="resolve"`) {
			t.Errorf("with queue file %q the stuck release is not on the page", file)
		}
		if strings.Contains(page, "github.com/aaaa/no-file") {
			t.Error("a repository with no queue file and no release is on the page")
		}
		if n := strings.Count(page, `data-queue-mode=`); n != 51 {
			t.Errorf("%d repositories are on the page, want 50 and the one with the release", n)
		}
	}
}

// When the server cannot say how releases are, the page still shows, with its stop, and says neither that
// they are on nor that nothing is pushed.
func TestQueueWithoutAStatusSaysSo(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "closed") // land is saved
	page, err := readMergeQueue(t.Context(), d.Owner, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := renderMergeQueue(&b, page); err != nil {
		t.Fatal(err)
	}
	if badge := queueBadge(t, b.String()); badge != "Status not known" {
		t.Errorf("the badge says %q", badge)
	}
	for part, want := range map[string]bool{"Release status has not been refreshed yet": true, `data-act="stop"`: true, `name="password"`: false,
		"tests and pushes nothing": false, "releases are not on": false, "from before releases were turned off": false} {
		if strings.Contains(b.String(), part) != want {
			t.Errorf("the page has %q: %v, want %v", part, !want, want)
		}
	}
}

var queueNeedRe = regexp.MustCompile(`data-need="([a-z_]+)"><span class="badge[^>]*>([^<]*)</span><span>([^<]*)</span>`)

// What is missing shows in the server's order and words. The password is asked for only when nothing but
// the owner's own confirmation is.
func TestQueueSaysWhatLandStillNeeds(t *testing.T) {
	t.Parallel()
	file := workflow.ReleaseNeed{Code: "file_mode", Text: "`.intelligence/queue.txt` on the main branch does not say `mode land`.", Who: "setup"}
	login := workflow.ReleaseNeed{Code: "check_login", Text: "The release login has not been checked in the last 10 minutes.", Who: "owner"}
	confirm := workflow.ReleaseNeed{Code: "confirm", Text: "You have not turned landing on.", Who: "owner"}
	stale := workflow.ReleaseNeed{Code: "confirm_stale", Text: "Confirm again.", Who: "owner"}
	const changed = "The setup changed since you confirmed. Confirm again."
	for name, tc := range map[string]struct {
		status  workflow.ReleaseStatus
		shown   []string
		confirm bool
	}{
		"setup and owner": {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1", Needs: []workflow.ReleaseNeed{file, login, confirm}},
			[]string{"Setup " + file.Text, "You " + login.Text, "You " + confirm.Text}, false},
		"only the confirmation":     {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1", Needs: []workflow.ReleaseNeed{confirm}}, []string{"You " + confirm.Text}, true},
		"the setup changed":         {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1", Needs: []workflow.ReleaseNeed{confirm}, Notices: []string{changed}}, []string{"You " + confirm.Text}, true},
		"any other need":            {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1", Needs: []workflow.ReleaseNeed{stale}}, []string{"You " + stale.Text}, false},
		"confirm and another":       {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1", Needs: []workflow.ReleaseNeed{stale, confirm}}, []string{"You " + stale.Text, "You " + confirm.Text}, false},
		"nothing to confirm":        {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Needs: []workflow.ReleaseNeed{confirm}}, []string{"You " + confirm.Text}, false},
		"confirmed, but stopped":    {workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "b1"}, nil, false},
		"on, and the file went off": {workflow.ReleaseStatus{Gate: workflow.ReleasesLand, Binding: "b1", Needs: []workflow.ReleaseNeed{file}}, []string{"Setup " + file.Text}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "planned")
			page := queueAs(t, d, tc.status)
			var shown []string
			for _, m := range queueNeedRe.FindAllStringSubmatch(page, -1) {
				shown = append(shown, m[2]+" "+m[3])
			}
			if !slices.Equal(shown, tc.shown) {
				t.Errorf("the page says %q is missing, want %q", shown, tc.shown)
			}
			for _, notice := range tc.status.Notices {
				if !strings.Contains(page, notice) {
					t.Errorf("the page does not say %q", notice)
				}
			}
			if got := strings.Contains(page, `name="password"`) && strings.Contains(page, `data-binding="b1"`); got != tc.confirm {
				t.Errorf("the page asks for the password: %v, want %v", got, tc.confirm)
			}
		})
	}
}

// The notices show as the server says them, and the last login check with what the login may do.
func TestQueueShowsNoticesAndTheLoginCheck(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "planned")
	notices := []string{
		workflow.NoticeNoWall,
		"Whether the release App can get past the branch's rules: not known.",
		"One push was already sent. It cannot be called back.",
		"The setup changed since you confirmed. Confirm again.",
	}
	status := workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Notices: notices}
	if page := queueAs(t, d, status); !strings.Contains(page, "Not checked yet.") {
		t.Error("the page does not say that the login was never checked")
	}
	webtest.Exec(t, d, `UPDATE repo_queue_settings SET land_checked_at=now(),
		land_check='{"ok":true,"permissions":{"contents":"write","metadata":"read"},"branch":{"ok":true,"bypass":"unknown","revoked":true}}'`)
	page := queueAs(t, d, status)
	for _, part := range append(notices, "The release login has what it needs.", "contents (write)", "metadata (read)", "Can get past the branch's rules: not known.") {
		if !strings.Contains(page, part) {
			t.Errorf("the page does not say %q", part)
		}
	}
	const reason = "The release App has more permissions than it needs."
	webtest.Exec(t, d, `UPDATE repo_queue_settings SET land_check=jsonb_build_object('ok', false, 'code', 'too_wide', 'reason', $1::text)`, reason)
	if page := queueAs(t, d, status); !strings.Contains(page, reason) || strings.Contains(page, "has what it needs") {
		t.Error("the page does not say why the login does not work")
	}
}

// The mode is not among the settings that are saved with the bots' names, so saving those keeps land.
func TestQueueSettingsFormHasNoMode(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "closed")
	page := queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesLand})
	form := regexp.MustCompile(`(?s)<section class="card" data-queue-settings=.*?</form>`).FindString(page)
	if form == "" || strings.Contains(form, `name="mode"`) {
		t.Fatalf("the settings form: %s", form)
	}
	if !regexp.MustCompile(`data-act="mode-land" aria-pressed="true"`).MatchString(page) {
		t.Error("the page does not show that land is chosen")
	}
}

// A release may be resolved by hand only once its push can no longer be on its way.
func TestQueueOffersToResolveOnlyAStuckRelease(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		phase, until string
		want         bool
	}{
		"uncertain, long over":   {"uncertain", "now() - interval '20 minutes'", true},
		"uncertain, no deadline": {"uncertain", "NULL", false},
		"pushing, long over":     {"pushing", "now() - interval '20 minutes'", true},
		"pushing, just over":     {"pushing", "now() - interval '10 seconds'", false},
		"pushing, allowed":       {"pushing", "now() + interval '50 seconds'", false},
		"deploying, long over":   {"deploying", "now() - interval '20 minutes'", true},
		"deploying, just over":   {"deploying", "now() - interval '10 seconds'", false},
		"watching":               {"watching", "now() - interval '20 minutes'", false},
		"testing":                {"checking", "now() - interval '20 minutes'", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			webtest.SeedReleases(t, d, h.(*testServer).acct.ID, tc.phase)
			webtest.Exec(t, d, "UPDATE repo_merge_trains SET release_until="+tc.until)
			page := queueAs(t, d, workflow.ReleaseStatus{Gate: workflow.ReleasesDraining})
			for _, part := range []string{`data-act="resolve"`, "Check main and resolve stuck release", "It never pushes again."} {
				if strings.Contains(page, part) != tc.want {
					t.Errorf("the page has %q: %v, want %v", part, !tc.want, tc.want)
				}
			}
		})
	}
}

// The push command may outlive the push's permission: until it is over, the push may still come.
func TestQueueWaitsForThePushCommandToEnd(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "uncertain")
	webtest.Exec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('builder', now())")
	webtest.Exec(t, d, `WITH c AS (INSERT INTO commands (host, kind, args, status, created_at, expires_at)
			VALUES ('builder', 'send_message', '{}', 'running', now(), now() + interval '5 minutes') RETURNING id)
		UPDATE repo_merge_trains SET release_until=now() - interval '20 minutes', command_id=(SELECT id FROM c)`)
	draining := workflow.ReleaseStatus{Gate: workflow.ReleasesDraining}
	if strings.Contains(queueAs(t, d, draining), `data-act="resolve"`) {
		t.Error("the release can be resolved while its push command runs")
	}
	webtest.Exec(t, d, "UPDATE commands SET expires_at=now() - interval '2 minutes'")
	if !strings.Contains(queueAs(t, d, draining), `data-act="resolve"`) {
		t.Error("the release cannot be resolved after its push command ended")
	}
}

// The owner's list of hosts shows only while release checks run without a wall, apart from the mode, and
// says what saving does to the changes handed over.
func TestQueueHostListShowsWhileChecksHaveNoWall(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedReleases(t, d, h.(*testServer).acct.ID, "closed")
	hosts := func(status workflow.ReleaseStatus) string {
		return regexp.MustCompile(`(?s)<section class="card" data-queue-hosts=.*?</section>`).FindString(queueAs(t, d, status))
	}
	rowRe := regexp.MustCompile(`(?s)name="release" value="([^"]*)".*?name="runs" value="([^"]*)"`)
	rows := func(card string) (got []string) {
		for _, m := range rowRe.FindAllStringSubmatch(card, -1) {
			got = append(got, m[1]+": "+m[2])
		}
		return got
	}
	unwalled := workflow.ReleaseStatus{Gate: workflow.ReleasesLand, Notices: []string{workflow.NoticeNoWall}}
	if got := rows(hosts(unwalled)); !slices.Equal(got, []string{": "}) {
		t.Errorf("a list that names nobody shows %q, want one empty row", got)
	}
	webtest.Exec(t, d, `UPDATE repo_queue_settings SET unwalled_host_allowlist='{"second":["runner-3"],"builder":["runner-1","runner-2"]}'`)
	card := hosts(unwalled)
	if got, want := rows(card), []string{"builder: runner-1, runner-2", "second: runner-3", ": "}; !slices.Equal(got, want) {
		t.Errorf("the list shows %q, want %q", got, want)
	}
	for _, part := range []string{"Land stays on", "takes back every change handed over and not yet sent"} {
		if !strings.Contains(card, part) {
			t.Errorf("the list does not say %q", part)
		}
	}
	if strings.Contains(card, `name="mode"`) {
		t.Error("the list is saved with a mode")
	}
	if hosts(workflow.ReleaseStatus{Gate: workflow.ReleasesLand}) != "" {
		t.Error("the list shows although the checks have a wall")
	}
}

// TestQueueSaysWhatHoldsUpTheNextVersion: a new server that waits for a database dump, or gave up on one, is
// on /queue and /queue/releases for as long as that is news.
func TestQueueSaysWhatHoldsUpTheNextVersion(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	says := func() bool {
		t.Helper()
		on := func(path string) bool {
			return strings.Contains(get(t, h, path, nil).Body.String(), "data-deploy-wait")
		}
		merging := on("/queue")
		if releases := on("/queue/releases"); releases != merging {
			t.Fatalf("shown on /queue %v, on /queue/releases %v", merging, releases)
		}
		return merging
	}
	if says() {
		t.Fatal("something holds up a version, with none on its way")
	}
	for _, c := range []struct {
		status, seen string
		want         bool
	}{
		{"waiting", "0 seconds", true},
		{"waiting", "-2 minutes", false}, // its server was killed
		{"over", "0 seconds", false},
		{"gave_up", "1 second", true},
		{"stopped", "1 second", true},
		{"gave_up", "-1 hour", false}, // before this server started, so another version is live since
	} {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO deploy_waits (server, version, status, detail, until, seen_at)
			VALUES ('new', 'abc1234', $1, 'because of <a dump>', now(), now() + $2::text::interval)
			ON CONFLICT (server, version) DO UPDATE SET status = excluded.status, seen_at = excluded.seen_at`, c.status, c.seen); err != nil {
			t.Fatal(err)
		}
		if got := says(); got != c.want {
			t.Errorf("%s, written %s from now: shown %v, want %v", c.status, c.seen, got, c.want)
		}
	}
}
