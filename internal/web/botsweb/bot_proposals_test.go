package botsweb

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestBotProposalsLifecycleMCPAndHostAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	acct := ts.Account.ID
	hostKey := keyOf(t, h, "host-1")
	_, mcpTok := mintMCP(t, h)

	// Report a host catalog and usage login, then create a model group so bot_create and bot_update can target it.
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"high"}}}}})
	sendReport(t, h, rep)
	for _, s := range []string{
		`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude','one',now(),now())`,
		`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','claude','one',true,now())`,
		`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES('claude','one','7d',604800,30,now()+interval '1 day',now(),now())`,
		`INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1','claude','one',now(),now())`,
	} {
		if _, err := d.Owner.Exec(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	mgBody, _ := json.Marshal(map[string]any{
		"name":    "Frontier",
		"members": []any{map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high", "login": "one", "longWindow": "7d", "enabled": true}},
	})
	mgRec := call(t, h, http.MethodPost, "/api/model-groups", string(mgBody), sameOriginFetch)
	if mgRec.Code != http.StatusCreated {
		t.Fatalf("create model group = %d %s", mgRec.Code, mgRec.Body)
	}
	var mg workflow.ModelGroup
	decodeBotBody(t, mgRec.Body.Bytes(), &mg)
	groupID := mg.ID

	// 1. Propose bot_create via MCP propose_mutation (including initial file + primary).
	res := mcpOK(t, h, mcpTok, "propose_mutation", map[string]any{
		"operation": "bot_create",
		"summary":   "Create Scout bot for daily monitoring",
		"bot": map[string]any{
			"slug":       "scout",
			"name":       "Scout",
			"emoji":      "🔭",
			"role":       "Watches builds",
			"primary":    true,
			"modelGroup": mg.Token,
			"runtime":    "paseo",
			"files":      map[string]string{"NOTES.md": "Initial notes.\n"},
		},
	})
	var createProp struct {
		ID          string `json:"id"`
		ApprovalURL string `json:"approvalURL"`
		EmbedURL    string `json:"embedURL"`
	}
	if err := json.Unmarshal([]byte(res), &createProp); err != nil {
		t.Fatalf("decode propose_mutation: %v (%s)", err, res)
	}
	if createProp.ID == "" || !strings.Contains(createProp.ApprovalURL, "/workflow-proposals/"+createProp.ID) || createProp.EmbedURL == "" {
		t.Fatalf("createProp = %+v", createProp)
	}

	// Review page and embed panel both render cleanly before approval.
	if rec := call(t, h, http.MethodGet, "/workflow-proposals/"+createProp.ID, "", nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "Scout") || !strings.Contains(rec.Body.String(), "scout") {
		t.Fatalf("review page = %d", rec.Code)
	}
	embedU, err := url.Parse(createProp.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodGet, embedU.RequestURI(), "", nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "New bot proposal") || !strings.Contains(rec.Body.String(), "Scout (scout)") {
		t.Fatalf("embed page = %d %s", rec.Code, rec.Body)
	}

	// Approve bot_create via browser session.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+createProp.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve bot_create = %d %s", rec.Code, rec.Body)
	}
	var botID string
	var isPrimary bool
	var modelGroupID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text, is_primary, coalesce(model_group_id::text, '') FROM bots WHERE account_id = $1 AND slug = 'scout' AND deleted_at IS NULL`, acct).
		Scan(&botID, &isPrimary, &modelGroupID); err != nil {
		t.Fatalf("created bot not found: %v", err)
	}
	if !isPrimary || modelGroupID != groupID {
		t.Fatalf("bot primary=%v modelGroupID=%q want true/%q", isPrimary, modelGroupID, groupID)
	}
	var propBotID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(bot_id::text, '') FROM workflow_proposal_status WHERE id = $1`, createProp.ID).Scan(&propBotID); err != nil || propBotID != botID {
		t.Fatalf("proposal bot_id = %q err=%v, want %q", propBotID, err, botID)
	}

	// Undo bot_create archives the bot.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+createProp.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo bot_create = %d %s", rec.Code, rec.Body)
	}
	var deleted bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT deleted_at IS NOT NULL FROM bots WHERE id = $1`, botID).Scan(&deleted); err != nil || !deleted {
		t.Fatalf("undo bot_create deleted=%v err=%v", deleted, err)
	}

	// 2. Create a bot directly, then propose bot_update via Host API (including file upsert & delete).
	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","files":{"OLD.md":"old content\n","KEEP.md":"before\n"}}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner create = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)

	updateBody := map[string]any{
		"operation":     "bot_update",
		"botSlug":       "chief",
		"baseUpdatedAt": chief.UpdatedAt.UTC().Format(time.RFC3339Nano),
		"summary":       "Switch Chief to Frontier model group and container runtime",
		"bot": map[string]any{
			"name":        "Chief Updated",
			"primary":     true,
			"modelGroup":  mg.Token,
			"runtime":     "container",
			"maxTurns":    1,
			"files":       map[string]string{"KEEP.md": "after\n", "NEW.md": "hello\n"},
			"deleteFiles": []string{"OLD.md"},
		},
	}
	ub, _ := json.Marshal(updateBody)
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(ub), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("host propose bot_update = %d %s", rec.Code, rec.Body)
	}
	var updProp struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &updProp)

	// Review page shows field-by-field diff including changed files.
	rec = call(t, h, http.MethodGet, "/workflow-proposals/"+updProp.ID, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Model group") || !strings.Contains(rec.Body.String(), "Turns at once") || !strings.Contains(rec.Body.String(), "File “KEEP.md”") {
		t.Fatalf("update review page = %d", rec.Code)
	}

	// Reject, then Reopen, then Approve.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+updProp.ID+"/reject", `{"reason":"Wait a moment"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reject = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+updProp.ID+"/reopen", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reopen = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+updProp.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve bot_update = %d %s", rec.Code, rec.Body)
	}

	var name, runtime string
	if err := d.Owner.QueryRow(t.Context(), `SELECT name, runtime, is_primary FROM bots WHERE id = $1`, chief.ID).
		Scan(&name, &runtime, &isPrimary); err != nil {
		t.Fatal(err)
	}
	maxTurns := func() (n int) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(max_turns, 0) FROM bots WHERE id = $1`, chief.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := maxTurns(); n != 1 {
		t.Errorf("max_turns = %d after the update, want 1", n)
	}
	if name != "Chief Updated" || runtime != "container" || !isPrimary {
		t.Fatalf("updated bot = %q %q primary=%v", name, runtime, isPrimary)
	}
	var keepContent, newContent string
	if err := d.Owner.QueryRow(t.Context(), `SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'KEEP.md'`, chief.ID).Scan(&keepContent); err != nil || keepContent != "after\n" {
		t.Fatalf("KEEP.md = %q err=%v", keepContent, err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'NEW.md'`, chief.ID).Scan(&newContent); err != nil || newContent != "hello\n" {
		t.Fatalf("NEW.md = %q err=%v", newContent, err)
	}
	var oldExists bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM bot_files WHERE bot_id = $1 AND path = 'OLD.md')`, chief.ID).Scan(&oldExists); err != nil || oldExists {
		t.Fatalf("OLD.md should be deleted, exists=%v", oldExists)
	}

	// Undo bot_update restores all fields and files!
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+updProp.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo bot_update = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT name, runtime, is_primary FROM bots WHERE id = $1`, chief.ID).Scan(&name, &runtime, &isPrimary); err != nil {
		t.Fatal(err)
	}
	if n := maxTurns(); n != bot.NewBotDefaultMaxTurns {
		t.Errorf("max_turns = %d after the undo, want %d", n, bot.NewBotDefaultMaxTurns)
	}
	if name != "Chief" || runtime != "paseo" || isPrimary {
		t.Fatalf("undone bot = %q %q primary=%v", name, runtime, isPrimary)
	}
	var oldContent string
	if err := d.Owner.QueryRow(t.Context(), `SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'OLD.md'`, chief.ID).Scan(&oldContent); err != nil || oldContent != "old content\n" {
		t.Fatalf("restored OLD.md = %q err=%v", oldContent, err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'KEEP.md'`, chief.ID).Scan(&keepContent); err != nil || keepContent != "before\n" {
		t.Fatalf("restored KEEP.md = %q err=%v", keepContent, err)
	}
	var newExists bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM bot_files WHERE bot_id = $1 AND path = 'NEW.md')`, chief.ID).Scan(&newExists); err != nil || newExists {
		t.Fatalf("NEW.md should be removed on undo, exists=%v", newExists)
	}

	// 3. Propose bot_delete, approve, and undo (un-archive).
	delRes := mcpOK(t, h, mcpTok, "propose_mutation", map[string]any{
		"operation": "bot_delete",
		"botId":     chief.ID,
		"summary":   "Archive Chief bot",
	})
	var delProp struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, []byte(delRes), &delProp)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+delProp.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve bot_delete = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT deleted_at IS NOT NULL FROM bots WHERE id = $1`, chief.ID).Scan(&deleted); err != nil || !deleted {
		t.Fatalf("after bot_delete deleted=%v err=%v", deleted, err)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+delProp.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo bot_delete = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT deleted_at IS NOT NULL FROM bots WHERE id = $1`, chief.ID).Scan(&deleted); err != nil || deleted {
		t.Fatalf("after undo bot_delete deleted=%v err=%v", deleted, err)
	}
}

func TestBotProposalsStaleAndCrossAccountIsolation(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	hostKey := keyOf(t, h, "host-1")

	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"ops","name":"Ops","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var ops bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &ops)

	// Stale baseUpdatedAt is refused immediately with 409.
	badBase, _ := json.Marshal(map[string]any{
		"operation":     "bot_update",
		"botId":         ops.ID,
		"baseUpdatedAt": ops.UpdatedAt.Add(-time.Minute).UTC().Format(time.RFC3339Nano),
		"summary":       "Stale edit",
		"bot":           map[string]any{"name": "Ops 2"},
	})
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(badBase), hostJSON(hostKey)); rec.Code != http.StatusConflict {
		t.Fatalf("stale baseUpdatedAt = %d %s, want 409", rec.Code, rec.Body)
	}

	// File a valid proposal, then mutate the bot before approval -> effective_status is stale and approve returns 409.
	goodProp, _ := json.Marshal(map[string]any{
		"operation": "bot_update",
		"botId":     ops.ID,
		"summary":   "Rename Ops",
		"bot":       map[string]any{"name": "Ops New"},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(goodProp), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var prop struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &prop)

	// Cross-account isolation: another account cannot view or approve this proposal, nor propose against ops.
	other := extraAccountFor(t, h, "other")
	otherCookie := sessionFor(t, ts.Store, other)
	otherMCP, err := ts.Store.CreateMCPToken(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch, otherCookie); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account approve = %d %s", rec.Code, rec.Body)
	}
	if isErr, _ := mcpCall(t, h, otherMCP.Token, "propose_mutation", map[string]any{
		"operation": "bot_delete",
		"botId":     ops.ID,
		"summary":   "Cross-account delete attempt",
	}); !isErr {
		t.Fatalf("expected cross-account bot_delete proposal to fail")
	}

	// Mutate bot directly -> proposal becomes stale.
	if rec := call(t, h, http.MethodPut, "/api/bots/ops", `{"role":"Changed concurrently"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("concurrent update = %d %s", rec.Code, rec.Body)
	}
	var eff string
	if err := d.Owner.QueryRow(t.Context(), `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, prop.ID).Scan(&eff); err != nil || eff != "stale" {
		t.Fatalf("effective_status = %q err=%v, want stale", eff, err)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("approve stale = %d %s, want 409", rec.Code, rec.Body)
	}
}

func TestAgentTokenBotEditAndDelete(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	hostKey := keyOf(t, h, "host-1")

	// Requesting bot_edit with a narrower scope than all is refused at request time.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens",
		`{"scope":"repo","scopeValue":"github.com/example/app","actions":["bot_edit"],"ttl":"1h","reason":"edit"}`,
		hostJSON(hostKey)); rec.Code != http.StatusBadRequest {
		t.Fatalf("repo-scoped bot_edit request = %d %s, want 400", rec.Code, rec.Body)
	}

	// Owner creates a primary bot and a routine.
	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"chief","name":"Chief","primary":true,"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create primary bot = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)
	rec = call(t, h, http.MethodPost, "/api/bots/chief/routines",
		`{"name":"Daily","instructions":"Check in.","every":"1h"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create routine = %d %s", rec.Code, rec.Body)
	}
	var rt bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &rt)

	// Token with only create is refused on PUT /api/bots/{id}, DELETE /api/bots/{id}, primary file edits, and routine update/delete.
	createOnly := botToken(t, h, acct, "create")
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief", `{"name":"Nope"}`, tokenJSON(createOnly)); rec.Code != http.StatusForbidden {
		t.Fatalf("create-only update bot = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief", "", tokenJSON(createOnly)); rec.Code != http.StatusForbidden {
		t.Fatalf("create-only delete bot = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/files", `{"path":"USER.md","content":"nope"}`, tokenJSON(createOnly)); rec.Code != http.StatusForbidden {
		t.Fatalf("create-only primary file put = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/routines/"+rt.ID, `{"status":"paused"}`, tokenJSON(createOnly)); rec.Code != http.StatusForbidden {
		t.Fatalf("create-only routine update = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief/routines/"+rt.ID, "", tokenJSON(createOnly)); rec.Code != http.StatusForbidden {
		t.Fatalf("create-only routine delete = %d %s", rec.Code, rec.Body)
	}

	// Narrower-scope token is also refused.
	repoScoped := scopedBotToken(t, h, acct, "repo", "github.com/example/app", "create")
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief", `{"name":"Nope"}`, tokenJSON(repoScoped)); rec.Code != http.StatusForbidden {
		t.Fatalf("repo-scoped update = %d %s", rec.Code, rec.Body)
	}

	// Token with bot_edit can update bot settings, edit primary bot files, and update/delete routines.
	editor := botToken(t, h, acct, "bot_edit")
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief", `{"name":"Chief Edited","runtime":"container","status":"paused"}`, tokenJSON(editor)); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"Chief Edited"`) || !strings.Contains(rec.Body.String(), `"container"`) {
		t.Fatalf("bot_edit update = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/files", `{"path":"USER.md","content":"Edited by token."}`, tokenJSON(editor)); rec.Code != http.StatusOK {
		t.Fatalf("bot_edit primary file put = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief/files", `{"path":"USER.md"}`, tokenJSON(editor)); rec.Code != http.StatusOK {
		t.Fatalf("bot_edit primary file delete = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/routines/"+rt.ID, `{"status":"paused"}`, tokenJSON(editor)); rec.Code != http.StatusOK {
		t.Fatalf("bot_edit routine update = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief/routines/"+rt.ID, "", tokenJSON(editor)); rec.Code != http.StatusOK {
		t.Fatalf("bot_edit routine delete = %d %s", rec.Code, rec.Body)
	}
	// bot_edit alone still cannot delete the bot!
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief", "", tokenJSON(editor)); rec.Code != http.StatusForbidden {
		t.Fatalf("bot_edit delete bot = %d %s, want 403", rec.Code, rec.Body)
	}

	// Cross-account bot_delete token gets 404.
	other := extraAccountFor(t, h, "other")
	otherDeleter := botToken(t, h, other.ID, "bot_delete")
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief", "", tokenJSON(otherDeleter)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account delete = %d %s", rec.Code, rec.Body)
	}

	// Token with bot_delete can archive the bot.
	deleter := botToken(t, h, acct, "bot_delete")
	if rec := call(t, anon(h), http.MethodDelete, "/api/bots/chief", "", tokenJSON(deleter)); rec.Code != http.StatusOK {
		t.Fatalf("bot_delete = %d %s", rec.Code, rec.Body)
	}

	// Verify audit rows in agent_approval_token_uses (both allowed and refused).
	var allowedCount, refusedCount int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE allowed), count(*) FILTER (WHERE NOT allowed)
		FROM agent_approval_token_uses WHERE account_id = $1 AND bot_id = $2`, acct, chief.ID).Scan(&allowedCount, &refusedCount); err != nil {
		t.Fatal(err)
	}
	if allowedCount < 6 || refusedCount < 6 {
		t.Fatalf("audit counts allowed=%d refused=%d, want >=6 each", allowedCount, refusedCount)
	}
}

func TestBotProposalUndoRestoresPreviousPrimary(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	hostKey := keyOf(t, h, "host-1")

	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"main","name":"Main","primary":true,"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create main = %d %s", rec.Code, rec.Body)
	}
	var mainBot bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &mainBot)

	rec = call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"other","name":"Other","primary":false,"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create other = %d %s", rec.Code, rec.Body)
	}
	var otherBot bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &otherBot)

	propBody, _ := json.Marshal(map[string]any{
		"operation": "bot_update",
		"botId":     otherBot.ID,
		"summary":   "Promote Other to primary",
		"bot":       map[string]any{"primary": true},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose promote = %d %s", rec.Code, rec.Body)
	}
	var prop struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &prop)

	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve promote = %d %s", rec.Code, rec.Body)
	}
	var mainPrimary, otherPrimary bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT is_primary FROM bots WHERE id = $1`, mainBot.ID).Scan(&mainPrimary); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT is_primary FROM bots WHERE id = $1`, otherBot.ID).Scan(&otherPrimary); err != nil {
		t.Fatal(err)
	}
	if mainPrimary || !otherPrimary {
		t.Fatalf("after approve: mainPrimary=%v otherPrimary=%v, want false/true", mainPrimary, otherPrimary)
	}

	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo promote = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT is_primary FROM bots WHERE id = $1`, mainBot.ID).Scan(&mainPrimary); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT is_primary FROM bots WHERE id = $1`, otherBot.ID).Scan(&otherPrimary); err != nil {
		t.Fatal(err)
	}
	if !mainPrimary || otherPrimary {
		t.Fatalf("after undo: mainPrimary=%v otherPrimary=%v, want true/false", mainPrimary, otherPrimary)
	}
	// Both times the bot nobody named changed too, and its own history says so.
	var history []string
	if err := d.Owner.QueryRow(t.Context(), `SELECT array_agg((summary->'changed_fields')::text || (summary->'before'->>'primary') || (summary->'after'->>'primary') ORDER BY id)
		FROM audit_events WHERE action = 'bot.update' AND object_id = $1`, mainBot.ID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if want := []string{`["primary"]truefalse`, `["primary"]falsetrue`}; !slices.Equal(history, want) {
		t.Errorf("audited changes of the other bot = %q, want %q", history, want)
	}
}

func TestBotProposalUndoBotDeleteReactivatesRoutines(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	hostKey := keyOf(t, h, "host-1")

	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"watch","name":"Watch","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create watch = %d %s", rec.Code, rec.Body)
	}
	var watchBot bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &watchBot)

	rec = call(t, h, http.MethodPost, "/api/bots/watch/routines",
		`{"name":"Hourly","instructions":"Check health.","every":"1h","status":"active"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create active routine = %d %s", rec.Code, rec.Body)
	}
	var activeRT bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &activeRT)

	rec = call(t, h, http.MethodPost, "/api/bots/watch/routines",
		`{"name":"Paused","instructions":"Paused check.","every":"2h","status":"paused"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create paused routine = %d %s", rec.Code, rec.Body)
	}
	var pausedRT bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &pausedRT)

	propBody, _ := json.Marshal(map[string]any{
		"operation": "bot_delete",
		"botId":     watchBot.ID,
		"summary":   "Archive Watch",
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose delete = %d %s", rec.Code, rec.Body)
	}
	var prop struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &prop)

	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve delete = %d %s", rec.Code, rec.Body)
	}
	var st, reason string
	var nextAt *time.Time
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, status_reason, next_at FROM bot_routines WHERE id = $1`, activeRT.ID).Scan(&st, &reason, &nextAt); err != nil {
		t.Fatal(err)
	}
	if st != "ended" || nextAt != nil {
		t.Fatalf("after delete active routine: status=%q nextAt=%v, want ended/nil", st, nextAt)
	}

	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo delete = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, status_reason, next_at FROM bot_routines WHERE id = $1`, activeRT.ID).Scan(&st, &reason, &nextAt); err != nil {
		t.Fatal(err)
	}
	if st != "active" || reason != "" || nextAt == nil || !nextAt.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("after undo active routine: status=%q reason=%q nextAt=%v, want active with future nextAt", st, reason, nextAt)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, status_reason, next_at FROM bot_routines WHERE id = $1`, pausedRT.ID).Scan(&st, &reason, &nextAt); err != nil {
		t.Fatal(err)
	}
	if st != "paused" || reason != "" || nextAt != nil {
		t.Fatalf("after undo paused routine: status=%q reason=%q nextAt=%v, want paused/nil", st, reason, nextAt)
	}
}
