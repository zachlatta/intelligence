package bot

import (
	"strings"
	"testing"
)

// The bot prompt tells every bot how to manage workflow runs itself: ask the owner once for an
// agent session, send them the approval link, check it, then act on runs within it.
func TestPromptTellsTheBotAboutItsAgentSession(t *testing.T) {
	t.Parallel()
	system, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager"},
		Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
	})
	for _, want := range []string{
		"## Workflow runs: your agent session",
		"intelligence bot routine ls|create|update|pause|resume|rm",
		"intelligence bot session request",
		"intelligence bot session status",
		"intelligence bot runs approve|deny|reply|input",
		"intelligence bot runs launch",
		"approval link",
		"never ask for create",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("the bot prompt lacks %q", want)
		}
	}
}

// How a bot reads runs depends on where its turn runs: a V1 (paseo) bot reads them with
// intelligence sql on its host; a V2 container bot cannot reach /api/sql from its container, so it
// is told so, and where its run ids come from instead.
func TestPromptSaysHowThisBotReadsRuns(t *testing.T) {
	t.Parallel()
	prompt := func(runtime string) string {
		system, _ := BuildPrompt(PromptInput{
			Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager", Runtime: runtime},
			Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		})
		return system
	}
	v1 := prompt(RuntimePaseo)
	for _, want := range []string{"Read runs with `intelligence sql`", "workflow_runs"} {
		if !strings.Contains(v1, want) {
			t.Errorf("the V1 prompt lacks %q", want)
		}
	}
	if strings.Contains(v1, "inside your container") || strings.Contains(v1, "where it works") {
		t.Error("the V1 prompt talks about a container or hedges")
	}
	v2 := prompt(RuntimeContainer)
	for _, want := range []string{"`intelligence sql` does not work inside your container", "from the owner's messages",
		"`intelligence bot runs launch` prints", "never guess"} {
		if !strings.Contains(v2, want) {
			t.Errorf("the container prompt lacks %q", want)
		}
	}
	if strings.Contains(v2, "Read runs with `intelligence sql`") || strings.Contains(v2, "where it works") {
		t.Error("the container prompt tells the bot to use intelligence sql")
	}
}

// A bot reads skills for itself, never into a reply, and keeps a quick message quick.
func TestPromptKeepsSkillsOutOfRepliesAndQuickMessagesLight(t *testing.T) {
	t.Parallel()
	system, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager"},
		Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
	})
	for _, want := range []string{"start-here", "never print, quote or dump", "raw JSON", "quick ping", "one or two short\n  sentences"} {
		if !strings.Contains(system, want) {
			t.Errorf("the bot prompt lacks %q", want)
		}
	}
	if strings.Contains(strings.ToLower(system), "print its whole output") {
		t.Error("the bot prompt tells it to print a skill")
	}
}

// The recalled history keeps the newest messages that fit its budget, oldest first.
func TestClipHistoryKeepsTheNewestWithinBudget(t *testing.T) {
	t.Parallel()
	var msgs []Message
	for i := range 10 {
		msgs = append(msgs, Message{ID: int64(i), Body: strings.Repeat("x", historyMessageCap+500)})
	}
	got := clipHistory(msgs)
	if len(got) == 0 || len(got) == len(msgs) || got[len(got)-1].ID != 9 {
		t.Fatalf("kept %d, last %d", len(got), got[len(got)-1].ID)
	}
	total := 0
	for _, m := range got {
		total += len(m.Body)
	}
	if total > historyBudget {
		t.Fatalf("history is %d bytes", total)
	}
}

// A primary bot gets the account's live bot roster and Chief-of-Staff delegation instructions;
// a non-primary bot gets neither.
func TestPromptPrimaryBotInjectsLiveRosterAndChiefOfStaffGuidance(t *testing.T) {
	t.Parallel()
	roster := []RosterEntry{
		{Slug: "chief", Name: "Chief", Role: "Primary front door", Status: StatusActive, Primary: true, ActiveTurnStatus: TurnRunning, ActiveRoutines: 2},
		{Slug: "ops", Name: "Ops Watch", Role: "Watches hosts and disk", Status: StatusActive, ActiveTurnStatus: "", ActiveRoutines: 3},
		{Slug: "travel", Name: "Travel", Role: "Plans trips", Status: StatusPaused, ActiveRoutines: 0},
	}
	primarySys, _ := BuildPrompt(PromptInput{
		Bot:    Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "chief", Name: "Chief", Primary: true},
		Turn:   Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		Roster: roster,
	})
	for _, want := range []string{
		"## Your Bot Roster (live)",
		"ops",
		"Ops Watch",
		"Watches hosts and disk",
		"3 routines",
		"travel",
		"paused",
		"primary front door",
		"never scold",
		"intelligence bot delegate --to <slug> --text",
		"+ New bot",
	} {
		if !strings.Contains(primarySys, want) {
			t.Errorf("primary bot prompt lacks %q", want)
		}
	}

	nonPrimarySys, _ := BuildPrompt(PromptInput{
		Bot:    Bot{ID: "22222222-2222-4333-8444-555555555555", Slug: "ops", Name: "Ops Watch", Primary: false},
		Turn:   Turn{ID: "66666666-7777-4888-9999-000000000001", Kind: "message"},
		Roster: roster,
	})
	for _, forbidden := range []string{
		"## Your Bot Roster (live)",
		"intelligence bot delegate",
	} {
		if strings.Contains(nonPrimarySys, forbidden) {
			t.Errorf("non-primary bot prompt should not contain %q", forbidden)
		}
	}
}

// Every bot gets the two-tier shared-vs-individual skill model and shared skill provenance rules
// naming its bot slug and turn ID.
func TestPromptSharedVsLocalSkillsAndProvenance(t *testing.T) {
	t.Parallel()
	const turnID = "66666666-7777-4888-9999-000000000000"
	sys, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "alpha-bot", Name: "Alpha"},
		Turn: Turn{ID: turnID, Kind: "message"},
	})
	for _, want := range []string{
		"Shared skills",
		"Individual skills",
		"skills__skill_read",
		"skills__skill_write",
		"skills__skill_edit",
		"skills__skill_delete",
		"provenance",
		"bot/alpha-bot",
		turnID,
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, forbidden := range []string{"Shared skills are read-only for you", "NEVER call skills__skill_write"} {
		if strings.Contains(sys, forbidden) {
			t.Errorf("prompt should not contain %q", forbidden)
		}
	}
}
