package schedule

import (
	"strings"
	"testing"
	"time"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestCronNext(t *testing.T) {
	t.Parallel()
	ny := mustZone(t, "America/New_York")
	den := mustZone(t, "America/Denver")
	utc := time.UTC
	for _, tt := range []struct {
		expr  string
		loc   *time.Location
		after time.Time
		want  []time.Time // the next slots, in order
	}{
		{"0 5 * * *", ny, time.Date(2026, 12, 13, 12, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 14, 5, 0, 0, 0, ny), time.Date(2026, 12, 15, 5, 0, 0, 0, ny)}},
		// A slot equal to after is not next: after is the slot just fired.
		{"0 5 * * *", ny, time.Date(2026, 12, 14, 5, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 15, 5, 0, 0, 0, ny)}},
		{"0 6-22/2 * * *", ny, time.Date(2026, 12, 13, 21, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 13, 22, 0, 0, 0, ny), time.Date(2026, 12, 14, 6, 0, 0, 0, ny), time.Date(2026, 12, 14, 8, 0, 0, 0, ny)}},
		{"30 11,23 * * *", ny, time.Date(2026, 12, 13, 12, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 13, 23, 30, 0, 0, ny), time.Date(2026, 12, 14, 11, 30, 0, 0, ny)}},
		// Weekdays: Friday 2026-12-18 at 10 then Monday.
		{"0 10 * * 1-5", ny, time.Date(2026, 12, 18, 9, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 18, 10, 0, 0, 0, ny), time.Date(2026, 12, 21, 10, 0, 0, 0, ny)}},
		// Sunday as 0 and as 7, and by name.
		{"0 13 * * 0", ny, time.Date(2026, 12, 14, 0, 0, 0, 0, ny), []time.Time{time.Date(2026, 12, 20, 13, 0, 0, 0, ny)}},
		{"0 13 * * 7", ny, time.Date(2026, 12, 14, 0, 0, 0, 0, ny), []time.Time{time.Date(2026, 12, 20, 13, 0, 0, 0, ny)}},
		{"0 13 * * SUN", ny, time.Date(2026, 12, 14, 0, 0, 0, 0, ny), []time.Time{time.Date(2026, 12, 20, 13, 0, 0, 0, ny)}},
		// Every third day of the month: 1, 4, 7, ... 31, then the 1st.
		{"0 10 */3 * *", ny, time.Date(2026, 12, 29, 0, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 31, 10, 0, 0, 0, ny), time.Date(2027, 1, 1, 10, 0, 0, 0, ny), time.Date(2027, 1, 4, 10, 0, 0, 0, ny)}},
		// A dated one-shot in a month: next year after it passes.
		{"0 9 1,8,15 12 *", ny, time.Date(2026, 12, 13, 0, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 12, 15, 9, 0, 0, 0, ny), time.Date(2027, 12, 1, 9, 0, 0, 0, ny)}},
		{"59 17 14 12 *", den, time.Date(2026, 12, 11, 0, 0, 0, 0, den), []time.Time{time.Date(2026, 12, 14, 17, 59, 0, 0, den)}},
		// Day of month and day of week both restricted: either matches (Vixie cron).
		{"0 0 13 * 5", utc, time.Date(2026, 11, 1, 0, 0, 0, 0, utc),
			[]time.Time{time.Date(2026, 11, 6, 0, 0, 0, 0, utc), time.Date(2026, 11, 13, 0, 0, 0, 0, utc), time.Date(2026, 11, 20, 0, 0, 0, 0, utc)}},
		// Leap day.
		{"0 0 29 2 *", utc, time.Date(2026, 3, 1, 0, 0, 0, 0, utc), []time.Time{time.Date(2028, 2, 29, 0, 0, 0, 0, utc)}},
		{"@hourly", utc, time.Date(2026, 1, 1, 0, 30, 0, 0, utc), []time.Time{time.Date(2026, 1, 1, 1, 0, 0, 0, utc)}},
		{"@weekly", utc, time.Date(2026, 12, 14, 0, 0, 0, 0, utc), []time.Time{time.Date(2026, 12, 20, 0, 0, 0, 0, utc)}},
		{"*/15 * * * *", utc, time.Date(2026, 1, 1, 0, 7, 30, 0, utc), []time.Time{time.Date(2026, 1, 1, 0, 15, 0, 0, utc), time.Date(2026, 1, 1, 0, 30, 0, 0, utc)}},
		{"0 9 * JAN,dec MON-fri", utc, time.Date(2026, 12, 31, 10, 0, 0, 0, utc), []time.Time{time.Date(2027, 1, 1, 9, 0, 0, 0, utc)}},
	} {
		c, err := ParseCron(tt.expr)
		if err != nil {
			t.Errorf("%q: %v", tt.expr, err)
			continue
		}
		after := tt.after
		for i, want := range tt.want {
			got, ok := c.Next(after, tt.loc)
			if !ok || !got.Equal(want) {
				t.Errorf("%q after %v (#%d): got %v (%v), want %v", tt.expr, after, i, got, ok, want)
				break
			}
			after = got
		}
	}
}

// A wall time that does not exist (spring forward) still fires that day, right after the jump;
// one that happens twice (fall back) fires once.
func TestCronNextAcrossDST(t *testing.T) {
	t.Parallel()
	ny := mustZone(t, "America/New_York")
	c, err := ParseCron("30 2 * * *")
	if err != nil {
		t.Fatal(err)
	}
	// 2027-03-14: clocks jump from 02:00 EST to 03:00 EDT.
	got, ok := c.Next(time.Date(2027, 3, 13, 12, 0, 0, 0, ny), ny)
	if want := time.Date(2027, 3, 14, 7, 30, 0, 0, time.UTC); !ok || !got.Equal(want) {
		t.Errorf("spring forward: got %v, want %v (03:30 EDT)", got.UTC(), want)
	}
	next, _ := c.Next(got, ny)
	if want := time.Date(2027, 3, 15, 6, 30, 0, 0, time.UTC); !next.Equal(want) {
		t.Errorf("day after spring forward: got %v, want %v", next.UTC(), want)
	}

	// 2026-11-01: 01:30 happens twice (EDT then EST); fire once, at the first.
	c, _ = ParseCron("30 1 * * *")
	first, _ := c.Next(time.Date(2026, 10, 31, 12, 0, 0, 0, ny), ny)
	if want := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC); !first.Equal(want) {
		t.Errorf("fall back: got %v, want %v (01:30 EDT)", first.UTC(), want)
	}
	second, _ := c.Next(first, ny)
	if want := time.Date(2026, 11, 2, 6, 30, 0, 0, time.UTC); !second.Equal(want) {
		t.Errorf("after fall back: got %v, want %v (next day 01:30 EST)", second.UTC(), want)
	}

	// An hourly job fires once per wall-clock hour through fall back: the repeated 01:00 fires
	// once (EDT), then 02:00 EST.
	c, _ = ParseCron("0 * * * *")
	at := time.Date(2026, 11, 1, 4, 30, 0, 0, time.UTC) // 00:30 EDT
	var slots []string
	for range 4 {
		at, _ = c.Next(at, ny)
		slots = append(slots, at.UTC().Format("15:04"))
	}
	if got, want := strings.Join(slots, " "), "05:00 07:00 08:00 09:00"; got != want {
		t.Errorf("hourly through fall back: %s, want %s", got, want)
	}
}

func TestParseCronRefusesBadExpressions(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *",
		"* * * 13 *", "* * * * 8", "*/0 * * * *", "5-1 * * * *", "a * * * *", "1,,2 * * * *", "@sometimes",
		"0 0 30 2 *", // never: February has no 30th
	} {
		if _, err := ParseCron(expr); err == nil {
			t.Errorf("%q: accepted", expr)
		}
	}
}

func TestCadenceText(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 14, 17, 59, 0, 0, time.UTC)
	for _, tt := range []struct {
		cron  string
		every *int
		at    *time.Time
		want  string
	}{
		{"0 5 * * *", nil, nil, "daily at 05:00"},
		{"0 10 * * 1-5", nil, nil, "weekdays at 10:00"},
		{"0 13 * * 0", nil, nil, "Sundays at 13:00"},
		{"30 * * * *", nil, nil, "hourly at :30"},
		{"0 6-22/2 * * *", nil, nil, "cron 0 6-22/2 * * *"},
		{"05 5 * * *", nil, nil, "cron 05 5 * * *"},
		{"", ptr(7200), nil, "every 2h"},
		{"", ptr(5400), nil, "every 1h30m"},
		{"", ptr(60), nil, "every 1m"},
		{"", nil, &at, "once at 2026-12-14T17:59:00Z"},
	} {
		if got := CadenceText(tt.cron, tt.every, tt.at); got != tt.want {
			t.Errorf("%q %v %v: %q, want %q", tt.cron, tt.every, tt.at, got, tt.want)
		}
	}
}

// TestCronAndEveryText: the words both schedule pages (workflow and Paseo daemon) give a cadence.
func TestCronAndEveryText(t *testing.T) {
	t.Parallel()
	for cron, want := range map[string]string{"0 7 * * *": "daily at 07:00", "30 17 * * 1-5": "weekdays at 17:30",
		"0 3 * * 1": "Mondays at 03:00", "0 */3 * * *": "cron 0 */3 * * *", "15 * * * *": "hourly at :15"} {
		if got := CronText(cron); got != want {
			t.Errorf("CronText(%q) = %q, want %q", cron, got, want)
		}
	}
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", 2 * time.Hour: "2h", 90 * time.Minute: "1h30m", 45 * time.Second: "45s"} {
		if got := EveryText(d); got != want {
			t.Errorf("EveryText(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestCatchUpText(t *testing.T) {
	t.Parallel()
	for secs, want := range map[int]string{0: "0s", 3600: "1h", 1800: "30m", 5400: "1h30m", 604800: "168h", 90: "90s"} {
		if got := (Schedule{CatchUpSeconds: secs}).CatchUpText(); got != want {
			t.Errorf("CatchUpText(%d) = %q, want %q", secs, got, want)
		}
	}
}
