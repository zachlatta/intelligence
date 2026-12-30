package bot

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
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
		"intelligence bot runs approve|deny|reply|input|escalate",
		"intelligence bot runs launch",
		"intelligence bot runs cancel", "--replaced-by", "--finished-in", "--dropped-because",
		"approval link",
		"To act, you need an owner-approved session (yours alone, across turns)",
		"never ask for create",
		"Escalate what only the owner can decide.",
		"those the session covers. Never approve your own or edited ones.",
		"never send a run back only to rebase",
		"--hold 'land after run <id> lands'",
		"never a time",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("the bot prompt lacks %q", want)
		}
	}
}

// Both runtimes can read runs. A container bot uses its turn's socket.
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
	for _, want := range []string{"Read runs with `intelligence sql`", "workflow_runs", "turn's socket",
		"intelligence schema", "intelligence describe", "Never guess"} {
		if !strings.Contains(v2, want) {
			t.Errorf("the container prompt lacks %q", want)
		}
	}
	if strings.Contains(v2, "cannot list runs") || strings.Contains(v2, "where it works") {
		t.Error("the container prompt suggests SQL is unavailable")
	}
}

// A bot reads skills for itself, never into a reply, and keeps a quick message quick.
func TestPromptKeepsSkillsOutOfRepliesAndQuickMessagesLight(t *testing.T) {
	t.Parallel()
	system, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager"},
		Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
	})
	for _, want := range []string{"start-here", "never print, quote or dump", "raw JSON", "quick ping", "one to three sentences"} {
		if !strings.Contains(strings.Join(strings.Fields(system), " "), want) {
			t.Errorf("the bot prompt lacks %q", want)
		}
	}
	if strings.Contains(strings.ToLower(system), "print its whole output") {
		t.Error("the bot prompt tells it to print a skill")
	}
}

// The prompt says how to write to the owner: what comes first, how long, one ask, links that open,
// and which decisions wake the bot: a goal's answer (answerGoalTx), and those on its proposals and
// session requests (TellDecisionTx). It is for what the owner reads only.
func TestPromptSaysHowToWriteToTheOwner(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		system, _ := BuildPrompt(PromptInput{Bot: Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager", Runtime: runtime}})
		_, rest, ok := strings.Cut(system, "\n## Writing to the owner\n")
		section, _, end := strings.Cut(rest, "\n## ")
		if !ok || !end {
			t.Fatalf("%s: no section on writing to the owner", runtime)
		}
		for _, want := range []string{
			"The first sentence answers", "ask one thing next", "one word",
			"or one tap: a which/when question, then 2-9 answers from `1.`, last; never approvals/purchases",
			"At most 60 words, as a rule one to three sentences", "The rest goes after a line with only `Details`",
			"A draft to approve or a list they asked for stays before it, at any length",
			"run ids", "command names", "settings names", "first line says what changes", "what you did not do", "https://",
			"guest", "keep their own rules", "your own files",
			"Every time", "home zone's first, then the owner's", "routine",
			"A goal's answer, or a decision on your proposal or session request, wakes you", "\"Done\"", "Check other approvals yourself",
		} {
			if !strings.Contains(strings.Join(strings.Fields(section), " "), want) {
				t.Errorf("%s: the section lacks %q:\n%s", runtime, want, section)
			}
		}
		words := strings.Join(strings.Fields(section), " ")
		_, rest, _ = strings.Cut(words, "Before that line, never only after it: ")
		before, rest, _ := strings.Cut(rest, "After it: ")
		after, _, _ := strings.Cut(rest, "Nowhere: ")
		for part, wants := range map[string][]string{
			before: {"your mistakes", "wrongly get in or is locked out", "what is unsafe or broken", "any question"},
			after:  {"what you checked and could not", "timing", "small risks", "unconfirmed", "waits on them", "links to more"},
		} {
			for _, want := range wants {
				if !strings.Contains(part, want) {
					t.Errorf("%s: %q is not said where it belongs:\n%s", runtime, want, section)
				}
			}
		}
		if strings.Contains(words, "Always say, in a line each") {
			t.Errorf("%s: the section still asks for a line each:\n%s", runtime, section)
		}
	}
}

// The shared rules reach every new session, so they do not grow: something new replaces something.
// These were their sizes before a reply had details (SplitDetails).
func TestSharedRulesDoNotGrow(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		bot         Bot
		bytes, most int
	}{
		"paseo":         {Bot{Runtime: RuntimePaseo}, 6801, 995},
		"several turns": {Bot{Runtime: RuntimePaseo, MaxTurns: 3}, 7309, 1089},
		"primary":       {Bot{Runtime: RuntimePaseo, Primary: true}, 7445, 1094},
		"container":     {Bot{Runtime: RuntimeContainer}, 6955, 1026},
	} {
		c.bot.ID, c.bot.Slug, c.bot.Name = "bot-id", "bot-slug", "Bot"
		system, _ := BuildPrompt(PromptInput{Bot: c.bot})
		if words := len(strings.Fields(system)); len(system) > c.bytes || words > c.most {
			t.Errorf("%s: %d bytes and %d words, want at most %d and %d", name, len(system), words, c.bytes, c.most)
		}
	}
}

// Only a turn with a message from the owner tells them of its reply, so the prompt says that any
// other turn (a routine, a goal round, another bot's message) must notify when it needs them.
func TestPromptSaysWhichRepliesReachTheOwner(t *testing.T) {
	t.Parallel()
	bt := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager"}
	const id = "66666666-7777-4888-9999-000000000000"
	system, routine := BuildPrompt(PromptInput{Bot: bt, Turn: Turn{ID: id, Kind: "routine"},
		Routine: &Routine{Name: "Morning check", Instructions: "Check systems."}})
	_, goal := BuildPrompt(PromptInput{Bot: bt, Turn: Turn{ID: id, Kind: "goal"},
		Goal: &Goal{ID: "77777777-8888-4999-8aaa-000000000000", Title: "Ship it"}})
	for name, c := range map[string]struct{ prompt, want string }{
		"notify limit": {system, "at most one ordinary and one urgent notice a turn"},
		"reply rule":   {system, "Your reply notifies them only in a turn with a message from them"},
		"routine":      {routine, "marked unread without alerting the phone"},
		"goal":         {goal, "does not notify the owner"},
	} {
		if !strings.Contains(c.prompt, c.want) {
			t.Errorf("the %s prompt lacks %q", name, c.want)
		}
	}
}

// Every bot (both paseo and container runtimes) gets the standing Factory Tasks execution rule
// under ## Rules, right beside the quick-message rule.
func TestPromptRequiresFactoryTasksForExecution(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		system, _ := BuildPrompt(PromptInput{
			Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Manager", Runtime: runtime},
			Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		})
		t.Logf("runtime=%s system_bytes=%d system_lines=%d", runtime, len(system), strings.Count(system, "\n"))
		for _, want := range []string{
			"Match your effort to the message",
			"quick ping",
			"Factory Tasks for execution",
			"Never push to GitHub, notes and docs included; a Factory Task does it.",
			"multi-step errands",
			"Fine here:",
			"Every brief:",
			"owner's words",
			"proof of done",
			"verify that proof yourself before reporting done",
			"approvals still apply",
		} {
			if !strings.Contains(strings.Join(strings.Fields(system), " "), want) {
				t.Errorf("runtime %s: prompt lacks %q", runtime, want)
			}
		}
		quickIdx := strings.Index(system, "- Match your effort to the message")
		factoryIdx := strings.Index(system, "\n- Factory Tasks for execution")
		if quickIdx < 0 || factoryIdx < 0 || factoryIdx <= quickIdx {
			t.Errorf("runtime %s: want Factory Tasks rule right after quick-message rule (quickIdx=%d, factoryIdx=%d)", runtime, quickIdx, factoryIdx)
		} else if between := system[quickIdx:factoryIdx]; strings.Contains(between, "\n- ") {
			t.Errorf("runtime %s: unexpected bullet between quick-message and Factory Tasks rules: %q", runtime, between)
		}
	}
}

// What a bot changes in its own turn, and what it always hands to a workflow.
func TestPromptSaysWhatATurnMayChange(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
		for _, primary := range []bool{false, true} {
			system, _ := BuildPrompt(PromptInput{Bot: Bot{ID: "bot-id", Slug: "example-bot", Name: "Example", Runtime: runtime, Primary: primary}})
			for _, want := range []string{
				"Fine here: own files/routines, messages, shared skills, urgent safety (heat/locks).",
				"Hand off: reruns, services/timers, prod settings, DB writes, big work.",
			} {
				if !strings.Contains(system, want) {
					t.Errorf("%s, primary %v: the prompt lacks %q", runtime, primary, want)
				}
			}
			for _, old := range []string{"one quick safe action", "(rerun, message, setting)"} {
				if strings.Contains(system, old) {
					t.Errorf("%s, primary %v: the prompt still says %q", runtime, primary, old)
				}
			}
		}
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
		"fleet-wide",
		"Individual skills",
		"skills__skill_search",
		"skills__skill_read",
		"skills__skill_write",
		"skills__skill_edit",
		"skills__skill_delete",
		"provenance",
		"bot/alpha-bot",
		turnID,
		"YAML",
		"companion",
		"SOUL.md",
		"AGENTS.md",
		"USER.md",
		"MEMORY.md",
		"memory/YYYY-MM-DD.md",
		"pages/<slug>.md",
		"state/*.json",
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

// With the main chat only the owner's, a notice without its reason is refused, so whatever tells a new bot of
// notices names the reasons: the rules, and the starter file that asks for them.
func TestNewBotsLearnToNotifyWithAReason(t *testing.T) {
	t.Parallel()
	const reason = "--reason decision|asked|urgent"
	system, _ := BuildPrompt(PromptInput{Bot: Bot{Runtime: RuntimePaseo}})
	if !strings.Contains(system, "`intelligence bot notify "+reason+" ") {
		t.Errorf("the rules show bot notify without %s", reason)
	}
	for _, f := range templateFiles(TemplateMonitor, "Scout", "Checks things") {
		if f.Path == "AGENTS.md" && !strings.Contains(f.Content, "Notify (`"+reason+"`) only for a change") {
			t.Errorf("the monitor's starter file asks for notices without %s:\n%s", reason, f.Content)
		}
	}
}

func TestTemplateFilesAgentsMDSplitAndNoRedundantCLI(t *testing.T) {
	t.Parallel()
	for _, tmpl := range []string{TemplateBlank, TemplateChiefOfStaff, TemplateMonitor} {
		files := templateFiles(tmpl, "Scout", "Checks things")
		var agents string
		for _, f := range files {
			if f.Path == "AGENTS.md" {
				agents = f.Content
			}
		}
		if agents == "" {
			t.Fatalf("%s: missing AGENTS.md", tmpl)
		}
		for _, want := range []string{
			"PDW",
			hostclient.BotSkillPath("<name>"),
			"external_untrusted",
		} {
			if !strings.Contains(agents, want) {
				t.Errorf("%s: starter AGENTS.md lacks %q:\n%s", tmpl, want, agents)
			}
		}
		for _, redundant := range []string{
			"intelligence bot file ls",
			"intelligence bot reply",
			"intelligence bot notify",
		} {
			if strings.Contains(agents, redundant) {
				t.Errorf("%s: starter AGENTS.md still lists redundant CLI command %q", tmpl, redundant)
			}
		}
	}
}

// runtimeLoads is what each provider's agent loads by itself, as project instructions, from its
// working directory (the bot's directory, on a host or in a container), given the files there:
//   - Antigravity: every GEMINI.md and AGENTS.md, each as its own <RULE[...]> (a probe with both
//     saw both: GEMINI.md does not stand in for AGENTS.md);
//   - Claude Code: CLAUDE.md and CLAUDE.local.md, and AGENTS.md only where there is neither (probes
//     of Claude Code 2.1.345 with AGENTS.md alone, beside CLAUDE.md and beside CLAUDE.local.md);
//   - Codex: AGENTS.override.md where there is one, else AGENTS.md.
//
// Any other provider loads none of them.
func runtimeLoads(provider string, inDir map[string]bool) []string {
	var out []string
	has := func(p string) bool { return inDir[p] }
	switch provider {
	case "antigravity":
		for _, p := range []string{"GEMINI.md", "AGENTS.md"} {
			if has(p) {
				out = append(out, p)
			}
		}
	case "claude":
		for _, p := range []string{"CLAUDE.md", "CLAUDE.local.md"} {
			if has(p) {
				out = append(out, p)
			}
		}
		if !has("CLAUDE.md") && !has("CLAUDE.local.md") && has("AGENTS.md") {
			out = append(out, "AGENTS.md")
		}
	case "codex":
		if has("AGENTS.override.md") {
			out = append(out, "AGENTS.override.md")
		} else if has("AGENTS.md") {
			out = append(out, "AGENTS.md")
		}
	}
	return out
}

// Each of a bot's instruction files reaches the model exactly once per turn, on every provider
// and runtime: in the composed prompt, unless the provider's agent already loads it from the
// bot's directory as its instructions, which is the copy kept. A bot file that stops the agent
// loading AGENTS.md (Claude's CLAUDE.md, Codex's AGENTS.override.md), or an AGENTS.md the turn
// could not write into the directory, keeps AGENTS.md in the prompt.
func TestPromptSendsEachBotInstructionFileOnce(t *testing.T) {
	t.Parallel()
	identity := map[string]string{
		"SOUL.md":   "Soul marker: speak plainly and keep promises.",
		"AGENTS.md": "Agents marker: always check the queue before answering.\n\n## Example rules\n\n- one\n- two",
		"USER.md":   "User marker: the owner prefers short answers.",
		"MEMORY.md": "Memory marker: the weekly report goes out on Mondays.",
	}
	cases := []struct {
		name     string
		extra    map[string]string // other bot files in the directory
		notSent  []string          // bot files the turn did not write into the directory
		agentsIn map[string]bool   // providers whose prompt must carry AGENTS.md
		twiceOn  string            // the provider that may get AGENTS.md twice: never none
	}{
		{name: "identity files only", agentsIn: map[string]bool{"example": true, "": true}},
		{name: "a CLAUDE.md", extra: map[string]string{"CLAUDE.md": "Claude file marker."},
			agentsIn: map[string]bool{"claude": true, "example": true, "": true}},
		{name: "a CLAUDE.local.md", extra: map[string]string{"CLAUDE.local.md": "Claude local marker."},
			agentsIn: map[string]bool{"claude": true, "example": true, "": true}},
		{name: "an AGENTS.override.md", extra: map[string]string{"AGENTS.override.md": "Override marker."},
			agentsIn: map[string]bool{"codex": true, "example": true, "": true}},
		{name: "a GEMINI.md", extra: map[string]string{"GEMINI.md": "Gemini file marker."},
			agentsIn: map[string]bool{"example": true, "": true}},
		{name: "AGENTS.md not written", notSent: []string{"AGENTS.md"},
			agentsIn: map[string]bool{"antigravity": true, "claude": true, "codex": true, "example": true, "": true}},
		// A shadow the turn could not write (the host then removes any old copy, so the agent loads
		// AGENTS.md too): the prompt keeps AGENTS.md all the same, rather than risk a stale shadow.
		{name: "a CLAUDE.md not written", extra: map[string]string{"CLAUDE.md": "Claude file marker."}, notSent: []string{"CLAUDE.md"},
			agentsIn: map[string]bool{"claude": true, "example": true, "": true}, twiceOn: "claude"},
		{name: "a CLAUDE.local.md not written", extra: map[string]string{"CLAUDE.local.md": "Claude local marker."}, notSent: []string{"CLAUDE.local.md"},
			agentsIn: map[string]bool{"claude": true, "example": true, "": true}, twiceOn: "claude"},
		{name: "an AGENTS.override.md not written", extra: map[string]string{"AGENTS.override.md": "Override marker."}, notSent: []string{"AGENTS.override.md"},
			agentsIn: map[string]bool{"codex": true, "example": true, "": true}, twiceOn: "codex"},
	}
	for _, c := range cases {
		files := maps.Clone(identity)
		maps.Copy(files, c.extra)
		inDir := map[string]bool{}
		for p := range files {
			inDir[p] = !slices.Contains(c.notSent, p)
		}
		for _, provider := range []string{"antigravity", "claude", "codex", "example", ""} {
			for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
				system, turn := BuildPrompt(PromptInput{
					Bot:         Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "example-bot", Name: "Example Bot", Runtime: runtime},
					Turn:        Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
					Provider:    provider,
					Files:       files,
					InDirectory: inDir,
					Messages:    []Message{{ID: 1, Role: "user", Body: "Hello"}},
				})
				// What the model sees on a new agent's turn: the prompt, plus what the runtime loads.
				seen := system + "\n" + turn
				for _, f := range runtimeLoads(provider, inDir) {
					seen += "\n" + files[f]
				}
				for path, content := range identity {
					if n := strings.Count(seen, content); n != 1 && (n != 2 || path != "AGENTS.md" || provider != c.twiceOn) {
						t.Errorf("%s, provider %q, runtime %s: %s reaches the model %d times, want once", c.name, provider, runtime, path, n)
					}
				}
				if got := strings.Contains(system, identity["AGENTS.md"]); got != c.agentsIn[provider] {
					t.Errorf("%s, provider %q, runtime %s: AGENTS.md in the prompt = %v, want %v", c.name, provider, runtime, got, c.agentsIn[provider])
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

// The host removes a leftover of every file that stops an agent loading AGENTS.md, so none lingers
// from an earlier turn to shadow it while the prompt leaves AGENTS.md out.
func TestHostRemovesEveryAgentsMDShadow(t *testing.T) {
	t.Parallel()
	for provider, files := range runtimeLoadedFiles {
		for _, f := range files {
			for _, sh := range f.shadows {
				if !slices.Contains(hostclient.BotInstructionShadows, sh) {
					t.Errorf("%s: %s shadows %s but hostclient.BotInstructionShadows lacks it", provider, sh, f.path)
				}
			}
		}
	}
}

// A bot's session continues only while its shared rules hash the same: its own details never change
// the hash, its mode and runtime (which change the rules) do.
func TestSharedRulesHashIgnoresTheBotsOwnDetails(t *testing.T) {
	t.Parallel()
	a := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "one", Name: "One", Role: "Plans"}
	b := Bot{ID: "66666666-7777-4888-9999-000000000000", Slug: "two", Name: "Two"}
	want := SharedRulesHash(a)
	if len(want) != 16 || SharedRulesHash(a) != want || SharedRulesHash(b) != want {
		t.Errorf("hashes = %q, %q, want the same 16 characters", want, SharedRulesHash(b))
	}
	primary, container := a, a
	primary.Primary, container.Runtime = true, RuntimeContainer
	if SharedRulesHash(primary) == want || SharedRulesHash(container) == want {
		t.Error("the hash misses a change of the rules: a primary or container bot has others")
	}
}

func TestPromptSkillDescriptionsCompanionCountAndSizeNote(t *testing.T) {
	t.Parallel()
	longBody := strings.Repeat("word ", 40) // 200 chars, should clip cleanly around 140 chars
	bigSkill := "---\nname: big\ndescription: Oversized skill\n---\n\n" + strings.Repeat("x", (16<<10)+100)
	sk := func(name, rel string) string { return hostclient.BotSkillsDir + "/" + name + "/" + rel }
	sys, _ := BuildPrompt(PromptInput{
		Bot:  Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "alpha-bot", Name: "Alpha"},
		Turn: Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		Files: map[string]string{
			hostclient.BotSkillPath("plain"):      "---\nname: plain\ndescription: Plain single line summary\n---\n# Plain\nBody.",
			hostclient.BotSkillPath("dquoted"):    "---\nname: dquoted\ndescription: \"Quoted: \\\"hello\\\" world\"\n---\nBody.",
			hostclient.BotSkillPath("squoted"):    "---\nname: squoted\ndescription: 'Single ''quoted'' desc'\n---\nBody.",
			hostclient.BotSkillPath("folded"):     "---\nname: folded\ndescription: >-\n  Folded multi-line\n  description text.\n---\nBody.",
			hostclient.BotSkillPath("literal"):    "---\nname: literal\ndescription: |\n  Literal line one\n  and line two.\n---\nBody.",
			hostclient.BotSkillPath("wrapped"):    "---\nname: wrapped\ndescription: Plain text that\n  goes on here.\nlicense: none\n---\nBody.",
			hostclient.BotSkillPath("qwrapped"):   "---\nname: qwrapped\ndescription: \"Quoted text that\n  goes on here.\"\n---\nBody.",
			hostclient.BotSkillPath("fallback"):   "---\nname: fallback\n---\n\n# Heading\n\n## Subheading\n\n" + longBody,
			hostclient.BotSkillPath("empty"):      "# Only a heading\n\n",
			hostclient.BotSkillPath("with-files"): "---\nname: with-files\ndescription: Has companions\n---\nBody.",
			sk("with-files", "ref.md"):            "Reference material.",
			sk("with-files", "scripts/a"):         "#!/bin/sh\necho hi\n",
			hostclient.BotSkillPath("one-file"):   "---\nname: one-file\ndescription: One companion\n---\nBody.",
			sk("one-file", "helper.py"):           "print('hi')\n",
			hostclient.BotSkillPath("big"):        bigSkill,
		},
	})
	for _, want := range []string{
		"- " + hostclient.BotSkillPath("plain") + " — Plain single line summary\n",
		"- " + hostclient.BotSkillPath("dquoted") + " — Quoted: \"hello\" world\n",
		"- " + hostclient.BotSkillPath("squoted") + " — Single 'quoted' desc\n",
		"- " + hostclient.BotSkillPath("folded") + " — Folded multi-line description text.\n",
		"- " + hostclient.BotSkillPath("literal") + " — Literal line one and line two.\n",
		"- " + hostclient.BotSkillPath("wrapped") + " — Plain text that goes on here.\n",
		"- " + hostclient.BotSkillPath("qwrapped") + " — Quoted text that goes on here.\n",
		"- " + hostclient.BotSkillPath("empty") + "\n",
		"- " + hostclient.BotSkillPath("with-files") + " (+2 files) — Has companions\n",
		"- " + hostclient.BotSkillPath("one-file") + " (+1 file) — One companion\n",
		"16 KiB",
		hostclient.BotSkillPath("big"),
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("prompt lacks %q\n--- skills section ---\n%s", want, sys)
		}
	}
	for _, forbidden := range []string{
		"- " + sk("with-files", "ref.md"),
		"- " + sk("with-files", "scripts/a"),
		"- " + sk("one-file", "helper.py"),
		"- " + hostclient.BotSkillPath("empty") + " —",
	} {
		if strings.Contains(sys, forbidden) {
			t.Errorf("prompt should not list companion or empty separator %q", forbidden)
		}
	}
	// Check fallback line was clipped cleanly around 140 chars.
	fallbackPrefix := "- " + hostclient.BotSkillPath("fallback") + " — "
	for _, line := range strings.Split(sys, "\n") {
		if strings.HasPrefix(line, fallbackPrefix) {
			desc := strings.TrimPrefix(line, fallbackPrefix)
			if len([]rune(desc)) > 145 || !strings.HasSuffix(desc, "…") {
				t.Errorf("fallback description = %q (len %d), want clipped to ~140 chars with ellipsis", desc, len([]rune(desc)))
			}
		}
	}
	// Small skills produce no 16 KiB warning.
	smallSys, _ := BuildPrompt(PromptInput{
		Bot:   Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "alpha-bot", Name: "Alpha"},
		Turn:  Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
		Files: map[string]string{hostclient.BotSkillPath("plain"): "---\ndescription: Small\n---\nHello."},
	})
	if strings.Contains(smallSys, "16 KiB") {
		t.Error("small skill should not trigger 16 KiB note")
	}
}

func TestPromptAboutTheOwnerAndWarmRefresh(t *testing.T) {
	t.Parallel()
	bt := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "alpha-bot", Name: "Alpha"}
	tr := Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"}

	// Nothing written: omitted completely from system and turn prompts.
	sysEmpty, turnEmpty := BuildPrompt(PromptInput{Bot: bt, Turn: tr})
	if strings.Contains(sysEmpty, "About the owner") || strings.Contains(turnEmpty, "About the owner") {
		t.Error("an empty profile should be omitted completely")
	}

	// Written: in the system prompt; a long one clipped at 4,000 characters.
	longRule := strings.Repeat("a", ownerRulesBudget+500)
	sysLong, _ := BuildPrompt(PromptInput{Bot: bt, Turn: tr, OwnerRules: longRule})
	if !strings.Contains(sysLong, "\n## About the owner\n\n"+strings.Repeat("a", ownerRulesBudget)+"\n\n[... this is only the start: read it all with `intelligence bot profile get`]") {
		t.Errorf("a long profile is not there or not clipped:\n%s", sysLong)
	}

	// A warm session is told of a change.
	_, turnUpdated := BuildPrompt(PromptInput{Bot: bt, Turn: tr, OwnerRules: "- Always use UTC.", OwnerRulesChanged: true})
	if !strings.Contains(turnUpdated, "## About the owner (updated)") || !strings.Contains(turnUpdated, "- Always use UTC.") {
		t.Errorf("warm session turn prompt missing the updated profile:\n%s", turnUpdated)
	}

	// And when it is cleared.
	_, turnCleared := BuildPrompt(PromptInput{Bot: bt, Turn: tr, OwnerRules: "", OwnerRulesChanged: true})
	if !strings.Contains(turnCleared, "was cleared since your last turn") {
		t.Errorf("warm session turn prompt missing cleared notice:\n%s", turnCleared)
	}
}
