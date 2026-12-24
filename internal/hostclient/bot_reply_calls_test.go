package hostclient

import (
	"encoding/json"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
)

func timelineEntry(t *testing.T, seq int, item map[string]any) paseo.TimelineEntry {
	t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return paseo.TimelineEntry{SeqStart: seq, SeqEnd: seq, Item: b}
}

// lastAnswer is what a container turn's host sends as its agent's last words.
func lastAnswer(entries []paseo.TimelineEntry) string {
	return SummarizeContainerTimeline(entries, "").Answer
}

func TestLastAnswerIgnoresTextBeforeBotReplyAndKeepsTextAfter(t *testing.T) {
	t.Parallel()
	replyTool := func(seq int, cmd string) paseo.TimelineEntry {
		return timelineEntry(t, seq, map[string]any{
			"type":   "tool_call",
			"name":   "Bash",
			"status": "completed",
			"detail": map[string]any{"type": "shell", "command": cmd},
		})
	}
	asst := func(seq int, text string) paseo.TimelineEntry {
		return timelineEntry(t, seq, map[string]any{"type": "assistant_message", "text": text})
	}
	user := func(seq int, text string) paseo.TimelineEntry {
		return timelineEntry(t, seq, map[string]any{"type": "user_message", "text": text})
	}

	// Text before `intelligence bot reply` with nothing after it is NOT final text.
	beforeOnly := []paseo.TimelineEntry{
		user(1, "Check the greenhouse."),
		asst(2, "Let me check the sensors first."),
		replyTool(3, `intelligence bot reply --text "All sensors are green."`),
	}
	if got := lastAnswer(beforeOnly); got != "" {
		t.Fatalf("beforeOnly lastAnswer = %q, want empty", got)
	}

	// Text after `intelligence bot reply` IS final text, even when there was also text before it.
	afterReply := []paseo.TimelineEntry{
		user(1, "Check the greenhouse."),
		asst(2, "Let me check the sensors first."),
		replyTool(3, `intelligence bot reply --text "Checking now..."`),
		asst(4, "Greenhouse is 72F and humidity is 55%."),
	}
	if got := lastAnswer(afterReply); got != "Greenhouse is 72F and humidity is 55%." {
		t.Fatalf("afterReply lastAnswer = %q, want final answer", got)
	}

	// Multiple bot reply commands: only text after the LAST one counts.
	twoReplies := []paseo.TimelineEntry{
		user(1, "Run checks."),
		replyTool(2, `/usr/local/bin/intelligence bot reply --text "Step 1"`),
		asst(3, "Working on step 2..."),
		replyTool(4, `FOO=1 intelligence bot reply --text "Step 2 done."`),
	}
	if got := lastAnswer(twoReplies); got != "" {
		t.Fatalf("twoReplies lastAnswer = %q, want empty", got)
	}

	// Failed bot reply tool call does not clear prior assistant text.
	failedReply := []paseo.TimelineEntry{
		user(1, "Check."),
		asst(2, "Here is the answer."),
		timelineEntry(t, 3, map[string]any{
			"type":   "tool_call",
			"name":   "Bash",
			"status": "error",
			"detail": map[string]any{"type": "shell", "command": `intelligence bot reply --text "nope"`},
		}),
	}
	if got := lastAnswer(failedReply); got != "Here is the answer." {
		t.Fatalf("failedReply lastAnswer = %q, want prior answer", got)
	}

	// Non-zero exitCode on shell tool call also does not clear prior assistant text.
	nonZeroExit := []paseo.TimelineEntry{
		user(1, "Check."),
		asst(2, "Here is the fallback answer."),
		timelineEntry(t, 3, map[string]any{
			"type":   "tool_call",
			"name":   "Bash",
			"status": "completed",
			"detail": map[string]any{"type": "shell", "command": `intelligence bot reply --text "nope"`, "exitCode": 1},
		}),
	}
	if got := lastAnswer(nonZeroExit); got != "Here is the fallback answer." {
		t.Fatalf("nonZeroExit lastAnswer = %q, want prior answer", got)
	}

	// Shell command that only prints "intelligence bot reply" in quotes is not a reply call.
	echoOnly := []paseo.TimelineEntry{
		user(1, "Check."),
		asst(2, "Still the final answer."),
		replyTool(3, `echo "use intelligence bot reply; to post"`),
	}
	if got := lastAnswer(echoOnly); got != "Still the final answer." {
		t.Fatalf("echoOnly lastAnswer = %q, want prior answer", got)
	}

	// Piped and bash -lc invocations ARE recognized as bot reply calls.
	for name, cmd := range map[string]string{
		"pipe":                    `printf 'done' | intelligence bot reply`,
		"bash-lc":                 `bash -lc 'intelligence bot reply --text "done"'`,
		"zsh-lc":                  `/bin/zsh -lc 'intelligence bot reply --text hi'`,
		"and-cmd":                 `intelligence bot reply --text "a; b" && intelligence bot done`,
		"heredoc-stdin":           "intelligence bot reply --text - <<'EOF'\nIt's done\nEOF",
		"file-heredoc-balanced":   "cat > r.md <<'EOF'\nAll done\nEOF\nintelligence bot reply --text @r.md",
		"file-heredoc-apostrophe": "cat > r.md <<'EOF'\nIt's done\nEOF\nintelligence bot reply --text @r.md",
		"heredoc-strip-tabs":      "cat > r.md <<-EOF\n\tIt's done\n\tEOF\nintelligence bot reply --text @r.md",
		"timeout-wrapper":         `timeout 60 intelligence bot reply --text hi`,
		"timeout-flags":           `timeout -k 5 --signal=TERM 60 intelligence bot reply --text hi`,
		"nice-nohup":              `nohup nice -n 5 intelligence bot reply --text hi`,
		"brace-group":             `{ intelligence bot reply --text hi; }`,
		"comment-apostrophe":      "# don't wait\nintelligence bot reply --text hi",
		"cmd-subst":               `out=$(intelligence bot reply --text hi)`,
	} {
		entries := []paseo.TimelineEntry{
			user(1, "Go."),
			asst(2, "Thinking aloud..."),
			replyTool(3, cmd),
		}
		if got := lastAnswer(entries); got != "" {
			t.Fatalf("%s: lastAnswer = %q, want empty", name, got)
		}
	}

	// SummarizeContainerTimeline tracks both succeeded reply calls and any-status bot-reply
	// commands (e.g. a compound command where bot reply succeeded and a later grep exited 1), plus
	// reply JSON output matching for opaque scripts.
	t.Run("SummarizeContainerTimeline", func(t *testing.T) {
		const tid = "11111111-2222-4333-8444-555555555555"

		// Compound command where reply ran then grep exited 1, without stdout captured:
		// failed without output proof gives zero exit-code credit (so it fails safe).
		failingCompound := []paseo.TimelineEntry{
			user(1, "Status?"),
			asst(2, "Let me write that up for you."),
			timelineEntry(t, 3, map[string]any{
				"type":   "tool_call",
				"name":   "Bash",
				"status": "failed",
				"detail": map[string]any{
					"type":     "shell",
					"command":  `intelligence bot reply --text hi; grep -q nope r.md`,
					"exitCode": 1,
				},
			}),
		}
		sum := SummarizeContainerTimeline(failingCompound, tid)
		if !sum.HasReplyMeta || len(sum.ProvenReplyIDs) != 0 || sum.ExitCodeReplyCalls != 0 || sum.AnswerAfterBoundary != "" {
			t.Fatalf("failingCompound summary = %+v", sum)
		}

		// Same failing compound command, but with stdout containing the reply JSON for this turn:
		failingWithOutput := []paseo.TimelineEntry{
			user(1, "Status?"),
			asst(2, "Let me write that up for you."),
			timelineEntry(t, 3, map[string]any{
				"type":   "tool_call",
				"name":   "Bash",
				"status": "failed",
				"detail": map[string]any{
					"type":     "shell",
					"command":  `./helper.sh`,
					"exitCode": 1,
					"output":   `{"id":42,"role":"bot","turnId":"` + tid + `","body":"hi"}`,
				},
			}),
		}
		sumOut := SummarizeContainerTimeline(failingWithOutput, tid)
		if len(sumOut.ProvenReplyIDs) != 1 || sumOut.ProvenReplyIDs[0] != 42 || sumOut.AnswerAfterProven != "" {
			t.Fatalf("failingWithOutput summary = %+v", sumOut)
		}

		// Two-reply && command counts both exit-code-proven invocations.
		twoInOne := []paseo.TimelineEntry{
			user(1, "Status?"),
			replyTool(2, `intelligence bot reply --text "Part one." && intelligence bot reply --text "Part two."`),
			asst(3, "FINAL ANSWER"),
		}
		sumTwo := SummarizeContainerTimeline(twoInOne, tid)
		if sumTwo.ExitCodeReplyCalls != 2 || sumTwo.AnswerAfterBoundary != "FINAL ANSWER" {
			t.Fatalf("twoInOne summary = %+v", sumTwo)
		}

		// Pipe-masked reply (`| tail -5`) without output proof gets zero exit-code credit.
		pipedReply := []paseo.TimelineEntry{
			user(1, "Status?"),
			replyTool(2, `intelligence bot reply --text @r.md | tail -5`),
			asst(3, "PRE-REPLY TEXT"),
		}
		sumPiped := SummarizeContainerTimeline(pipedReply, tid)
		if sumPiped.ExitCodeReplyCalls != 0 || sumPiped.HasExitCodeLoop {
			t.Fatalf("pipedReply summary = %+v, want 0 exit-code credit", sumPiped)
		}

		// Shell forms where exit 0 does NOT prove `intelligence bot reply` ran and succeeded
		// must all receive zero exit-code credit.
		unproven := []string{
			`intelligence bot reply --text @r.md && echo sent || true`,
			`intelligence bot reply --text @r.md && echo sent || echo failed`,
			`intelligence bot reply --text @r.md && echo sent; ls`,
			`n=0; until intelligence bot reply --text @r.md || [ $n -ge 5 ]; do n=$((n+1)); sleep 2; done`,
			`test ! -s r.md || intelligence bot reply --text @r.md`,
			`if [ -s r.md ]; then intelligence bot reply --text @r.md; fi`,
			`! intelligence bot reply --text @r.md`,
			`intelligence bot reply --help`,
			`intelligence bot reply -h`,
		}
		for _, cmd := range unproven {
			s := SummarizeContainerTimeline([]paseo.TimelineEntry{
				user(1, "Status?"),
				replyTool(2, cmd),
				asst(3, "PRE-REPLY TEXT"),
			}, tid)
			if s.ExitCodeReplyCalls != 0 || s.HasExitCodeLoop {
				t.Errorf("cmd %q: got ExitCodeReplyCalls=%d HasExitCodeLoop=%v, want 0/false", cmd, s.ExitCodeReplyCalls, s.HasExitCodeLoop)
			}
		}
	})
}
