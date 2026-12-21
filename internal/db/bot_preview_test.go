package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestBotStatusPreviewIsTheFirstMeaningfulLine: bot_status.last_message_preview is the newest
// message's first line with something to read, skipping blank lines, code fences, rules, table
// delimiter rows and lines of nothing but block markers (#, >, -, 1.), so a reply that opens with a
// fence previews its code, not a bare ```.
func TestBotStatusPreviewIsTheFirstMeaningfulLine(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	twoAccounts(t, d)
	var botID, thread string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
		VALUES (1, 'chief', 'Bot', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`).Scan(&botID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, botID).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 1500)
	for _, c := range []struct{ body, want string }{
		{"plain", "plain"},
		{"\n\n   \n**Done**: shipped\nmore", "**Done**: shipped"},
		{"```go\nfunc main() {}\n```", "func main() {}"},
		{"~~~\n\n  ~~~\nafter", "after"},
		{"---\n***\n# Heading", "# Heading"},
		{"\r\n- item one\r\n", "- item one"},
		{"```\n```", ""},
		{"#\nThe real first sentence", "The real first sentence"},
		{">\n> quoted reply text", "> quoted reply text"},
		{"-\n* \n1.\n2)\n+\n> >\n> -\n> #\n## \nafter the markers", "after the markers"},
		{"| Host | Status |\n|---|---|\n| a | up |", "| Host | Status |"},
		{"|---|:---:|\n--- | ---\n| :-- | --: |\n| a | up |", "| a | up |"},
		{"well-known - fine | ok", "well-known - fine | ok"},
		{"|\n||\n| a |", "| a |"},
		{"- - -\n-- not a table", "-- not a table"},
		{long, long[:1000]},
	} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
			VALUES (1, $1, $2, 'bot', 'bot', $3)`, botID, thread, c.body); err != nil {
			t.Fatal(err)
		}
		var got *string
		if err := d.Owner.QueryRow(ctx, `SELECT last_message_preview FROM bot_status WHERE id = $1`, botID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if g := deref(got); g != c.want {
			t.Errorf("body %q: preview %q, want %q", c.body, g, c.want)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
