package cli

import (
	"net/http"
	"strings"
	"testing"
)

// A kind of fixed action that was taken out, and the commands that said who may use one, are wrong usage: nothing
// is sent, and the help offers none.
func TestBotCLIHasOneFixedAction(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (int, string) {
		var out strings.Builder
		code := BotCLI(t.Context(), args, func(string) string { return "" }, strings.NewReader(""), &out, &out, http.DefaultClient)
		return code, out.String()
	}
	for _, kind := range []string{"workflow_start", "skill_edit", "production_retry"} {
		code, out := run("runs", "action", "--turn", testTurn, "--workflow", testWorkflow, "--input", `{"kind":"`+kind+`","reason":"x","start":{},"skill":{}}`)
		if why, help, _ := strings.Cut(out, "\n"); code != 2 || !strings.Contains(why, "Factory Task") || strings.Contains(help, kind) {
			t.Errorf("%s: exit %d: %s", kind, code, why)
		}
	}
	for _, args := range [][]string{{"maintains", "helper", "example-skill", "on"}, {"starts", "helper", "acme/app", "test.yml", "on"},
		{"clears", "helper", "--input", "{}"}, {"runs", "clear", "--turn", testTurn, "--input", "{}"}} {
		if code, out := run(args...); code != 2 {
			t.Errorf("%q: exit %d: %.200s", args, code, out)
		}
	}
}
