package botsweb

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestAnArchivedBotAgentsPageStaysReadable: once Paseo archives an agent that ran a bot's turn, its page still
// opens, closed and read-only, with its transcript; the fleet no longer lists it; and nothing can be sent to it.
func TestAnArchivedBotAgentsPageStaysReadable(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	host := sendReport(t, h, sampleReport)
	report := func(rep hostclient.Report) {
		t.Helper()
		if ack := host.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	other := sampleReport.Paseo.Agents[1].ID // of no bot
	for _, id := range []string{agentA1, other} {
		tr := batch(true, "e1", tentry(1, `{"type":"assistant_message","text":"The gate is fixed."}`))
		tr.AgentID = id
		if ack := host.Call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &tr}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"alpha-bot","name":"Alpha","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var m bot.Message
	decodeBotBody(t, call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"Fix the gate"}`, sameOriginFetch).Body.Bytes(), &m)
	if _, err := ts.App.Bots().StartTurn(t.Context(), ts.Account.ID, m.TurnID, "host-1", agentA1); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.App.Bots().Done(t.Context(), ts.Account.ID, "host-1", m.TurnID, "done"); err != nil {
		t.Fatal(err)
	}

	gone := sampleReport
	gone.Paseo.Agents = slices.Clone(sampleReport.Paseo.Agents[2:])
	report(gone)
	report(gone)
	page := func() string {
		t.Helper()
		rec := get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("page = %d", rec.Code)
		}
		return rec.Body.String()
	}
	body := page()
	for _, want := range []string{"The gate is fixed.", "Fix the &lt;b&gt;login&lt;/b&gt; page", "claude · claude-opus-5-5", `<span class="pill closed" id="status">`, "This agent was archived."} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, not := range []string{`id="archive"`, `id="chat"`, `src="/attachments.js"`, `class="dot live"`} {
		if strings.Contains(body, not) {
			t.Errorf("the page has %q", not)
		}
	}
	if rec := get(t, h, "/hosts/host-1/agents/"+agentA1+"/blocks", nil); rec.Code != http.StatusOK || rec.Header().Get("X-Agent-Status") != "closed" {
		t.Errorf("blocks = %d, %s", rec.Code, rec.Header().Get("X-Agent-Status"))
	}
	for kind, args := range map[string]map[string]string{"send_message": {"text": "Go on"}, "archive_agent": {}, "cancel_agent": {}, "rename_agent": {"title": "New"}} {
		args["agentId"] = agentA1
		b, _ := json.Marshal(map[string]any{"kind": kind, "args": args})
		if rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", string(b), sameOriginFetch); rec.Code != http.StatusConflict {
			t.Errorf("%s = %d %s, want 409", kind, rec.Code, rec.Body)
		}
	}
	for _, path := range []string{"/hosts", "/api/hosts"} {
		if strings.Contains(get(t, h, path, nil).Body.String(), agentA1) {
			t.Errorf("%s lists it", path)
		}
	}
	if rec := get(t, h, "/hosts/host-1/agents/"+other, nil); rec.Code != http.StatusNotFound {
		t.Errorf("an archived agent of no bot has a page: %d", rec.Code)
	}

	report(sampleReport) // it is back
	if body := page(); !strings.Contains(body, `id="chat"`) || !strings.Contains(body, "The gate is fixed.") || strings.Contains(body, "This agent was archived.") {
		t.Error("back in Paseo, its page is not the live one")
	}
}
