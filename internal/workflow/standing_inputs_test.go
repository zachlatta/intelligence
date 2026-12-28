package workflow

import (
	"testing"
	"time"
)

func TestStandingScopeMatches(t *testing.T) {
	t.Parallel()
	const wf = "11111111-1111-1111-1111-111111111111"
	for _, c := range []struct {
		scopeWF, scopeRepo, runWF, runRepo string
		want                               bool
	}{
		{"", "", wf, "", true},
		{"", "", "", "/w/app", true},
		{wf, "", wf, "/w/app", true},
		{wf, "", "22222222-2222-2222-2222-222222222222", "/w/app", false},
		{"", "/w/app", wf, "/w/app/", true},
		{"", "/w/app", wf, "/w/other", false},
		{"", "/w/app", wf, "", false},
		{"", "app", wf, "/w/app", true},
		{"", "app", wf, "/w/application", false},
		{"", "w/app", wf, "/w/app", false},
		{"", "https://github.com/o/app", wf, "HTTPS://github.com/o/app/", true},
		{"", "https://github.com/o/app", wf, "/w/app", false},
		{wf, "app", wf, "/w/app", true},
		{wf, "app", wf, "/w/other", false},
	} {
		if got := StandingScopeMatches(c.scopeWF, c.scopeRepo, c.runWF, c.runRepo); got != c.want {
			t.Errorf("StandingScopeMatches(%q, %q, %q, %q) = %v, want %v", c.scopeWF, c.scopeRepo, c.runWF, c.runRepo, got, c.want)
		}
	}
}

func TestParseStandingExpiry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for raw, want := range map[string]time.Time{
		"24h":                  now.Add(24 * time.Hour),
		"2h30m":                now.Add(150 * time.Minute),
		"7d":                   now.Add(7 * 24 * time.Hour),
		"1d12h":                now.Add(36 * time.Hour),
		"30d":                  now.Add(30 * 24 * time.Hour),
		"2026-12-15T12:00:00Z": now.Add(24 * time.Hour),
	} {
		got, err := ParseStandingExpiry(raw, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseStandingExpiry(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "0h", "-1h", "0d", "31d", "30d1m", "2026-12-14T11:00:00Z", "soon", "1dxyz"} {
		if _, err := ParseStandingExpiry(raw, now); err == nil {
			t.Errorf("ParseStandingExpiry(%q) succeeded, want an error", raw)
		}
	}
}
