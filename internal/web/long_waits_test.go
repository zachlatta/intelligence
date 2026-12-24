package web

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// longWaitRig is host-1, too busy to start anything, with a bot that owns runs.
type longWaitRig struct {
	t               *testing.T
	d               dbtest.DB
	h               http.Handler
	clock           *fakeClock
	b               *rawHost
	wf, turn, botID string
}

func newLongWaitRig(t *testing.T) *longWaitRig {
	t.Helper()
	r := &longWaitRig{t: t, d: dbtest.New(t), clock: &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}}
	r.h = newServer(t, r.d, r.d.Owner, "v", func(c *Config) { c.Now = r.clock.Now; c.QueueInterval = time.Hour })
	r.b = sendReport(t, r.h, wfReport())
	r.wf = fixedWorkflow(t, r.h)
	bot, turn, _ := setupBotWithSession(t, r.h, keyOf(t, r.h, "host-1"), "release-bot", "Release Bot", r.wf, []string{"input", "launch"}, "7d")
	r.turn, r.botID = turn, bot.ID
	return r
}

// asks has run start and ask a question.
func (r *longWaitRig) asks(run, agent string) {
	r.t.Helper()
	succeed(r.t, r.b, r.b.command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	r.asksAgain(run)
}

func (r *longWaitRig) asksAgain(run string) {
	r.t.Helper()
	if code, msg := move(r.t, r.h, keyOf(r.t, r.h, "host-1"), run, map[string]string{"move": "ask", "note": "Which title?"}); code != http.StatusOK {
		r.t.Fatalf("ask = %d %s", code, msg)
	}
	succeed(r.t, r.b, r.b.command(), `{"parkedAgents":[]}`) // parks its agents
}

// answered replies to run, which the busy host puts back in the queue.
func (r *longWaitRig) answered(run string) {
	r.t.Helper()
	rawMinute(r.t, r.d, r.clock.Now(), 97, 100*gib, 70*gib)
	if rec := call(r.t, r.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"The second one."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		r.t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if got := runField(r.t, r.h, run, "status"); got != "queued" {
		r.t.Fatalf("an answered run on a busy host is %v, want queued", got)
	}
}

// pass is one pass of a server that has just started: nothing but the database remembers earlier ones.
func (r *longWaitRig) pass() error {
	e := workflow.NewEngine(r.d.Owner, r.clock.Now)
	e.BotProposals = r.h.(*testServer).srv.bots
	return e.TellLongWaits(r.t.Context())
}

// told are the messages the bot has had about run's wait.
func (r *longWaitRig) told(run string) (texts []string) {
	r.t.Helper()
	rows, err := r.d.Owner.Query(r.t.Context(), `SELECT body FROM bot_messages WHERE bot_id = $1 AND role = 'user' AND origin_class = 'system' AND body LIKE '%' || $2 || '%' ORDER BY id`, r.botID, run)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			r.t.Fatal(err)
		}
		texts = append(texts, body)
	}
	return texts
}

func (r *longWaitRig) wantTold(run string, n int, when string) []string {
	r.t.Helper()
	if err := r.pass(); err != nil {
		r.t.Fatal(err)
	}
	texts := r.told(run)
	if len(texts) != n {
		r.t.Fatalf("%s the bot has %d messages about the wait, want %d: %q", when, len(texts), n, texts)
	}
	return texts
}

// The bot that owns a run which had begun, and waits half an hour for room, is told once: not again
// by a later pass, by several servers at once or after a restart, but again for the run's next wait.
func TestABotIsToldOnceOfEachLongWaitOfItsRun(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	run := launchBotRun(t, r.h, keyOf(t, r.h, "host-1"), r.turn, r.wf, "Pick a title", "idem-1")
	r.asks(run, "orch-1")
	r.clock.Add(3 * time.Hour) // how long its question waited is not a wait for room
	r.answered(run)
	r.wantTold(run, 0, "as it is queued")
	r.clock.Add(29 * time.Minute)
	r.wantTold(run, 0, "after 29 minutes")

	r.clock.Add(6 * time.Minute)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := r.pass(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	text := r.wantTold(run, 1, "after 35 minutes")[0]
	for _, want := range []string{"35 minutes", "host-1", "CPU 97% now", "intelligence bot runs cancel --run " + run, "--replaced-by", "Start now"} {
		if !strings.Contains(text, want) {
			t.Errorf("the message does not say %q: %s", want, text)
		}
	}
	if strings.Contains(text, "--why") {
		t.Errorf("the message says --why, which runs cancel does not take: %s", text)
	}
	r.clock.Add(5 * time.Hour)
	r.wantTold(run, 1, "five hours later")

	// It goes on, asks again, and waits long again.
	if rec := call(t, r.h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("start = %d %s", rec.Code, rec.Body)
	}
	if _, err := r.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET started_by_hand = false WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	succeed(t, r.b, r.b.command(), `{}`) // unparks it
	r.asksAgain(run)
	r.answered(run)
	r.wantTold(run, 1, "as its next wait begins")
	r.clock.Add(31 * time.Minute)
	r.wantTold(run, 2, "after its next long wait")
}

// A run that never began has nobody told: it waits its turn as new runs do. One that began and has no
// bot shows on the Workflows page, with why, and nothing is sent to the owner's phone.
func TestALongWaitWithoutABotShowsOnTheWorkflowsPage(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	mine := startRun(t, r.h, r.wf, "Name the garden")
	r.asks(mine, "orch-1")
	r.answered(mine)
	fresh := launchBotRun(t, r.h, keyOf(t, r.h, "host-1"), r.turn, r.wf, "Never began", "idem-1")
	alerts := func() (n int) {
		t.Helper()
		if err := r.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM notification_events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := alerts()
	page := func() string { return get(t, r.h, "/workflows", nil).Body.String() }
	if strings.Contains(page(), "long-wait") {
		t.Error("a wait that has just begun shows as a long one")
	}
	r.clock.Add(35 * time.Minute)
	r.wantTold(mine, 0, "about a run it does not own,")
	r.wantTold(fresh, 0, "about a run that never began,")
	if n := alerts(); n != before {
		t.Errorf("%d notifications were sent about waits", n-before)
	}
	_, after, ok := strings.Cut(page(), `class="banner note long-wait"`)
	if !ok {
		t.Fatal("the page does not show the long wait")
	}
	wait, rest, _ := strings.Cut(after, "</p>")
	for _, want := range []string{"/workflow-runs/" + mine, "35m", "host-1", "CPU 97% now", "No bot owns it"} {
		if !strings.Contains(wait, want) {
			t.Errorf("the long wait does not say %q: %s", want, wait)
		}
	}
	if strings.Contains(rest, "long-wait") {
		t.Error("the run that never began shows as a long wait")
	}
}

// overdueRun is a run of the bot's that has waited 35 minutes to go on.
func (r *longWaitRig) overdueRun() string {
	r.t.Helper()
	run := launchBotRun(r.t, r.h, keyOf(r.t, r.h, "host-1"), r.turn, r.wf, "Pick a title", "idem-1")
	r.asks(run, "orch-1")
	r.answered(run)
	r.clock.Add(35 * time.Minute)
	return run
}

// What archives a bot locks it and then its runs' rows, so telling it of a wait takes the bot first and
// holds no run while it waits for the bot: the two never wait for each other.
func TestTellingOfALongWaitLocksTheBotBeforeTheRun(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	run := r.overdueRun()
	tx, err := r.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM bots WHERE id = $1 FOR NO KEY UPDATE`, r.botID); err != nil {
		t.Fatal(err)
	}
	passed := make(chan error, 1)
	go func() { passed <- r.pass() }()
	waitForLockWaiters(t, r.d.Owner, 1)
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE NOWAIT`, run); err != nil {
		t.Fatalf("a pass that waits for the bot holds its run: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-passed; err != nil {
		t.Fatal(err)
	}
	r.wantTold(run, 1, "once the bot is free")
}

// A bot archived since the pass listed its run is told nothing, and the pass goes on.
func TestAnArchivedBotIsNotToldOfALongWait(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	run := r.overdueRun()
	tx, err := r.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := tx.Exec(t.Context(), `UPDATE bots SET status = 'archived', is_primary = false, deleted_at = $2 WHERE id = $1`, r.botID, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	passed := make(chan error, 1)
	go func() { passed <- r.pass() }()
	waitForLockWaiters(t, r.d.Owner, 1)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-passed; err != nil {
		t.Fatal(err)
	}
	if texts := r.told(run); len(texts) != 0 {
		t.Fatalf("an archived bot was told: %q", texts)
	}
}

// emptiedStore takes every delete.
type emptiedStore struct{ workflow.BundleStore }

func (emptiedStore) Delete(context.Context, string) error { return nil }

// The watchdog's pass both tells bots of long waits and does the sweep that ends it.
func TestTheWatchdogTellsOfLongWaitsAndSweepsBundles(t *testing.T) {
	t.Parallel()
	r := newLongWaitRig(t)
	run := r.overdueRun()
	sha := strings.Repeat("a", 40)
	ownerExec(t, r.d, `INSERT INTO repo_change_bundles (account_id, run_id, repo, host, head, base, object_key, size_bytes, sha256, created_at, upload_expires_at, uploaded_at, expires_at)
		SELECT account_id, id, 'example-org/app', 'host-1', $2, $2, 'objects/old', 1, $3, $4::timestamptz - interval '2 days', $4::timestamptz - interval '2 days', $4::timestamptz - interval '2 days', $4::timestamptz - interval '1 day'
		FROM workflow_runs WHERE id = $1`, run, sha, strings.Repeat("b", 64), r.clock.Now())
	e := workflow.NewEngine(r.d.Owner, r.clock.Now)
	e.BotProposals, e.Bundles = r.h.(*testServer).srv.bots, emptiedStore{}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); e.RunStallWatchdog(ctx) }()
	swept := func() (yes bool) {
		if err := r.d.Owner.QueryRow(t.Context(), `SELECT deleted_why = 'expired' FROM repo_change_bundles WHERE run_id = $1`, run).Scan(&yes); err != nil {
			t.Fatal(err)
		}
		return yes
	}
	for deadline := time.Now().Add(20 * time.Second); (len(r.told(run)) == 0 || !swept()) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-done
	if n := len(r.told(run)); n != 1 || !swept() {
		t.Fatalf("after a pass the bot has %d messages (want 1), and the old bundle is swept: %v", n, swept())
	}
}
