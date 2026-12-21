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

// runtimeInstructionFiles are the bot files each provider's agent loads by itself from its
// working directory (the bot's directory, on a host or in a container) as project instructions:
// Antigravity's workspace rules (AGENTS.md, shown to the model as a <RULE[...AGENTS.md]>), Claude
// Code's project instructions (AGENTS.md where there is no CLAUDE.md, and a bot's directory never
// has one) and Codex's project docs (AGENTS.md). A provider not listed loads none of them.
var runtimeInstructionFiles = map[string][]string{
	"antigravity": {"AGENTS.md"},
	"claude":      {"AGENTS.md"},
	"codex":       {"AGENTS.md"},
	"example":     nil,
	"":            nil,
}

// Each of a bot's instruction files reaches the model exactly once per turn, on every provider
// and runtime: in the composed prompt, unless the provider's agent already loads it from the
// bot's directory as its instructions, which is the copy kept.
func TestPromptSendsEachBotInstructionFileOnce(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"SOUL.md":   "Soul marker: speak plainly and keep promises.",
		"AGENTS.md": "Agents marker: always check the queue before answering.\n\n## Example rules\n\n- one\n- two",
		"USER.md":   "User marker: the owner prefers short answers.",
		"MEMORY.md": "Memory marker: the weekly report goes out on Mondays.",
	}
	for provider, loaded := range runtimeInstructionFiles {
		for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
			system, turn := BuildPrompt(PromptInput{
				Bot:      Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Bot", Runtime: runtime},
				Turn:     Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
				Provider: provider,
				Files:    files,
				Messages: []Message{{ID: 1, Role: "user", Body: "Hello"}},
			})
			// What the model sees on a new agent's turn: the prompt, plus what the runtime loads.
			seen := system + "\n" + turn
			for _, f := range loaded {
				seen += "\n" + files[f]
			}
			for path, content := range files {
				if n := strings.Count(seen, content); n != 1 {
					t.Errorf("provider %q, runtime %s: %s reaches the model %d times, want once", provider, runtime, path, n)
				}
			}
		}
	}
}

// The bytes a new agent's prompt saves on a provider that loads AGENTS.md itself: the whole file,
// less a one-line note saying where it is.
func TestPromptBytesSavedWhenTheRuntimeLoadsAgentsMD(t *testing.T) {
	t.Parallel()
	agents := strings.Repeat("Follow the example checklist before every reply.\n", 40) // about 2 KB, a realistic AGENTS.md
	in := PromptInput{
		Bot:   Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Bot", Runtime: RuntimePaseo},
		Turn:  Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		Files: map[string]string{"SOUL.md": "Soul.", "AGENTS.md": agents},
	}
	in.Provider = "example"
	before, _ := BuildPrompt(in)
	for _, provider := range []string{"antigravity", "claude", "codex"} {
		in.Provider = provider
		after, _ := BuildPrompt(in)
		saved := len(before) - len(after)
		t.Logf("%s: system prompt %d -> %d bytes (%d saved; AGENTS.md is %d bytes)", provider, len(before), len(after), saved, len(agents))
		if saved < len(agents)-200 {
			t.Errorf("%s: saved %d bytes, want about the %d of AGENTS.md", provider, saved, len(agents))
		}
		if !strings.Contains(after, "AGENTS.md") {
			t.Errorf("%s: the prompt no longer says where AGENTS.md is", provider)
		}
	}
}
