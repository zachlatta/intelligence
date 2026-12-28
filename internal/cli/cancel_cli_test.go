package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestBotCLIKeepsHoldHelpWithApprove(t *testing.T) {
	t.Parallel()
	_, runs, ok := strings.Cut(BotCLIUsage, "intelligence bot runs approve|deny")
	approve, _, cancel := strings.Cut(runs, "intelligence bot runs cancel")
	if !ok || !cancel || !strings.Contains(approve, "approve [--hold") {
		t.Error("expected --hold help under approve before cancel")
	}
}

func TestCancelCommandsRequireOneOutcome(t *testing.T) {
	t.Parallel()
	calls, getenv, srv := botCLIServer(t)
	for _, cmd := range []string{"bot", "agent-token", "workflow"} {
		for _, flags := range [][]string{{"--why", "Stopping"}, {"--replaced-by", testTurn, "--dropped-because", "Stopping"}, {"--dropped-because", " "}, {"--finished-in", testTurn}} {
			args := append([]string{"cancel", "--run", "11111111-1111-4111-8111-111111111111"}, flags...)
			var out, stderr bytes.Buffer
			var code int
			switch cmd {
			case "bot":
				code = BotCLI(t.Context(), append([]string{"runs", "cancel", "--turn", testTurn}, args[1:]...), getenv, nil, &out, &stderr, srv.Client())
			case "agent-token":
				code = AgentTokenCLI(t.Context(), args, getenv, nil, &out, &stderr, srv.Client(), nil)
			case "workflow":
				code = CLI(t.Context(), args, getenv, nil, &out, &stderr, srv.Client())
			}
			first, _, _ := strings.Cut(stderr.String(), "\n")
			if flags[0] == "--finished-in" {
				if code != 0 || len(calls()) == 0 || calls()[len(calls())-1].body["finished_in"] != testTurn {
					t.Errorf("%s %v: exit %d, %s", cmd, flags, code, first)
				}
			} else if code != 2 || !strings.Contains(first, "--replaced-by <run UUID>") || !strings.Contains(first, "--finished-in <run UUID>") || !strings.Contains(first, "--dropped-because") {
				t.Errorf("%s %v: exit %d, %s", cmd, flags, code, first)
			}
		}
	}
	if len(calls()) != 3 {
		t.Errorf("sent %d requests, want three", len(calls()))
	}
}
