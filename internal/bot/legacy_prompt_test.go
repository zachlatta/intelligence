package bot

import (
	_ "embed"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

//go:embed testdata/legacy_prompts.golden
var legacyPromptsGolden string

// legacyPrompts renders the prompts of generic bots, with everything LegacyPrompt keeps out.
func legacyPrompts() string {
	files := map[string]string{
		"SOUL.md": "Be kind.", "MEMORY.md": "- A fact.", "pages/plan.md": "# Plan", "memory/2026-12-20.md": "Noted.",
		hostclient.BotSkillPath("alpha"):                  "---\nname: alpha\ndescription: Alpha summary\n---\nBody.",
		hostclient.BotSkillsDir + "/alpha/scripts/run.sh": "#!/bin/sh\necho ok\n",
		hostclient.BotSkillPath("big"):                    "---\ndescription: Oversized\n---\n" + strings.Repeat("x", 17<<10),
	}
	many := map[string]string{}
	for i := range 45 {
		many[hostclient.BotSkillPath(fmt.Sprintf("skill-%02d", i))] = "Do it."
	}
	var out strings.Builder
	for _, c := range []struct {
		name  string
		bot   Bot
		files map[string]string
	}{
		{"one at a time", legacyBot(Bot{Runtime: RuntimePaseo}), files},
		{"primary, several turns", legacyBot(Bot{Runtime: RuntimePaseo, Primary: true, MaxTurns: 3}), files},
		{"container, many skills", legacyBot(Bot{Runtime: RuntimeContainer}), many},
	} {
		c.bot.ID, c.bot.Slug, c.bot.Name = "11111111-2222-4333-8444-555555555555", "example-bot", "Example Bot"
		system, turn := BuildPrompt(withOwnerRules(PromptInput{
			Bot: c.bot, Files: c.files,
			Turn:     Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"},
			Messages: []Message{{ID: 1, Role: "user", Origin: OriginOwner, Body: "Hello"}},
		}))
		fmt.Fprintf(&out, "=== %s (rules %s)\n%s\n--- turn\n%s\n", c.name, SharedRulesHash(c.bot), system, turn)
	}
	return out.String()
}

func legacyBot(b Bot) Bot { b.LegacyPrompt = true; return b }

func withOwnerRules(in PromptInput) PromptInput {
	in.OwnerRules, in.OwnerRulesChanged = "- Never send external emails without approval.", true
	return in
}

// A bot with LegacyPrompt keeps the prompt it had before skill descriptions, the two-tier skill
// rules, the owner's standing rules and the details of a reply, byte for byte, and its rules hash, so
// its warm session goes on. The golden file is what legacyPrompts printed on the commit before them (without
// LegacyPrompt and OwnerRules, which it lacked). A later change to the rules both kinds of prompt
// share changes it too: check the diff is only that, then rewrite it with UPDATE_GOLDEN=1.
func TestPromptLegacyOptOutMatchesPreChangeByteForByte(t *testing.T) {
	t.Parallel()
	got, want := legacyPrompts(), strings.ReplaceAll(legacyPromptsGolden, "{skills}", hostclient.BotSkillsDir) // the hygiene check takes the path for a repository
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile("testdata/legacy_prompts.golden", []byte(strings.ReplaceAll(got, hostclient.BotSkillsDir+"/", "{skills}/")), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got != want {
		g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
		for i := range min(len(g), len(w)) {
			if g[i] != w[i] {
				t.Fatalf("line %d differs:\n got %q\nwant %q", i+1, g[i], w[i])
			}
		}
		t.Fatalf("%d lines, want %d", len(g), len(w))
	}
}
