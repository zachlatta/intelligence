package web

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestBotPreviewTextIsPlain: a roster preview reads as the message would in Bot Chat, without its
// Markdown: emphasis, code, links and images keep their words, a heading, list or quote loses its
// marker, raw HTML stays text (the template escapes it), and it fits one line.
func TestBotPreviewTextIsPlain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"plain words", "plain words"},
		{"**bold** and __strong__", "bold and strong"},
		{"*italics* and _emphasis_", "italics and emphasis"},
		{"~~gone~~ now", "gone now"},
		{"run `make test` first", "run make test first"},
		{"see [the docs](https://example.com/docs) now", "see the docs now"},
		{"![a chart](https://example.com/c.png) attached", "a chart attached"},
		{"![](https://example.com/c.png)", "image"},
		{"<https://example.com/x>", "https://example.com/x"},
		{"# Heading", "Heading"},
		{"### **Weekly** review", "Weekly review"},
		{"- item one", "item one"},
		{"* item two", "item two"},
		{"1. first step", "first step"},
		{"- [x] done task", "done task"},
		{"> quoted **words**", "quoted words"},
		{"> - nested item", "nested item"},
		{"    indented code", "indented code"},
		{"```go", ""},
		{"<b>hi</b> <script>alert(1)</script>", "<b>hi</b> <script>alert(1)</script>"},
		{"a\tb   c", "a b c"},
		{"[label](javascript:alert(1))", "label"},
		{"[unclosed](https://exam", "[unclosed](https://exam"},
		{"5 * 3 = 15", "5 * 3 = 15"},
		{`\*not emphasis\*`, "*not emphasis*"},
		{"Tom &amp; Jerry", "Tom & Jerry"},
		{"#", ""},
		{"> -", ""},
		{"| Host | Status |", "Host · Status"},
		{"| **Host** | `up` |", "Host · up"},
		{"Host | Status | Notes", "Host · Status · Notes"},
		{"| a |  | [b](https://example.com) |", "a · b"},
		{`| a \| b | c |`, "a | b · c"},
		{"| `a | b` | c |", "a | b · c"},
		{"cats | dogs", "cats | dogs"},
		{"use `a || b` here", "use a || b here"},
	} {
		if got := botPreviewText(c.in); got != c.want {
			t.Errorf("botPreviewText(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	long := botPreviewText("**" + strings.Repeat("é", 300) + "**")
	if n := utf8.RuneCountInString(long); n != botPreviewRunes+1 || !strings.HasSuffix(long, "…") || strings.Contains(long, "*") {
		t.Errorf("long preview: %d runes %q, want %d runes ending in …", n, long, botPreviewRunes+1)
	}
	if got := botPreviewText(strings.Repeat("a", botPreviewRunes)); got != strings.Repeat("a", botPreviewRunes) {
		t.Errorf("a preview exactly the limit was clamped: %q", got)
	}
}

// TestBotsRosterPreviewsMarkdownAsPlainText: the roster has each bot's newest message
// without its Markdown (a table row's cells joined with " · ") as text, never as HTML, says whose it
// is (the app puts "You: " before the owner's), and skips a first line of bare block markers rather
// than having none.
func TestBotsRosterPreviewsMarkdownAsPlainText(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	ctx := t.Context()
	for _, body := range []string{
		`{"slug":"alpha","name":"Alpha","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"bravo","name":"Bravo","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"delta","name":"Delta","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"echo","name":"Echo","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"foxtrot","name":"Foxtrot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"golf","name":"Golf","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
	}
	say := func(slug, role, body string) {
		t.Helper()
		if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
			SELECT b.account_id, b.id, th.id, $2, CASE WHEN $2 = 'user' THEN 'owner' ELSE 'bot' END, $3
			FROM bots b JOIN bot_threads th ON th.bot_id = b.id AND th.is_default WHERE b.slug = $1`, slug, role, body); err != nil {
			t.Fatal(err)
		}
	}
	say("alpha", "bot", "\n```go\nfmt.Println(\"hi\")\n```")
	say("bravo", "bot", "# **Weekly** review: see [the plan](https://example.com/plan) and `make test`\n- next")
	say("delta", "user", "> <img src=x onerror=alert(1)> **please** check")
	say("echo", "bot", "#\nThe real first sentence")
	say("foxtrot", "bot", ">\n> quoted reply text")
	say("golf", "bot", "| **Host** | Status |\n|---|---|\n| a | up |")

	previews := map[string]string{}
	for _, b := range bootOf(t, h, "/bots").Roster.Bots {
		previews[b.Slug] = b.Preview
		if want := map[bool]string{true: "user", false: "bot"}[b.Slug == "delta"]; b.LastMessageRole != want {
			t.Errorf("%s: newest message is from %q, want %q", b.Slug, b.LastMessageRole, want)
		}
	}
	for slug, want := range map[string]string{
		"alpha":   `fmt.Println("hi")`,
		"bravo":   `Weekly review: see the plan and make test`,
		"delta":   `<img src=x onerror=alert(1)> please check`,
		"echo":    `The real first sentence`,
		"foxtrot": `quoted reply text`,
		"golf":    `Host · Status`,
	} {
		if previews[slug] != want {
			t.Errorf("%s: preview %q, want %q", slug, previews[slug], want)
		}
	}
	if page := get(t, h, "/bots", nil).Body.String(); strings.Contains(page, "<img src=x") {
		t.Error("a message's HTML reached the page")
	}
}
