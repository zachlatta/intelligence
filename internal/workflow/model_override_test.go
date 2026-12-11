package workflow

import (
	"testing"
)

func TestStripQuotedReply(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain message",
			in:   "Use opus to do it",
			want: "Use opus to do it",
		},
		{
			name: "gmail on wrote quote",
			in:   "Can you check the total?\n\nOn Mon, Dec 10, 2026 at 10:00 AM Alice wrote:\n> thanks, opus is great",
			want: "Can you check the total?",
		},
		{
			name: "wrapped on wrote quote",
			in:   "Looks good.\n\nOn Mon, Dec 10, 2026 at 10:00 AM Alice <alice@example.com>\nwrote:\n> thanks, opus is great",
			want: "Looks good.",
		},
		{
			name: "leading quoted line",
			in:   "> thanks, opus is great\n\nCan you also check the total?",
			want: "Can you also check the total?",
		},
		{
			name: "original message divider",
			in:   "Please re-check.\n\n-----Original Message-----\nFrom: Bob\nUse opus",
			want: "Please re-check.",
		},
		{
			name: "only quoted text",
			in:   "> thanks, opus is great",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := StripQuotedReply(tc.in); got != tc.want {
				t.Fatalf("StripQuotedReply(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDetectModelMention(t *testing.T) {
	t.Parallel()
	catalog := []CatalogModel{
		{Provider: "claude", ID: "claude-opus-5-5", Label: "Opus 5.5"},
		{Provider: "claude", ID: "claude-sonnet-5-5", Label: "Sonnet 5.5"},
		{Provider: "claude", ID: "claude-haiku-5-5", Label: "Haiku 5.5"},
		{Provider: "codex", ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol"},
		{Provider: "antigravity", ID: "gemini-4-neon", Label: "Gemini 4 Neon"},
		{Provider: "antigravity", ID: "claude-opus-5-5", Label: "Claude Opus 5.5"},
	}
	cases := []struct {
		name      string
		body      string
		wantFound bool
		wantMatch string
	}{
		{name: "simple opus", body: "Use opus to do it", wantFound: true, wantMatch: "opus"},
		{name: "case insensitive opus 5.5", body: "Please retry with OPUS 5.5.", wantFound: true, wantMatch: "OPUS 5.5"},
		{name: "sonnet", body: "Try sonnet instead", wantFound: true, wantMatch: "sonnet"},
		{name: "gpt", body: "Can you run this with gpt?", wantFound: true, wantMatch: "gpt"},
		{name: "exact model id", body: "Run on claude-opus-5-5 please", wantFound: true, wantMatch: "claude-opus-5-5"},
		{name: "gemini", body: "Use gemini for this", wantFound: true, wantMatch: "gemini"},
		{name: "unknown model family", body: "Try llama for this", wantFound: true, wantMatch: "llama"},
		{name: "unknown opus version", body: "Use opus 9.9 to check", wantFound: true, wantMatch: "opus 9.9"},
		{name: "word boundary octopus", body: "Tell me about the octopus exhibit", wantFound: false},
		{name: "word boundary claudette", body: "Email Claudette about Tuesday", wantFound: false},
		{name: "url ignored", body: "Check https://example.com/opus/guide for details", wantFound: false},
		{name: "email address ignored", body: "CC opus@example.com on the thread", wantFound: false},
		{name: "quoted reply ignored", body: "Can you double check?\n\nOn Mon, Dec 10, 2026 at 10:00 AM Bob wrote:\n> thanks, opus is great", wantFound: false},
		{name: "inline quote ignored", body: "> thanks, opus is great\n\nPlease check the total.", wantFound: false},
		{name: "normal follow-up", body: "Can you also check the total for last month?", wantFound: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, ok := DetectModelMention(tc.body, catalog, nil)
			if ok != tc.wantFound {
				t.Fatalf("DetectModelMention(%q) found=%v (%+v), want %v", tc.body, ok, m, tc.wantFound)
			}
			if tc.wantFound && m.Matched != tc.wantMatch {
				t.Fatalf("DetectModelMention(%q) matched=%q, want %q", tc.body, m.Matched, tc.wantMatch)
			}
		})
	}
}
