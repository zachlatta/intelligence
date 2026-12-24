package bot

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The data warehouse matches a bot's turns to its agents' sessions by the prompt's intro line and by
// the turn's header line, so both are exact, byte for byte, whatever else the prompt says. If this
// fails, put the lines back: changing them here breaks the match for every turn from then on.
func TestPromptIntroAndTurnHeaderLinesAreFixed(t *testing.T) {
	t.Parallel()
	const intro = "# You are Robo Helper, a persistent Intelligence bot\n\n" +
		"- Name: Robo Helper\n- Slug: robo-helper\n- Bot id: 11111111-2222-3333-4444-555555555555\n"
	persist := "\nYou persist across turns. Your working directory is your own bot directory: your files are there, " +
		"and edits you make to SOUL.md, AGENTS.md, USER.md, MEMORY.md, memory/*.md, " + hostclient.BotSkillPath("<name>") + ", pages/*.md and " +
		"state/*.json are saved back to your files when the turn ends. Nothing else in it is kept.\n"
	for _, kind := range []string{"message", "goal", "routine", "heartbeat", KindReflect} {
		for name, in := range map[string]PromptInput{
			"as the bot runs by default": {Bot: Bot{Runtime: RuntimePaseo}},
			"several turns at once": {Bot: Bot{Runtime: RuntimePaseo, MaxTurns: 3},
				Others:    []OtherTurn{{Kind: "message", Main: true}},
				Conflicts: []Conflict{{Path: "state/x.json", StoredPath: "conflicts/x.json", Kind: conflictBothEdited}}},
			"in a container": {Bot: Bot{Runtime: RuntimeContainer}},
		} {
			in.Bot.Name, in.Bot.Slug, in.Bot.ID = "Robo Helper", "robo-helper", "11111111-2222-3333-4444-555555555555"
			in.Turn = Turn{ID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", Kind: kind}
			in.Messages = []Message{{ID: 1, Role: "user", Origin: "owner", Body: "Hi"}}
			system, turn := BuildPrompt(in)
			if !strings.HasPrefix(system, intro+persist) {
				t.Errorf("%s, %s: the prompt starts\n%s", kind, name, system[:min(len(system), len(intro+persist))])
			}
			if want := "--- Turn aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee (bot robo-helper, " + kind + ") ---\n"; !strings.HasPrefix(turn, want) {
				t.Errorf("%s, %s: the turn starts %q, want %q", kind, name, turn[:min(len(turn), len(want))], want)
			}
		}
	}
}
