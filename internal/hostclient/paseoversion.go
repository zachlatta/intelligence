package hostclient

import (
	"strconv"
	"strings"
)

// MinDevboxPaseoVersion is the oldest Paseo daemon a burst devbox may run. Paseo 0.17 is the first
// to list Antigravity models with thinking levels ("gemini-4-neon", thinking "high"); an older one
// lists only flat per-level models and refuses every hire that names a model and a level.
const MinDevboxPaseoVersion = "0.17.0"

// PaseoVersionAtLeast reports whether the Paseo version v (as the daemon reports it, with or
// without a leading "v" and a pre-release suffix) is at least min. An empty or unreadable
// version is never at least anything.
func PaseoVersionAtLeast(v, min string) bool {
	a, ok := parseVersion(v)
	if !ok {
		return false
	}
	b, ok := parseVersion(min)
	if !ok {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
