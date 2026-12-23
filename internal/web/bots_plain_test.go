package web

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestBotStepNames: a step is named for a reader, never by its command, path, query or tool.
func TestBotStepNames(t *testing.T) {
	t.Parallel()
	shell := func(cmd string) map[string]any { return map[string]any{"type": "shell", "command": cmd} }
	for _, c := range []struct {
		name   string
		detail map[string]any
		want   string
	}{
		{"Read", map[string]any{"type": "read", "filePath": "/work/bot/memory/2026-12-20.md"}, "Reading its notes"},
		{"read_file", map[string]any{"type": "read", "filePath": "MEMORY.md"}, "Reading its notes"},
		{"Read", map[string]any{"type": "read", "filePath": "/w/triage/SKILL.md"}, "Reading a skill"},
		{"Read", map[string]any{"type": "read", "filePath": "/w/shop/main.go"}, "Reading a file"},
		{"Edit", map[string]any{"type": "edit", "filePath": "pages/plan.md"}, "Updating its notes"},
		{"Write", map[string]any{"type": "write", "filePath": "/w/shop/main.go"}, "Writing a file"},
		{"Grep", map[string]any{"type": "search", "query": "launch", "toolName": "grep"}, "Looking through files"},
		{"WebSearch", map[string]any{"type": "search", "query": "launch"}, "Searching the web"},
		{"WebFetch", map[string]any{"type": "fetch", "url": "https://example.com/a/b"}, "Reading a web page"},
		{"Task", map[string]any{"type": "sub_agent"}, "Getting help from another agent"},
		{"mcp__thing", map[string]any{"type": "unknown"}, "Using a tool"},
		{"update_steps", map[string]any{"type": "unknown"}, "Planning"},
		{"Bash", shell("pdw call skills__skill_read --data '{}'"), "Reading a skill"},
		{"Bash", shell("pdw sql 'select 1'"), "Searching your data"},
		{"Bash", shell("intelligence sql 'SELECT 1' | head -3"), "Checking the database"},
		{"Bash", shell(`r=$(intelligence sql "SELECT 1"); echo "$r"`), "Checking the database"},
		{"Bash", shell("intelligence bot reply --text hi"), "Posting its reply"},
		{"Bash", shell("intelligence bot message --to scout hi"), "Writing to another bot"},
		{"Bash", shell("intelligence bot file read --path MEMORY.md"), "Reading its notes"},
		{"Bash", shell("intelligence workflow next 1234"), "Checking its work runs"},
		{"Bash", shell("cd /work/bot && git status --short"), "Checking the code"},
		{"Bash", shell("cd /w && FOO=1 go test ./..."), "Running tests"},
		{"Bash", shell("cat memory/2026-12-20.md"), "Reading its notes"},
		{"Bash", shell("cat > /w/notes.txt <<'EOF'\nintelligence sql is a command\nEOF"), "Writing a file"},
		{"Bash", shell("grep -rn launch /w/shop"), "Looking through files"},
		{"Bash", shell("curl -s https://example.com"), "Checking a web page"},
		{"Bash", shell(`echo "$r"`), "Running a command"},
		{"Bash", shell(""), "Running a command"},
	} {
		e := fleet.Entry{TranscriptEntry: hostclient.TranscriptEntry{Item: []byte(demoTool(c.name, "running", c.detail))}}
		if got := botStepName(parseTool(e), c.name); got != c.want {
			t.Errorf("%s %v = %q, want %q", c.name, c.detail, got, c.want)
		}
	}
}

// TestBotWords: what an agent wrote is shown as a plain line, or not at all when it is machinery.
func TestBotWords(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Now I'm checking the **example** launch:":                                         "Now I'm checking the example launch",
		"\n\n## Next\n\nmore":                                                              "Next",
		"Updated `MEMORY.md`. Next, the dates.":                                            "Updated MEMORY.md. Next, the dates.",
		"Checking run 11111111-1111-4111-8111-111111111111 now.":                           "Checking run now.",
		"Commit d4ae87ab30a1 is live.":                                                     "Commit is live.",
		"Commit 1a2b3c4d is live, and 4d3c2b1a is not.":                                    "Commit is live, and … is not.",
		"`1a2b3c4d` finished, but it skipped a step before `5e6f7a8b` (`9a8b7c6d`).":       "… finished, but it skipped a step before ….",
		"Checking example-box-20260102-1a2b3c.":                                            "Checking example-box-20260102-1a2b3c.",
		"Workspace wks_1a2b3c4d5e6f7a8b is ready.":                                         "Workspace … is ready.",
		"It failed (req_011CabcDEF234567), so I retry.":                                    "It failed, so I retry.",
		"Asked agent-1a2b3c4d for the list.":                                               "Asked … for the list.",
		"Session agent-11111111-1111-4111-8111-111111111111 is done.":                      "Session is done.",
		"The bot_messages table and step_2 are done.":                                      "The bot_messages table and step_2 are done.",
		"The agent-side plan is up.":                                                       "The agent-side plan is up.",
		"Added 12345678 to the decade list.":                                               "Added … to the decade list.",
		"https://example.com/a/b":                                                          "",
		"The page is up: https://example.com/a?b=1":                                        "The page is up: a link",
		"Running `intelligence sql 'SELECT 1'` next.":                                      "",
		"{\"type\":\"error\"}":                                                             "",
		"API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}":    "",
		"```\nmake test\n```":                                                              "",
		"HEARTBEAT_OK":                                                                     "",
		"NO_REPLY":                                                                         "",
		"--- Turn 11111111-1111-4111-8111-111111111111 (bot chief) ---\n\nNew messages in": "",
		"![Image](file:///w/a.png)":                                                        "",
		"":                                                                                 "",
	} {
		if got := botWords(in); got != want {
			t.Errorf("botWords(%q) = %q, want %q", in, got, want)
		}
	}
	if got := botWords(strings.Repeat("word ", 100)); len([]rune(got)) > botWordsRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("long words = %q", got)
	}
}

func TestBotAbout(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"**Garden plan:** ready for a look.\n\nMore":               "Garden plan: ready for a look.",
		"From the agent running the example loop. The plan is up.": "The plan is up.",
		"From scout.\n\n- The seed list is done":                   "The seed list is done",
		"```\nx\n```":                                              "",
	} {
		if got := botAbout(in); got != want {
			t.Errorf("botAbout(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBotSpeaksToOwner: a line that begins with the owner's name is for the owner.
func TestBotSpeaksToOwner(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{
		"**Ann, the text is ready for your approval:** here": true,
		"Done.\n\n- Annie: which day suits you?":             true,
		"@ann can you pick a day?":                           true,
		"All done. One thing: Ann, which day suits you?":     true,
		botOwnerName + ", two questions about the day":       true,
		"For Ann: which day?":                                true,
		"**For Ann**\n- Pick a day":                          true,
		"Two things need Ann today.":                         true,
		"3. **Need your OK:** a second table":                true,
		"One run is waiting for you.":                        true,
		"Asked: https://example.com/agent-tokens#token-1":    true,
		"I told Ann, and Ann said yes.":                      false,
		"An, the other one, is done":                         false,
		"Anna, hello":                                        false,
		"Scout, all is done.":                                false,
		"Nothing for Ann to do.":                             false,
		"Nothing more for Ann to do.":                        false,
		"Nothing new for Ann.":                               false,
		"All clear — nothing for Ann to do today.":           false,
		"Ann, nothing for you to do.":                        false,
		"Ann, nothing needed from you.":                      false,
		"Ann, you don't need to approve this.":               false,
		"Ann, nothing for you to do. All tests pass.":        false,
		"Ann: nothing to do.":                                false,
		"For Ann: nothing to do.":                            false,
		"No action needed for Ann.":                          false,
		"No new action for Ann.":                             false,
		"Ann does not need to approve this.":                 false,
		"This does not need Ann.":                            false,
		"Doesn't need Ann to step in.":                       false,
		"No longer needs Ann.":                               false,
		"Not waiting for you anymore.":                       false,
		"Does not need your approval.":                       false,
		// Group A: same-sentence exceptions/clauses after no-action opening must stay in view.
		"Nothing for Ann to do except pick a date by Friday.":                    true,
		"Nothing for Ann to do until noon, then Ann must sign the form.":         true,
		"Nothing for Ann to do until noon. Then Ann must sign the form.":         true,
		"Nothing for Ann to do until noon; then Ann must sign the form.":         true,
		"Nothing for Ann to do today, Ann must sign by Friday.":                  true,
		"Nothing for Ann to do today, then sign the form tomorrow.":              true,
		"Ann, nothing for you to do except pick a date.":                         true,
		"Ann, you don't need to approve this, can you pick a date?":              true,
		"Ann, you don't need to approve this, just tell me which day suits you.": true,
		"Ann, you do not need to sign today, please sign by Friday.":             true,
		"Ann, you don't need to approve this but please pick a date.":            true,
		"Ann, you don't need to approve this but can you pick a date?":           true,
		"Ann, you don't need to approve this but I need a date from you.":        true,
		"Ann, you don't need to do anything except pick a date.":                 true,
		"Ann, you don't need to do anything except sign the form by Friday.":     true,
		"Ann, you don't need to approve this unless the price is over $50.":      true,
		"Ann, you don't need to do anything other than sign the form.":           true,
		"Ann, you do not need to approve this however please sign the form.":     true,
		"Ann, you don't need to approve this — just pick a date.":                true,
		"Ann, you don't need to approve this - please pick a date.":              true,
		"Ann, you don't need to sign until Friday.":                              true,
		"Ann, you don't need to approve this and please pick a date.":            true,
		"Ann, you don't need to approve this: just pick a date.":                 true,
		// Group B: follow-up instructions or asks in a later sentence must stay in view.
		"Ann, nothing for you to do. Can you pick a date?":            true,
		"Ann, nothing for you to do. Please sign the form by Friday.": true,
		"Ann, no action needed. Which day suits you?":                 true,
		"Ann, nothing for you to do. Pick a date by Friday.":          true,
		"Ann, nothing for you to do today. Sign the form tomorrow.":   true,
		"Ann, no action needed today. Then sign the form tomorrow.":   true,
		"Nothing for Ann to do today. Then sign the form tomorrow.":   true,
		"Nothing for Ann to do. Reply with a date by Friday.":         true,
		"Nothing for Ann to do now. Ann will need to sign tomorrow.":  true,
		"Nothing for Ann to do now. Waiting on Ann to sign tomorrow.": true,
		"Does not need your approval. Pick a date by Friday.":         true,
		// Group C: asks BEFORE a no-action phrase must stay in view.
		"Please sign the form by Friday. Nothing else for Ann.":            true,
		"Can you pick a date? Nothing else for Ann to do.":                 true,
		"Pick a date by Friday. Nothing else for Ann.":                     true,
		"Please pick a date. This does not need your approval.":            true,
		"Nothing for Ann on the garden.\n\nAnn, which day suits you best?": true,
	} {
		if got := botSpeaksTo(body, "anniexample", botOwnerName); got != want {
			t.Errorf("botSpeaksTo(%q) = %v", body, got)
		}
	}
}

// TestBotFailures: a failed turn is said in one plain sentence, with none of the raw error.
func TestBotFailures(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`API Error: 529 {"type":"error","error":{"type":"overloaded_error"}}`: "The model was too busy to answer.",
		"You've hit your usage limit. Try again later":                        "The model's usage limit was reached.",
		"API Error: 429 Too Many Requests":                                    "The model's usage limit was reached.",
		"Failed to authenticate: OAuth token has expired":                     "The bot is signed out of its model.",
		"Prompt is too long":                                                  "The conversation got too long for the model.",
		"timed out after 1h0m0s":                                              "It ran out of time before it could answer.",
		"its agent is gone":                                                   "It stopped before it could answer.",
		"its agent stopped without answering":                                 "It stopped before it could answer.",
		"stream disconnected before completion: x":                            "The connection to the model was lost.",
		"API Error: 400 {\"a\":1}":                                            "The model had a problem and could not answer.",
		"exit status 3 {\"a\":1}":                                             "Something went wrong before it could answer.",
		"":                                                                    "Something went wrong before it could answer.",
	} {
		if got := botFailure(in); got != want {
			t.Errorf("botFailure(%q) = %q, want %q", in, got, want)
		}
	}
}
