package webtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const KnownFiler = "a2000000-0000-4000-8000-000000000002"

func SQLString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func Bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}
}

func TokenJSON(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json", workflow.AgentHeader: "agent-helper"}
}

func Keyed(headers map[string]string, idem string) map[string]string {
	out := maps.Clone(headers)
	out["Idempotency-Key"] = idem
	return out
}

func PostJSON(t *testing.T, h http.Handler, path, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	SignIn(h, req)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func AllowBotTurns(t *testing.T, d dbtest.DB, host string) {
	t.Helper()
	if tag, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET bot_turns_allowed = true WHERE name = $1", host); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("allow %s: %v %v", host, tag, err)
	}
}

func ScopedBotToken(t *testing.T, d dbtest.DB, account int64, scope, value string, actions ...string) string {
	t.Helper()
	var raw string
	if err := d.Owner.QueryRow(t.Context(), `SELECT 'iapt_' || replace(gen_random_uuid()::text, '-', '')`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(raw))
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at,
		 request_expires_at, scope, scope_value, workflow_ids, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash)
		VALUES ($1, 'approved', 'host-1', 'all', $2, 3600, gen_random_uuid()::text, now(), now() + interval '1 day', $4, $5,
		        CASE WHEN $4 = 'workflows' THEN ARRAY[gen_random_uuid()] ELSE '{}'::uuid[] END, $2, 3600,
		        now(), now() + interval '1 hour', now(), $3)`, account, actions, hex.EncodeToString(sum[:]), scope, value); err != nil {
		t.Fatal(err)
	}
	return raw
}

func BotToken(t *testing.T, d dbtest.DB, account int64, actions ...string) string {
	t.Helper()
	return ScopedBotToken(t, d, account, "all", "", actions...)
}

func ProposeBot(t *testing.T, h http.Handler, key, agentID string, body map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := Call(t, Anon(h), http.MethodPost, "/api/workflow-proposals", string(b),
		map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: agentID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose %v = %d %s", body, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	Decode(t, rec.Body.Bytes(), &out)
	return out.ID
}

type SQLAPIResp struct {
	Columns []any   `json:"columns"`
	Rows    [][]any `json:"rows"`
	Error   string  `json:"error"`
}

func RunSQLAPI(t *testing.T, h http.Handler, cookie *http.Cookie, query string) SQLAPIResp {
	t.Helper()
	body, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	var cookies []*http.Cookie
	if cookie != nil {
		cookies = []*http.Cookie{cookie}
	}
	rec := Call(t, h, http.MethodPost, "/api/sql", string(body), SameOriginFetch, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sql = %d: %s", rec.Code, rec.Body.String())
	}
	var resp SQLAPIResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode sql resp: %v", err)
	}
	if resp.Error != "" {
		t.Fatalf("sql error: %s", resp.Error)
	}
	return resp
}

func APIWorkflowDef(host string) workflow.Definition {
	return workflow.Definition{
		Host:       host,
		Trigger:    workflow.TriggerManual,
		APITrigger: true,
		Project:    workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{
			Provider:     "claude",
			Model:        "opus",
			Instructions: "Orchestrate the contract check.",
		},
		Steps: []workflow.Step{
			{ID: "check", Kind: workflow.KindStep, Title: "Check contract", Instructions: "Review {{input}}."},
			{ID: "approve", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask if needed."},
		},
	}
}

func IssueAPIKey(t *testing.T, h http.Handler, wfID, name string) (id, secret string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name})
	rec := Call(t, h, http.MethodPost, "/api/workflows/"+wfID+"/api-keys", string(body), SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflows/%s/api-keys = %d %s", wfID, rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var out struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ID == "" || !strings.HasPrefix(out.Key, "iwfk_") {
		t.Fatalf("unexpected key response: %s", rec.Body)
	}
	return out.ID, out.Key
}

func GrantBotSession(t *testing.T, h http.Handler, key, turnID, askBody string) string {
	t.Helper()
	rec := Call(t, Anon(h), http.MethodPost, "/api/bot-turns/"+turnID+"/agent-session", askBody, HostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request bot session = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	Decode(t, rec.Body.Bytes(), &asked)
	if rec := Call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, SameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve bot session = %d %s", rec.Code, rec.Body)
	}
	return asked.ID
}

func KnownApprover(t *testing.T, d dbtest.DB) {
	t.Helper()
	Exec(t, d, `UPDATE agent_approval_tokens SET requested_host = 'host-1', requested_agent_id = 'a1000000-0000-4000-8000-000000000001' WHERE bot_id IS NULL`)
}

func WithStartingOrchestrator(ps []hostclient.Provider) []hostclient.Provider {
	o := workflow.Starting.Orchestrator
	out := append([]hostclient.Provider(nil), ps...)
	for i, p := range out {
		if p.Name == o.Provider {
			out[i].Models = append(append([]hostclient.Model(nil), p.Models...), hostclient.Model{ID: o.Model})
			return out
		}
	}
	return append(out, hostclient.Provider{Name: o.Provider, Available: true, Models: []hostclient.Model{{ID: o.Model}}})
}

func BotMessageSearchSQL(query string) string {
	lit := "'" + strings.ReplaceAll(strings.ReplaceAll(query, "\x00", ""), "'", "''") + "'"
	return fmt.Sprintf("SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages(%s, 50)", lit)
}

func ProposalStatus(t *testing.T, d dbtest.DB, id string) (state string) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}
