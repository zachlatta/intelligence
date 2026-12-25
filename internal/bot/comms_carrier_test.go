package bot

import "testing"

// The first bot woken in a topic that no bot carries carries it: the first the post names that could be woken,
// whoever posts. It stays the carrier, unless a post names another as its owner.
func TestTheFirstBotWokenCarriesTheTopic(t *testing.T) {
	t.Parallel()
	carrier := func(t *testing.T, f *engineFixture, when, topic, want string) {
		t.Helper()
		if got := f.topic(topic).Topic.OwnerBot; got != want {
			t.Errorf("%s: carried by %q, want %q", when, got, want)
		}
	}
	for name, byBot := range map[string]bool{"a bot's post": true, "the owner's post": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := commsFixture(t)
			from := ""
			if byBot {
				from = f.working("alpha-bot")
			}
			posts := func(title, text, owns string) CommsPosted {
				t.Helper()
				in := CommsPost{Channel: "general", Topic: title, Text: text, Owner: owns}
				p, err := f.s.PostTopic(f.ctx, f.ann, owner, in)
				if byBot {
					p, err = f.s.HostPostTopic(f.ctx, f.ann, "host-1", from, in)
				}
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			// whichever has the lower id, the order of the names decides
			p := posts("Feed", "@gamma-bot and @beta-bot, look", "")
			if p.Topic.OwnerBot != "gamma-bot" {
				t.Errorf("the answer to the post shows %q as its carrier", p.Topic.OwnerBot)
			}
			carrier(t, f, "after the first wake", p.Topic.ID, "gamma-bot")
			q := posts("Tests", "@beta-bot and @gamma-bot, look", "")
			carrier(t, f, "after the first wake", q.Topic.ID, "beta-bot")
			posts("Tests", "@gamma-bot, you too", "")
			carrier(t, f, "after a later wake", q.Topic.ID, "beta-bot")
			posts("Tests", "@beta-bot, hand it over", "gamma-bot")
			carrier(t, f, "after --owner", q.Topic.ID, "gamma-bot")
			o := posts("Named", "@beta-bot, look", "gamma-bot")
			carrier(t, f, "with --owner from the start", o.Topic.ID, "gamma-bot")

			// one that was refused carries nothing
			f.topicWakes("beta-bot", false)
			r := posts("Refused", "@beta-bot, look", "")
			carrier(t, f, "after a refused wake", r.Topic.ID, "")
			r = posts("Refused", "@beta-bot or @gamma-bot, look", "")
			carrier(t, f, "after a refused and a taken one", r.Topic.ID, "gamma-bot")
		})
	}
}

// A topic that wakes nobody has no carrier.
func TestATopicThatWakesNobodyHasNoCarrier(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	from := f.working("alpha-bot")
	id := f.tells(from, "Notes", "The feed is fine. FYI @_beta-bot, and `@gamma-bot`").Topic.ID
	f.pauseWakes(true)
	f.tells(from, id, "@beta-bot, look")
	if got := f.topic(id).Topic.OwnerBot; got != "" {
		t.Errorf("carried by %q", got)
	}
}
