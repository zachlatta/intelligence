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
