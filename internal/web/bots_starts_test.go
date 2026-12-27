package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// TestBotStreamSendsTurnsThatCouldNotStart: the chat hears of each turn whose start failed, why,
// and whether it is being retried; the retry route puts one given up on back in the queue.
func TestBotStreamSendsTurnsThatCouldNotStart(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()

	_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	if first := log.of("starts"); len(first) != 1 || len(decodeFrame[botStreamStarts](t, first[0]).Starts) != 0 {
		t.Fatalf("starts at first = %+v", first)
	}
	change := func(sql string) botStreamStart {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, chief.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(chief.ID)); err != nil {
			t.Fatal(err)
		}
		got := decodeFrame[botStreamStarts](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "starts" })).Starts
		if len(got) != 1 {
			t.Fatalf("starts = %+v", got)
		}
		return got[0]
	}
	s := change(`UPDATE bot_turns SET start_failures = 1, start_retry_at = now() + interval '1 minute',
		error = 'could not start: No eligible model in main on host-1' WHERE bot_id = $1 AND status = 'queued'`)
	if !s.Retrying || s.RetryAt == nil || s.CanRetry || s.Reason != "no model was available" || !strings.Contains(s.Detail, "No eligible model") {
		t.Fatalf("waiting = %+v", s)
	}
	retry := "/api/bots/chief/turns/" + s.TurnID + "/retry"
	if w := call(t, h, http.MethodPost, retry, `{}`, sameOriginFetch); w.Code != http.StatusConflict {
		t.Fatalf("retry of a waiting turn: %d %s", w.Code, w.Body)
	}
	s = change(`UPDATE bot_turns SET status = 'failed', outcome = 'failed', finished_at = now(), start_failed = true, start_uncertain = true,
		start_retry_at = NULL, error = 'could not start: expired with no result from the host' WHERE bot_id = $1 AND start_failures = 1`)
	if s.Retrying || !s.CanRetry || !s.Uncertain || s.Reason != "its computer did not answer in time" {
		t.Fatalf("given up = %+v", s)
	}
	w := call(t, h, http.MethodPost, retry, `{}`, sameOriginFetch)
	var turn bot.Turn
	if err := json.Unmarshal(w.Body.Bytes(), &turn); err != nil || w.Code != http.StatusOK || turn.ID != s.TurnID || turn.Status != bot.TurnQueued {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	got := decodeFrame[botStreamStarts](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "starts" })).Starts
	if len(got) != 1 || !got[0].Retrying || got[0].RetryAt != nil || got[0].Reason != s.Reason {
		t.Fatalf("after the retry = %+v", got)
	}
}

func TestBotStartReasons(t *testing.T) {
	t.Parallel()
	for detail, want := range map[string]string{
		"could not start: No eligible model in main":                                                                                                                "no model was available",
		"could not start: expired before the host was connected to receive it":                                                                                      "its computer did not answer in time",
		"could not start: the bot's host h1 is not an enrolled host of this account":                                                                                "it is set up to run somewhere that is not available",
		"could not start: bot agent: agent env X would carry a credential":                                                                                          "its computer could not start the agent",
		"could not start: no connected host of this account can run the bot's turn":                                                                                 "no computer was connected to run it",
		"could not start: no always-on connected host can run the bot's model claude/m: choose another model for the bot, or connect a host that has it":            "no always-on connected computer can run its model",
		`could not start: no always-on connected host can run the bot's model group "Main": No eligible model in main on always-on-b: Quota reserve.`:               "no always-on connected computer can run its model group",
		`could not start: no always-on connected host can run the bot's model group "Main" or its fixed model claude/m: No eligible model in main`:                  "no always-on connected computer can run its model group",
		"could not start: no connected host of this account can run the bot's turn: its computer h1 is not allowed to run bot turns (allow it on the account page)": "no computer that may run bots could take it",
		"": "it could not start", // nothing is known: no computer is blamed
	} {
		if got := botStartReason(detail); got != want {
			t.Errorf("botStartReason(%q) = %q, want %q", detail, got, want)
		}
	}
}

// TestBotChatSaysNoHostCanRunTheModel: the chat's reason for a turn the launcher refuses, as the
// launcher words it, says that no always-on computer can run the bot's model or model group.
func TestBotChatSaysNoHostCanRunTheModel(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ spec, want string }{
		"model":       {`"provider":"claude","model":"no-such-model"`, "no always-on connected computer can run its model"},
		"model group": {`"modelGroup":"Main"`, "no always-on connected computer can run its model group"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			sendReport(t, h, wfReport())
			allowBotTurns(t, d, "host-1")
			if _, err := d.Owner.Exec(t.Context(), `INSERT INTO model_groups (account_id, name, token) SELECT account_id, 'Main', 'main_model' FROM host_keys WHERE host = 'host-1'`); err != nil {
				t.Fatal(err)
			}
			if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief",`+c.spec+`}`, sameOriginFetch); rec.Code != http.StatusCreated {
				t.Fatalf("create %d %s", rec.Code, rec.Body)
			}
			rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Hello?"}`, sameOriginFetch)
			var m bot.Message
			decodeBotBody(t, rec.Body.Bytes(), &m)
			srv := h.(*testServer).srv
			if err := srv.botEngine.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			starts, err := readBotStarts(t.Context(), viewer{pool: d.Owner}, m.ThreadID)
			if err != nil || len(starts) != 1 || !starts[0].Retrying || starts[0].Reason != c.want {
				t.Fatalf("starts = %+v (%v), want one retrying because %s", starts, err, c.want)
			}
		})
	}
}
