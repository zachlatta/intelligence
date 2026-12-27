package bot

import (
	"slices"
	"testing"
)

func TestAnArchivedAskersAnswerDoesNotGoToTheCarrier(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	p := f.tells(f.working("alpha-bot"), "Supplies", "@beta-bot check prices. @owner buy cedar?")
	f.archive("alpha-bot")
	// The scheduler has not yet removed the question from its topic.
	f.wantTopic("before", p.Topic.ID, TopicWaitingOwner, 1)
	if answer := f.asks(p.Topic.ID, "Yes."); len(answer.Wakes) != 0 {
		t.Errorf("wakes after archive = %+v", answer.Wakes)
	}
}

func TestAnOwnerAnswerWakesEachAskerOnce(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		askers []string
		answer string
		want   []string
	}{
		"another bot carries":           {[]string{"alpha-bot"}, "Buy it.", []string{"alpha-bot"}},
		"three questions from two bots": {[]string{"alpha-bot", "beta-bot", "alpha-bot"}, "Buy all three.", []string{"alpha-bot", "beta-bot"}},
		"nothing asked":                 {nil, "Go ahead.", []string{"gamma-bot"}},
		"explicit mention":              {[]string{"alpha-bot"}, "@beta-bot buy it.", []string{"beta-bot"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _ := ownerFixture(t)
			p := f.asks("Supplies", "@gamma-bot plan it.")
			f.atWork(p.Wakes[0].TurnID, "agent-plan")
			f.endTurnNow(p.Wakes[0].TurnID)
			for i, slug := range c.askers {
				turn := f.working(slug)
				f.tells(turn, p.Topic.ID, "@owner buy "+[]string{"cedar", "paint", "nails"}[i]+"?")
				f.endTurnNow(turn)
			}
			if len(c.askers) > 0 {
				f.wantTopic("before", p.Topic.ID, TopicWaitingOwner, len(c.askers))
			}
			answer := f.asks(p.Topic.ID, c.answer)
			f.wantTopic("answered", p.Topic.ID, TopicOpen, 0)
			var got []string
			for _, w := range answer.Wakes {
				if w.Status != WakeQueued {
					t.Errorf("wanted a new turn, got %+v", w)
				}
				got = append(got, w.Bot)
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) || answer.Topic.OwnerBot != "gamma-bot" {
				t.Errorf("woke %v, want %v, carrier %q, want gamma-bot", got, c.want, answer.Topic.OwnerBot)
			}
		})
	}
}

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
