package bot

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (f *engineFixture) seedPendingTargets(account int64) (proposalID, signoffRunID, scheduleID, tokenID string) {
	f.t.Helper()
	var wfID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
		VALUES ($1, 'Example Task', '', 1, now(), now()) RETURNING id::text`, account).Scan(&wfID); err != nil {
		f.t.Fatal(err)
	}
	def := `{"steps":[{"title":"Sign off","kind":"signoff"}]}`
	f.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2::uuid, 1, $3::jsonb, now())`, account, wfID, def)

	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, proposer, before_state, expires_at, created_at)
		SELECT $1, 'run', w.id, 'Ship docs update', 'Update README', 'bot',
		       jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		       now() + interval '1 day', now()
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $2::uuid RETURNING id::text`, account, wfID).Scan(&proposalID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'Deploy release', 'Ship v1', 0, 'waiting', now(), now()) RETURNING id::text`, account, wfID).Scan(&signoffRunID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, cron, timezone, status, created_by, updated_by, source, created_at, updated_at)
		VALUES ($1, $2::uuid, 'Nightly check', 'Check status', '0 8 * * *', 'UTC', 'pending_approval', 'host:host-1', 'host:host-1', 'host', now(), now()) RETURNING id::text`, account, wfID).Scan(&scheduleID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-1', 'Approve routine deploys', 'all', '', ARRAY['approve'], 3600, $2, now() + interval '1 hour', now())
		RETURNING id::text`, account, "claim-"+wfID).Scan(&tokenID); err != nil {
		f.t.Fatal(err)
	}
	return proposalID, signoffRunID, scheduleID, tokenID
}

func (f *engineFixture) messageCards(msgID int64) []MessageCard {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT `+cardColumns+` FROM bot_message_cards WHERE message_id = $1 ORDER BY created_at, id`, msgID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []MessageCard
	for rows.Next() {
		c, err := scanCard(rows)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestAutoAttachReplyCardsAndCrossAccountIsolation(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	annProp, annRun, annSched, annTok := f.seedPendingTargets(f.ann)
	bobProp, bobRun, bobSched, bobTok := f.seedPendingTargets(f.bob)

	b := f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Check what needs me")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}

	replyText := strings.Join([]string{
		"Pending items for you:",
		"- Proposal: https://intelligence.example.com/workflow-proposals/" + annProp,
		"- Duplicate proposal: /workflow-proposals/" + annProp,
		"- Sign-off: /workflow-runs/" + annRun,
		"- Schedule: /schedules/" + annSched,
		"- Agent token: /agent-tokens#token-" + annTok,
		// Cross-account links must be silently ignored:
		"- Other account proposal: /workflow-proposals/" + bobProp,
		"- Other account run: /workflow-runs/" + bobRun,
		"- Other account schedule: /schedules/" + bobSched,
		"- Other account token: /agent-tokens#token-" + bobTok,
	}, "\n")

	botMsg, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, replyText)
	if err != nil {
		t.Fatal(err)
	}
	cards := f.messageCards(botMsg.ID)
	if len(cards) != 4 {
		t.Fatalf("got %d cards, want 4 (deduped same-account pending targets only): %+v", len(cards), cards)
	}
	gotTools := map[string]bool{}
	for i, c := range cards {
		if c.Kind != CardKindMCPApp || c.ResourceURI != MCPReviewAppURI {
			t.Errorf("card %d = (%s, %s, %s), want mcp_app %s", i, c.Kind, c.ResourceURI, c.ToolName, MCPReviewAppURI)
		}
		gotTools[c.ToolName] = true
		if strings.Contains(strings.ToLower(string(c.Payload)), "embedurl") {
			t.Errorf("card %d payload persisted embedURL: %s", i, c.Payload)
		}
	}
	for _, want := range []string{"show_proposal", "show_signoff", "show_schedule", "show_agent_token"} {
		if !gotTools[want] {
			t.Errorf("missing auto-attached card for tool %s (got %v)", want, gotTools)
		}
	}

	// Explicit cross-account attachment must fail with ErrNotFound.
	if _, err := f.s.AttachTurnCard(f.ctx, f.ann, "host-1", m.TurnID, TurnCardInput{ProposalID: bobProp}); err != ErrNotFound {
		t.Fatalf("AttachTurnCard cross-account proposal = %v, want ErrNotFound", err)
	}
}

func TestAttachTurnCardStagingAndGenericStripEmbedURL(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	propID, _, _, _ := f.seedPendingTargets(f.ann)

	b := f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Review this")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}

	// Stage a proposal card and a generic MCP App card BEFORE posting the reply.
	c1, err := f.s.AttachTurnCard(f.ctx, f.ann, "host-1", m.TurnID, TurnCardInput{ProposalID: propID[:8]})
	if err != nil {
		t.Fatal(err)
	}
	if c1.MessageID != nil {
		t.Fatalf("expected staged card with nil messageId, got %d", *c1.MessageID)
	}

	c2, err := f.s.AttachTurnCard(f.ctx, f.ann, "host-1", m.TurnID, TurnCardInput{
		MCPApp: &MCPAppCardInput{
			ResourceURI: "ui://pdw/mutation",
			ToolName:    "pdw__propose_mutation",
			Title:       "PDW mutation",
			Server:      "pdw",
			ToolResult:  json.RawMessage(`{"id":"m1","embedURL":"https://example.com/secret?token=abc","nested":{"embed_url":"nope","ok":true}}`),
			HTML:        "<!doctype html><html><body>hi</body></html>",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(c2.Payload)), "embedurl") || strings.Contains(strings.ToLower(string(c2.Payload)), "embed_url") {
		t.Fatalf("generic MCP App card persisted embedURL: %s", c2.Payload)
	}

	// Posting the reply binds staged cards to the bot message.
	botMsg, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Here are the cards.")
	if err != nil {
		t.Fatal(err)
	}
	cards := f.messageCards(botMsg.ID)
	if len(cards) != 2 {
		t.Fatalf("got %d cards after reply, want 2", len(cards))
	}
}

func TestAutoAttachLivingPageCardOnWriteAndCollect(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Update my weekly plan")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		t.Fatalf("want 1 start command, got %d", len(starts))
	}
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-1", WorkspaceID: "wks-bot"}, "")

	// Direct HostWriteFile of pages/weekly-plan.md stages a page card.
	if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", m.TurnID, "pages/weekly-plan.md",
		"# Weekly Plan\n\nFocus on **MCP Apps** and shipping iteration 2.\n", ""); err != nil {
		t.Fatal(err)
	}

	// Agent finishes with a final answer; finalize posts reply and binds staged page card.
	f.agent("ag-1", "idle", 1, "Updated your weekly plan and notes.")
	f.clock.Add(2 * f.e.settle())
	f.pass()
	f.clock.Add(2 * f.e.settle())
	f.pass()

	var botMsgID int64
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id DESC LIMIT 1`, m.TurnID).Scan(&botMsgID); err != nil {
		t.Fatal(err)
	}
	cards := f.messageCards(botMsgID)
	if len(cards) != 1 || cards[0].Kind != CardKindPage || cards[0].Title != "Weekly Plan" {
		t.Fatalf("after HostWriteFile + finalize, got cards = %+v", cards)
	}

	// Workspace collect adds another changed living page (pages/roadmap.md) and attaches its card.
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	if len(collects) != 1 {
		t.Fatalf("want 1 collect command, got %d", len(collects))
	}
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{
		BotFiles: &hostclient.BotFilesResult{
			Changed: []hostclient.BotFileChange{
				{Path: "pages/roadmap.md", Content: "# Q1 Roadmap\n\nShip inline cards in bot chat.\n"},
				{Path: "MEMORY.md", Content: "Not a living page."},
			},
		},
	}, "")

	cards = f.messageCards(botMsgID)
	if len(cards) != 2 {
		t.Fatalf("after collect, got %d cards, want 2: %+v", len(cards), cards)
	}
	var p map[string]string
	if err := json.Unmarshal(cards[1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p["path"] != "pages/roadmap.md" || p["url"] != "/bots/chief/pages/roadmap" || p["title"] != "Q1 Roadmap" || !strings.Contains(p["excerpt"], "Ship inline cards") {
		t.Fatalf("unexpected collected page card payload: %+v", p)
	}
}
