package hostclient

import "testing"

func TestPaseoVersionAtLeast(t *testing.T) {
	t.Parallel()
	cases := []struct {
		v, min string
		ok     bool
	}{
		{"0.18.2", "0.17.0", true},
		{"0.17.0", "0.17.0", true},
		{"v0.17.1", "0.17.0", true},
		{"0.15.4", "0.17.0", false},
		{"0.9.0", "0.17.0", false},
		{"1.0.0", "0.17.0", true},
		{"0.17.0-beta.1", "0.17.0", true},
		{"", "0.17.0", false},
		{"garbage", "0.17.0", false},
	}
	for _, c := range cases {
		if got := PaseoVersionAtLeast(c.v, c.min); got != c.ok {
			t.Errorf("PaseoVersionAtLeast(%q, %q) = %v, want %v", c.v, c.min, got, c.ok)
		}
	}
}
