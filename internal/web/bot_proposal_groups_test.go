package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func createLegacyBotForTest(t *testing.T, h http.Handler, slug, name, emoji string, legacy bool) bot.Bot {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"slug":         slug,
		"name":         name,
		"emoji":        emoji,
		"role":         "Helps with " + name,
		"provider":     "claude",
		"model":        "claude-opus-5-5",
		"bgProvider":   "claude",
		"bgModel":      "claude-haiku-5-5",
		"legacyPrompt": legacy,
	})
	rec := call(t, h, http.MethodPost, "/api/bots", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot %s = %d %s", slug, rec.Code, rec.Body)
	}
	var out bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &out)
	return out
}

func proposeBotUpdateForTest(t *testing.T, h http.Handler, hostKey, slug, summary string, patch map[string]any, more map[string]any, headers map[string]string) string {
	t.Helper()
	req := map[string]any{
		"operation": "bot_update",
		"botSlug":   slug,
		"summary":   summary,
		"bot":       patch,
	}
	for k, v := range more {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	hdr := map[string]string{"Authorization": "Bearer " + hostKey, "Content-Type": "application/json"}
	for k, v := range headers {
		hdr[k] = v
	}
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(b), hdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose bot_update %s = %d %s", slug, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	return out.ID
}

// drawnGroup reads the one card Needs you draws for ids and returns the batch its Approve sends with
// every bot ticked: exactly the members shown, each at the revision shown.
func drawnGroup(t *testing.T, h http.Handler, ids ...string) approveProposalsBatchRequest {
	t.Helper()
	rows := needsRows(t, h)
	if len(rows) != 1 || rows[0].BotUpdate == nil || rows[0].GroupCount != len(ids) {
		t.Fatalf("needs_you = %+v, want one card for %d bots", rows, len(ids))
	}
	card := approveProposalsBatchRequest{Revisions: map[string]int{}}
	for _, m := range rows[0].BotUpdate.Members {
		card.IDs = append(card.IDs, m.ProposalID)
		card.Revisions[m.ProposalID] = m.Revision
	}
	got, want := slices.Sorted(slices.Values(card.IDs)), slices.Sorted(slices.Values(ids))
	if !slices.Equal(got, want) {
		t.Fatalf("card's proposals = %v, want %v", got, want)
	}
	return card
}

// Proof #1: eight equal bot_update requests from the same asker are one row in needs_you and one count.
func TestBotUpdateGroupEightEqualAreOneRowAndOneCount(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	slugs := []string{"fern", "maple", "clover", "cedar", "willow", "birch", "sage", "moss"}
	emojis := []string{"🌿", "🍁", "🍀", "🌲", "🌾", "🌳", "🪴", "🌱"}
	for i, slug := range slugs {
		name := strings.ToUpper(slug[:1]) + slug[1:]
		createLegacyBotForTest(t, h, slug, name, emojis[i], true)
		proposeBotUpdateForTest(t, h, key, slug,
			fmt.Sprintf("Move %s onto the new skills prompt and shared standing rules", name),
			map[string]any{"legacyPrompt": false},
			nil, nil)
	}

	if n := needsValue[int](t, d, `SELECT count(*) FROM needs_you WHERE NOT older`); n != 1 {
		t.Fatalf("needs_you count = %d, want 1 for 8 equal bot_update proposals", n)
	}
	boot := bootOf(t, h, "/bots")
	if len(boot.Needs.Items) != 1 || boot.Needs.Recent != 1 || boot.Needs.Total != 1 {
		t.Fatalf("boot.Needs = %d items (recent=%d total=%d), want 1", len(boot.Needs.Items), boot.Needs.Recent, boot.Needs.Total)
	}
	row := boot.Needs.Items[0]
	if row.Kind != "proposal" || row.GroupCount != 8 {
		t.Fatalf("row = %+v, want kind=proposal groupCount=8", row)
	}
	if row.BotUpdate == nil {
		t.Fatalf("expected row.BotUpdate to be populated: %+v", row)
	}
	if len(row.BotUpdate.Members) != 8 {
		t.Fatalf("members = %d, want 8", len(row.BotUpdate.Members))
	}
	if !row.BotUpdate.OwnerOnly {
		t.Errorf("expected OwnerOnly=true for legacyPrompt group")
	}
	if len(row.BotUpdate.Changes) != 1 {
		t.Fatalf("changes = %+v, want 1 setting change", row.BotUpdate.Changes)
	}
	ch := row.BotUpdate.Changes[0]
	if ch.Key != "legacyPrompt" || !strings.Contains(strings.ToLower(ch.Effect), "skills") || !strings.Contains(strings.ToLower(ch.Effect), "standing rules") {
		t.Errorf("change = %+v, want plain-word skills + standing rules sentence", ch)
	}
	if ch.Old != "true" || ch.New != "false" {
		t.Errorf("change values = %q -> %q, want true -> false", ch.Old, ch.New)
	}
	if row.AskerKind != "unknown" || row.AskerVerified || row.AskerHost != "host-1" {
		t.Errorf("asker = kind:%q verified:%v host:%q, want unknown/false/host-1", row.AskerKind, row.AskerVerified, row.AskerHost)
	}
}

// Proof #2: approving a group with one bot left out changes exactly the others, leaves the unticked
// bot open as its own request, and keeps undo possible per bot.
func TestBotUpdateGroupApproveWithOneLeftOut(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	slugs := []string{"fern", "maple", "clover", "cedar"}
	ids := map[string]string{}
	for _, slug := range slugs {
		name := strings.ToUpper(slug[:1]) + slug[1:]
		createLegacyBotForTest(t, h, slug, name, "", true)
		ids[slug] = proposeBotUpdateForTest(t, h, key, slug, "Turn off legacy prompt for "+name, map[string]any{"legacyPrompt": false}, nil, nil)
	}

	// Approve 3 of the card's 4, leaving cedar unticked.
	card := drawnGroup(t, h, ids["fern"], ids["maple"], ids["clover"], ids["cedar"])
	card.IDs = slices.DeleteFunc(card.IDs, func(id string) bool { return id == ids["cedar"] })
	delete(card.Revisions, ids["cedar"])
	payload, _ := json.Marshal(card)
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(payload), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve-batch = %d %s", rec.Code, rec.Body)
	}
	var resp approveProposalsBatchResponse
	decodeBotBody(t, rec.Body.Bytes(), &resp)
	if len(resp.Results) != 3 {
		t.Fatalf("results = %+v, want 3", resp.Results)
	}
	for _, r := range resp.Results {
		if r.Status != "approved" {
			t.Errorf("result %s = %+v, want approved", r.ID, r)
		}
	}

	// Verify the 3 ticked bots changed and cedar did not.
	for _, slug := range []string{"fern", "maple", "clover"} {
		if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = $1`, slug); legacy {
			t.Errorf("%s legacy_prompt = true, want false", slug)
		}
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'cedar'`); !legacy {
		t.Errorf("left-out bot cedar legacy_prompt = false, want true")
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, ids["cedar"]); st != "pending" {
		t.Errorf("left-out proposal status = %q, want pending", st)
	}
	rows := needsRows(t, h)
	if len(rows) != 1 || rows[0].ID != ids["cedar"] || rows[0].GroupCount != 1 {
		t.Fatalf("remaining needs_you = %+v, want single open request for cedar", rows)
	}

	// Undo stays possible per bot: undoing fern restores only fern.
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+ids["fern"]+"/undo", `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("undo fern = %d %s", rec.Code, rec.Body)
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'fern'`); !legacy {
		t.Errorf("undone bot fern legacy_prompt = false, want true")
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'maple'`); legacy {
		t.Errorf("maple should remain legacy_prompt = false after undoing fern")
	}
}

// Proof #3: a proposal that arrived, changed revision, or went stale after the card was drawn is
// never approved with it.
func TestBotUpdateGroupChangedAfterCardDrawnNotApproved(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	for _, slug := range []string{"fern", "maple", "clover", "cedar"} {
		name := strings.ToUpper(slug[:1]) + slug[1:]
		createLegacyBotForTest(t, h, slug, name, "", true)
	}
	pFern := proposeBotUpdateForTest(t, h, key, "fern", "Update Fern", map[string]any{"legacyPrompt": false}, nil, nil)
	pMaple := proposeBotUpdateForTest(t, h, key, "maple", "Update Maple", map[string]any{"legacyPrompt": false}, nil, nil)
	pClover := proposeBotUpdateForTest(t, h, key, "clover", "Update Clover", map[string]any{"legacyPrompt": false}, nil, nil)

	card := drawnGroup(t, h, pFern, pMaple, pClover)
	// Before the owner clicks Approve on that card:
	// 1. maple's proposal is edited to revision 2.
	needsExec(t, d, `UPDATE workflow_proposals SET revision = 2, summary = 'Edited Maple' WHERE id = $1`, pMaple)
	// 2. a new matching proposal arrives for cedar.
	pCedar := proposeBotUpdateForTest(t, h, key, "cedar", "Update Cedar", map[string]any{"legacyPrompt": false}, nil, nil)

	payload, _ := json.Marshal(card)
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(payload), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve-batch = %d %s", rec.Code, rec.Body)
	}
	var resp approveProposalsBatchResponse
	decodeBotBody(t, rec.Body.Bytes(), &resp)
	byID := map[string]approveProposalsBatchResult{}
	for _, r := range resp.Results {
		byID[r.ID] = r
	}
	if byID[pFern].Status != "approved" || byID[pClover].Status != "approved" {
		t.Fatalf("expected fern and clover approved, got %+v", byID)
	}
	if byID[pMaple].Status != "conflict" {
		t.Fatalf("edited proposal maple = %+v, want conflict", byID[pMaple])
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'maple'`); !legacy {
		t.Errorf("maple was approved despite revision change")
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'cedar'`); !legacy {
		t.Errorf("late-arriving cedar was approved with earlier card")
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, pCedar); st != "pending" {
		t.Errorf("late-arriving cedar status = %q, want pending", st)
	}
	// Both wait on a card of their own, at the revisions they have now.
	if next := drawnGroup(t, h, pMaple, pCedar); next.Revisions[pMaple] != 2 || next.Revisions[pCedar] != 1 {
		t.Errorf("next card's revisions = %v, want maple at 2 and cedar at 1", next.Revisions)
	}
}

// Proof #4: one bot that fails (stale) does not stop the rest of the group from succeeding.
func TestBotUpdateGroupOneFailedDoesNotStopRest(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	for _, slug := range []string{"fern", "maple", "clover"} {
		name := strings.ToUpper(slug[:1]) + slug[1:]
		createLegacyBotForTest(t, h, slug, name, "", true)
	}
	pFern := proposeBotUpdateForTest(t, h, key, "fern", "Update Fern", map[string]any{"legacyPrompt": false}, nil, nil)
	pMaple := proposeBotUpdateForTest(t, h, key, "maple", "Update Maple", map[string]any{"legacyPrompt": false}, nil, nil)
	pClover := proposeBotUpdateForTest(t, h, key, "clover", "Update Clover", map[string]any{"legacyPrompt": false}, nil, nil)

	card := drawnGroup(t, h, pFern, pMaple, pClover)
	// Make maple stale by editing it directly, after the card was drawn and before Approve.
	if rec := call(t, h, http.MethodPut, "/api/bots/maple", `{"role":"Changed directly"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("direct edit maple = %d %s", rec.Code, rec.Body)
	}

	payload, _ := json.Marshal(card)
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(payload), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve-batch = %d %s", rec.Code, rec.Body)
	}
	var resp approveProposalsBatchResponse
	decodeBotBody(t, rec.Body.Bytes(), &resp)
	byID := map[string]approveProposalsBatchResult{}
	for _, r := range resp.Results {
		byID[r.ID] = r
	}
	if byID[pFern].Status != "approved" || byID[pClover].Status != "approved" {
		t.Fatalf("expected fern and clover approved despite maple failure: %+v", byID)
	}
	if byID[pMaple].Status != "conflict" || !strings.Contains(strings.ToLower(byID[pMaple].Message), "stale") {
		t.Fatalf("expected maple conflict/stale, got %+v", byID[pMaple])
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'fern'`); legacy {
		t.Errorf("fern legacy_prompt = true, want false")
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'clover'`); legacy {
		t.Errorf("clover legacy_prompt = true, want false")
	}
	if legacy := needsValue[bool](t, d, `SELECT legacy_prompt FROM bots WHERE slug = 'maple'`); !legacy {
		t.Errorf("stale maple legacy_prompt = false, want true")
	}
}

// Proof #5: a different change or a different asker is never grouped.
func TestBotUpdateGroupDifferentChangeOrAskerNotGrouped(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	for _, slug := range []string{"fern", "maple", "clover", "cedar", "willow", "sage"} {
		name := strings.ToUpper(slug[:1]) + slug[1:]
		createLegacyBotForTest(t, h, slug, name, "", slug != "clover")
	}
	// 1. fern and sage: unknown asker on host-1, legacyPrompt true -> false (the one real group)
	pFern := proposeBotUpdateForTest(t, h, key, "fern", "Change fern", map[string]any{"legacyPrompt": false}, nil, nil)
	pSage := proposeBotUpdateForTest(t, h, key, "sage", "Change sage", map[string]any{"legacyPrompt": false}, nil, nil)
	// 2. maple: same unknown asker, DIFFERENT change (legacyPrompt false + maxTurns 3)
	proposeBotUpdateForTest(t, h, key, "maple", "Change maple", map[string]any{"legacyPrompt": false, "maxTurns": 3}, nil, nil)
	// 3. clover: same unknown asker, DIFFERENT old->new direction (legacyPrompt false -> true)
	proposeBotUpdateForTest(t, h, key, "clover", "Change clover", map[string]any{"legacyPrompt": true}, nil, nil)
	// 4. cedar: DIFFERENT asker (claimed "Garden helper"), same change (legacyPrompt true -> false)
	proposeBotUpdateForTest(t, h, key, "cedar", "Change cedar", map[string]any{"legacyPrompt": false}, map[string]any{"proposedBy": "Garden helper"}, nil)
	// 5. willow: DIFFERENT asker (another claimed "Orchard helper"), same change
	proposeBotUpdateForTest(t, h, key, "willow", "Change willow", map[string]any{"legacyPrompt": false}, map[string]any{"proposedBy": "Orchard helper"}, nil)

	if n := needsValue[int](t, d, `SELECT count(*) FROM needs_you WHERE NOT older`); n != 5 {
		t.Fatalf("needs_you count = %d, want fern and sage's group and 4 separate rows", n)
	}
	grouped := 0
	for _, r := range needsRows(t, h) {
		if r.GroupCount == 1 {
			continue
		}
		grouped++
		if r.GroupCount != 2 || r.BotUpdate == nil || !slices.ContainsFunc(r.BotUpdate.Members, func(m needsYouBotMember) bool { return m.ProposalID == pFern }) ||
			!slices.ContainsFunc(r.BotUpdate.Members, func(m needsYouBotMember) bool { return m.ProposalID == pSage }) {
			t.Errorf("row %s = %+v, want only fern and sage grouped", r.ID, r)
		}
	}
	if grouped != 1 {
		t.Errorf("groups = %d, want 1", grouped)
	}
}

// Proof #6: an agent approval token cannot approve a group (and still cannot approve legacyPrompt per proposal).
func TestBotUpdateGroupAgentTokenCannotApprove(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	createLegacyBotForTest(t, h, "fern", "Fern", "", true)
	createLegacyBotForTest(t, h, "maple", "Maple", "", true)
	p1 := proposeBotUpdateForTest(t, h, key, "fern", "Update fern", map[string]any{"legacyPrompt": false}, nil, map[string]string{workflow.AgentHeader: knownFiler})
	p2 := proposeBotUpdateForTest(t, h, key, "maple", "Update maple", map[string]any{"legacyPrompt": false}, nil, map[string]string{workflow.AgentHeader: knownFiler})

	_, tok := issueAgentTokenGranting(t, h, key,
		`{"scope":"all","actions":["proposal-approve","proposal-approve-privileged","proposal-reject"],"ttl":"2h","reason":"Review proposals"}`, `{}`)
	knownApprover(t, d)
	tokHdr := map[string]string{
		"Authorization":      "Bearer " + tok,
		"Content-Type":       "application/json",
		workflow.AgentHeader: "reviewer-agent",
	}

	batchBody, _ := json.Marshal(drawnGroup(t, h, p1, p2))
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/approve-batch", string(batchBody), tokHdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("agent token on approve-batch = %d %s, want 401/403", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/reject-batch", string(batchBody), tokHdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("agent token on reject-batch = %d %s, want 401/403", rec.Code, rec.Body)
	}
	// Single-proposal endpoint still refuses legacyPrompt for agent tokens.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p1+"/approve", `{}`, tokHdr); rec.Code != http.StatusForbidden {
		t.Fatalf("agent token on legacyPrompt proposal = %d %s, want 403", rec.Code, rec.Body)
	} else if !strings.Contains(rec.Body.String(), "this proposal changes legacyPrompt") {
		t.Errorf("agent token on legacyPrompt proposal is refused for another reason: %s", rec.Body)
	}

	// Even for a non-owner-only group (maxTurns), the agent token cannot approve the group at once.
	p3 := proposeBotUpdateForTest(t, h, key, "fern", "More turns", map[string]any{"maxTurns": 3}, nil, map[string]string{workflow.AgentHeader: knownFiler})
	p4 := proposeBotUpdateForTest(t, h, key, "maple", "More turns", map[string]any{"maxTurns": 3}, nil, map[string]string{workflow.AgentHeader: knownFiler})
	batch2, _ := json.Marshal(approveProposalsBatchRequest{IDs: []string{p3, p4}, Revisions: map[string]int{p3: 1, p4: 1}})
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/approve-batch", string(batch2), tokHdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("agent token on non-legacy approve-batch = %d %s, want 401/403", rec.Code, rec.Body)
	}
	// Per-proposal approval still works only for the one proposal it names.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p3+"/approve", `{}`, tokHdr); rec.Code != http.StatusOK {
		t.Fatalf("agent token single non-legacy approve = %d %s", rec.Code, rec.Body)
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, p4); st != "pending" {
		t.Errorf("sibling proposal p4 status = %q, want pending", st)
	}
}

// Who and why: verified bot, verified run (title + link), verified agent session, claimed (never as proof),
// unknown (host + time), plus reason.
func TestBotUpdateAskerProvenanceAndReason(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	// Bots to update
	bTarget1 := createLegacyBotForTest(t, h, "maple", "Maple", "🍁", true)
	bTarget2 := createLegacyBotForTest(t, h, "clover", "Clover", "🍀", true)
	bTarget3 := createLegacyBotForTest(t, h, "cedar", "Cedar", "🌲", true)
	bTarget4 := createLegacyBotForTest(t, h, "willow", "Willow", "🌾", true)
	bTarget5 := createLegacyBotForTest(t, h, "birch", "Birch", "🌳", true)

	// 1. Verified bot turn
	askerBot, _ := startedBotTurn(t, h, "fern")
	needsExec(t, d, `UPDATE bots SET name = 'Fern' WHERE id = $1`, askerBot.ID)
	needsExec(t, d, `UPDATE bot_turns SET agent_id = 'agent-fern-turn', host = 'host-1' WHERE bot_id = $1`, askerBot.ID)
	pBot := proposeBotUpdateForTest(t, h, key, bTarget1.Slug, "Switch Maple", map[string]any{"legacyPrompt": false},
		map[string]any{"reason": "Owner asked to upgrade garden bots"},
		map[string]string{workflow.AgentHeader: "agent-fern-turn"})

	// 2. Verified workflow run
	runID := askedRun(t, h, host, key, wf, "Upgrade garden bots", "agent-run-1")
	pRun := proposeBotUpdateForTest(t, h, key, bTarget2.Slug, "Switch Clover", map[string]any{"legacyPrompt": false},
		map[string]any{"runId": runID, "reason": "Requested in the upgrade task"},
		map[string]string{workflow.AgentHeader: "agent-run-1"})

	// 3. Verified agent session (reported by host with title)
	rep := wfReport()
	rep.Paseo.Agents = append([]hostclient.Agent(nil), rep.Paseo.Agents...)
	rep.Paseo.Agents[0].ID = "agent-titled-1"
	rep.Paseo.Agents[0].Title = "Garden cleanup session"
	sendReport(t, h, rep)
	pAgent := proposeBotUpdateForTest(t, h, key, bTarget3.Slug, "Switch Cedar", map[string]any{"legacyPrompt": false},
		map[string]any{"reason": "From the cleanup request"},
		map[string]string{workflow.AgentHeader: "agent-titled-1"})

	// 4. Claimed name only (no verified agent header -> NEVER proof, even if claiming bot:fern!)
	pClaimed := proposeBotUpdateForTest(t, h, key, bTarget4.Slug, "Switch Willow", map[string]any{"legacyPrompt": false},
		map[string]any{"proposedBy": "Garden helper", "reason": "Owner asked in chat"}, nil)

	// 5. Unknown asker (old-style filing: no agent header, no proposedBy, no runId, no reason)
	pUnknown := proposeBotUpdateForTest(t, h, key, bTarget5.Slug, "Switch Birch", map[string]any{"legacyPrompt": false}, nil, nil)

	rows := needsRows(t, h)
	check := func(id, wantKind string, wantVerified bool, wantSubstr, wantReason string) {
		t.Helper()
		r := needOf(rows, id)
		if r == nil {
			t.Fatalf("missing needs_you row for %s", id)
		}
		if r.AskerKind != wantKind || r.AskerVerified != wantVerified {
			t.Errorf("%s: kind=%q verified=%v, want %q/%v", id, r.AskerKind, r.AskerVerified, wantKind, wantVerified)
		}
		if wantSubstr != "" && !strings.Contains(r.Asker, wantSubstr) && !strings.Contains(r.AskerClaimed, wantSubstr) {
			t.Errorf("%s: asker=%q claimed=%q missing %q", id, r.Asker, r.AskerClaimed, wantSubstr)
		}
		if r.Reason != wantReason {
			t.Errorf("%s: reason=%q, want %q", id, r.Reason, wantReason)
		}
	}
	check(pBot, "bot", true, "Fern", "Owner asked to upgrade garden bots")
	check(pRun, "run", true, "Upgrade garden bots", "Requested in the upgrade task")
	if r := needOf(rows, pRun); r == nil || r.AskerRunID != runID {
		t.Errorf("pRun AskerRunID = %+v, want %s", r, runID)
	}
	check(pAgent, "agent", true, "Garden cleanup session", "From the cleanup request")
	check(pClaimed, "claimed", false, "Garden helper", "Owner asked in chat")
	check(pUnknown, "unknown", false, "", "")

	// Proposal page shows run link for pRun, claimed badge for pClaimed, and plain unknown message for pUnknown.
	rec := call(t, h, http.MethodGet, "/workflow-proposals/"+pRun, "", nil)
	if !strings.Contains(rec.Body.String(), "/workflow-runs/"+runID) || !strings.Contains(rec.Body.String(), "Requested in the upgrade task") {
		t.Errorf("pRun page missing run link or reason")
	}
	rec = call(t, h, http.MethodGet, "/workflow-proposals/"+pClaimed, "", nil)
	if !strings.Contains(strings.ToLower(rec.Body.String()), "claimed") {
		t.Errorf("pClaimed page must mark claimed name as claimed")
	}
	rec = call(t, h, http.MethodGet, "/workflow-proposals/"+pUnknown, "", nil)
	if !strings.Contains(strings.ToLower(rec.Body.String()), "did not say who") || !strings.Contains(rec.Body.String(), "host-1") {
		t.Errorf("pUnknown page must say plainly asker did not say who it is with host")
	}
}

// Primary bot's advice stays visible on a group, including when it differs between bots.
func TestBotUpdateGroupDifferingAdviceStaysVisible(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	createLegacyBotForTest(t, h, "maple", "Maple", "🍁", true)
	createLegacyBotForTest(t, h, "clover", "Clover", "🍀", true)

	pMaple := proposeBotUpdateForTest(t, h, key, "maple", "Upgrade Maple", map[string]any{"legacyPrompt": false}, nil, nil)
	pClover := proposeBotUpdateForTest(t, h, key, "clover", "Upgrade Clover", map[string]any{"legacyPrompt": false}, nil, nil)

	for _, body := range []string{
		`{"id":"` + pMaple + `","revision":1,"verdict":"approve","reason":"Maple is ready for standing rules."}`,
		`{"id":"` + pClover + `","revision":1,"verdict":"look_first","reason":"Check Clover custom skill first."}`,
	} {
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise", body, hostJSON(key)); rec.Code != http.StatusOK {
			t.Fatalf("advise = %d %s", rec.Code, rec.Body)
		}
	}

	rows := needsRows(t, h)
	if len(rows) != 1 || rows[0].BotUpdate == nil || len(rows[0].BotUpdate.Members) != 2 {
		t.Fatalf("expected 1 grouped row with 2 members, got %+v", rows)
	}
	verdicts := map[string]string{}
	for _, m := range rows[0].BotUpdate.Members {
		verdicts[m.BotSlug] = m.AdviceVerdict + ":" + m.AdviceReason
	}
	if verdicts["maple"] != "approve:Maple is ready for standing rules." || verdicts["clover"] != "look_first:Check Clover custom skill first." {
		t.Fatalf("member advices = %+v, want both differing advices preserved", verdicts)
	}
}

// Rejecting a group with one left out rejects only the selected members and keeps the unticked one pending.
func TestBotUpdateGroupRejectBatchLeavesUntickedOpen(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	createLegacyBotForTest(t, h, "fern", "Fern", "", true)
	createLegacyBotForTest(t, h, "maple", "Maple", "", true)
	createLegacyBotForTest(t, h, "clover", "Clover", "", true)
	p1 := proposeBotUpdateForTest(t, h, key, "fern", "Update fern", map[string]any{"legacyPrompt": false}, nil, nil)
	p2 := proposeBotUpdateForTest(t, h, key, "maple", "Update maple", map[string]any{"legacyPrompt": false}, nil, nil)
	p3 := proposeBotUpdateForTest(t, h, key, "clover", "Update clover", map[string]any{"legacyPrompt": false}, nil, nil)

	payload, _ := json.Marshal(rejectProposalsBatchRequest{
		IDs:       []string{p1, p2},
		Revisions: map[string]int{p1: 1, p2: 1},
		Reason:    "Not now",
	})
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/reject-batch", string(payload), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("reject-batch = %d %s", rec.Code, rec.Body)
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, p1); st != "rejected" {
		t.Errorf("p1 status = %q, want rejected", st)
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, p2); st != "rejected" {
		t.Errorf("p2 status = %q, want rejected", st)
	}
	if st := needsValue[string](t, d, `SELECT status FROM workflow_proposals WHERE id = $1`, p3); st != "pending" {
		t.Errorf("unticked p3 status = %q, want pending", st)
	}
}

// "Not now" on a group is in the audit log as each bot's own refusal, once, with who made it and
// from which browser, as approving it is. The unticked bot's request has none.
func TestBotUpdateGroupRejectBatchIsAudited(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	ids := map[string]string{}
	for _, slug := range []string{"fern", "maple", "clover"} {
		createLegacyBotForTest(t, h, slug, slug, "", true)
		ids[slug] = proposeBotUpdateForTest(t, h, key, slug, "Update "+slug, map[string]any{"legacyPrompt": false}, nil, nil)
	}
	card := drawnGroup(t, h, ids["fern"], ids["maple"], ids["clover"])
	card.IDs = slices.DeleteFunc(card.IDs, func(id string) bool { return id == ids["clover"] })
	delete(card.Revisions, ids["clover"])
	payload, _ := json.Marshal(rejectProposalsBatchRequest{IDs: card.IDs, Revisions: card.Revisions, Reason: "Not now"})
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/reject-batch", string(payload), map[string]string{
		"Sec-Fetch-Site":  "same-origin",
		"User-Agent":      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/131.0.0.0 Safari/537.36",
		"X-Forwarded-For": "203.0.113.10",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reject-batch = %d %s", rec.Code, rec.Body)
	}

	session := needsValue[string](t, d, `SELECT id::text FROM sessions WHERE account_id = $1`, ts.acct.ID)
	who := "browser|" + ts.acct.Username + "|" + session + "|Chrome on Mac|203.0.113.10|done"
	for slug, want := range map[string]string{"fern": who, "maple": who, "clover": ""} {
		got := needsValue[string](t, d, `SELECT coalesce(string_agg(concat_ws('|', actor_kind, actor_id, session_id, device, client_addr, result), ' and '), '')
			FROM audit_log WHERE account_id = $1 AND action = 'workflow_proposal.rejected' AND object_type = 'workflow_proposal' AND object_id = $2`, ts.acct.ID, ids[slug])
		if got != want {
			t.Errorf("%s's refusal is in the audit log as %q, want %q", slug, got, want)
		}
	}
}
