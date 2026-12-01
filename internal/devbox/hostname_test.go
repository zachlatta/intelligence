package devbox_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

var rfc1123Label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func TestNewHostNameUsesThePrefixDateAndSixHex(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 23, 30, 0, 0, time.FixedZone("EST", -5*3600)) // 2026-12-01 in UTC
	for _, tc := range []struct{ prefix, want string }{
		{"", `^devbox-20261201-[0-9a-f]{6}$`}, // unset: the default
		{"devbox", `^devbox-20261201-[0-9a-f]{6}$`},
		{"zrl-devbox", `^zrl-devbox-20261201-[0-9a-f]{6}$`},
		{strings.Repeat("a", devbox.MaxHostNamePrefixLen), `^a{47}-20261201-[0-9a-f]{6}$`},
	} {
		name := devbox.NewHostName(tc.prefix, now)
		if !regexp.MustCompile(tc.want).MatchString(name) {
			t.Errorf("NewHostName(%q) = %q, want %s", tc.prefix, name, tc.want)
		}
		if !rfc1123Label.MatchString(name) || len(name) > 63 {
			t.Errorf("NewHostName(%q) = %q is not a DNS label", tc.prefix, name)
		}
		if !devbox.IsHostName(tc.prefix, name) {
			t.Errorf("IsHostName(%q, %q) = false for its own name", tc.prefix, name)
		}
	}
	if a, b := devbox.NewHostName("zrl-devbox", now), devbox.NewHostName("zrl-devbox", now); a == b {
		t.Errorf("two names collided: %q", a)
	}
}

func TestIsHostNameMatchesOnlyThisPrefixsGeneratedNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prefix, name string
		want         bool
	}{
		{"", "devbox-20261130-a1b2c3", true},
		{"devbox", "devbox-20261130-a1b2c3", true},
		{"zrl-devbox", "zrl-devbox-20261130-a1b2c3", true},
		// Another person's prefix, or the default when a custom one is set: not ours.
		{"zrl-devbox", "devbox-20261130-a1b2c3", false},
		{"devbox", "zrl-devbox-20261130-a1b2c3", false},
		{"zrl-devbox", "zrl-devbox-x-20261130-a1b2c3", false},
		{"zrl", "zrl-devbox-20261130-a1b2c3", false},
		// Not a generated name: hand-named servers in a shared account stay untouched.
		{"devbox", "devbox-mine", false},
		{"devbox", "devbox-", false},
		{"devbox", "devbox", false},
		{"devbox", "", false},
		{"devbox", "devbox-2026113-a1b2c3", false},
		{"devbox", "devbox-20261130-a1b2c", false},
		{"devbox", "devbox-20261130-a1b2c3d", false},
		{"devbox", "devbox-20261130-A1B2C3", false},
		{"devbox", "DEVBOX-20261130-a1b2c3", false},
		{"devbox", "devbox-20261130-a1b2c3.example", false},
		{"devbox", "xdevbox-20261130-a1b2c3", false},
		// Regex metacharacters in a prefix are literal (an invalid prefix never matches anything).
		{"dev.box", "devxbox-20261130-a1b2c3", false},
	} {
		if got := devbox.IsHostName(tc.prefix, tc.name); got != tc.want {
			t.Errorf("IsHostName(%q, %q) = %v, want %v", tc.prefix, tc.name, got, tc.want)
		}
	}
}

func TestValidateHostNamePrefix(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"devbox", "zrl-devbox", "a", "0", "z9", "a-b-c", "box2", "a--b",
		strings.Repeat("a", 47), "a" + strings.Repeat("-", 45) + "b"} {
		if err := devbox.ValidateHostNamePrefix(ok); err != nil {
			t.Errorf("ValidateHostNamePrefix(%q) = %v, want ok", ok, err)
		}
	}
	for _, bad := range []string{"", " ", "-devbox", "devbox-", "-", "ZRL-devbox", "zrl_devbox", "zrl.devbox",
		"zrl devbox", " zrl", "zrl ", "zrl\n", "dévbox", strings.Repeat("a", 48)} {
		err := devbox.ValidateHostNamePrefix(bad)
		if err == nil {
			t.Errorf("ValidateHostNamePrefix(%q) = nil, want an error", bad)
		}
	}
	if err := devbox.ValidateHostNamePrefix(strings.Repeat("a", 48)); err == nil || !strings.Contains(err.Error(), "47") {
		t.Errorf("too-long prefix error = %v, want it to name the 47-character limit", err)
	}
}
