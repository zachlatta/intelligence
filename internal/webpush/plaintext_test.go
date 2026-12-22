package webpush

import (
	"strings"
	"testing"
)

func TestPlainTextStripsMarkdownAndShortensLongLinks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "headings bold italic inline code",
			in:   "## Status update\n\nThe **deploy** for `service_worker` is _done_ and ~~old~~ `v1` is gone.",
			want: "Status update\nThe deploy for service_worker is done and old v1 is gone.",
		},
		{
			name: "preserves snake_case identifiers",
			in:   "Updated bot_status and unread_count_total in schema.",
			want: "Updated bot_status and unread_count_total in schema.",
		},
		{
			name: "markdown links and images",
			in:   "See [the release notes](https://example.com/org/repo/releases/tag/v1.2.3?ref=abc) and ![chart](https://example.com/img.png).",
			want: "See the release notes and chart.",
		},
		{
			name: "bare long link shortened to host with punctuation preserved",
			in:   "Check https://docs.example.com/team/2026/12/quarterly-review-summary?tab=overview#section-3, then reply.",
			want: "Check docs.example.com, then reply.",
		},
		{
			name: "www prefix stripped on shortened link",
			in:   "Opened https://www.example.com/a/very/long/path/to/some/resource/123456.",
			want: "Opened example.com.",
		},
		{
			name: "fenced code block",
			in:   "Ran:\n```bash\nmake test\n```\nAll green.",
			want: "Ran:\nmake test\nAll green.",
		},
		{
			name: "tables and horizontal rules",
			in:   "Summary:\n---\n| Service | State |\n|---|---|\n| API | healthy |\n| Worker | queued |",
			want: "Summary:\nService · State\nAPI · healthy\nWorker · queued",
		},
		{
			name: "bullets task lists and blockquotes",
			in:   "> Quote line\n- [x] First item\n- [ ] Second item\n* Third item",
			want: "Quote line\nFirst item\nSecond item\nThird item",
		},
		{
			name: "escaped markdown punctuation",
			in:   `Use \*stars\* and \[brackets\] literally.`,
			want: "Use *stars* and [brackets] literally.",
		},
		{
			name: "unclosed bold at truncation boundary",
			in:   "Status: **still running when clipped…",
			want: "Status: still running when clipped…",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := PlainText(tc.in)
			if got != tc.want {
				t.Fatalf("PlainText(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
			for _, bad := range []string{"**", "```", "~~", "](http", "https://", "http://"} {
				if strings.Contains(got, bad) {
					t.Errorf("PlainText output %q still contains %q", got, bad)
				}
			}
		})
	}
}

func TestPlainTitleSingleLine(t *testing.T) {
	t.Parallel()
	got := PlainTitle("## **Weekly** `report`\nwith https://example.com/very/long/path/here")
	want := "Weekly report with example.com"
	if got != want {
		t.Fatalf("PlainTitle = %q, want %q", got, want)
	}
}
