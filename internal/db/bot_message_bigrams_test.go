package db_test

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The function's first definition, which the index of older messages was made with.
const oldBigrams = `CREATE FUNCTION pg_temp.old_bigrams(s text) RETURNS text[] LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT COALESCE(ARRAY(
        SELECT DISTINCT ch || next_ch
        FROM (
            SELECT ch, lead(ch) OVER (ORDER BY ord) AS next_ch
            FROM unnest(string_to_array(lower(s), NULL)) WITH ORDINALITY AS u(ch, ord)
        ) pairs
        WHERE next_ch IS NOT NULL
          AND ch !~ '\s'
          AND next_ch !~ '\s'
    ), ARRAY[]::text[]);
$$`

// TestBotMessageBigrams: the index on bot_message_bigrams is not made again when the function changes, so
// every text must keep the bigrams it had. A long text takes about a third of the time it took. Both are
// timed on one connection, in turns, so a busy machine slows both.
func TestBotMessageBigrams(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c, err := dbtest.New(t).Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := c.Exec(ctx, oldBigrams); err != nil {
		t.Fatal(err)
	}
	of := func(function, text string) ([]string, time.Duration) {
		t.Helper()
		var got []string
		start := time.Now()
		if err := c.QueryRow(ctx, "SELECT "+function+"($1)", text).Scan(&got); err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		slices.Sort(got)
		return got, took
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	random := func(n int, alphabet string) string {
		runes, b := []rune(alphabet), strings.Builder{}
		for range n {
			b.WriteRune(runes[rnd.IntN(len(runes))])
		}
		return b.String()
	}
	texts := []string{"", "a", " ", "  ", "ab", "aB", "a b", " ab ", "aaaa", "a\tb\nc\r\nd", "a\u00a0b\u2003c\u3000d\u2028e\u0085f", "kö東京unbroken99",
		"İstanbul ΣΑΣ ß ẞ ŉ", "e\u0301é e\u0301", "ﬀ ff", "👩‍👩‍👧 🇫🇷", "%_\\'\"{},NULL null", "a\u200bb\u200dc\ufeffd", "Ⅷⅷ ①１1", "ǅ Ǆ ǆ"}
	for range 200 {
		texts = append(texts, random(rnd.IntN(60), "aAbB1 \t\n\u00a0\u2003\u3000éÉe\u0301İiıIßẞΣσς東京👩\u200d%_\\'"))
	}
	for _, text := range texts {
		got, _ := of("bot_message_bigrams", text)
		if want, _ := of("pg_temp.old_bigrams", text); !slices.Equal(got, want) {
			t.Errorf("bigrams of %q = %q, want %q", text, got, want)
		}
	}

	long := strings.Repeat("abcdefghij0123456789", 10000) + "kö東京unbroken99"
	before, now := time.Hour, time.Hour
	for range 3 {
		want, old := of("pg_temp.old_bigrams", long)
		got, took := of("bot_message_bigrams", long)
		if !slices.Equal(got, want) {
			t.Fatalf("a long text has the bigrams %q, want %q", got, want)
		}
		before, now = min(before, old), min(now, took)
	}
	if now >= before {
		t.Errorf("a long text takes %v, and took only %v before", now, before)
	}
	t.Logf("a long text: %v, before %v", now, before)
}
