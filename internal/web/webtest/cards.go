package webtest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// WaitingCard is one request seeded in a bot's chat for TestBotChatWaitingCardsBrowser: which kind,
// with little to read or more than fits its box, and what the browser is to do with it.
type WaitingCard struct {
	Kind   string   `json:"kind"` // run, dependent_run, workflow_change, bot_change, token, schedule or signoff
	Size   string   `json:"size"` // short or long
	ID     string   `json:"id"`
	Decide string   `json:"decide"` // approve or reject
	Says   []string `json:"says"`   // words the card shows before any tap
	Risk   string   `json:"risk"`   // a warning it shows, "" for none
}

// WaitingCards files requests as agents do and shows them in bots' chats. Every name in it is invented.
type WaitingCards struct {
	Handler   http.Handler
	DB        dbtest.DB
	AccountID int64
	BaseURL   string
	HostKey   string
	n         int
}

func (s *WaitingCards) post(t *testing.T, h http.Handler, path string, body any, headers map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := Call(t, h, http.MethodPost, path, string(raw), headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == "" {
		t.Fatalf("POST %s: no id: %v %s", path, err, rec.Body)
	}
	return out.ID
}

func (s *WaitingCards) Propose(t *testing.T, body map[string]any) string {
	t.Helper()
	return s.post(t, Anon(s.Handler), "/api/workflow-proposals", body, HostJSON(s.HostKey))
}

func (s *WaitingCards) Bot(t *testing.T, slug, role string) bot.Bot {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"slug": slug, "name": slug, "role": role, "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"})
	rec := Call(t, s.Handler, http.MethodPost, "/api/bots", string(raw), SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot %s = %d %s", slug, rec.Code, rec.Body)
	}
	var b bot.Bot
	Decode(t, rec.Body.Bytes(), &b)
	return b
}

func (s *WaitingCards) state(name, instructions string) map[string]any {
	return map[string]any{"name": name, "description": "Waters the example garden", "definition": map[string]any{
		"trigger": "task", "host": "host-1", "project": map[string]any{"mode": "fixed", "directory": "/w/garden"},
		"orchestrator": map[string]any{"provider": "claude", "model": "claude-opus-5-5", "instructions": instructions},
		"steps":        []any{map[string]any{"id": "signoff", "title": "Human sign-off", "kind": "signoff", "instructions": "Review and sign off."}},
	}}
}

func (s *WaitingCards) Workflow(t *testing.T, name string) string {
	t.Helper()
	return s.post(t, s.Handler, "/api/workflows", s.state(name, "Water the beds."), SameOriginFetch)
}

func (s *WaitingCards) ScanID(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var id string
	if err := s.DB.Owner.QueryRow(t.Context(), sql, args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// longText is more than any card's box holds, with last at its end.
func longText(last string) string {
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "Bed %d: check the soil, then water it if the top is dry.\n", i+1)
	}
	return b.String() + last
}

// card files one request of kind and returns it, not yet in any chat.
func (s *WaitingCards) Card(t *testing.T, kind, size, decide string) WaitingCard {
	t.Helper()
	s.n++
	tag := fmt.Sprintf("%s %s %d", strings.ReplaceAll(kind, "_", " "), size, s.n)
	c := WaitingCard{Kind: kind, Size: size, Decide: decide}
	last := fmt.Sprintf("LAST-LINE-%d", s.n)
	text := "Water bed " + last
	if size == "long" {
		text = longText(last)
	}
	c.Says = []string{last}
	switch kind {
	case "run", "dependent_run":
		wf := s.Workflow(t, "Garden "+tag)
		body := map[string]any{"operation": "run", "workflowId": wf, "summary": "Water " + tag, "input": text, "host": "host-1"}
		c.Says = append(c.Says, "Water "+tag, "/w/garden", "host-1")
		if kind == "dependent_run" {
			body["dependsOn"] = []string{s.Propose(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "First " + tag, "input": "Dig", "host": "host-1"})}
			c.Says = append(c.Says, "after another run or request")
		}
		c.ID = s.Propose(t, body)
	case "workflow_change":
		wf := s.Workflow(t, "Garden "+tag)
		c.ID = s.Propose(t, map[string]any{"operation": "update", "workflowId": wf, "baseVersion": 1, "summary": "Change " + tag, "reason": "Asked for " + tag, "workflow": s.state("Garden "+tag, text)})
		c.Says = append(c.Says, "Change "+tag, "Asked for "+tag)
	case "bot_change":
		slug := fmt.Sprintf("gardener-%d", s.n)
		s.Bot(t, slug, "Waters the beds.")
		c.ID = s.Propose(t, map[string]any{"operation": "bot_update", "botSlug": slug, "summary": "Change " + tag, "reason": "Asked for " + tag,
			"bot": map[string]any{"name": slug, "role": "Waters the beds.\n" + text, "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}})
		c.Says = append(c.Says, "Change "+tag, "Asked for "+tag)
	case "token":
		scope, scopeValue, actions := "all", "", []string{"approve"}
		var ids []string
		c.Says = []string{"Approve " + tag, "Every run in your account"}
		c.Risk = "Wide scope"
		if size == "long" {
			names := []string{"Seeds " + tag, "Hedges " + tag, "Pond " + tag, "Compost " + tag, "Paths " + tag, "Greenhouse " + tag, "Tools " + tag, "Orchard " + last}
			scope, actions, c.Risk = "workflows", []string{"approve", "deny", "input", "launch"}, ""
			for _, n := range names {
				ids = append(ids, s.Workflow(t, n))
			}
			c.Says = append([]string{"Approve " + tag}, names...)
		}
		c.ID = s.ScanID(t, `INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
				requested_workflow_ids, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
			VALUES ($1, 'host-1', 'ag-1', $2, $3, $4, coalesce($5::text[]::uuid[], '{}'), $6, 3600, $7, now() + interval '1 hour', now()) RETURNING id::text`,
			s.AccountID, "Approve "+tag, scope, scopeValue, ids, actions, "claim-"+tag)
	case "schedule":
		wf := s.Workflow(t, "Garden "+tag)
		body, err := json.Marshal(map[string]string{"workflowId": wf, "name": "Garden " + tag, "input": text, "cron": "0 8 * * *", "timezone": "UTC"})
		if err != nil {
			t.Fatal(err)
		}
		code, status, id := CreateSchedule(t, Anon(s.Handler), HostJSON(s.HostKey), string(body))
		if code != 201 {
			t.Fatalf("schedule: %d %s", code, status)
		}
		c.ID = id
		c.Says = append(c.Says, "daily at 08:00 (UTC)", "No end date")
	case "signoff":
		c.ID = s.signoffRun(t, "Garden "+tag, "Release "+tag, text)
		c.Says = append(c.Says, "Release "+tag, "Human sign-off")
	default:
		t.Fatalf("no such kind %q", kind)
	}
	return c
}

func (s *WaitingCards) signoffRun(t *testing.T, name, title, note string) string {
	t.Helper()
	wf := s.Workflow(t, name)
	id := s.ScanID(t, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, note, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', $3, $4, 'Water', 0, 'waiting', $5, now(), now()) RETURNING id::text`, s.AccountID, wf, fmt.Sprintf("ag-garden-%d", s.n), title, note)
	Exec(t, s.DB, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at) VALUES ($1, $2::uuid, 'ask', 0, $3, now())`, s.AccountID, id, note)
	return id
}

// Signoff seeds a distinct waiting ask for each decision, including a parked V2 run.
func (s *WaitingCards) Signoff(t *testing.T, kind string) WaitingCard {
	t.Helper()
	s.n++
	id := s.signoffRun(t, fmt.Sprintf("Garden guide, edition %d", s.n), "Publish the garden guide",
		"Publish the updated watering schedule for the community garden?")
	switch kind {
	case "ordinary":
	case "required":
		Exec(t, s.DB, `UPDATE workflow_versions v SET definition=jsonb_set(v.definition,'{steps,0,requireHumanSignoff}','true')
			FROM workflow_runs r WHERE r.id=$1 AND v.workflow_id=r.workflow_id AND v.version=r.version`, id)
	case "parked":
		Exec(t, s.DB, `UPDATE workflow_runs SET runtime='container', status='parked_signoff' WHERE id=$1`, id)
	default:
		t.Fatalf("unknown sign-off kind %q", kind)
	}
	return WaitingCard{Kind: "signoff", ID: id}
}

// QuestionChoices are the answers Question offers unless told otherwise, with the marks a page must escape.
var QuestionChoices = []map[string]string{
	{"key": "A", "text": `Prune the "old" <b>roses</b> & plant 'two' &amp; more`},
	{"key": "B", "text": "Leave the roses until spring"},
	{"key": "C", "text": "Ask the gardener first"},
}

// Question starts a run at a build step before a required sign-off and a last step, and has its agent ask with move, whose
// fields go over a security question with QuestionChoices. A nil field takes one away.
func (s *WaitingCards) Question(t *testing.T, move map[string]any) WaitingCard {
	t.Helper()
	s.n++
	state := s.state(fmt.Sprintf("Garden plan, edition %d", s.n), "Plan the beds.")
	state["definition"].(map[string]any)["steps"] = []any{
		map[string]any{"id": "build", "title": "Plan the beds", "kind": "step", "instructions": "Plan them."},
		map[string]any{"id": "signoff", "title": "Human sign-off", "kind": "signoff", "requireHumanSignoff": true, "instructions": "Review and sign off."},
		map[string]any{"id": "plant", "title": "Plant the beds", "kind": "step", "instructions": "Plant them."},
	}
	wf := s.post(t, s.Handler, "/api/workflows", state, SameOriginFetch)
	id := s.ScanID(t, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, workspace_id, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', $3, $4, 'Plan the rose beds', 'Plan', 0, 'running', now(), now()) RETURNING id::text`,
		s.AccountID, wf, fmt.Sprintf("ag-plan-%d", s.n), fmt.Sprintf("ws-plan-%d", s.n))
	s.Ask(t, id, move)
	return WaitingCard{Kind: "question", ID: id}
}

// Ask has the agent of run ask as Question says, once more if it had asked before.
func (s *WaitingCards) Ask(t *testing.T, run string, move map[string]any) {
	t.Helper()
	Exec(t, s.DB, `UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run)
	m := map[string]any{"move": "ask", "note": "Which way for the rose beds?", "blockedBy": "security", "choices": QuestionChoices}
	for k, v := range move {
		if m[k] = v; v == nil {
			delete(m, k)
		}
	}
	if code, msg := MoveAny(t, s.Handler, s.HostKey, run, m); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
}

// show puts cards in b's chat, one message each, the last the newest.
func (s *WaitingCards) Show(t *testing.T, b bot.Bot, cards []WaitingCard) {
	t.Helper()
	for i, c := range cards {
		tool, field, path := "show_proposal", "approvalURL", "/workflow-proposals/"
		switch c.Kind {
		case "token":
			tool, field, path = "show_agent_token", "agentTokenURL", "/agent-tokens#token-"
		case "schedule":
			tool, field, path = "show_schedule", "scheduleURL", "/schedules/"
		case "signoff":
			tool, field, path = "show_signoff", "signoffURL", "/workflow-runs/"
		case "question":
			tool, field, path = "show_signoff", "signoffURL", "/workflow-runs/"
		}
		shown := map[string]any{"id": c.ID, field: s.BaseURL + path + c.ID}
		if c.Kind == "question" { // the card stays with the ask it was shown for
			shown["kind"] = "question"
			shown["askEventId"] = Value[int64](t, s.DB, `SELECT max(id) FROM workflow_run_events WHERE run_id = $1::uuid AND kind = 'ask'`, c.ID)
		}
		result, _ := json.Marshal(shown)
		if _, err := s.DB.Owner.Exec(t.Context(), `WITH m AS (
				INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
				VALUES ($1, $2, $3, 'bot', 'bot', 'seed', $4, now() - $5 * interval '1 minute') RETURNING *
			)
			INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
			SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', $6, $7::jsonb FROM m`,
			s.AccountID, b.ID, b.DefaultThreadID, "This waits on you: "+strings.ReplaceAll(c.Kind, "_", " ")+".", len(cards)-i, tool, string(result)); err != nil {
			t.Fatal(err)
		}
	}
}

// decided is what the database says became of a card's request.
func (s *WaitingCards) Decided(t *testing.T, c WaitingCard) string {
	t.Helper()
	switch c.Kind {
	case "token":
		return s.ScanID(t, `SELECT status FROM agent_approval_tokens WHERE id = $1`, c.ID)
	case "schedule":
		return s.ScanID(t, `SELECT coalesce((SELECT status FROM workflow_schedules WHERE id = $1),'deleted')`, c.ID)
	case "signoff", "question":
		return s.ScanID(t, `SELECT string_agg(kind, ',' ORDER BY id) FROM workflow_run_events WHERE run_id = $1::uuid`, c.ID)
	}
	return s.ScanID(t, `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, c.ID)
}

func (s *WaitingCards) SQL(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out *string
	if err := s.DB.Owner.QueryRow(t.Context(), query, args...).Scan(&out); err != nil {
		t.Fatal(err)
	}
	if out == nil {
		return ""
	}
	return *out
}

func (s *WaitingCards) BotGroup(t *testing.T) [2]string {
	t.Helper()
	var ids [2]string
	for i := range ids {
		s.n++
		slug := fmt.Sprintf("grouped-%d", s.n)
		s.Bot(t, slug, "Waters the beds.")
		ids[i] = s.ChangeRole(t, slug)
	}
	return ids
}

// scheduleOf files a schedule as a host does, so it waits for the owner and no one ever approved it.
func (s *WaitingCards) ScheduleOf(t *testing.T) string {
	t.Helper()
	s.n++
	wf := s.Workflow(t, fmt.Sprintf("Scheduled garden %d", s.n))
	code, status, id := CreateSchedule(t, Anon(s.Handler), HostJSON(s.HostKey), `{"workflowId":"`+wf+`","name":"Morning watering","input":"Water the beds.","every":"2h"}`)
	if code != http.StatusCreated || status != "pending_approval" {
		t.Fatalf("create schedule = %d %s", code, status)
	}
	return id
}

// modelScheduleOf is an approved schedule for which a host asks another model.
func (s *WaitingCards) ModelScheduleOf(t *testing.T) string {
	t.Helper()
	id := s.ScheduleOf(t)
	if rec := Call(t, s.Handler, http.MethodPost, "/api/workflow-schedules/"+id+"/approve", `{"version":"`+ShownVersion(t, s.Handler, id, "approve")+`"}`, SameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("approve schedule = %d %s", rec.Code, rec.Body)
	}
	if rec := Call(t, Anon(s.Handler), http.MethodPut, "/api/workflow-schedules/"+id, `{"provider":"claude","model":"claude-opus-5-5"}`, HostJSON(s.HostKey)); rec.Code != http.StatusNoContent {
		t.Fatalf("ask another model = %d %s", rec.Code, rec.Body)
	}
	if s.SQL(t, `SELECT pending_model::text FROM workflow_schedules WHERE id = $1`, id) == "" {
		t.Fatal("no model waits")
	}
	return id
}

func (s *WaitingCards) ChangeRole(t *testing.T, slug string) string {
	t.Helper()
	return s.Propose(t, RoleChange(slug))
}

// RoleChange is the proposal ChangeRole files: those of several bots are one group.
func RoleChange(slug string) map[string]any {
	return map[string]any{"operation": "bot_update", "botSlug": slug, "summary": "Rename the role", "reason": "Asked for it",
		"bot": map[string]any{"name": slug, "role": "Waters the hedges.", "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}}
}

func (s *WaitingCards) CheckGroupUndo(t *testing.T, ids [2]string) {
	t.Helper()
	for i, want := range []string{"applied:Waters the hedges.", "undone:Waters the beds."} {
		if got := s.SQL(t, `SELECT p.status||':'||b.role FROM workflow_proposals p JOIN bots b ON p.bot_id=b.id WHERE p.id=$1`, ids[i]); got != want {
			t.Errorf("member %d: %q, want %q", i, got, want)
		}
	}
	if s.SQL(t, `SELECT count(*)::text FROM audit WHERE request_id=ANY($1) AND (data->>'decision'='approved' OR action='request.undone') AND client->>'via'='bots_chat' AND client->>'session_id' IS NOT NULL`, ids[:]) != "3" {
		t.Fatal("expected both approvals and one undo from Bots chat")
	}
}

func InsertToolCall(t *testing.T, d dbtest.DB, host, agentID string, seq int, item any) {
	t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen) VALUES ($1, now()) ON CONFLICT DO NOTHING`, host); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ($1, $2, 'e1', now()) ON CONFLICT DO NOTHING`, host, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item) VALUES ($1, $2, $3, $3, $4::jsonb)`,
		host, agentID, seq, string(b)); err != nil {
		t.Fatal(err)
	}
}

func CreateSchedule(t *testing.T, h http.Handler, header map[string]string, body string) (int, string, string) {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/workflow-schedules", body, header)
	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusCreated {
		return rec.Code, rec.Body.String(), ""
	}
	return rec.Code, out.Status, out.ID
}

// ShownVersion is the version the page of schedule id gives its action button, or "" with none.
func ShownVersion(t *testing.T, h http.Handler, id, action string) string {
	t.Helper()
	page := Call(t, h, http.MethodGet, "/schedules/"+id, "", nil).Body.String()
	button := regexp.MustCompile(`<button[^>]* data-ws-action="` + action + `" data-schedule="` + id + `"[^>]*>`).FindString(page)
	if button == "" {
		t.Fatalf("the page of schedule %s has no %s button", id, action)
	}
	if m := regexp.MustCompile(` data-version="([0-9]+)"`).FindStringSubmatch(button); m != nil {
		return m[1]
	}
	return ""
}

// NewWaitingCards is a server a browser can open, with host-1 enrolled and reporting.
func NewWaitingCards(t *testing.T, app func(string) http.Handler) *WaitingCards {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h := app(baseURL)
	fixture := serverOf(t, h)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)
	hostKey := KeyOf(t, h, "host-1")
	report := WorkflowReport()
	if ack := OpenStream(t, h, "host-1").Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	return &WaitingCards{Handler: h, DB: fixture.DB, AccountID: fixture.Account.ID, BaseURL: baseURL, HostKey: hostKey}
}
