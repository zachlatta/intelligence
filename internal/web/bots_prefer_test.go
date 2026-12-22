package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestBotPrefersAModelWithAGroupAsBackup: a bot can be set, through its settings and through a
// proposal, to run its own model first with a model group as the backup. SQL reads the choice, the
// proposal's review shows it, the roster names the model rather than the group, and a reply from
// the backup says so in the chat's stream, and when it is loaded by scrolling back.
func TestBotPrefersAModelWithAGroupAsBackup(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	srv := serve(t, h)
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "sol", Thinking: []string{"high"}}, {ID: "terra"}}}})
	sendReport(t, h, rep)
	for _, s := range []string{
		`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('codex','one',now(),now())`,
		`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','codex','one',true,now())`,
		`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES('codex','one','7d',604800,30,now()+interval '1 day',now(),now())`,
	} {
		if _, err := d.Owner.Exec(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(map[string]any{"name": "Main", "members": []any{map[string]any{"provider": "codex", "model": "sol", "thinking": "high", "login": "one", "longWindow": "7d", "enabled": true}}})
	rec := call(t, h, http.MethodPost, "/api/model-groups", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("group %d %s", rec.Code, rec.Body)
	}
	var g workflow.ModelGroup
	decodeBotBody(t, rec.Body.Bytes(), &g)

	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"codex","model":"terra"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/chief", `{"preferModel":true}`, sameOriginFetch); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "backup") {
		t.Fatalf("a preference with no backup = %d %s", rec.Code, rec.Body)
	}
	set := func(body string) bot.Bot {
		t.Helper()
		rec := call(t, h, http.MethodPut, "/api/bots/chief", body, sameOriginFetch)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, rec.Code, rec.Body)
		}
		var b bot.Bot
		decodeBotBody(t, rec.Body.Bytes(), &b)
		return b
	}
	want := func(when string, prefer, bgPrefer bool, model string, isGroup bool) {
		t.Helper()
		code, res := sqlPost(t, h, q(`SELECT prefer_model, bg_prefer_model FROM bot_status WHERE slug = 'chief'`))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != prefer || res.Rows[0][1] != bgPrefer {
			t.Fatalf("%s: sql = %d %v", when, code, res.Rows)
		}
		if c := bootOf(t, h, "/bots").Roster.Bots[0]; c.Model != model || c.ModelIsGroup != isGroup {
			t.Fatalf("%s: roster = %q group %v", when, c.Model, c.ModelIsGroup)
		}
	}
	if b := set(`{"modelGroup":"Main","preferModel":true}`); !b.PreferModel || b.BGPreferModel || b.ModelGroupID != g.ID {
		t.Fatalf("bot = %+v", b)
	}
	want("set", true, false, "codex/terra", false)
	set(`{"modelGroup":""}`)
	want("group gone", false, false, "codex/terra", false)
	set(`{"modelGroup":"Main"}`)
	want("group first", false, false, "Main", true)

	// The same through a proposal, whose review names the change.
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals", `{"operation":"bot_update","botSlug":"chief","summary":"Own model first",
		"bot":{"preferModel":true,"bgModelGroup":"Main","bgPreferModel":true}}`, hostJSON(keyOf(t, h, "host-1")))
	if rec.Code/100 != 2 {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var p struct{ ID string }
	decodeBotBody(t, rec.Body.Bytes(), &p)
	page := call(t, h, http.MethodGet, "/workflow-proposals/"+p.ID, "", nil).Body.String()
	for _, s := range []string{"Use first", "Background use first", "the model group", "the fixed model, the group as its backup"} {
		if !strings.Contains(page, s) {
			t.Errorf("proposal review lacks %q", s)
		}
	}
	want("only proposed", false, false, "Main", true)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	want("approved", true, true, "codex/terra", false)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/undo", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("undo = %d %s", rec.Code, rec.Body)
	}
	want("undone", false, false, "Main", true)

	// Two replies, one from the backup: only that one says so.
	for _, s := range []string{
		`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, created_by, created_at, finished_at, status, host, provider, model, backup_for)
			SELECT b.account_id, b.id, th.id, th.id, 'message', 'test', now(), now(), 'succeeded', 'host-1', 'codex', x.model, x.backup_for
			FROM bots b JOIN bot_threads th ON th.bot_id = b.id AND th.is_default, (VALUES ('terra', ''), ('sol', 'codex/terra')) x(model, backup_for)`,
		`INSERT INTO bot_messages (account_id, bot_id, thread_id, turn_id, role, origin_class, author, body, created_at)
			SELECT account_id, bot_id, thread_id, id, 'bot', 'bot', 'chief', 'From ' || model, now() FROM bot_turns ORDER BY model DESC`,
	} {
		if _, err := d.Owner.Exec(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{"", "?before_event_id=9999999"} {
		_, r := openBotStream(t, srv, h.(*testServer).cookie, "/api/bots/chief/stream"+query, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		got := map[string][2]string{}
		for _, f := range log.of("message") {
			m := decodeFrame[botStreamMessage](t, f)
			got[m.Body] = [2]string{m.BackupModel, m.BackupFor}
		}
		if len(got) != 2 || got["From terra"] != [2]string{} || got["From sol"] != [2]string{"codex/sol", "codex/terra"} {
			t.Fatalf("stream%s: messages' backups = %v", query, got)
		}
	}
}
