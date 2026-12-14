package workflow

import (
	"encoding/json"
	"strings"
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

func TestParseInputCLIStanding(t *testing.T) {
	t.Parallel()
	const wf = "11111111-1111-1111-1111-111111111111"
	path, body, _, err := parseInputCLI([]string{"--standing", "--expires", "7d", "--workflow", wf, "--repo", "/w/app", "--text", "Routine staging updates are approved."}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/workflow-standing-inputs" {
		t.Errorf("path = %q", path)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"text": "Routine staging updates are approved.", "expires": "7d", "workflowId": wf, "repo": "/w/app"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("body[%q] = %q, want %q", k, got[k], v)
		}
	}
	for _, args := range [][]string{
		{"--standing", "--text", "x"},                                         // no --expires
		{"--standing", "--expires", "1h", "--run", "abcd1234", "--text", "x"}, // --run with --standing
		{"--standing", "--expires", "1h", "--workflow", "nope", "--text", "x"},
		{"--run", "abcd1234", "--expires", "1h", "--text", "x"}, // scope flags without --standing
		{"--run", "abcd1234", "--repo", "/w/app", "--text", "x"},
	} {
		if _, _, _, err := parseInputCLI(args, strings.NewReader("")); err == nil {
			t.Errorf("parseInputCLI(%q) succeeded, want an error", args)
		}
	}
}
