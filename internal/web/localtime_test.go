package web

import (
	"bytes"
	"html/template"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A time the server shows is a <time> the browser rewrites in its own zone and locale (localtime.js),
// with the instant in UTC as its fallback text for a browser that runs no script.
func TestLocalTimeMarkup(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 11, 23, 57, 5, 0, time.UTC)
	for _, tc := range []struct{ format, want string }{
		{"time", `<time datetime="2026-11-11T23:57:05Z" data-format="time" title="2026-11-11T23:57:05Z">23:57 UTC</time>`},
		{"day", `<time datetime="2026-11-11T23:57:05Z" data-format="day" title="2026-11-11T23:57:05Z">Nov 11</time>`},
		{"short", `<time datetime="2026-11-11T23:57:05Z" data-format="short" title="2026-11-11T23:57:05Z">Nov 11 23:57 UTC</time>`},
		{"seconds", `<time datetime="2026-11-11T23:57:05Z" data-format="seconds" title="2026-11-11T23:57:05Z">Nov 11 23:57:05 UTC</time>`},
		{"weekday", `<time datetime="2026-11-11T23:57:05Z" data-format="weekday" title="2026-11-11T23:57:05Z">Wed Nov 11 23:57 UTC</time>`},
		{"minute", `<time datetime="2026-11-11T23:57:05Z" data-format="minute" title="2026-11-11T23:57:05Z">Nov 11, 2026 23:57 UTC</time>`},
		{"full", `<time datetime="2026-11-11T23:57:05Z" data-format="full" title="2026-11-11T23:57:05Z">Nov 11, 2026 23:57:05 UTC</time>`},
	} {
		if got := localTime(at, tc.format); got != template.HTML(tc.want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.format, got, tc.want)
		}
	}
	// a time in another zone is the same instant
	if got := localTime(at.In(time.FixedZone("JST", 9*3600)), "time"); !strings.Contains(string(got), `datetime="2026-11-11T23:57:05Z"`) {
		t.Errorf("zoned time: %s", got)
	}
	if got := localTime(time.Time{}, "short"); got != "" {
		t.Errorf("zero time = %q, want nothing", got)
	}
	// a relative time keeps its words; the browser adds the local instant as its title
	now := at.Add(5 * time.Minute)
	if got, want := localAgo(now, at), template.HTML(`<time datetime="2026-11-11T23:57:05Z" title="2026-11-11T23:57:05Z">5m ago</time>`); got != want {
		t.Errorf("localAgo = %s, want %s", got, want)
	}
	if got := localAgo(now, time.Time{}); got != "never" {
		t.Errorf("localAgo(zero) = %s", got)
	}
}

// Text the server stored with an instant in it (a queued run's reason) shows the instant locally.
func TestLocalTextWrapsInstants(t *testing.T) {
	t.Parallel()
	got := localText(`host-1 <a> has no room yet (last measured 2026-11-11T23:57:00Z)`)
	want := template.HTML(`host-1 &lt;a&gt; has no room yet (last measured <time datetime="2026-11-11T23:57:00Z" data-format="short" title="2026-11-11T23:57:00Z">Nov 11 23:57 UTC</time>)`)
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}

// A run event's Markdown (a queued run's reason) shows its instants locally too, but never inside a
// tag's attributes.
func TestLocalMarkdownWrapsInstantsInText(t *testing.T) {
	t.Parallel()
	got := string(localMarkdown("Queued: waiting (last measured 2026-11-11T23:57:00Z), see [log](https://example.com/?at=2026-11-11T23:57:00Z)"))
	if !strings.Contains(got, `(last measured <time datetime="2026-11-11T23:57:00Z" data-format="short"`) {
		t.Errorf("instant in text not local: %s", got)
	}
	if !strings.Contains(got, `href="https://example.com/?at=2026-11-11T23:57:00Z"`) {
		t.Errorf("instant in an attribute was changed: %s", got)
	}
}

// Chart axes label their ends with times the browser localizes too (an SVG <text>, which takes no <time>).
func TestChartLabelsAreLocal(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 11, 4, 3, 0, 0, 0, time.UTC)
	svg := string(usageChart(nil, from, from.Add(7*24*time.Hour)))
	if !strings.Contains(svg, `data-datetime="2026-11-04T03:00:00Z" data-format="day"`) {
		t.Errorf("usage chart start label is not local: %s", svg)
	}
}

// No page formats a clock time on the server: every one goes through localTime, so it shows in the
// reader's zone. Text other packages store or return for pages to show (an error, a reason) names
// an instant in RFC 3339, UTC, which localText shows locally. A new template, handler or package
// that formats a clock time fails here.
func TestNoServerFormattedClockTimes(t *testing.T) {
	t.Parallel()
	clock := regexp.MustCompile(`15:04|"Mon Jan|"Jan 2|\bMST\b|time\.(DateTime|Kitchen|Stamp\w*|ANSIC|UnixDate|RubyDate|RFC822\w*|RFC850|RFC1123\w*)\b|` +
		`toISOString\(\)\.replace\("T"|toISOString\(\)\.slice\(0, 16\)`)
	// what is never shown on a page: localtime.go holds the fallback layouts, and the host client's
	// enrollment code is logged on the host itself, in that host's zone; hostwatch writes phone
	// notifications, read on the phone in NOTIFY_TIME_ZONE (the banner formats its own times in the browser)
	allowed := map[string]bool{"localtime.go": true, filepath.Join("..", "hostclient", "keys.go"): true,
		filepath.Join("..", "hostwatch", "hostwatch.go"): true}
	for _, root := range []string{".", "..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(f string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if root == ".." && f == filepath.Join("..", "web") { // walked as "."
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(f, "_test.go") || allowed[f] ||
				!(strings.HasSuffix(f, ".go") || strings.HasSuffix(f, ".html") || strings.HasSuffix(f, ".js")) {
				return nil
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			// Fast literal prefilter avoids running the 12-way NFA regexp under -race on files that cannot match.
			matched := false
			for _, lit := range [][]byte{
				[]byte("15:04"), []byte(`"Mon Jan`), []byte(`"Jan 2`), []byte("MST"),
				[]byte("time.DateTime"), []byte("time.Kitchen"), []byte("time.Stamp"),
				[]byte("time.ANSIC"), []byte("time.UnixDate"), []byte("time.RubyDate"),
				[]byte("time.RFC822"), []byte("time.RFC850"), []byte("time.RFC1123"),
				[]byte("toISOString"),
			} {
				if bytes.Contains(b, lit) {
					matched = true
					break
				}
			}
			if !matched || !clock.Match(b) {
				return nil
			}
			for i, line := range strings.Split(string(b), "\n") {
				if clock.MatchString(line) {
					t.Errorf("%s:%d formats a clock time on the server; use localTime (internal/web/localtime.go), or RFC 3339 in UTC for text a page shows: %s",
						f, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Every page loads localtime.js, and the server serves it.
func TestPagesLoadLocalTimeScript(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for _, path := range []string{"/", "/workflows", "/schedules", "/usage", "/resources", "/whats-new", "/account", "/workflow-proposals"} {
		page := get(t, h, path, nil)
		if page.Code != 200 || !strings.Contains(page.Body.String(), `<script src="/localtime.js" defer></script>`) {
			t.Errorf("%s: %d, no localtime.js", path, page.Code)
		}
	}
	if r := call(t, h, "GET", "/localtime.js", "", nil); r.Code != 200 || !strings.Contains(r.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("localtime.js: %d %s", r.Code, r.Header())
	}
}

// localtime.js shows each time in the browser's own zone: the same instant reads differently in
// New York and Tokyo, a relative time keeps its words, and a date alone is left as written.
func TestLocalTimeScriptUsesBrowserZone(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/localtime.test.ts", "")
}
