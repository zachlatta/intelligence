package bot

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The title of a post made from a final answer is the answer's own first sentence, plain, and is not said again.
func TestAnswerPost(t *testing.T) {
	t.Parallel()
	long := "The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it for you until noon."
	for name, c := range map[string]struct{ answer, title, body, text string }{
		"one sentence":         {"Free on Friday, for 120.", "Free on Friday, for 120.", "", "**Free on Friday, for 120.**"},
		"two sentences":        {"It is free on Friday. A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold first":           {"**It is free on Friday.** A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold, period after":   {"**It is free on Friday**. A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold line":            {"**Free on Friday**\n\nA day costs 120.", "Free on Friday", "A day costs 120.", "**Free on Friday**\n\nA day costs 120."},
		"bold words only":      {"**Friday** is free. A day costs 120.", "Friday is free.", "A day costs 120.", "**Friday is free.**\n\nA day costs 120."},
		"bold within":          {"It is **free** on Friday. **Book** now.", "It is free on Friday.", "**Book** now.", "**It is free on Friday.**\n\n**Book** now."},
		"heading":              {"## The boathouse\n\nIt is free.", "The boathouse", "It is free.", "**The boathouse**\n\nIt is free."},
		"link":                 {"See [the price list](https://example.com/a_b?x=1.2). It is new.", "See the price list.", "It is new.", "**See [the price list](https://example.com/a_b?x=1.2).**\n\nIt is new."},
		"code":                 {"Run `make all`. Then wait.", "Run make all.", "Then wait.", "**Run `make all`.**\n\nThen wait."},
		"no end in the middle": {"Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more. Fine?", "Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more.", "Fine?", "**Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more.**\n\nFine?"},
		"wrapped line":         {"It is free\non Friday. Good.", "It is free on Friday.", "Good.", "**It is free on Friday.**\n\nGood."},
		"before a list":        {"Two prices:\n- 120 a day\n- 70 a morning", "Two prices:", "- 120 a day\n- 70 a morning", "**Two prices:**\n\n- 120 a day\n- 70 a morning"},
		"a list":               {"- 120 a **day**\n- 70 a morning", "120 a day", "- 120 a **day**\n- 70 a morning", "- 120 a **day**\n- 70 a morning"},
		"a table":              {"| a | b |\n|---|---|\n| 1 | 2 |", "a | b |", "| a | b |\n|---|---|\n| 1 | 2 |", "| a | b |\n|---|---|\n| 1 | 2 |"},
		"too long": {long + " A day costs 120.",
			"The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it…", "…for you until noon. A day costs 120.",
			"**The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it…**\n\n…for you until noon. A day costs 120."},
	} {
		title, body, text := answerPost(c.answer)
		if title != c.title || body != c.body || text != c.text {
			t.Errorf("%s:\n title %q\n want  %q\n body  %q\n want  %q\n text  %q\n want  %q", name, title, c.title, body, c.body, text, c.text)
		}
	}
	for _, s := range []string{"**" + long + " " + long + "** Yes.", strings.Repeat("x", 300), "```\nx\n```", "[a](b", "**", "***", "`a", "…", "**a** **b"} {
		if title, _, text := answerPost(s); title == "" || text == "" || utf8.RuneCountInString(title) > 100 || strings.Contains(title, "**") && s != "***" {
			t.Errorf("answerPost(%q): title %q, text %q", s, title, text)
		}
	}
}

// The post says what came of it, and quotes what the owner asked, or, when that was a word to an earlier post,
// that post's title. A title that the bot gave stays.
func TestAPostFromAnAnswerIsTitledByItsFirstSentence(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a := f.onBot("chief", "Chief")
	f.onBot("scout", "Scout")
	f.primary(a)
	handsOn := func(asked Message) string {
		f.pass()
		f.run(asked.TurnID, "agent-a")
		m, err := f.s.Delegate(f.ctx, f.ann, "host-1", asked.TurnID, "scout", "Look into it")
		if err != nil {
			t.Fatal(err)
		}
		f.says(asked.TurnID, "Scout is looking.")
		f.does(m.TurnID, "agent-b", "Done.")
		return f.hears(a, "agent-a-bg")
	}
	post := func(asked Message) (id, title, body, text, quoted string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT p.id::text, p.title, p.body, m.body, `+PostAskedWords+` FROM bot_owner_posts p
			JOIN bot_messages m ON m.id = p.message_id JOIN bot_messages a ON a.id = p.asked_message_id WHERE p.asked_message_id = $1`, asked.ID).Scan(&id, &title, &body, &text, &quoted); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := func(what string, asked Message, wantTitle, wantBody, wantText, wantQuoted string) string {
		t.Helper()
		id, title, body, text, quoted := post(asked)
		if title != wantTitle || body != wantBody || text != wantText || quoted != wantQuoted {
			t.Errorf("%s: title %q, body %q, in the chat %q, quotes %q", what, title, body, text, quoted)
		}
		return id
	}

	first := f.post1("chief", owner, NewMessage{Text: "What would the boathouse cost on Friday?"})
	heard := handsOn(first)
	has(t, "the prompt", f.promptOf(heard), "One post for one thing they asked for; a second only when it changes something for them.")
	f.says(heard, "**The boathouse costs 120.** It is free all day.")
	want("an answer", first, "The boathouse costs 120.", "It is free all day.", "**The boathouse costs 120.**\n\nIt is free all day.", "What would the boathouse cost on Friday?")

	short := f.post1("chief", owner, NewMessage{Text: "Yes, book it"}) // right after that post
	f.says(handsOn(short), "It is booked for Friday. Bring the key back by six.")
	want("three words after a post", short, "It is booked for Friday.", "Bring the key back by six.", "**It is booked for Friday.**\n\nBring the key back by six.", "The boathouse costs 120.")

	more := f.post1("chief", owner, NewMessage{Text: "Yes, and please ask about a second boat"})
	turn := handsOn(more)
	f.notify(turn, Notice{Title: "A second boat is free", Body: "It costs 40. Shall I?", Reason: ReasonAsked})
	f.says(turn, "Told them.")
	id := want("a title of its own", more, "A second boat is free", "It costs 40. Shall I?", "**A second boat is free**\n\nIt costs 40. Shall I?", "Yes, and please ask about a second boat")
	f.exec(`UPDATE bot_owner_posts SET answer_message_id = $1 WHERE asked_message_id = $2`, more.ID, short.ID)
	if got := id; got != want("an answer to a post", more, "A second boat is free", "It costs 40. Shall I?", "**A second boat is free**\n\nIt costs 40. Shall I?", "It is booked for Friday.") {
		t.Error("another post")
	}

	f.does(f.post1("chief", owner, NewMessage{Text: "Good morning"}).TurnID, "agent-a", "Good morning.")
	late := f.post1("chief", owner, NewMessage{Text: "Any news?"}) // after an ordinary reply
	f.says(handsOn(late), "None yet.")
	want("two words after a reply", late, "None yet.", "", "**None yet.**", "Any news?")
}
