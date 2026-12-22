package web

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The spawn forms start on the newest Opus the host's own Paseo lists, so a new Opus release is the
// default as soon as a host can run it, and a host that cannot yet keeps the one it can.
func TestSpawnDefaultIsTheNewestOpusTheHostLists(t *testing.T) {
	t.Parallel()
	host := func(models ...string) fleet.Host {
		var h fleet.Host
		var ms []hostclient.Model
		for _, id := range models {
			ms = append(ms, hostclient.Model{ID: id})
		}
		h.Report.Paseo.Providers = []hostclient.Provider{
			{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "claude-opus-9-9-medium"}}},
			{Name: "claude", Available: true, Models: ms},
		}
		return h
	}
	cases := []struct {
		name string
		host fleet.Host
		want string
	}{
		{"opus 5.6 listed", host("claude-opus-5-5", "claude-opus-5-6", "claude-opus-5", "claude-fable-5-2"), "claude-opus-5-6"},
		{"order does not matter", host("claude-opus-5-6", "claude-opus-4-8", "claude-opus-5-5"), "claude-opus-5-6"},
		{"two-digit minor", host("claude-opus-5-9", "claude-opus-5-10"), "claude-opus-5-10"},
		{"only opus 5.5", host("claude-opus-5-5", "claude-opus-5", "claude-sonnet-5-5"), "claude-opus-5-5"},
		{"1m variants are not the default", host("claude-opus-5-5", "claude-opus-5-7[1m]"), "claude-opus-5-5"},
		{"no catalog yet", host(), "claude-opus-5-5"},
		{"no claude provider", fleet.Host{}, "claude-opus-5-5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := defaultAgent(tc.host)
			if got.Model != tc.want {
				t.Fatalf("defaultAgent model = %q, want %q", got.Model, tc.want)
			}
			if got.Provider != "claude" || got.Thinking != "medium" || got.Mode != "bypassPermissions" {
				t.Fatalf("defaultAgent = %+v, want claude, medium, bypassPermissions", got)
			}
		})
	}
}
