package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// needsRows are the Needs you rows the Bots page starts with.
func needsRows(t *testing.T, h http.Handler) []needsYouRow {
	t.Helper()
	return bootOf(t, h, "/bots").Needs.Items
}

func needOf(rows []needsYouRow, id string) *needsYouRow {
	if i := slices.IndexFunc(rows, func(r needsYouRow) bool { return r.ID == id }); i >= 0 {
		return &rows[i]
	}
	return nil
}

// needsProposal has host key's agent propose a run of wf, and is the proposal's id.
func needsProposal(t *testing.T, h http.Handler, key, wf, summary string, more map[string]any, headers map[string]string) string {
	t.Helper()
	body := map[string]any{"operation": "run", "workflowId": wf, "summary": summary, "input": "Do the made-up job"}
	for k, v := range more {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	hdr := hostJSON(key)
	for k, v := range headers {
		hdr[k] = v
	}
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(b), hdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	return out.ID
}

// The list has one row for each thing that waits on the owner, newest first, in plain words, and none
// for what does not; what waits for over a week is marked older. A bot's running goal hides no other.
func TestNeedsYouHasARowForEachAsk(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	if got := bootOf(t, h, "/bots").Needs; len(got.Items) != 0 || got.Total != 0 || got.Recent != 0 {
		t.Fatalf("with nothing waiting: %+v", got)
	}
	wf := fixedWorkflow(t, h)
	b, turn := startedBotTurn(t, h, "fern")
	thread := b.DefaultThreadID

	goal := func(title, status, question, ago string) string {
		return needsValue[string](t, d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by, updated_at)
			SELECT account_id, id, $2, $3, 'o', $4, $5, 'owner', now() - $6::interval FROM bots WHERE id = $1 RETURNING id::text`, b.ID, thread, title, status, question, ago)
	}
	asks := goal("Plan the beds", "needs_input", "Which **bed** first?\n\n- north\n- south", "1 hour")
	runs := goal("Water the plants", "active", "", "1 minute")
	old := goal("Pick a colour", "needs_input", "Red or blue?", "8 days")
	prop := needsProposal(t, h, key, wf, "Print the garden signs", nil, nil)
	run := askedRun(t, h, host, key, wf, "the made-up job", "agent-a")
	perm := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["input"],"ttl":"2h","reason":"Answer while you garden"}`)
	needsExec(t, d, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its computer went away', finished_at = now() - interval '2 hours' WHERE id = $1`, turn)

	boot := bootOf(t, h, "/bots")
	rows := boot.Needs.Items
	if len(rows) != 6 || boot.Needs.Total != 6 || boot.Needs.Recent != 5 {
		t.Fatalf("rows = %+v", rows)
	}
	type want struct{ kind, asker, text, action string }
	msg := needsValue[string](t, d, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'user'`, turn)
	for id, w := range map[string]want{
		asks:    {"goal", b.Name, "Which bed first? north south", "answer"},
		old:     {"goal", b.Name, "Red or blue?", "answer"},
		prop:    {"proposal", "An agent", "Start " + needsValue[string](t, d, `SELECT name FROM workflows WHERE id = $1`, wf) + ": Print the garden signs. Prompt: “Do the made-up job”", "decide"},
		perm.ID: {"permission", "An agent", "May I answer asks for The made-up job, for 2 hours? Answer while you garden", "decide"},
		run:     {"run", needsValue[string](t, d, `SELECT name FROM workflows WHERE id = $1`, wf), "The made-up job: Go ahead with the made-up job?", "answer"},
		turn:    {"failed", b.Name, "Could not answer you: “" + msg + "”", "retry"},
	} {
		r := needOf(rows, id)
		if r == nil {
			t.Errorf("no row for the %s: %+v", w.kind, rows)
			continue
		}
		if got := (want{r.Kind, r.Asker, r.Text, r.Action}); got != w {
			t.Errorf("row = %+v, want %+v", got, w)
		}
		if r.Link != "" || r.Card != nil {
			t.Errorf("expected no link or live card on the initial %s row", w.kind)
		}
		if r.Older != (id == old) {
			t.Errorf("%s: older = %v", w.kind, r.Older)
		}
	}
	if needOf(rows, runs) != nil {
		t.Error("a running goal is listed")
	}
	if rows[len(rows)-1].ID != old || !slices.IsSortedFunc(rows, func(a, b needsYouRow) int { return b.AskedAt.Compare(a.AskedAt) }) {
		t.Errorf("not newest first: %+v", rows)
	}
	if r := needOf(rows, asks); r != nil && (r.BotID != b.ID || r.ThreadID != thread) {
		t.Errorf("the goal's chat = %+v", r)
	}

	// Another account sees none of it.
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "someone-else"))
	_, r2 := openBotStream(t, serve(t, h), other, "/api/bots/stream", "")
	var log runStreamLog
	if got := decodeFrame[needsYou](t, log.read(t, r2, func(f sseFrame) bool { return f.Event == "needs" })); len(got.Items) != 0 {
		t.Fatalf("another account sees %+v", got)
	}
}

func TestNeedsYouInitialReviewLinks(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	schedule := s.ScheduleOf(t)
	signoff := s.Card(t, "signoff", "short", "").ID
	rows := needsRows(t, s.Handler)
	for id, kind := range map[string]string{schedule: "schedule", signoff: "run"} {
		r := needOf(rows, id)
		if r == nil || r.Kind != kind || r.Action != "review" || r.Link != "" || r.Card != nil {
			t.Errorf("expected %s review with no link or live card, got %+v", kind, r)
		}
	}

	commsDemoInBothChats(t, func(t *testing.T, h http.Handler, turn string, host map[string]string, on bool) {
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/post", `{"channel":"general","topic":"Garden","text":"@owner shall I water?","new":true,"kind":"money"}`, host)
		if rec.Code != http.StatusCreated {
			t.Fatalf("post = %d %s", rec.Code, rec.Body)
		}
		rows := needsRows(t, h)
		if len(rows) != 1 {
			t.Fatalf("expected one question, got %+v", rows)
		}
		r := rows[0]
		kind, action, link := "topic", "review", "/bots/channels/general/"+r.ID
		if on {
			kind, action, link = "decision", "answer_post", ""
		}
		if r.Kind != kind || r.Action != action || r.Link != link || r.Card != nil {
			t.Errorf("expected %s with action %q and link %q before the stream, got %+v", kind, action, link, r)
		}
	})
}

// What the row does not show in full is shown before it is settled there (preview), and what needs a
// closer look is never settled on the row: it opens its page.
func TestNeedsYouSettlesOnTheRowOnlyWhatIsPlain(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	run := askedRun(t, h, host, key, wf, "the made-up job", "agent-a")
	action := func(id string) string {
		t.Helper()
		r := needOf(needsRows(t, h), id)
		if r == nil {
			t.Fatalf("no row for %s", id)
		}
		if r.Link != "" || r.Card != nil {
			t.Errorf("expected no link or live card for %s %s", r.Kind, r.Action)
		}
		return r.Action
	}

	plain := needsProposal(t, h, key, wf, "Print the signs", nil, nil)
	if got := action(plain); got != "decide" {
		t.Errorf("a plain run = %s", got)
	}
	for name, c := range map[string]struct {
		summary string
		more    map[string]any
		want    string
	}{
		"whose prompt is its summary":   {"Print the signs", map[string]any{"input": "Print the  signs"}, "decide"},
		"whose prompt is longer":        {"Print the signs", map[string]any{"input": strings.Repeat("Then paint them. ", 20)}, "preview"},
		"whose words are many":          {strings.Repeat("long ", 50), nil, "preview"},
		"whose link would not show":     {"Print the signs", map[string]any{"input": "Print [these](https://example.com/signs)"}, "preview"},
		"in another repository":         {"Print the signs", map[string]any{"repo": "/w/app"}, "preview"},
		"on whichever computer is free": {"Print the signs", map[string]any{"host": "auto"}, "preview"},
	} {
		if got := action(needsProposal(t, h, key, wf, c.summary, c.more, nil)); got != c.want {
			t.Errorf("a run %s = %s, want %s", name, got, c.want)
		}
	}
	secret := needsProposal(t, h, key, wf, "Post the signs", nil, nil)
	needsExec(t, d, `UPDATE workflow_proposals SET secret_slots = '[{"name":"EXAMPLE_TOKEN"}]' WHERE id = $1`, secret)
	if got := action(secret); got != "review" {
		t.Errorf("a run that asks for a secret = %s", got)
	}
	needsExec(t, d, `UPDATE hosts SET ephemeral = true WHERE name = 'host-1'`)
	needsExec(t, d, `UPDATE workflow_proposals SET host = 'host-1' WHERE id = $1`, plain)
	if got := action(plain); got != "review" {
		t.Errorf("a run on a burst devbox = %s", got)
	}
	needsExec(t, d, `UPDATE workflow_proposals SET operation = 'create', workflow_id = NULL, host = '' WHERE id = $1`, plain)
	if got := action(plain); got != "review" {
		t.Errorf("a change to a workflow = %s", got)
	}

	for name, c := range map[string]struct{ body, want string }{
		"one run":        {`{"scope":"run","scopeValue":"` + run + `","actions":["input","approve","deny"],"ttl":"24h","reason":"r"}`, "decide"},
		"for long":       {`{"scope":"run","scopeValue":"` + run + `","actions":["input"],"ttl":"25h","reason":"r"}`, "review"},
		"wide":           {`{"scope":"all","actions":["input"],"ttl":"1h","reason":"r"}`, "review"},
		"a workflow":     {`{"scope":"workflow","scopeValue":"` + wf + `","actions":["input"],"ttl":"1h","reason":"r"}`, "review"},
		"starts runs":    {`{"scope":"workflows","workflows":["` + wf + `"],"actions":["launch"],"ttl":"1h","reason":"r"}`, "review"},
		"many words":     {`{"scope":"run","scopeValue":"` + run + `","actions":["input"],"ttl":"1h","reason":"` + strings.Repeat("long ", 50) + `"}`, "preview"},
		"odd minutes":    {`{"scope":"run","scopeValue":"` + run + `","actions":["input"],"ttl":"150m","reason":"r"}`, "decide"},
		"makes anything": {`{"scope":"all","actions":["create"],"ttl":"1h","reason":"r"}`, "review"},
	} {
		if got := action(requestAgentToken(t, h, key, c.body).ID); got != c.want {
			t.Errorf("a permission %s = %s, want %s", name, got, c.want)
		}
	}

	if n := needsValue[int](t, d, `SELECT count(*) FROM needs_you WHERE kind = 'permission' AND title LIKE '%, for 150 minutes?'`); n != 1 {
		t.Error("a permission for two and a half hours does not say so")
	}

	// A run that waits for a secret, or for sign-off, is settled on its page.
	needsExec(t, d, `UPDATE workflow_runs SET status = 'parked_signoff' WHERE id = $1`, run)
	if got := action(run); got != "review" {
		t.Errorf("a sign-off = %s", got)
	}
}

// A failed message goes from the list once the owner writes to that bot again, in any thread, or says
// Never mind; another bot's, or one written before it failed elsewhere, changes nothing.
func TestNeedsYouDropsAFailedMessage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	b, turn := startedBotTurn(t, h, "fern")
	other, _ := startedBotTurn(t, h, "maple")
	fail := func(turn string) {
		t.Helper()
		needsExec(t, d, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its computer went away', finished_at = now() WHERE id = $1`, turn)
	}
	listed := func(turn string) bool {
		t.Helper()
		return needOf(needsRows(t, h), turn) != nil
	}
	thread := func(slug string) string {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/bots/"+slug+"/threads", `{"title":"Side plan"}`, sameOriginFetch)
		var out struct {
			ID string `json:"id"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		return out.ID
	}
	write := func(slug, thread, text string) string {
		t.Helper()
		body := fmt.Sprintf(`{"text":%q,"threadId":%q,"notAnswer":true}`, text, thread)
		if rec := call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("message = %d %s", rec.Code, rec.Body)
		}
		return needsValue[string](t, d, `SELECT turn_id::text FROM bot_messages WHERE body = $1`, text)
	}
	side := thread("fern")
	write("fern", side, "While that one runs")
	fail(turn)
	if !listed(turn) {
		t.Fatal("a failed message is not listed")
	}
	write("maple", other.DefaultThreadID, "Hello Maple")
	if !listed(turn) {
		t.Error("a message to another bot, or one from before it failed, took it off the list")
	}
	late := write("fern", side, "And now?")
	if listed(turn) {
		t.Error("still listed after the owner wrote to the bot in another thread")
	}

	// Never mind: for good, on every device, and only for a message of this bot's that failed.
	at := "/api/bots/fern/turns/" + late + "/dismiss"
	if rec := call(t, h, http.MethodPost, at, `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("dismiss one that did not fail = %d %s", rec.Code, rec.Body)
	}
	fail(late)
	if !listed(late) {
		t.Fatal("the second failed message is not listed")
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/maple/turns/"+late+"/dismiss", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("dismiss another bot's = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, at, `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden && rec.Code != http.StatusSeeOther {
		t.Errorf("dismiss when signed out = %d", rec.Code)
	}
	for range 2 {
		if rec := call(t, h, http.MethodPost, at, `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("dismiss = %d %s", rec.Code, rec.Body)
		}
	}
	if listed(late) {
		t.Error("still listed after Never mind")
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_turns WHERE bot_id = $1 AND dismissed_at IS NOT NULL`, b.ID); n != 1 {
		t.Errorf("%d turns are dismissed, want 1", n)
	}
}

// Retry on a failed message's row is the chat's own Retry: a new turn has the message and passes over
// the model whose provider failed, and the row goes. When that fails too, it is the one row, until it
// is answered.
func TestNeedsYouRetriesAFailedMessage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	b, first := startedBotTurn(t, h, "fern")
	fail := func(turn string) {
		t.Helper()
		needsExec(t, d, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'API Error: 529 Overloaded', provider = 'claude', model = 'example-model',
			host = 'host-1', started_at = now(), finished_at = now(), settled_at = now() WHERE id = $1`, turn)
	}
	listed := func() []string {
		t.Helper()
		ids := []string{}
		for _, r := range needsRows(t, h) {
			if r.Kind == "failed" {
				ids = append(ids, r.ID)
			}
		}
		return ids
	}
	fail(first)
	if got := listed(); !slices.Equal(got, []string{first}) {
		t.Fatalf("listed = %v, want the failed turn %s", got, first)
	}
	at := "/api/bots/fern/turns/" + first + "/retry"
	if rec := call(t, h, http.MethodPost, at, `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body)
	}
	if got := listed(); len(got) != 0 {
		t.Errorf("still listed while it is tried again: %v", got)
	}
	second := needsValue[string](t, d, `SELECT t.id::text FROM bot_turns t JOIN bot_messages m ON m.turn_id = t.id AND m.role = 'user'
		WHERE t.retry_of_turn_id = $1 AND t.status = 'queued' AND t.exclude_model = 'claude/example-model'`, first)
	fail(second)
	if got := listed(); !slices.Equal(got, []string{second}) {
		t.Fatalf("listed = %v, want only the failed retry %s", got, second)
	}
	needsExec(t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
		SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'fern', 'All right.', id FROM bot_turns WHERE id = $1 AND bot_id = $2`, second, b.ID)
	if got := listed(); len(got) != 0 {
		t.Errorf("an answered message is listed: %v", got)
	}
}

// An answer to a goal that has to wait for another of the bot's has no turn yet, but the owner has
// written to the bot all the same.
func TestNeedsYouDropsAFailedMessageForAQueuedAnswer(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	b, turn := startedBotTurn(t, h, "fern")
	needsExec(t, d, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its computer went away', finished_at = now() - interval '1 minute' WHERE id = $1`, turn)
	rec := call(t, h, http.MethodPost, "/api/bots/fern/threads", `{"title":"Side plan"}`, sameOriginFetch)
	var side struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &side)
	needsExec(t, d, `UPDATE bots SET max_goals = 1 WHERE id = $1`, b.ID)
	for title, status := range map[string]string{"Water the plants": "active", "Plan the beds": "needs_input"} {
		needsExec(t, d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by, updated_at)
			SELECT account_id, id, $2, $3, 'o', $4, 'Which bed?', 'owner', now() FROM bots WHERE id = $1`, b.ID, side.ID, title, status)
	}
	if needOf(needsRows(t, h), turn) == nil {
		t.Fatal("the failed message is not listed")
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/fern/messages", fmt.Sprintf(`{"text":"The north one","threadId":%q}`, side.ID), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	if !needsValue[bool](t, d, `SELECT turn_id IS NULL FROM bot_messages WHERE body = 'The north one'`) {
		t.Fatal("the answer did not have to wait")
	}
	if needOf(needsRows(t, h), turn) != nil {
		t.Error("the failed message is still listed")
	}
}

// A proposal that another bot or agent decides with its session or token is news to its asker, who
// hears who decided; one that decided its own knows, and a withdrawal is told to no one.
func TestAskersAreToldOfAnotherAgentsDecision(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	fern, fernTurn := startedBotTurn(t, h, "fern")
	maple, mapleTurn := startedBotTurn(t, h, "maple")
	needsExec(t, d, `UPDATE bots SET name = 'Maple the Reviewer' WHERE id = $1`, maple.ID)
	const session = `{"op":"request","scope":"all","actions":["proposal-approve","proposal-reject","proposal-withdraw"],"ttl":"1d","reason":"Review"}`
	grantBotSession(t, h, key, fernTurn, session)
	grantBotSession(t, h, key, mapleTurn, session)
	_, token := issueAgentTokenGranting(t, h, key, `{"scope":"all","actions":["proposal-reject"],"ttl":"1h","reason":"Review"}`, `{}`)
	agent := needsValue[string](t, d, `SELECT id FROM agents WHERE host = 'host-1' ORDER BY id LIMIT 1`)
	needsExec(t, d, `UPDATE agents SET title = 'Garden reviewer' WHERE host = 'host-1' AND id = $1`, agent)
	heard := func(id string) []string {
		t.Helper()
		for range 2 { // telling again changes nothing
			if err := h.(*testServer).srv.wf.TellAskers(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		return needsValue[[]string](t, d, `SELECT coalesce(array_agg(body), '{}') FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system' AND body LIKE '%' || $2 || '%'`, fern.ID, id)
	}
	knownTurn(t, d, fernTurn, knownFiler)
	knownTurn(t, d, mapleTurn, "agent-of-maple")
	propose := func(summary string) string {
		t.Helper()
		return proposeRunAs(t, h, key, wf, summary, "Do it", knownFiler, "bot:fern", "")
	}
	by := func(turn, id, op, body string) {
		t.Helper()
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/"+op, body, hostJSON(key)); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", op, rec.Code, rec.Body)
		}
	}
	told := func(what, id string, want ...string) {
		t.Helper()
		got := heard(id)
		if len(got) != 1 {
			t.Errorf("%s: told %d times", what, len(got))
			return
		}
		for _, w := range want {
			if !strings.Contains(got[0], w) {
				t.Errorf("%s: %q does not say %q", what, got[0], w)
			}
		}
		if strings.Contains(got[0], "Zach approved") || strings.Contains(got[0], "Zach did not") || strings.Contains(got[0], "Zach wrote") {
			t.Errorf("%s: %q says the owner decided", what, got[0])
		}
	}

	approved := propose("Print the signs")
	by(mapleTurn, approved, "approve", `{}`)
	told("approved by a bot", approved, "Maple the Reviewer approved your proposal",
		needsValue[string](t, d, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, approved))
	rejected := propose("Paint the signs")
	by(mapleTurn, rejected, "reject", `{"reason":"Use the blue paper"}`)
	told("rejected by a bot", rejected, "Maple the Reviewer did not approve your proposal", "Maple the Reviewer wrote: Use the blue paper")
	byAgent := propose("Post the signs")
	headers := launchJSON(token, "")
	headers[workflow.AgentHeader] = agent
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+byAgent+"/reject", `{"reason":"Too many"}`, headers); rec.Code != http.StatusOK {
		t.Fatalf("reject = %d %s", rec.Code, rec.Body)
	}
	told("rejected by an agent", byAgent, "Garden reviewer did not approve your proposal", "Garden reviewer wrote: Too many")

	own := propose("Fold the signs")
	by(fernTurn, own, "reject", `{"reason":"Not needed"}`)
	if got := heard(own); len(got) != 0 {
		t.Errorf("told of its own decision: %q", got)
	}
	gone := propose("Burn the signs")
	by(mapleTurn, gone, "withdraw", `{"reason":"Not needed"}`)
	if got := heard(gone); len(got) != 0 {
		t.Errorf("told of a withdrawal: %q", got)
	}
}

// Whoever asks goes by the name people know it by, never by what it wrote to identify itself, and a
// bot that only its words name hears the decision too.
func TestNeedsYouNamesTheAsker(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	b, turn := startedBotTurn(t, h, "fern")
	needsExec(t, d, `UPDATE bots SET name = 'Fern of the Garden' WHERE id = $1`, b.ID)
	proposed := map[string]string{}
	for by, want := range map[string]string{
		"bot/fern turn " + turn:                           "Fern of the Garden",
		"bot/fern (turn " + turn + "): the signs are due": "Fern of the Garden",
		"bot:fern":                       "Fern of the Garden",
		"bot/fern":                       "Fern of the Garden",
		"bot/renamed-since turn " + turn: "Fern of the Garden",
		"bot/nobody turn 00000000-0000-4000-8000-000000000001": "An agent",
		"claude/example-model run 12":                          "An agent",
		"Garden helper":                                        "Garden helper",
		"":                                                     "An agent",
	} {
		id := needsProposal(t, h, key, wf, "Print the signs", map[string]any{"proposedBy": by}, nil)
		proposed[by] = id
		r := needOf(needsRows(t, h), id)
		if r == nil {
			t.Fatalf("no row for %q", by)
		}
		if r.Asker != want {
			t.Errorf("proposed by %q: the row names %q, want %q", by, r.Asker, want)
		}
		if want == "Fern of the Garden" && r.BotID != b.ID {
			t.Errorf("proposed by %q: bot = %q", by, r.BotID)
		}
	}
	for by, thread := range map[string]string{"bot/fern turn " + turn: b.DefaultThreadID, "bot/fern": b.BackgroundThreadID} {
		id := proposed[by]
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/reject", `{"reason":"Not now"}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("reject = %d %s", rec.Code, rec.Body)
		}
		if n := needsValue[int](t, d, `SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND thread_id = $2 AND origin_class = 'system' AND body LIKE '%' || $3 || '%'`, b.ID, thread, id); n != 1 {
			t.Errorf("proposed by %q: the bot heard the decision %d times", by, n)
		}
	}
}

// A run's ask starts with its question or reason, not with the form it was filed on.
func TestNeedsYouAskWithoutItsForm(t *testing.T) {
	t.Parallel()
	for note, want := range map[string]string{
		"**Blocked by:** other: The shop is closed.\n\nWait or pick another?": "Job: The shop is closed. Wait or pick another?",
		"**Blocked by:** money (spending money)\n\nMay I buy the paint?":      "Job: May I buy the paint?",
		"**Blocked by:** scope-change: The shed is gone. Paint the fence?":    "Job: The shed is gone. Paint the fence?",
		"**Blocked by:** security (a real security risk)":                     "Job: a real security risk",
		"Which colour?\n\n**Blocked by:** other: not the start":               "Job: Which colour? Blocked by: other: not the start",
		"Blocked by the weather: wait?":                                       "Job: Blocked by the weather: wait?",
	} {
		if got := needsYouText("run", "Job", note); got != want {
			t.Errorf("%q = %q, want %q", note, got, want)
		}
	}
}

// The list on an open page follows what is asked and settled anywhere within 5 seconds, also when
// nothing tells the page of it. The stream's clock is the test's: the 5 seconds are the stream's own wait,
// whatever the machine is busy with.
func TestNeedsYouStreamsWithinFiveSeconds(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	ticks, asked := make(chan time.Time), make(chan time.Duration, 1)
	h.(*testServer).srv.needsLooks = func(every time.Duration) <-chan time.Time {
		asked <- every
		return ticks
	}
	resp, r := openBotStream(t, serve(t, h), h.(*testServer).cookie, "/api/bots/stream", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream = %d", resp.StatusCode)
	}
	var log runStreamLog
	next := func() needsYou {
		t.Helper()
		return decodeFrame[needsYou](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "needs" }))
	}
	if got := next(); len(got.Items) != 0 {
		t.Fatalf("first = %+v", got)
	}
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	every := <-asked
	// wait passes 5 seconds on the stream's clock, which starts anew just before them: the longest wait there is.
	wait := func() {
		t.Helper()
		if every > 5*time.Second {
			t.Fatalf("the stream looks every %s", every)
		}
		for at := every; at <= 5*time.Second; at += every {
			select {
			case ticks <- time.Time{}:
			case <-time.After(time.Minute):
				t.Fatal("the stream does not look")
			}
		}
	}
	id := needsProposal(t, h, key, wf, "Print the signs", nil, nil)
	wait()
	if got := next(); len(got.Items) != 1 || got.Items[0].ID != id {
		t.Fatalf("asked = %+v", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/reject", `{"reason":"Not now"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reject = %d %s", rec.Code, rec.Body)
	}
	wait()
	if got := next(); len(got.Items) != 0 {
		t.Fatalf("settled = %+v", got)
	}
}

// A run that an agent launched with its approval token asks that agent: the owner is neither alerted
// nor shown it for 30 minutes, then once. Without a token that can answer it is the owner's at once,
// as is one of their own runs, and a failure alerts as ever.
func TestAnAgentsRunAsksItsAgentFirst(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting)
	grant := func(actions string) string {
		_, token := issueAgentTokenGranting(t, h, key, `{"scope":"workflows","workflows":["`+wf+`"],"actions":`+actions+`,"ttl":"4h","reason":"Run the made-up job"}`, `{}`)
		return token
	}
	token := grant(`["launch","input"]`)
	// started has the host start the newest run's orchestrator, past what it is told of the runs before.
	started := func() {
		t.Helper()
		for {
			c := host.command()
			succeed(t, host, c, `{"workspaceId":"w-orch","agentId":"orch-1"}`)
			if c.Kind == hostclient.CreateWorkspaceKind {
				return
			}
		}
	}
	n := 0
	launched := func(token string) string {
		t.Helper()
		n++
		rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Sort the seeds","repo":"/w/app"}`, launchJSON(token, fmt.Sprint("k", n)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("launch = %d %s", rec.Code, rec.Body)
		}
		var out struct {
			RunID string `json:"runId"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		started()
		return out.RunID
	}
	asked := func(token string) string {
		t.Helper()
		run := launched(token)
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "By size or by colour?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		return run
	}
	// waits moves the run's ask back, for the database's clock and the server's alike.
	waits := func(run, ago string) {
		t.Helper()
		needsExec(t, d, `UPDATE workflow_run_events SET at = now() - $2::interval WHERE run_id = $1 AND kind = 'ask'`, run, ago)
		if err := h.(*testServer).srv.wf.SendAgentAskAlerts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, run string, listed bool, alerts int) {
		t.Helper()
		if got := needOf(needsRows(t, h), run) != nil; got != listed {
			t.Errorf("%s: listed = %v, want %v", what, got, listed)
		}
		if got := countRunAskNotifications(t, d, run); got != alerts {
			t.Errorf("%s: %d alerts, want %d", what, got, alerts)
		}
	}

	run := asked(token)
	check("just asked", run, false, 0)
	if got := readActivityWaitingOn(t, d, run); got != "the agent that started it" {
		t.Errorf("waits on %q", got)
	}
	waits(run, "29 minutes")
	check("after 29 minutes", run, false, 0)
	waits(run, "30 minutes")
	check("after 30 minutes", run, true, 1)
	waits(run, "50 minutes")
	check("later", run, true, 1)

	// The agent's token ends while the run waits: only the owner can answer now.
	lost := asked(token)
	needsExec(t, d, `UPDATE agent_approval_tokens SET revoked_at = now() WHERE revoked_at IS NULL`)
	waits(lost, "1 minute")
	check("its token revoked", lost, true, 1)

	check("a token that may not answer", asked(grant(`["launch"]`)), true, 1)
	mine := startRun(t, h, fixedWorkflow(t, h), "Water the beds")
	started()
	if code, msg := move(t, h, key, mine, map[string]string{"move": "ask", "note": "Now?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	check("the owner's own run", mine, true, 1)

	// A failure still alerts.
	failed := launched(grant(`["launch","input"]`))
	if code, msg := move(t, h, key, failed, map[string]string{"move": "fail", "why": "The seeds are gone"}); code != http.StatusOK {
		t.Fatalf("fail = %d %s", code, msg)
	}
	if got := needsValue[int](t, d, `SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "workflow-"+failed); got == 0 {
		t.Error("a failed run did not alert")
	}
}

// Whoever asked for a proposal or a permission is told of the decision, once, and goes on by itself: a
// bot in the thread it asked from, another agent in its own chat.
func TestAskersAreToldOfDecisions(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	agent := needsValue[string](t, d, `SELECT id FROM agents WHERE host = 'host-1' ORDER BY id LIMIT 1`)
	sent := func(id string) []string {
		t.Helper()
		rows, err := d.Owner.Query(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = $1 AND args->>'agentId' = $2 AND args->>'text' LIKE '%' || $3 || '%'`, hostclient.SendMessageKind, agent, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	decide := func(path, body string) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, path, body, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	tell := func() {
		t.Helper()
		if err := ts.srv.wf.TellAskers(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	// An agent's proposal, turned down with a reason, then reopened and approved.
	prop := needsProposal(t, h, key, wf, "Print the signs", nil, map[string]string{workflow.AgentHeader: agent})
	if got := needsValue[string](t, d, `SELECT filed_by_agent_id FROM workflow_proposals WHERE id = $1`, prop); got != agent {
		t.Fatalf("filed by %q, want %q", got, agent)
	}
	decide("/api/workflow-proposals/"+prop+"/reject", `{"reason":"Use the blue paper"}`)
	tell()
	got := sent(prop)
	if len(got) != 1 || !strings.Contains(got[0], "did not approve") || !strings.Contains(got[0], "Use the blue paper") {
		t.Fatalf("told of a rejection: %q", got)
	}
	decide("/api/workflow-proposals/"+prop+"/reopen", `{}`)
	tell()
	decide("/api/workflow-proposals/"+prop+"/approve", `{"revision":1}`)
	tell()
	run := needsValue[string](t, d, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop)
	if got = sent(prop); len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), run) {
		t.Fatalf("told of the approval: %q", got)
	}

	// An agent's token request: approved, it may claim it by itself first; then it is told to.
	perm := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"Answer asks"}`)
	needsExec(t, d, `UPDATE agent_approval_tokens SET requested_agent_id = $2 WHERE id = $1`, perm.ID, agent)
	decide("/api/agent-tokens/"+perm.ID+"/approve", `{}`)
	tell()
	if got := sent(perm.ID); len(got) != 0 {
		t.Fatalf("told before it could claim it: %q", got)
	}
	needsExec(t, d, `UPDATE agent_approval_tokens SET decided_at = decided_at - interval '1 minute' WHERE id = $1`, perm.ID)
	tell()
	tell()
	if got := sent(perm.ID); len(got) != 1 || !strings.Contains(got[0], "agent-token claim "+perm.ID) {
		t.Fatalf("told of its token: %q", got)
	}

	// A bot's request for a session, from its turn: a message in that chat, which it works on.
	b, turn := startedBotTurn(t, h, "fern")
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/agent-session", `{"op":"request","scope":"all","actions":["input"],"ttl":"1h","reason":"Answer asks"}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	decide("/api/agent-tokens/"+asked.ID+"/approve", `{}`)
	tell()
	var body, thread, kind string
	if err := d.Owner.QueryRow(t.Context(), `SELECT m.body, m.thread_id::text, t.kind FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id
		WHERE m.bot_id = $1 AND m.origin_class = 'system'`, b.ID).Scan(&body, &thread, &kind); err != nil {
		t.Fatal(err)
	}
	if thread != b.DefaultThreadID || kind != "message" || !strings.Contains(body, "Zach approved") || !strings.Contains(body, "nothing to claim") {
		t.Fatalf("the bot heard %q in %s (%s)", body, thread, kind)
	}

	// Its own withdrawal is no news to it.
	if n := needsValue[int](t, d, `SELECT count(*) FROM agent_approval_tokens WHERE asker_told_at IS NULL AND status <> 'pending'`); n != 0 {
		t.Errorf("%d decisions were left untold", n)
	}
}

// The list is planned once for each connection, not each time it is read: its view is large, and planning it
// took twice as long as running it.
func TestNeedsYouIsPlannedOnce(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	reader, err := ts.store.Reader(t.Context(), ts.acct)
	if err != nil {
		t.Fatal(err)
	}
	cfg := reader.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for range 3 {
		if _, err := readNeedsYou(t.Context(), pool); err != nil {
			t.Fatal(err)
		}
	}
	var generic, custom int
	if err := pool.QueryRow(t.Context(), `SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE statement = $1`, needsYouQuery).Scan(&generic, &custom); err != nil {
		t.Fatal(err)
	}
	if generic != 3 || custom != 0 {
		t.Errorf("read 3 times: a plan kept was used %d times and one made anew %d times", generic, custom)
	}
}
