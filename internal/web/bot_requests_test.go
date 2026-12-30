package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestRequestRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"guide","name":"Guide","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != 201 {
		t.Fatal(rec.Body)
	}
	var messages []bot.Message
	for _, word := range []string{"Find the route", "Check opening hours", "Pack a lunch"} {
		rec := call(t, h, http.MethodPost, "/api/bots/guide/messages", fmt.Sprintf(`{"text":%q}`, word), sameOriginFetch)
		if rec.Code != 201 {
			t.Fatal(rec.Body)
		}
		var m bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &m)
		messages = append(messages, m)
	}
	turn := messages[0].TurnID
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, turn, "host-1", "agent-a"); err != nil {
		t.Fatal(err)
	}
	path := "/api/bot-turns/" + turn
	closeOne := func(op, why string, index, code int) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, path+"/request", fmt.Sprintf(`{"op":%q,"id":%d,"why":%q}`, op, messages[index].ID, why), hostJSON(key))
		if rec.Code != code {
			t.Fatalf("%s: %d %s", op, rec.Code, rec.Body)
		}
	}
	closeOne("drop", " ", 1, 400)
	closeOne("done", "Route found", 0, 200)
	closeOne("drop", "Closed <today>", 1, 200)
	closeOne("done", "Too late", 1, 409)
	if rec := call(t, h, http.MethodPost, "/api/bots/guide/requests/dismiss", fmt.Sprintf(`{"id":%d}`, messages[2].ID), sameOriginFetch); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body)
	}
	for _, body := range []string{`{"text":"Looking","ack":true}`, `{"text":"Here is the map."}`, `{"text":"And a key."}`} {
		if rec := call(t, anon(h), http.MethodPost, path+"/reply", body, hostJSON(key)); rec.Code != 201 {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/bots/guide", nil)
	rows, err := ts.srv.readBotMessages(t.Context(), req, viewer{pool: d.Owner, acct: ts.acct}, messages[0].ThreadID, 0, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var shown int
	for _, row := range rows {
		if strings.Contains(row.HTML, "Dropped request") {
			shown++
			if row.Body != "Here is the map." || !strings.Contains(row.HTML, "Closed &lt;today&gt;") {
				t.Fatalf("drop on %q: %s", row.Body, row.HTML)
			}
		}
	}
	if shown != 1 {
		t.Fatalf("saw %d drop explanations", shown)
	}
	var unseen int
	count := func(want int) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM bot_unseen_request_drops`).Scan(&unseen); err != nil || unseen != want {
			t.Fatalf("unseen drops %d, want %d: %v", unseen, want, err)
		}
	}
	count(1)
	if rec := call(t, h, http.MethodPost, "/api/bots/guide/requests/dismiss", fmt.Sprintf(`{"id":%d,"seen":true}`, messages[1].ID), sameOriginFetch); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body)
	}
	count(0)
	var got string
	if err := d.Owner.QueryRow(t.Context(), `SELECT string_agg(r.state||'/'||r.ended_by_kind||coalesce('/'||m.body,''),',' ORDER BY r.asked_message_id)
 FROM bot_requests r LEFT JOIN bot_messages m ON m.id=r.shown_message_id
 WHERE r.ended_by_kind='owner' OR r.ended_by_id=$1 AND r.show_drop=(r.state='dropped')`, turn).Scan(&got); err != nil || got != "done/bot,dropped/bot/Here is the map.,dropped/owner" {
		t.Fatalf("decisions: %q (%v)", got, err)
	}
}

// oldRequests is old requests of bot guide's, whose end is unknown, and the turn of bot reader that has read them.
type oldRequests struct {
	t      *testing.T
	h      http.Handler
	d      dbtest.DB
	key    string
	old    []bot.Message
	reader bot.Message // the message its turn runs for, a request of its own
}

func newOldRequests(t *testing.T) *oldRequests {
	t.Helper()
	h, d := dbServer(t)
	ts := h.(*testServer)
	o := &oldRequests{t: t, h: h, d: d, key: keyOf(t, h, "host-1")}
	post := func(slug, text string) bot.Message {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", fmt.Sprintf(`{"text":%q}`, text), sameOriginFetch)
		if rec.Code != 201 {
			t.Fatal(rec.Code, rec.Body)
		}
		var m bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &m)
		return m
	}
	for _, slug := range []string{"guide", "reader"} {
		if rec := call(t, h, http.MethodPost, "/api/bots", fmt.Sprintf(`{"slug":%q,"name":"Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, slug), sameOriginFetch); rec.Code != 201 {
			t.Fatal(rec.Body)
		}
	}
	o.old = []bot.Message{post("guide", "Find the route"), post("guide", "Nice view")}
	o.exec(`UPDATE bot_turns SET status='canceled',finished_at=now(),settled_at=now()`)
	o.exec(`UPDATE bot_requests SET state='unknown',historical=true`)
	o.reader = post("reader", "Read the old notes")
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, o.reader.TurnID, "host-1", "agent-a"); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o *oldRequests) exec(sql string, args ...any) {
	o.t.Helper()
	if _, err := o.d.Owner.Exec(o.t.Context(), sql, args...); err != nil {
		o.t.Fatal(err)
	}
}

// sends posts body to the reader's turn and wants code with want in the answer.
func (o *oldRequests) sends(body string, code int, want string) {
	o.t.Helper()
	rec := call(o.t, anon(o.h), http.MethodPost, "/api/bot-turns/"+o.reader.TurnID+"/request", body, hostJSON(o.key))
	if rec.Code != code || !strings.Contains(rec.Body.String(), want) {
		o.t.Fatalf("%s: %d %s, want %d %s", body, rec.Code, rec.Body, code, want)
	}
}

// settles posts body about request id twice: the second time it is so already.
func (o *oldRequests) settles(id int64, body string) {
	o.t.Helper()
	o.sends(body, 200, fmt.Sprintf(`{"id":%d}`, id))
	o.sends(body, 200, fmt.Sprintf(`{"id":%d,"already":true}`, id))
}

func TestRequestRouteRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()
	o := newOldRequests(t)
	o.sends(fmt.Sprintf(`{"op":"close","id":%d,"why":"x"}`, o.old[0].ID), 400, "no request command")
	o.sends(fmt.Sprintf(`{"op":"drop","id":%d,"why":"x","old":true}`, o.reader.ID), 400, "does not settle an old request")
	o.sends(fmt.Sprintf(`{"op":"done","id":%d,"why":"x","carier":"guide"}`, o.reader.ID), 400, "unknown field")
}
