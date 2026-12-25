package bot

import (
	"strings"
	"testing"
)

// A bot's post that names a bot or the owner only in code marks wakes nobody, and says so: to the bot that
// posted, at once, and in the topic, once. A name outside them, a paused bot's, no bot's or its own is as ever.
func TestANameInCodeMarksWakesNobodyAndSaysSo(t *testing.T) {
	t.Parallel()
	const nobody, notAll = "This woke nobody: ", "This did not reach "
	for name, c := range map[string]struct {
		text, want string
		names      []string
	}{
		"a bot":                    {"`@beta-bot` please restart the feed", nobody, []string{"@beta-bot"}},
		"two bots":                 {"`@beta-bot` `@gamma-bot`: done?", nobody, []string{"@beta-bot, @gamma-bot"}},
		"in a longer span":         {"`@beta-bot please restart`", nobody, []string{"@beta-bot"}},
		"in a block":               {"Ask:\n```\n@Beta-Bot restart\n```", nobody, []string{"@beta-bot"}},
		"the owner":                {"`@owner` may I?", nobody, []string{"@owner"}},
		"the owner's name":         {"`@ann` may I?", nobody, []string{"@ann"}},
		"beside one that is woken": {"@gamma-bot ask `@beta-bot`", notAll, []string{"@beta-bot"}},
		"also outside":             {"@beta-bot: write `@beta-bot`", "", nil},
		"told in passing":          {"FYI @_beta-bot (`@beta-bot`)", "", nil},
		"told in code":             {"write `@_beta-bot`", "", nil},
		"no mention":               {"see `beta-bot`", "", nil},
		"no bot":                   {"see `@someone` and `ann@example.com`", "", nil},
		"a paused bot":             {"see `@delta-bot`", "", nil},
		"itself":                   {"I am `@alpha-bot`", "", nil},
		"an ordinary mention":      {"@beta-bot please", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := commsFixture(t)
			f.bot(f.ann, "delta-bot")
			f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'delta-bot'`)
			p := f.tells(f.working("alpha-bot"), "Feed is late", c.text)
			said := f.notes(p.Topic.ID)
			if c.want == "" {
				if p.Notice != "" || len(said) != 0 {
					t.Errorf("notice %q, notes %q, want none", p.Notice, said)
				}
				return
			}
			if !strings.HasPrefix(p.Notice, c.want) || len(said) != 1 || said[0] != p.Notice {
				t.Fatalf("notice %q, notes %q, want one that begins with %q", p.Notice, said, c.want)
			}
			for _, n := range c.names {
				if !strings.Contains(p.Notice, n) {
					t.Errorf("%q does not name %s", p.Notice, n)
				}
			}
			for _, w := range p.Wakes {
				if w.Bot != "gamma-bot" {
					t.Errorf("woke %s", w.Bot)
				}
			}
			if p.Topic.Status != TopicOpen {
				t.Errorf("the topic is %s", p.Topic.Status)
			}
		})
	}
}

// The owner's own post says nothing of the kind: what they write in code is theirs to mean.
func TestTheOwnersCodeMarksAreLeftAlone(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	if p := f.asks("Feed is late", "`@beta-bot` is the one"); p.Notice != "" || len(f.notes(p.Topic.ID)) != 0 {
		t.Errorf("notice = %q", p.Notice)
	}
}
