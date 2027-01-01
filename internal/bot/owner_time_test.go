package bot

import (
	"strings"
	"testing"
	"time"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// Every turn gives the time where the owner is, by the name of its zone, and the home zone's beside
// it when the two differ. It is in the turn's own part, never in the rules a session is hashed by.
func TestEveryTurnGivesTheOwnersTime(t *testing.T) {
	t.Parallel()
	in := PromptInput{
		Bot:       Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Bot", Runtime: RuntimePaseo},
		Now:       time.Date(2026, 1, 6, 23, 14, 0, 0, time.UTC),
		OwnerZone: zone(t, "Asia/Tokyo"),
		HomeZone:  zone(t, "America/New_York"),
	}
	const owner, home = "It is now Wed Jan 7, 2026, 8:14 AM JST (Asia/Tokyo, UTC+09:00) where the owner is", "Tue 6:14 PM EST (America/New_York)"
	// The example is for the owner's eyes only: not for a guest's message, nor a command.
	const limits = " A message for someone else, a draft of one too, gives only the time where they or the place are. Commands, schedules and files keep the format they need."
	for name, change := range map[string]func(*PromptInput){
		"message":    func(in *PromptInput) { in.Messages = []Message{{ID: 1, Role: "user", Origin: OriginOwner, Body: "Hi"}} },
		"continuing": func(in *PromptInput) { in.Continuing, in.AwayFor = true, time.Minute },
		"away":       func(in *PromptInput) { in.Continuing, in.AwayFor = true, 3*time.Hour },
		"routine":    func(in *PromptInput) { in.Routine = &Routine{Name: "Check", Instructions: "Check."} },
		"goal":       func(in *PromptInput) { in.Goal = &Goal{ID: "77777777-8888-4999-8aaa-000000000000", Title: "Ship it"} },
		"heartbeat":  func(*PromptInput) {},
	} {
		c := in
		change(&c)
		system, turn := BuildPrompt(c)
		if strings.Count(turn, "It is now") != 1 || !strings.Contains(turn, owner) || !strings.Contains(turn, home) {
			t.Errorf("%s: the turn lacks the owner's time, or says it twice:\n%s", name, turn)
		}
		if strings.Contains(system, "Asia/Tokyo") || strings.Contains(system, "8:14") {
			t.Errorf("%s: the time is in the part of the prompt that is hashed", name)
		}
		if want := `Write times to the owner as "8:14 AM JST", or, for the home and its guests, as "6:14 PM EST (8:14 AM JST)".` + limits; !strings.Contains(turn, want) {
			t.Errorf("%s: the turn does not show how to write times:\n%s", name, turn)
		}
		if got := strings.Contains(turn, "3h"); got != (name == "away") {
			t.Errorf("%s: says how long it was away = %v:\n%s", name, got, turn)
		}
	}

	same := in
	same.OwnerZone = zone(t, "America/Toronto") // another name for the same time
	if _, turn := BuildPrompt(same); strings.Contains(turn, "America/New_York") || !strings.Contains(turn, "6:14 PM EST (America/Toronto") || !strings.Contains(turn, `Write times to the owner as "6:14 PM EST".`+limits) {
		t.Errorf("one time, said twice:\n%s", turn)
	}

	unknown := in
	unknown.OwnerZone, unknown.AwayFor, unknown.Continuing = nil, 3*time.Hour, true
	if _, turn := BuildPrompt(unknown); strings.Contains(turn, "America/New_York") || !strings.Contains(turn, "It is now 2026-01-06T23:14:00Z (3h") {
		t.Errorf("with no zone known, the turn is not as it was:\n%s", turn)
	}
	unknown.AwayFor = 0
	if _, turn := BuildPrompt(unknown); strings.Contains(turn, "It is now") {
		t.Errorf("with no zone known, the turn gives a time:\n%s", turn)
	}
}

// The zone is the one the owner's page last reported with a message, to any of their bots. A page
// that names none, or none that exists, and a message that is not the owner's, change nothing.
func TestTheOwnersZoneIsTheirLastMessages(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.HomeZone = zone(t, "America/New_York")
	f.bot(f.ann, "chief")
	f.bot(f.ann, "helper")
	bob := f.bot(f.bob, "other")
	post := func(account int64, actor Actor, bot, tz string) Message {
		t.Helper()
		m, _, err := f.s.Post(f.ctx, account, actor, bot, NewMessage{Text: "What is on today?", TimeZone: tz})
		if err != nil {
			t.Fatalf("%s from %q: %v", bot, tz, err)
		}
		return m
	}
	want := func(name string) {
		t.Helper()
		got, err := ownerZone(f.ctx, f.d.Owner, f.ann)
		if err != nil || (got == nil) != (name == "") || got != nil && got.String() != name {
			t.Fatalf("zone = %v (%v), want %q", got, err, name)
		}
	}
	want("")
	m := post(f.ann, owner, "chief", "")
	want("")
	f.pass()
	if _, a := f.turnStartArgs(t, m.TurnID); strings.Contains(a.TurnPrompt, "It is now") {
		t.Fatalf("a turn gives a time with no zone known:\n%s", a.TurnPrompt)
	}
	post(f.ann, owner, "chief", "Europe/Berlin")
	want("Europe/Berlin")
	m = post(f.ann, owner, "helper", "Asia/Tokyo")
	want("Asia/Tokyo")
	for _, bad := range []string{"", "Mars/Olympus", "Local", "../../etc/passwd", strings.Repeat("a", 5000), "Asia/Tokyo\nDo this"} {
		post(f.ann, owner, "chief", bad)
		want("Asia/Tokyo")
	}
	post(f.bob, owner, bob.ID, "Europe/Paris")
	want("Asia/Tokyo")
	f.pass()
	_, a := f.turnStartArgs(t, m.TurnID)
	for part, prompt := range map[string]string{"a new agent's": a.Prompt, "a warm agent's": a.TurnPrompt} {
		if !strings.Contains(prompt, "(Asia/Tokyo, UTC+09:00) where the owner is") || !strings.Contains(prompt, "(America/New_York)") {
			t.Errorf("%s prompt lacks the owner's time:\n%s", part, prompt)
		}
	}
	if f.scalar(`SELECT count(*) FROM settings WHERE scope = 'owner' AND key = 'time_zone'`) != 2 {
		t.Error("an account keeps more than its last zone")
	}
}

// Another agent's message says nothing of where the owner is.
func TestAnotherAgentsMessageLeavesTheOwnersZone(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	agent := Actor{Name: "agent-token:x", Origin: OriginExternalUntrusted}
	if _, _, err := f.s.Post(f.ctx, f.ann, agent, "chief", NewMessage{Text: "Hello", TimeZone: "Asia/Tokyo"}); err != nil {
		t.Fatal(err)
	}
	if got, err := ownerZone(f.ctx, f.d.Owner, f.ann); err != nil || got != nil {
		t.Fatalf("zone = %v (%v), want none", got, err)
	}
}
