package web

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A page that shows a saved copy says which messages it has, and is sent only those that say anything else by
// now, or that it lacks; with the ones it is told to keep, it has just what a page without a copy is sent.
func TestBotStreamSendsWhatASavedCopyLacks(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`DELETE FROM bot_messages WHERE bot_id = $1`, chief.ID)
	exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
		SELECT account_id, id, $2, CASE WHEN n % 3 = 0 THEN 'user' ELSE 'bot' END, 'bot', 'bot:helper:turn:x', 'Entry ' || n
		FROM bots, generate_series(1, 105) n WHERE id = $1 ORDER BY n`, chief.ID, chief.DefaultThreadID)
	srv, cookie := serve(t, h), h.(*testServer).cookie
	open := func(have string) (kept []int64, msgs []botStreamMessage) {
		t.Helper()
		_, r := openBotStream(t, srv, cookie, "/api/bots/chief/stream?thread="+chief.DefaultThreadID+have, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		if k := log.of("kept"); len(k) > 0 {
			kept = decodeFrame[botStreamKept](t, k[0]).IDs
		} else if have != "" {
			t.Error("nothing said of what it has")
		}
		for _, f := range log.of("message") {
			msgs = append(msgs, decodeFrame[botStreamMessage](t, f))
		}
		return kept, msgs
	}
	_, copied := open("")
	if len(copied) != botStreamTail {
		t.Fatalf("%d messages", len(copied))
	}
	have := func(msgs []botStreamMessage) string {
		var all []string
		for _, m := range msgs {
			all = append(all, fmt.Sprintf("%d.%s", m.ID, m.Rev))
		}
		return "&have=" + strings.Join(all, ",")
	}
	// check opens with the copy, and answers the messages that were sent
	check := func(what string, copied []botStreamMessage) []int64 {
		t.Helper()
		kept, sent := open(have(copied))
		_, want := open("")
		var got []botStreamMessage
		for _, m := range copied {
			if slices.Contains(kept, m.ID) {
				got = append(got, m)
			}
		}
		var ids []int64
		for _, m := range sent {
			got, ids = append(got, m), append(ids, m.ID)
			if slices.Contains(kept, m.ID) {
				t.Errorf("%s: %d is sent and kept", what, m.ID)
			}
		}
		slices.SortFunc(got, func(a, b botStreamMessage) int { return int(a.ID - b.ID) })
		if g, w := fmt.Sprintf("%+v", dropPointers(got)), fmt.Sprintf("%+v", dropPointers(want)); g != w {
			t.Errorf("%s: with what it kept, the page has\n%s\nwant\n%s", what, g, w)
		}
		return ids
	}
	if got := check("nothing changed", copied); len(got) != 0 {
		t.Errorf("sent %v again", got)
	}
	first := slices.Clone(copied)
	at := func(i int) int64 { return first[i].ID }

	exec(`UPDATE bot_messages SET body = 'Entry, corrected' WHERE id = $1`, at(3))
	exec(`DELETE FROM bot_messages WHERE id = $1`, at(5))
	exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, id, $2, 'bot', 'bot', 'x', 'Late' FROM bots WHERE id = $1`, chief.ID, chief.DefaultThreadID)
	exec(`INSERT INTO bot_owner_posts (account_id, bot_id, thread_id, reason, status, title, body, message_id, posted_at)
		SELECT account_id, bot_id, thread_id, 'decision', 'posted', 'Which day?', 'Which day?', id, now() FROM bot_messages WHERE id = $1`, at(7))
	ts := h.(*testServer)
	_, _, _, tok := seedCardTestTargets(t, ts, ts.acct.ID)
	exec(`INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
		SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', $2::jsonb FROM bot_messages WHERE id = $1`,
		at(10), `{"id":"`+tok+`","agentTokenURL":"https://example.com/agent-tokens#token-`+tok+`"}`)
	sent := check("an edit, a removal, a new one, a post and a card", copied)
	if len(sent) != 4 || !slices.Contains(sent, at(3)) || !slices.Contains(sent, at(7)) || !slices.Contains(sent, at(10)) {
		t.Errorf("sent %v, want %d, %d, %d and the new one", sent, at(3), at(7), at(10))
	}

	_, copied = open("")
	exec(`UPDATE bot_owner_posts SET status = 'withdrawn', closed_at = now()`)
	if sent := check("a post withdrawn", copied); !slices.Contains(sent, at(7)) {
		t.Errorf("sent %v, want %d", sent, at(7))
	}
	exec(`UPDATE bots SET name = 'Helping hand' WHERE slug = 'helper'`)
	if sent := check("a sender's new name", copied); len(sent) < 30 {
		t.Errorf("sent %d messages again, want all that it wrote", len(sent))
	}
	// what is not what the server ever said is as not there
	copied[20].Rev = "x"
	if sent := check("a rev of its own making", copied); !slices.Contains(sent, copied[20].ID) {
		t.Errorf("sent %v, want %d", sent, copied[20].ID)
	}
	if kept, all := open("&have=,.,1,a.b,9999999.x"); len(kept) != 0 || len(all) != botStreamTail {
		t.Errorf("kept %v and sent %d for nonsense", kept, len(all))
	}
	// a stream that goes on after a message has nothing to compare
	_, r := openBotStream(t, srv, cookie, fmt.Sprintf("/api/bots/chief/stream?after_event_id=%d%s", at(90), have(copied)), "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	if len(log.of("kept")) != 0 {
		t.Error("a stream that resumes says what is kept")
	}
}

// dropPointers is msgs as text can be compared: a card's address is signed anew each time.
func dropPointers(msgs []botStreamMessage) (out []string) {
	for _, m := range msgs {
		post := ""
		if m.Post != nil {
			post = m.Post.ID + m.Post.Status
		}
		cards := len(m.Cards)
		m.Cards, m.Post, m.WaitedUntil, m.CopyOf = nil, nil, nil, nil
		if cards > 0 {
			m.Rev = ""
		}
		out = append(out, fmt.Sprintf("%+v %s %d cards", m, post, cards))
	}
	return out
}
