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
		"one sentence":          {"Free on Friday, for 120.", "Free on Friday, for 120.", "", "**Free on Friday, for 120.**"},
		"two sentences":         {"It is free on Friday. A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold first":            {"**It is free on Friday.** A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold two sentences":    {"**It's booked. It costs 120.** Bring the keys.", "It's booked. It costs 120.", "Bring the keys.", "**It's booked. It costs 120.**\n\nBring the keys."},
		"bold two sentences nl": {"**Done! The dock is yours.**\n\nBring the keys.", "Done! The dock is yours.", "Bring the keys.", "**Done! The dock is yours.**\n\nBring the keys."},
		"bold, period after":    {"**It is free on Friday**. A day costs 120.", "It is free on Friday.", "A day costs 120.", "**It is free on Friday.**\n\nA day costs 120."},
		"bold line":             {"**Free on Friday**\n\nA day costs 120.", "Free on Friday", "A day costs 120.", "**Free on Friday**\n\nA day costs 120."},
		"bold words only":       {"**Friday** is free. A day costs 120.", "Friday is free.", "A day costs 120.", "**Friday is free.**\n\nA day costs 120."},
		"bold within":           {"It is **free** on Friday. **Book** now.", "It is free on Friday.", "**Book** now.", "**It is free on Friday.**\n\n**Book** now."},
		"heading":               {"## The boathouse\n\nIt is free.", "The boathouse", "It is free.", "**The boathouse**\n\nIt is free."},
		"link":                  {"See [the price list](https://example.com/a_b?x=1.2). It is new.", "See the price list.", "It is new.", "**See [the price list](https://example.com/a_b?x=1.2).**\n\nIt is new."},
		"code":                  {"Run `make all`. Then wait.", "Run make all.", "Then wait.", "**Run `make all`.**\n\nThen wait."},
		"no end in the middle":  {"Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more. Fine?", "Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more.", "Fine?", "**Dr. Fern, e.g. at 9.30 a.m. on Friday, costs 1.5 more.**\n\nFine?"},
		"wrapped line":          {"It is free\non Friday. Good.", "It is free on Friday.", "Good.", "**It is free on Friday.**\n\nGood."},
		"before a list":         {"Two prices:\n- 120 a day\n- 70 a morning", "Two prices:", "- 120 a day\n- 70 a morning", "**Two prices:**\n\n- 120 a day\n- 70 a morning"},
		"a list":                {"- 120 a **day**\n- 70 a morning", "120 a day", "- 120 a **day**\n- 70 a morning", "- 120 a **day**\n- 70 a morning"},
		"a table":               {"| a | b |\n|---|---|\n| 1 | 2 |", "a | b |", "| a | b |\n|---|---|\n| 1 | 2 |", "| a | b |\n|---|---|\n| 1 | 2 |"},
		"too long": {long + " A day costs 120.",
			"The boathouse by the north shore is free on Friday from nine until six, and the keeper will hold it…",
			long + "\n\nA day costs 120.",
			"**" + long + "**\n\nA day costs 120."},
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

// Part D: The first sentence of an answer is never cut in the chat — even at 101 chars, 300 chars,
// with a link or code span crossing character 100, in bold, or as a heading — while the title for
// lists and notices stays <= 100 runes with "…" and body carries the whole sentence without
// broken "…" seams.
func TestAnswerPostLongFirstSentenceNeverCutInChat(t *testing.T) {
	t.Parallel()

	// Exact 101-rune sentence.
	s101 := "The harbor master confirmed the north boathouse dock is open all day Friday for your visiting guests."
	if got := utf8.RuneCountInString(s101); got != 101 {
		t.Fatalf("s101 length = %d, want 101", got)
	}
	// Exact 300-rune sentence.
	s300 := "The harbor master checked every berth along the north pier this morning and confirmed that slip four has fresh shore power, working water lines, new mooring cleats, and clear channel depth all the way out to the breakwater buoy, so your crew can arrive anytime after sunrise on Friday without delays."
	if got := utf8.RuneCountInString(s300); got != 300 {
		t.Fatalf("s300 length = %d, want 300", got)
	}
	// Link crossing character 100.
	linkSentence := "Before you confirm Friday at the north boathouse, please check the updated [harbor seasonal pricing and berth reservation guide](https://example.com/harbor/pricing) first."
	// Code span crossing character 100.
	codeSentence := "Before you confirm Friday at the north boathouse, run `intelligence bot status --verbose --include-background-lanes` once."
	// Bold sentence > 100 runes.
	boldSentence := "**" + s101 + "** Bring the extra keys."
	// Heading > 100 runes.
	headingAnswer := "## " + s101 + "\n\nBring the extra keys."

	cases := map[string]struct {
		answer       string
		wantText     string
		wantBody     string
		wantTitlePfx string
	}{
		"101 characters": {
			answer:       s101 + " Bring keys.",
			wantText:     "**" + s101 + "**\n\nBring keys.",
			wantBody:     s101 + "\n\nBring keys.",
			wantTitlePfx: "The harbor master confirmed the north boathouse dock is open all day Friday for your visiting",
		},
		"300 characters": {
			answer:       s300 + "\n\nCall the dock office on arrival.",
			wantText:     "**" + s300 + "**\n\nCall the dock office on arrival.",
			wantBody:     s300 + "\n\nCall the dock office on arrival.",
			wantTitlePfx: "The harbor master checked every berth along the north pier this morning and confirmed that slip",
		},
		"link across char 100": {
			answer:       linkSentence + " It was revised today.",
			wantText:     "**" + linkSentence + "**\n\nIt was revised today.",
			wantBody:     linkSentence + "\n\nIt was revised today.",
			wantTitlePfx: "Before you confirm Friday at the north boathouse, please check the updated harbor seasonal pricing",
		},
		"code across char 100": {
			answer:       codeSentence + " Then check output.",
			wantText:     "**" + codeSentence + "**\n\nThen check output.",
			wantBody:     codeSentence + "\n\nThen check output.",
			wantTitlePfx: "Before you confirm Friday at the north boathouse, run",
		},
		"bold sentence over 100 chars": {
			answer:       boldSentence,
			wantText:     "**" + s101 + "**\n\nBring the extra keys.",
			wantBody:     s101 + "\n\nBring the extra keys.",
			wantTitlePfx: "The harbor master confirmed the north boathouse dock is open all day Friday for your visiting",
		},
		"heading over 100 chars": {
			answer:       headingAnswer,
			wantText:     "**" + s101 + "**\n\nBring the extra keys.",
			wantBody:     s101 + "\n\nBring the extra keys.",
			wantTitlePfx: "The harbor master confirmed the north boathouse dock is open all day Friday for your visiting",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			title, body, text := answerPost(tc.answer)
			if text != tc.wantText {
				t.Errorf("text =\n  %q\nwant:\n  %q", text, tc.wantText)
			}
			if body != tc.wantBody {
				t.Errorf("body =\n  %q\nwant:\n  %q", body, tc.wantBody)
			}
			if !strings.HasSuffix(title, "…") || utf8.RuneCountInString(title) > maxAnswerTitle {
				t.Errorf("title = %q (len=%d), want <= %d runes ending with …", title, utf8.RuneCountInString(title), maxAnswerTitle)
			}
			if !strings.HasPrefix(title, tc.wantTitlePfx) {
				t.Errorf("title = %q, want prefix %q", title, tc.wantTitlePfx)
			}
			if strings.Contains(text, "**\n\n…") || strings.Contains(text, "…**") {
				t.Errorf("chat text cut the first sentence with an ellipsis: %q", text)
			}
		})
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
