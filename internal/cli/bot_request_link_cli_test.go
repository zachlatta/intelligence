package cli

import "testing"

func TestBotRequestLinkCommand(t *testing.T) {
	t.Parallel()
	requestSends(t, map[string]any{"op": "link", "id": 42.0, "answer": 57.0}, "link", "--turn", testTurn, "--id", "42", "--answer", "57")
	requestSends(t, map[string]any{"op": "link", "id": 42.0, "answer": 57.0, "why": "Same thing"}, "link", "--turn", testTurn, "--id", "42", "--answer", "57", "--why", "Same thing")
	requestRefuses(t, []string{"link", "--turn", testTurn, "--id", "42"}, []string{"link", "--turn", testTurn, "--id", "42", "--answer", "0"},
		[]string{"done", "--turn", testTurn, "--id", "42", "--answer", "57", "--why", "Complete"})
}
