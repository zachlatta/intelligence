package bot

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// wrote is a message in a thread of slug's: its main chat, or a new one titled thread.
func (f *engineFixture) wrote(slug, thread, role, author, text string, ack bool) int64 {
	f.t.Helper()
	f.clock.Add(time.Second)
	if thread == "" {
		thread = f.str(`SELECT h.id::text FROM bot_threads h JOIN bots b ON b.id=h.bot_id WHERE b.slug=$1 AND h.is_default`, slug)
	} else {
		thread = f.str(`WITH old AS (SELECT h.id FROM bot_threads h JOIN bots b ON b.id=h.bot_id WHERE b.slug=$1 AND h.title=$2),
 made AS (INSERT INTO bot_threads(account_id,bot_id,title) SELECT account_id,id,$2 FROM bots WHERE slug=$1 AND NOT EXISTS (SELECT 1 FROM old) RETURNING id)
 SELECT id::text FROM old UNION ALL SELECT id::text FROM made`, slug, thread)
	}
	return int64(f.count(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,author,body,ack,created_at)
 SELECT account_id,bot_id,id,$2,CASE WHEN $2='bot' THEN 'bot' ELSE $3 END,$3,$4,$5,$6 FROM bot_threads WHERE id=$1 RETURNING id`,
		thread, role, author, text, ack, f.clock.Now()))
}

// dated is message id, given another time than its number says.
func (f *engineFixture) dated(id int64, at time.Time) int64 {
	f.t.Helper()
	f.exec(`UPDATE bot_messages SET created_at=$2 WHERE id=$1`, id, at)
	return id
}

func TestRequestLinkRefusals(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	turn := f.reader()
	f.bot(f.bob, "other")
	before := f.wrote("chief", "", "bot", "turn:1", "Good morning.", false)
	early := f.wrote("chief", "", "bot", "turn:1", "Good morning again.", false)
	old := f.oldRequest("chief", "When does the ferry leave?")
	link := func(answer int64) RequestDecision { return RequestDecision{ID: old.ID, Op: "link", Answer: answer} }
	for _, c := range []struct {
		name   string
		answer int64
		status int
		words  string
	}{
		{"no answer named", 0, 400, "--answer"},
		{"no such message", 1 << 40, 404, "there is no message"},
		{"another account's", f.wrote("other", "", "bot", "turn:2", "At nine.", false), 404, "there is no message"},
		{"the owner's own", f.wrote("chief", "", "user", "owner", "I looked it up", false), 400, "not a bot's"},
		{"the server's note", f.wrote("chief", "", "bot", "goal-engine", "The goal stopped.", false), 400, "not a bot's"},
		{"an acknowledgment", f.wrote("chief", "", "bot", "turn:3", "Looking.", true), 400, "acknowledgment"},
		{"older than the request", before, 400, "not newer"},
		{"a later number, written before", f.dated(f.wrote("chief", "", "bot", "turn:7", "At nine.", false), old.CreatedAt.Add(-time.Hour)), 400, "not newer"},
		{"a later number, written at the same time", f.dated(f.wrote("chief", "", "bot", "turn:8", "At nine.", false), old.CreatedAt), 400, "not newer"},
		{"an earlier number, written after", f.dated(early, old.CreatedAt.Add(time.Hour)), 400, "not newer"},
		{"the request itself", old.ID, 400, "not a bot's"},
		{"between bots", f.wrote("chief", "Harbor", "bot", "turn:4", "At nine.", false), 400, "the owner"},
	} {
		t.Log(c.name)
		f.refusesRequest(turn, link(c.answer), c.status, c.words)
	}
	good := f.wrote("chief", "", "bot", "turn:5", "At nine.", false)
	for _, in := range []RequestDecision{
		{ID: old.ID, Op: "link", Answer: good, Why: strings.Repeat("a", 1001)},
		{ID: old.ID, Op: "done", Answer: good, Why: "Answered"},
	} {
		f.refusesRequest(turn, in, 400, "")
	}

	// The message is good, and the request is not: live, ended, or another account's.
	live := f.post("chief", "And the ferry back?")
	good = f.wrote("chief", "", "bot", "turn:6", "At six.", false)
	in := RequestDecision{ID: live.ID, Op: "link", Answer: good}
	f.refusesRequest(turn, in, 409, "is open")
	f.exec(`UPDATE bot_requests SET historical=true WHERE asked_message_id=$1`, live.ID)
	f.refusesRequest(turn, in, 409, "is open")
	f.exec(`UPDATE bot_requests SET state='done',ended_at=now(),ended_by_kind='answer',ended_by_id=$2 WHERE asked_message_id=$1`, live.ID, strconv.FormatInt(good, 10))
	f.refusesRequest(turn, in, 409, "is done")
	f.exec(`UPDATE bot_requests SET account_id=$2,state='unknown',historical=true,ended_at=NULL,ended_by_kind=NULL,ended_by_id=NULL WHERE asked_message_id=$1`, live.ID, f.bob)
	f.refusesRequest(turn, in, 404, "not found")
}

func TestRequestLink(t *testing.T) {
	t.Parallel()
	for _, thread := range []string{"", "Harbor"} { // a main chat, and a thread the owner has written in
		f := chief(t, true)
		turn := f.reader()
		old, other := f.oldRequest("chief", "When does the ferry leave?"), f.oldRequest("chief", "And from where?")
		if thread != "" {
			f.wrote("reader", thread, "user", "owner", "About the ferry", false)
		}
		answer := f.wrote("reader", thread, "bot", "turn:1", "At nine, from pier two.", false)
		at := f.clock.Now()
		f.clock.Add(time.Hour)
		in := RequestDecision{ID: old.ID, Op: "link", Answer: answer}
		f.settlesRequest(turn, in, false)
		f.settlesRequest(turn, RequestDecision{ID: other.ID, Op: "link", Answer: answer, Why: "Same answer"}, false)
		f.requestState(old.ID, "done/answer")
		f.requestState(other.ID, "done/answer")
		if n := f.count(`SELECT count(*) FROM bot_requests WHERE ended_by_id=$1 AND ended_at=$2 AND why=settled_why
 AND settled_by_turn_id=$3 AND settled_at=$4 AND settled_why=CASE WHEN asked_message_id=$5 THEN 'Same answer' ELSE 'Answered in message #'||$1 END`,
			strconv.FormatInt(answer, 10), at, turn, f.clock.Now(), other.ID); n != 2 {
			t.Fatal("the row does not name the answer, its time, the turn and why")
		}
		f.settlesRequest(turn, in, true)
		later := f.wrote("chief", "", "bot", "turn:2", "It left.", false)
		f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "link", Answer: later}, 409, "is done")
		f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "done", Why: "Handled"}, 404, "not found")
		f.says(turn, "")
		f.passesAfter(3 * silentAfter)
		f.requestState(old.ID, "done/answer")
		f.noNews(old.ID)
	}
}
