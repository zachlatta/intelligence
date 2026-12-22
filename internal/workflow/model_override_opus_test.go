package workflow

import (
	"slices"
	"testing"
)

// A follow-up that names Opus picks the newest Opus a host lists, and one that names Opus 5.6 or
// 5.5 gets exactly that release, with no code change when a new Opus ships.
func TestModelOverridePicksTheNamedOrNewestOpus(t *testing.T) {
	t.Parallel()
	catalog := []CatalogModel{
		{Provider: "claude", ID: "claude-opus-5-5", Label: "Opus 5.5"},
		{Provider: "claude", ID: "claude-opus-5-6", Label: "Opus 5.6"},
		{Provider: "claude", ID: "claude-opus-5", Label: "Opus 5"},
		{Provider: "claude", ID: "claude-opus-4-8[1m]", Label: "Opus 4.8 1M"},
		{Provider: "claude", ID: "claude-sonnet-5-5", Label: "Sonnet 5.5"},
		{Provider: "antigravity", ID: "claude-opus-5-5", Label: "Claude Opus 5.5"},
	}
	cases := []struct {
		body   string
		groups map[string]bool
		want   string
	}{
		{"Use opus 5.6 for this", nil, "claude/claude-opus-5-6"},
		{"Please retry with Claude Opus 5.6.", nil, "claude/claude-opus-5-6"},
		{"Run on claude-opus-5-6 please", nil, "claude/claude-opus-5-6"},
		{"Use opus 5.5 for this", nil, "claude/claude-opus-5-5"},
		{"Use opus for this", nil, "claude/claude-opus-5-6"},
		// An enabled model group member still wins, as before: groups are how a release is chosen.
		{"Use opus for this", map[string]bool{"claude/claude-opus-5-5": true}, "claude/claude-opus-5-5"},
		{"Use opus for this", map[string]bool{"claude/claude-opus-5-5": true, "claude/claude-opus-5-6": true}, "claude/claude-opus-5-6"},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			m, ok := DetectModelMention(tc.body, catalog, nil)
			if !ok {
				t.Fatalf("DetectModelMention(%q) found nothing", tc.body)
			}
			matches := matchCatalogModels(m, catalog)
			native := nativeProviderFor(m.Normalized)
			slices.SortStableFunc(matches, func(a, b CatalogModel) int {
				return compareCatalogCandidates(a, b, native, m.Normalized, tc.groups)
			})
			if len(matches) == 0 {
				t.Fatalf("%q (%+v) matched no catalog model", tc.body, m)
			}
			if got := matches[0].Provider + "/" + matches[0].ID; got != tc.want {
				t.Fatalf("%q picked %s, want %s (candidates %+v)", tc.body, got, tc.want, matches)
			}
		})
	}
}
