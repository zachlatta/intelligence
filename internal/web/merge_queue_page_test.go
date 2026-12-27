package web

import (
	"html"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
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
			page := get(t, h, "/queue", nil).Body.String()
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
			if strings.Contains(page, "tests and pushes nothing") {
				t.Error("the page says that nothing is pushed, over a release")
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

// TestQueueSaysWhetherItIsOn: whether releases are on is what the settings say, not whether there ever was
// a release: past ones stay on the page after they are turned off, and there are none at first.
func TestQueueSaysWhetherItIsOn(t *testing.T) {
	t.Parallel()
	const pushes, plansOnly, before = "tested together, pushed as one release", "tests and pushes nothing", "from before"
	for name, tc := range map[string]struct {
		seed, mode, badge string
		says              []string
		not               []string
	}{
		"off, one ended":    {"closed", "off", "Off", []string{"turned off here", before}, []string{pushes, plansOnly}},
		"shadow, one ended": {"closed", "shadow", "Shadow mode", []string{plansOnly, before}, []string{pushes}},
		"off, one watched":  {"watching", "off", "Off", []string{"turned off here", before}, []string{pushes, plansOnly}},
		"on, none yet":      {"planned", "land", "Releases on", []string{pushes}, []string{plansOnly, before}},
		"on, one ended":     {"closed", "land", "Releases on", []string{pushes}, []string{plansOnly, before}},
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
			page := html.UnescapeString(get(t, h, "/queue", nil).Body.String())
			badge := regexp.MustCompile(`(?s)<section class="card" data-queue=.*?<span class="badge[^>]*>([^<]*)</span>`).FindStringSubmatch(page)
			if badge == nil || badge[1] != tc.badge {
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
	page := get(t, h, "/queue", nil).Body.String()
	for _, part := range []string{`<span class="badge">Planned</span>`, change, "tests and pushes nothing"} {
		if !strings.Contains(page, part) {
			t.Errorf("the plan does not say %q", part)
		}
	}
	if strings.Contains(page, "data-release") {
		t.Error("a plan shows as a release")
	}
}
