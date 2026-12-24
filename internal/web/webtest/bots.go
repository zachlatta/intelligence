package webtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// triageSkill is chief's own skill: a SKILL.md in its skills directory.
var triageSkill = hostclient.BotSkillsDir + "/triage/SKILL.md"

// SeedBotPages makes the throwaway bots the bot page tests read: chief (primary, with a living
// page, a memory note, a skill, a routine with a gate-skipped and a fired slot, and a short chat),
// helper (paused) and gone (archived).
func SeedBotPages(t *testing.T, h http.Handler) bot.Bot {
	t.Helper()
	ts := serverOf(t, h)
	create := func(body string) bot.Bot {
		t.Helper()
		rec := Call(t, h, http.MethodPost, "/api/bots", body, SameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", body, rec.Code, rec.Body)
		}
		var b bot.Bot
		Decode(t, rec.Body.Bytes(), &b)
		return b
	}
	chief := create(`{"slug":"chief","name":"Chief","emoji":"🧭","role":"Keeps the week on track.","template":"chief-of-staff","primary":true,"ownerMain":false,
		"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`)
	create(`{"slug":"helper","name":"Helper","emoji":"🛠️","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini","runtime":"container"}`)
	create(`{"slug":"gone","name":"Gone bot","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini"}`)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/bots/helper", `{"status":"paused"}`},
		{http.MethodDelete, "/api/bots/gone", ``},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"pages/weekly-plan.md","content":"# Weekly plan\n\n- **Ship** the example launch\n- Review <script>alert(1)</script> notes\n"}`},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"memory/2026-12-20.md","content":"Example owner prefers short notes."}`},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"` + triageSkill + `","content":"# Triage\n\nSort the inbox by urgency."}`},
		{http.MethodPost, "/api/bots/chief/messages", `{"text":"What needs me **today**?"}`},
	} {
		if rec := Call(t, h, c.method, c.path, c.body, SameOriginFetch); rec.Code >= 300 {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	rec := Call(t, h, http.MethodPost, "/api/bots/chief/routines", `{"name":"Morning sweep","instructions":"Check the example queue.","cron":"0 7 * * *","tz":"UTC","gateCommand":"test -s queue.txt"}`, SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	var routine bot.Routine
	Decode(t, rec.Body.Bytes(), &routine)
	ctx := t.Context()
	if _, err := ts.DB.Owner.Exec(ctx, `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason, gate_summary, fired_by, at)
		VALUES ($1, $2, $3, 'scheduled', now() - interval '1 day', 'gate_skipped', '', 'Queue empty: nothing to do', 'scheduler', now() - interval '1 day'),
		       ($1, $2, $3, 'scheduled', now() - interval '2 days', 'gate_failed', 'gate timed out', '', 'scheduler', now() - interval '2 days')`,
		ts.Account.ID, chief.ID, routine.ID); err != nil {
		t.Fatal(err)
	}
	// the bot answers in its thread, as a turn's host would
	if _, err := ts.DB.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:x', 'Two things: the **example launch** review and a reply to the vendor.', now())`,
		ts.Account.ID, chief.ID, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	return chief
}

func SeedCardTestTargets(t *testing.T, h http.Handler, accountID int64) (proposalID, signoffRunID, scheduleID, tokenID string) {
	t.Helper()
	ts := serverOf(t, h)
	ctx := t.Context()
	var wfID string
	if err := ts.DB.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
		VALUES ($1, 'Factory Task', '', 1, now(), now()) RETURNING id::text`, accountID).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	def := `{"steps":[{"title":"Human sign-off","kind":"signoff"}]}`
	if _, err := ts.DB.Owner.Exec(ctx, `INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at)
		VALUES ($1, $2::uuid, 1, $3::jsonb, now())`, accountID, wfID, def); err != nil {
		t.Fatal(err)
	}
	if err := ts.DB.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, proposer, before_state, expires_at, created_at)
		SELECT $1, 'run', w.id, 'Ship docs update', 'Update README', 'bot',
		       jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		       now() + interval '1 day', now()
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $2::uuid RETURNING id::text`, accountID, wfID).Scan(&proposalID); err != nil {
		t.Fatal(err)
	}
	if err := ts.DB.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'Deploy release', 'Ship v1', 0, 'waiting', now(), now()) RETURNING id::text`, accountID, wfID).Scan(&signoffRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.DB.Owner.Exec(ctx, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
		VALUES ($1, $2::uuid, 'ask', 0, 'Ready to sign off?', now())`, accountID, signoffRunID); err != nil {
		t.Fatal(err)
	}
	if err := ts.DB.Owner.QueryRow(ctx, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, cron, timezone, status, created_by, updated_by, source, created_at, updated_at)
		VALUES ($1, $2::uuid, 'Morning sweep', 'Check queue', '0 8 * * *', 'UTC', 'pending_approval', 'host:host-1', 'host:host-1', 'host', now(), now()) RETURNING id::text`, accountID, wfID).Scan(&scheduleID); err != nil {
		t.Fatal(err)
	}
	if err := ts.DB.Owner.QueryRow(ctx, `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-1', 'Approve routine deploys', 'all', '', ARRAY['approve'], 3600, $2, now() + interval '1 hour', now())
		RETURNING id::text`, accountID, "claim-"+wfID).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	return proposalID, signoffRunID, scheduleID, tokenID
}

// FakeAssemblyAI is AssemblyAI's token endpoint: it checks the key and the request, and hands out tok.
func FakeAssemblyAI(t *testing.T, key, tok string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != key {
			http.Error(w, `{"error":"Invalid API key"}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Product    string `json:"product"`
			Expires    int    `json:"expires_in_seconds"`
			MaxSession int    `json:"max_session_duration_seconds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Product != "streaming" ||
			body.Expires < 1 || body.Expires > 600 || body.MaxSession < 60 || body.MaxSession > 10800 {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_in_seconds": body.Expires})
	}))
	t.Cleanup(s.Close)
	return s
}
