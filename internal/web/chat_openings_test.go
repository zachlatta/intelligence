package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
)

const openingsPath = "/api/bot-chat-openings"

// What a browser reports of a chat's opening is stored as it is, clamped, and its account alone
// reads it, also through the view.
func TestBotChatOpeningIsStored(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	for _, body := range []string{
		`{"opened":"switch","source":"saved","outcome":"ready","shownMs":31.5,"readyMs":420}`,
		`{"opened":"switch","source":"stream","outcome":"left","endedMs":2500}`,
		`{"opened":"switch","source":"stream","outcome":"failed","endedMs":99999999}`,
		`{"opened":"load","source":"saved","outcome":"hidden","shownMs":300,"endedMs":900}`,
	} {
		if res := call(t, h, http.MethodPost, openingsPath, body, sameOriginFetch); res.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", body, res.Code, res.Body)
		}
	}
	res := call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT opened, source, outcome, shown_ms, ready_ms, ended_ms FROM bot_chat_openings ORDER BY id"}`, sameOriginFetch)
	want := `[["switch","saved","ready",31.5,420,null],["switch","stream","left",null,null,2500],["switch","stream","failed",null,null,600000],["load","saved","hidden",300,null,900]]`
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), want) {
		t.Errorf("stored %d %s, want %s", res.Code, res.Body, want)
	}
	// those that never showed count with the time waited
	view := `{"query":"SELECT opened, source, openings, never_shown, shown_p50_ms, round(shown_p95_ms), never_ready, ready_p50_ms FROM bot_chat_opening_times ORDER BY opened, source"}`
	res = call(t, h, http.MethodPost, "/api/sql", view, sameOriginFetch)
	want = `[["load","saved",1,0,300,300,1,900],["switch","saved",1,0,31.5,32,0,420],["switch","stream",2,2,301250,570125,2,301250]]`
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), want) {
		t.Errorf("the view has %d %s, want %s", res.Code, res.Body, want)
	}
	// README's own query
	res = call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT opened, source, count(*), percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS p50, percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS p95 FROM bot_chat_openings WHERE at > now() - interval '24 hours' GROUP BY opened, source"}`, sameOriginFetch)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `["switch","saved",1,31.5,31.5]`) {
		t.Errorf("README's query: %d %s", res.Code, res.Body)
	}
	other := sessionFor(t, h.store, extraAccountFor(t, h, "other"))
	for _, relation := range []string{"bot_chat_openings", "bot_chat_opening_times"} {
		res = call(t, h, http.MethodPost, "/api/sql", `{"query":"SELECT count(*) FROM `+relation+`"}`, sameOriginFetch, other)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `[[0]]`) {
			t.Errorf("another account read the first's %s: %d %s", relation, res.Code, res.Body)
		}
	}
	if err := db.CheckContract(t.Context(), h.d.Owner, h.d.Readonly); err != nil {
		t.Error(err)
	}
}

// Only the known words and times are taken: nothing else has a field, and no word can be another.
func TestBotChatOpeningRefuses(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	good := `{"opened":"switch","source":"saved","outcome":"ready","shownMs":31.5,"readyMs":420}`
	for _, tc := range []struct {
		name   string
		h      http.Handler
		body   string
		header map[string]string
		want   int
	}{
		{"signed out", anon(h), good, sameOriginFetch, http.StatusUnauthorized},
		{"cross-site", h, good, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"other opened", h, strings.Replace(good, `"switch"`, `"example-bot"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"other source", h, strings.Replace(good, `"saved"`, `"Some words of a chat"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"other outcome", h, strings.Replace(good, `"ready"`, `"/bots/example"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"no outcome", h, strings.Replace(good, `"outcome":"ready",`, ``, 1), sameOriginFetch, http.StatusBadRequest},
		{"a bot", h, strings.Replace(good, `{`, `{"bot":"example",`, 1), sameOriginFetch, http.StatusBadRequest},
		{"negative", h, strings.Replace(good, `31.5`, `-1`, 1), sameOriginFetch, http.StatusBadRequest},
		{"words for a time", h, strings.Replace(good, `31.5`, `"words"`, 1), sameOriginFetch, http.StatusBadRequest},
		{"ready, never shown", h, strings.Replace(good, `"shownMs":31.5,`, ``, 1), sameOriginFetch, http.StatusBadRequest},
		{"ready, with no time", h, strings.Replace(good, `,"readyMs":420`, ``, 1), sameOriginFetch, http.StatusBadRequest},
		{"ready, and ended", h, strings.Replace(good, `}`, `,"endedMs":1}`, 1), sameOriginFetch, http.StatusBadRequest},
		{"left, with no time", h, `{"opened":"switch","source":"stream","outcome":"left"}`, sameOriginFetch, http.StatusBadRequest},
		{"left, and ready", h, strings.Replace(good, `"outcome":"ready"`, `"outcome":"left","endedMs":1`, 1), sameOriginFetch, http.StatusBadRequest},
	} {
		if res := call(t, tc.h, http.MethodPost, openingsPath, tc.body, tc.header); res.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, res.Code, res.Body, tc.want)
		}
	}
	var n int
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM bot_chat_openings`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d openings stored, %v", n, err)
	}
}

// The table has no column that could hold anything of a chat: its text columns take only the fixed words.
func TestBotChatOpeningsHoldOnlyWordsAndTimes(t *testing.T) {
	t.Parallel()
	h, _ := timedServer(t)
	var columns string
	if err := h.d.Owner.QueryRow(t.Context(), `SELECT string_agg(column_name || ' ' || data_type, ', ' ORDER BY ordinal_position)
		FROM information_schema.columns WHERE table_name = 'bot_chat_openings'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if want := "id bigint, at timestamp with time zone, account_id bigint, opened text, source text, outcome text, shown_ms double precision, ready_ms double precision, ended_ms double precision, client text"; columns != want {
		t.Errorf("columns are %s, want %s", columns, want)
	}
	for _, column := range []string{"opened", "source", "outcome"} {
		values := map[string]string{"opened": "'load'", "source": "'stream'", "outcome": "'left'"}
		values[column] = "'Some words of a chat'"
		if _, err := h.d.Owner.Exec(t.Context(), `INSERT INTO bot_chat_openings (at, account_id, opened, source, outcome, ended_ms)
			VALUES (now(), $1, `+values["opened"]+`, `+values["source"]+`, `+values["outcome"]+`, 1)`, h.acct.ID); err == nil {
			t.Errorf("%s took other words", column)
		}
	}
}
