package cli

import "testing"

func TestBotRequestOpenCommand(t *testing.T) {
	t.Parallel()
	requestSends(t, map[string]any{"op": "open", "id": 42.0, "carrier": "ops", "why": "Never done"}, "open", "--turn", testTurn, "--id", "42", "--carrier", "ops", "--why", "Never done")
	requestRefuses(t, []string{"open", "--turn", testTurn, "--id", "42", "--why", "Never done"}, []string{"open", "--turn", testTurn, "--id", "42", "--carrier", "ops"},
		[]string{"done", "--turn", testTurn, "--id", "42", "--carrier", "ops", "--why", "Complete"})
}
