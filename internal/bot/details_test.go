package bot

import (
	"strings"
	"testing"
	"time"
)

func TestSplitDetails(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ text, view, details string }{
		"a reply with details":                 {"The pump is on.\n\nDetails\n\n- Checked at noon", "The pump is on.", "- Checked at noon"},
		"no blank lines round it":              {"The pump is on.\nDetails\nChecked at noon", "The pump is on.", "Checked at noon"},
		"Windows line ends":                    {"The pump is on.\r\n\r\nDetails\r\n\r\nChecked", "The pump is on.", "Checked"},
		"no details":                           {"The pump is on.", "The pump is on.", ""},
		"the word in a sentence":               {"Details follow.\n\nDetails are below", "Details follow.\n\nDetails are below", ""},
		"a heading of a draft":                 {"Draft:\n\n## Details\n\nAt noon", "Draft:\n\n## Details\n\nAt noon", ""},
		"bold in a draft":                      {"Draft:\n\n**Details**\n\nAt noon", "Draft:\n\n**Details**\n\nAt noon", ""},
		"in a quoted draft":                    {"Draft:\n\n> Details\n> At noon", "Draft:\n\n> Details\n> At noon", ""},
		"in code":                              {"Run:\n\n```\nDetails\nmore\n```", "Run:\n\n```\nDetails\nmore\n```", ""},
		"after code":                           {"Run:\n\n```\nDetails\n```\n\nDetails\n\nIt is safe", "Run:\n\n```\nDetails\n```", "It is safe"},
		"in longer code":                       {"Run:\n\n````\n```\nDetails\n```\n````\nend", "Run:\n\n````\n```\nDetails\n```\n````\nend", ""},
		"code on one line":                     {"Run:\n\n```date```\n\nDetails\n\nIt is safe", "Run:\n\n```date```", "It is safe"},
		"nothing after it":                     {"The pump is on.\n\nDetails\n\n", "The pump is on.\n\nDetails\n\n", ""},
		"nothing before it":                    {"\nDetails\n\nChecked", "\nDetails\n\nChecked", ""},
		"nothing to read before it":            {"---\n\nDetails\n\nChecked", "---\n\nDetails\n\nChecked", ""},
		"two: the last, which hides the least": {"On.\n\nDetails\n\nDraft\n\nDetails\n\nChecked", "On.\n\nDetails\n\nDraft", "Checked"},
	} {
		view, details := SplitDetails(c.text)
		if view != c.view || details != c.details {
			t.Errorf("%s: %q and %q, want %q and %q", name, view, details, c.view, c.details)
		}
	}
}

const foldedReply = "The greenhouse pump is on again. Shall I leave it on tonight?\n\nDetails\n\n- Checked at noon\n- Not confirmed: the second valve"

// The phone's notice of a reply has only what the reply says before its details; the chat's message has it all.
func TestReplyNoticeHasOnlyWhatComesBeforeTheDetails(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Is the pump on?", "agent-1")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, foldedReply); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "Done.")
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	var body, notice string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT (SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'), (SELECT body FROM notification_events WHERE kind = 'bot_reply')`,
		m.TurnID).Scan(&body, &notice); err != nil {
		t.Fatal(err)
	}
	if body != foldedReply {
		t.Errorf("the message is %q", body)
	}
	if notice != "The greenhouse pump is on again. Shall I leave it on tonight?" {
		t.Errorf("the notice says %q", notice)
	}
}

func TestBotNotifyLeavesDetailsOutOfThePhoneNotice(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Watch the pump.", "agent-1")
	if _, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "The pump stopped", Body: foldedReply, Reason: ReasonUrgent}); err != nil {
		t.Fatal(err)
	}
	var notice string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM notification_events WHERE kind = 'bot_alert'`).Scan(&notice); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(notice, "Details") || strings.Contains(notice, "valve") || !strings.Contains(notice, "pump is on") {
		t.Errorf("the notice says %q", notice)
	}
}

// What a bot answers another bot goes to it whole, as it was written.
func TestAnswerToAnotherBotKeepsItsDetails(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	chief := f.onBot("chief", "Chief")
	f.primary(chief)
	f.bot(f.ann, "grower")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Ask about the pump.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.run(m.TurnID, "agent-1")
	asked, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "grower", "Is the pump on?")
	if err != nil {
		t.Fatal(err)
	}
	f.does(asked.TurnID, "agent-2", foldedReply)
	var got string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE answer_to_message_id = $1`, asked.ID).Scan(&got); err != nil || got != foldedReply {
		t.Errorf("the other bot got %q (%v)", got, err)
	}
}
