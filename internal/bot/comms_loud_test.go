package bot

import (
	"slices"
	"testing"
)

// Which loud mentions stand in a sentence that itself says no answer is needed.
func TestWhichLoudMentionsNeedNoAnswer(t *testing.T) {
	t.Parallel()
	for text, want := range map[string][]string{
		"@beta-bot FYI: the feed is back.":                                   {"beta-bot"},
		"FYI @beta-bot and @gamma-bot, the feed is back.":                    {"beta-bot", "gamma-bot"},
		"The feed is back.\n@Beta-Bot No answer needed.":                     {"beta-bot"},
		"- **@beta-bot** the feed is back, no reply is needed.":              {"beta-bot"},
		"@beta-bot for your information: the feed is back":                   {"beta-bot"},
		"@beta-bot the feed is back; nothing is needed from you.":            {"beta-bot"},
		"@beta-bot the feed is back, no need to reply. @gamma-bot, restart?": {"beta-bot"},

		// one loud and one silent: the FYI is for the one that is only told
		"@beta-bot can you restart it? @_gamma-bot FYI.":             nil,
		"@beta-bot restart it, FYI @_gamma-bot.":                     nil,
		"@_gamma-bot no answer needed.\n@beta-bot restart the feed.": nil,
		"@beta-bot FYI, the feed is back. @_gamma-bot too.":          {"beta-bot"},

		// quoted or shown, not said
		`@beta-bot does the page say "no answer needed"?`:              nil,
		`@beta-bot take "no answer needed" out of the page.`:           nil,
		"@beta-bot take “FYI” out of the page.":                        nil,
		"@beta-bot take `FYI` out of the page.":                        nil,
		"@beta-bot look:\n> @gamma-bot no answer needed.\nIs it true?": nil,
		"`@beta-bot` FYI, the feed is back.":                           nil,

		// another sentence's, or something is asked all the same
		"@beta-bot restart the feed. No answer needed.":              nil,
		"@beta-bot please restart the feed, no answer needed.":       nil,
		"@beta-bot can you restart the feed, no answer needed":       nil,
		"@beta-bot no answer needed unless the feed is late.":        nil,
		"@beta-bot no answer needed before noon.":                    nil,
		"@beta-bot this is not just FYI: restart the feed.":          nil,
		"@beta-bot there is no answer on the feed's port.":           nil,
		"@beta-bot has the feed no information?":                     nil,
		"The feed is back, no answer needed.":                        nil,
		"mail beta@example.com, no answer needed":                    nil,
		"@beta-bot the feed is back.\n\n@gamma-bot which one is it?": nil,
	} {
		if got := toldAloud(text); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

// The post stands and wakes as ever; the answer to the command says how to tell without waking.
func TestAPostThatNeedsNoAnswerIsWarnedOfNeverRefused(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	turn := f.working("alpha-bot")
	p := f.tells(turn, "Feed", "@beta-bot FYI: the feed is back. @gamma-bot, is yours?")
	if len(p.Wakes) != 2 || p.Wakes[0].Status != WakeQueued || p.Wakes[1].Status != WakeQueued || p.Notice != "" {
		t.Fatalf("posted = %+v", p)
	}
	has(t, "the warning", p.Warning, "Posted", "@beta-bot", "`@_beta-bot`", "without waking")
	hasNot(t, "the warning", p.Warning, "gamma-bot")
	v := f.topic(p.Topic.ID)
	if len(v.Messages) != 1 || v.Messages[0].Body != "@beta-bot FYI: the feed is back. @gamma-bot, is yours?" {
		t.Errorf("the topic holds %+v", v.Messages)
	}
	for name, text := range map[string]string{
		"silent":          "@_beta-bot FYI: the feed is back.",
		"itself":          "@alpha-bot FYI: the feed is back.",
		"no bot":          "@delta-bot FYI: the feed is back.",
		"the owner":       "@owner FYI: the feed is back.",
		"wants an answer": "@beta-bot is the feed back?",
	} {
		if p := f.tells(turn, "Feed", text); p.Warning != "" {
			t.Errorf("%s: warned: %s", name, p.Warning)
		}
	}
	if p := f.asks("Feed", "@beta-bot FYI: the feed is back."); p.Warning != "" {
		t.Errorf("the owner is warned: %s", p.Warning)
	}
}
