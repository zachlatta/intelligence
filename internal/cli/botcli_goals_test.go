package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A pause in a turn sends what the goal waits for as it is, and says when the bot that gave the goal was woken, and how not to.
func TestBotCLIGoalPauseWaitsFor(t *testing.T) {
	t.Parallel()
	const goal, run = "0123abcd", "run:7c2e5b1f-0000-4000-8000-000000000001"
	for name, c := range map[string]struct {
		args         []string
		status       int
		answer       string
		body         string // sent; "" for no call
		code         int
		says, saysNo string
	}{
		"quiet": {[]string{goal, "--waits-for", run, "--reason", "Tests"}, 200, `{"status":"paused"}`,
			`{"id":"0123abcd","op":"pause","reason":"Tests","waitsFor":"` + run + `"}`, 0, resumesNothingNote, "was woken"},
		"woken without it": {[]string{goal, "--reason", "Waiting"}, 200, `{"status":"paused","giverWoken":true}`,
			`{"id":"0123abcd","op":"pause","reason":"Waiting"}`, 0, giverWokenNote, giverAskedNote},
		"woken for its reason": {[]string{goal, "--waits-for", run, "--reason", "Stuck"}, 200, `{"status":"paused","giverWoken":true}`,
			`{"id":"0123abcd","op":"pause","reason":"Stuck","waitsFor":"` + run + `"}`, 0, giverAskedNote, giverWokenNote},
		"no giver, or an older server": {[]string{goal}, 200, `{"status":"paused"}`, `{"id":"0123abcd","op":"pause"}`, 0, "", "woken"},
		"refused": {[]string{goal, "--waits-for", run}, 409, `{"message":"run x finished already"}`,
			`{"id":"0123abcd","op":"pause","waitsFor":"` + run + `"}`, 1, "finished already", "woken"},
		"empty":        {[]string{goal, "--waits-for", ""}, 200, `{}`, "", 2, "--waits-for is run:<id>", ""},
		"with a --bot": {[]string{goal, "--bot", "chief", "--waits-for", run}, 200, `{}`, "", 2, "in its turn", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var sent string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				sent = r.URL.Path + " " + string(b)
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.answer))
			}))
			defer srv.Close()
			_, base, _ := botCLIServer(t)
			getenv := func(k string) string {
				if k == "HOST_SERVER" {
					return srv.URL
				}
				return base(k)
			}
			var out, errOut bytes.Buffer
			code := BotCLI(context.Background(), append([]string{"goal", "pause", "--turn", testTurn}, c.args...), getenv, strings.NewReader(""), &out, &errOut, srv.Client())
			want := ""
			if c.body != "" {
				want = "/api/bot-turns/" + testTurn + "/goals " + c.body
			}
			if sent != want {
				t.Errorf("sent %q, want %q", sent, want)
			}
			if code != c.code || !strings.Contains(errOut.String(), c.says) || c.saysNo != "" && strings.Contains(errOut.String(), c.saysNo) {
				t.Errorf("exit %d (want %d), said %q", code, c.code, errOut.String())
			}
		})
	}
	var out, errOut bytes.Buffer
	_, getenv, srv := botCLIServer(t)
	if code := BotCLI(context.Background(), []string{"goal", "resume", "--turn", testTurn, goal, "--waits-for", run}, getenv, strings.NewReader(""), &out, &errOut, srv.Client()); code != 2 {
		t.Errorf("resume with --waits-for = %d", code)
	}
}
