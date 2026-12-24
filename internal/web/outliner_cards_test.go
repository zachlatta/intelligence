package web

import (
	"encoding/json"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

const (
	exampleOutliner = "https://outliner.example.com:8443"
	exampleProposal = "0f0f0f0f-1111-4222-8333-444444444444"
)

// The address of an Outliner card is made from the server's one setting and the kept id. Without the
// setting there is no card, and the page is told of no Outliner.
func TestOutlinerCardsUseOnlyTheConfiguredAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, setting string
		want          []string
	}{
		{"set", exampleOutliner, []string{exampleOutliner + "/proposals/" + exampleProposal + "/card", exampleOutliner + "/proposals/card"}},
		{"empty", "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServerWithPublicURL(t, "https://intelligence.example.com", func(cfg *Config) { cfg.OutlinerURL = c.setting })
			chief := seedBotPages(t, h)
			ts := h.(*testServer)
			var msg int64
			if err := d.Owner.QueryRow(t.Context(), `SELECT max(id) FROM bot_messages WHERE bot_id = $1`, chief.ID).Scan(&msg); err != nil {
				t.Fatal(err)
			}
			for i, row := range [][3]string{
				{"outliner", bot.OutlinerProposalURI, `{"proposalId":"` + exampleProposal + `"}`},
				{"outliner", bot.OutlinerProposalURI, `{"list":true}`},
				// rows no capture writes: each stays without a card
				{"outliner", bot.OutlinerProposalURI, `{"proposalId":"../../evil"}`},
				{"outliner", bot.OutlinerProposalURI, `{"proposalId":"` + exampleProposal + `","list":true}`},
				{"outliner", bot.OutlinerProposalURI, `{"url":"https://elsewhere.example.net/proposals/card"}`},
				{"outliner", "ui://outliner/other", `{"list":true}`},
			} {
				if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result, created_at)
					SELECT account_id, bot_id, thread_id, id, $2, $3, 'review_proposals', $4::jsonb, now() + $5 * interval '1 second' FROM bot_messages WHERE id = $1`, msg, row[0], row[1], row[2], i); err != nil {
					t.Fatal(err)
				}
			}
			_, r := openBotStream(t, serve(t, h), ts.cookie, "/api/bots/chief/stream", "")
			var log runStreamLog
			log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
			var got []string
			for _, f := range log.of("message") {
				var m botStreamMessage
				if err := json.Unmarshal([]byte(f.Data), &m); err != nil {
					t.Fatal(err)
				}
				for _, card := range m.Cards {
					if card.Server != bot.MCPServerOutliner || len(card.StructuredContent) > 0 {
						t.Errorf("card = %+v, want the Outliner's, with nothing else", card)
					}
					got = append(got, card.AppURL)
				}
			}
			if len(got) != len(c.want) || (len(got) == 2 && (got[0] != c.want[0] || got[1] != c.want[1])) {
				t.Errorf("cards = %q, want %q", got, c.want)
			}
			if boot := bootOf(t, h, "/bots/chief"); boot.Outliner != c.setting {
				t.Errorf("the page is told of %q, want %q", boot.Outliner, c.setting)
			}
		})
	}
}
