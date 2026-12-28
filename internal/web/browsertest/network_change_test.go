package browsertest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestPartRunsOnceMoreOnlyAfterANetworkChange(t *testing.T) {
	t.Parallel()
	passed := botsPartRun{out: "ok"}
	changed := botsPartRun{failure: "first", networkChanged: true}
	for name, c := range map[string]struct {
		runs []botsPartRun // what each run would give
		want botsPartRun
		used int
	}{
		"passes":                          {[]botsPartRun{passed}, passed, 1},
		"passes though the network did":   {[]botsPartRun{{out: "ok", networkChanged: true}}, botsPartRun{out: "ok", networkChanged: true}, 1},
		"fails without a change":          {[]botsPartRun{{failure: "first"}, passed}, botsPartRun{failure: "first"}, 1},
		"fails with a change":             {[]botsPartRun{changed, passed}, passed, 2},
		"fails again":                     {[]botsPartRun{changed, {failure: "second"}, passed}, botsPartRun{failure: "second"}, 2},
		"fails again with a change":       {[]botsPartRun{changed, {failure: "second", networkChanged: true}, passed}, botsPartRun{failure: "second", networkChanged: true}, 2},
		"cannot start":                    {[]botsPartRun{{skipped: "no browser"}}, botsPartRun{skipped: "no browser"}, 1},
		"fails, and then no browser left": {[]botsPartRun{changed, {skipped: "no browser"}}, botsPartRun{failure: "it could not run once more: no browser"}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			used, said := 0, ""
			got := playBotsPart(func(a ...any) { said += fmt.Sprintln(a...) }, func() botsPartRun {
				used++
				return c.runs[used-1]
			})
			if got != c.want || used != c.used {
				t.Errorf("%d runs gave %+v, want %d and %+v", used, got, c.used, c.want)
			}
			if repeated := strings.Contains(said, "NETWORK CHANGED") && strings.Contains(said, "first"); repeated != (c.used == 2) {
				t.Errorf("it ran %d times and said %q", used, said)
			}
		})
	}
}

// TestPartRunsOnceMoreInTheBrowser runs parts that fail (testdata/network_change_parts.py) as the Bots and Channels
// parts run, in a worker of its own.
func TestPartRunsOnceMoreInTheBrowser(t *testing.T) {
	t.Parallel()
	require := webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))
	if skipped, reason, err := (webtest.PlaywrightRunner{Require: require}).Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	pool := newBotsNextPool(t.Context(), filepath.Join("testdata", "bots_next_browser.py"), 1, require)
	defer pool.closeAll()
	for _, c := range []struct {
		part     string
		repeated bool
		fails    string // in which try it fails for good
	}{
		{"once", true, ""},
		{"twice", true, "twice failed in try 2"},
		{"unchanged", false, "unchanged failed in try 1"}, // the changes of the part before do not count
		{"offline", false, "offline failed in try 1"},
		{"untold", true, ""},
		{"scene", true, ""}, // a part that repeats a scene itself still remembers the change
	} {
		said := ""
		got := playBotsPart(func(a ...any) { said += fmt.Sprintln(a...) }, func() botsPartRun { return pool.play(t, "network_change_parts", c.part) })
		if got.skipped != "" {
			t.Skip(got.skipped)
		}
		if (got.failure != "") != (c.fails != "") || !strings.Contains(got.failure, c.fails) {
			t.Errorf("%s: failure = %q, want %q", c.part, got.failure, c.fails)
		}
		if first := c.part + " failed in try 1"; strings.Contains(said, first) != c.repeated {
			t.Errorf("%s: repeated is to be %v, and it said %q", c.part, c.repeated, said)
		}
	}
}
