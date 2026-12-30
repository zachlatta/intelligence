package cli

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// withTurn is getenv inside turn testTurn, where a command needs no --turn.
func withTurn(getenv func(string) string) func(string) string {
	return func(k string) string {
		if k == "INTELLIGENCE_BOT_TURN_ID" {
			return testTurn
		}
		return getenv(k)
	}
}

// requestSends wants `bot request args...` to send exactly body.
func requestSends(t *testing.T, body map[string]any, args ...string) {
	t.Helper()
	calls, getenv, srv := botCLIServer(t)
	var out, errOut strings.Builder
	code := BotCLI(context.Background(), append([]string{"request"}, args...), withTurn(getenv), strings.NewReader("From stdin"), &out, &errOut, srv.Client())
	if got := calls(); code != 0 || len(got) != 1 || got[0].path != "/api/bot-turns/"+testTurn+"/request" || len(got[0].body) != len(body) {
		t.Fatalf("%v: exit %d, sent %+v: %s", args, code, got, errOut.String())
	}
	for k, v := range body {
		if calls()[0].body[k] != v {
			t.Fatalf("%v: sent %+v, want %+v", args, calls()[0].body, body)
		}
	}
}

// requestRefuses wants each command refused as wrong, with nothing sent.
func requestRefuses(t *testing.T, commands ...[]string) {
	t.Helper()
	calls, getenv, srv := botCLIServer(t)
	for _, args := range commands {
		var out, errOut strings.Builder
		if code := BotCLI(context.Background(), append([]string{"request"}, args...), withTurn(getenv), strings.NewReader("From stdin"), &out, &errOut, srv.Client()); code != 2 || len(calls()) != 0 {
			t.Errorf("%v: exit %d, sent %+v", args, code, calls())
		}
	}
}

// A flag that is not a command's own is refused however little it says: an unset variable must not turn a command
// about a list or an answer into one that closes a request.
func TestBotRequestRefusesForeignFlags(t *testing.T) {
	t.Parallel()
	values := map[string]string{"answer": "57", "carrier": "ops", "file": "-"}
	for name, op := range requestOps {
		args := []string{name, "--turn", testTurn, "--id", "42", "--why", "Checked"}
		if op.flag != "" {
			args = append(args, "--"+op.flag, values[op.flag])
		}
		for flag, value := range values {
			if flag != op.flag {
				requestRefuses(t, append(slices.Clone(args), "--"+flag, ""), append(slices.Clone(args), "--"+flag+"="), append(slices.Clone(args), "--"+flag, value))
			}
		}
		requestRefuses(t, append(slices.Clone(args), "--why", ""), append(slices.Clone(args), "--why", " "), append(slices.Clone(args), "--id", ""), append([]string{""}, args[1:]...))
		if op.flag != "" {
			requestRefuses(t, append(slices.Clone(args), "--"+op.flag, ""))
		}
	}
}

// The command is the first word, before any flag, and no other word is passed over: one that is left closes nothing.
func TestBotRequestArguments(t *testing.T) {
	t.Parallel()
	sent := func(why string) map[string]any { return map[string]any{"id": 42.0, "why": why} }
	for _, op := range []string{"done", "drop"} {
		for _, c := range []struct {
			args []string
			body map[string]any // nil: exit 2, nothing sent
		}{
			{[]string{op, "--id", "42", "--why", "Checked"}, sent("Checked")},
			{[]string{op, "--why=Checked", "--id=42"}, sent("Checked")},
			{[]string{op, "--id", "42", "--why", "not done"}, sent("not done")},
			{[]string{op, "--id", "42", "--why", op}, sent(op)},
			{[]string{op, "--id", "42", "--why", "-"}, sent("From stdin")},
			{[]string{op, "--id", "1", "--id", "42", "--why", "First", "--why", "Last"}, sent("Last")},
			// the command: missing, last, in the middle, twice, unknown, empty
			{[]string{}, nil},
			{[]string{"--id", "42", "--why", "Checked"}, nil},
			{[]string{"--id", "42", "--why", "Checked", op}, nil},
			{[]string{"--id", "42", op, "--why", "Checked"}, nil},
			{[]string{"--id", "42", "--why", "not", op}, nil},
			{[]string{"--", op, "--id", "42", "--why", "Checked"}, nil},
			{[]string{op, op, "--id", "42", "--why", "Checked"}, nil},
			{[]string{op, "--id", "42", "--why", "Checked", op}, nil},
			{[]string{"close", "--id", "42", "--why", "Checked"}, nil},
			{[]string{"", "--id", "42", "--why", "Checked"}, nil},
			{[]string{"", op, "--id", "42", "--why", "Checked"}, nil},
			// ids and reasons
			{[]string{op, "--why", "Checked"}, nil},
			{[]string{op, "--id", "", "--why", "Checked"}, nil},
			{[]string{op, "--id", "0", "--why", "Checked"}, nil},
			{[]string{op, "--id=-1", "--why", "Checked"}, nil},
			{[]string{op, "--id", "42x", "--why", "Checked"}, nil},
			{[]string{op, "--id", "42", "--id", "", "--why", "Checked"}, nil},
			{[]string{op, "--id", "42"}, nil},
			{[]string{op, "--id", "42", "--why"}, nil},
			{[]string{op, "--id", "42", "--why="}, nil},
			{[]string{op, "--id", "42", "--why", " "}, nil},
			{[]string{op, "--turn", "x", "--id", "42", "--why", "Checked"}, nil},
			{[]string{op, "--nosuch", "x", "--id", "42", "--why", "Checked"}, nil},
		} {
			if c.body == nil {
				requestRefuses(t, c.args)
				continue
			}
			c.body["op"] = op
			requestSends(t, c.body, c.args...)
		}
	}
}

// No command passes over a word that is not in its flags, wherever it stands.
func TestBotRequestRefusesStrayWords(t *testing.T) {
	t.Parallel()
	for name, op := range requestOps {
		flags := []string{"--id", "42", "--why", "Checked"}
		if op.flag != "" {
			flags = append([]string{"--" + op.flag, "57"}, flags...)
		}
		requestRefuses(t, append(slices.Clone(flags), name))
		for _, stray := range []string{"x", "", "-", "42", "done", name} {
			requestRefuses(t, append([]string{stray, name}, flags...), append([]string{name, stray}, flags...),
				slices.Concat([]string{name}, flags[:2], []string{stray}, flags[2:]), slices.Concat([]string{name}, flags, []string{stray}),
				slices.Concat([]string{name}, flags, []string{"--", stray}))
		}
	}
}
