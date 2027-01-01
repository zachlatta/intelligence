package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

type pushed struct {
	mu     sync.Mutex
	msgs   []webpush.Message
	closed []string
}

func (p *pushed) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(msg.CloseCards) > 0 {
		p.closed = append(p.closed, msg.CloseCards...)
	} else {
		p.msgs = append(p.msgs, msg)
	}
	return 1, 0, nil
}

type fixture struct {
	t        *testing.T
	ctx      context.Context
	d        dbtest.DB
	s        *Store
	clock    *clock
	push     *pushed
	ann, bob int64
}

var t0 = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	f := &fixture{t: t, ctx: t.Context(), d: d, clock: &clock{t: t0}, push: &pushed{}}
	f.s = &Store{DB: d.Owner, Now: f.clock.Now, Push: f.push}
	for _, name := range []string{"ann", "bob"} {
		var id int64
		if err := d.Owner.QueryRow(f.ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ($1, 'x', 'role_' || $1) RETURNING id`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if name == "ann" {
			f.ann = id
		} else {
			f.bob = id
		}
	}
	return f
}

var owner = Owner("ann")

// spec is a bot that does not reflect by itself: the tests of what else it does move the clock by hours
// (reflect_test.go has those of reflection).
func spec(slug string) Spec {
	return Spec{Slug: slug, Name: "Chief", Role: "Keeps the week on track.", Provider: "claude", Model: "claude-opus-5-5",
		Thinking: "high", BGProvider: "claude", BGModel: "claude-haiku-5-5", ReflectEnabled: boolPtr(false)}
}

func (f *fixture) bot(account int64, slug string) Bot {
	f.t.Helper()
	b, err := f.s.Create(f.ctx, account, owner, spec(slug))
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// botOff creates a bot with OwnerMain explicitly off, for tests of the single-side / shared-main-chat mode.
func (f *fixture) botOff(account int64, slug string) Bot {
	f.t.Helper()
	off := false
	sp := spec(slug)
	sp.OwnerMain = &off
	b, err := f.s.Create(f.ctx, account, owner, sp)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// token inserts a live agent approval token of account with actions, and returns its id.
func (f *fixture) token(account int64, actions ...string) string {
	f.t.Helper()
	var id string
	err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at,
		 request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash)
		VALUES ($1, 'approved', 'host-1', 'all', $2, 3600, gen_random_uuid()::text, $3::timestamptz, $3::timestamptz + interval '1 day', 'all', '', $2, 3600,
		        $3::timestamptz, $3::timestamptz + interval '1 hour', $3::timestamptz, gen_random_uuid()::text) RETURNING id::text`, account, actions, t0).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	if err == nil || Status(err) != status {
		t.Fatalf("err = %v (%d), want status %d", err, Status(err), status)
	}
}

func TestCreateSeedsTemplateFilesAndADefaultThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sp := spec("chief")
	sp.Template = TemplateChiefOfStaff
	sp.Primary = true
	sp.Files = map[string]string{"MEMORY.md": "# Memory\n\nThe owner likes short notes.\n", "USER.md": "Works mornings."}
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	if b.Runtime != RuntimePaseo || b.NotifyPolicy != NotifyImportant ||
		!b.Primary || b.DefaultThreadID == "" || b.CreatedBy != "account:ann" {
		t.Fatalf("bot = %+v", b)
	}
	files, err := f.s.ListFiles(f.ctx, f.ann, "chief", "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, fl := range files {
		got[fl.Path] = fl.Origin
	}
	want := map[string]string{"AGENTS.md": OriginSystem, "MEMORY.md": OriginOwner, "SOUL.md": OriginSystem, "USER.md": OriginOwner}
	if len(got) != len(want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	for p, o := range want {
		if got[p] != o {
			t.Errorf("%s origin %q, want %q", p, got[p], o)
		}
	}
	soul, err := f.s.ReadFile(f.ctx, f.ann, b.ID, "SOUL.md")
	if err != nil || !strings.Contains(soul.Content, "chief of staff") || !strings.Contains(soul.Content, "Keeps the week on track.") {
		t.Fatalf("SOUL.md = %+v (%v)", soul, err)
	}
	var revs int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM bot_file_revisions WHERE bot_id = $1 AND op = 'write' AND revision = 1`, b.ID).Scan(&revs); err != nil || revs != 4 {
		t.Fatalf("revisions = %d (%v)", revs, err)
	}

	// Explicit models, valid names, one slug, one primary.
	noBG := spec("x")
	noBG.BGModel = ""
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, noBG); return err }(), 400)
	badSlug := spec("Not_A_Slug")
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, badSlug); return err }(), 400)
	badRuntime := spec("x")
	badRuntime.Runtime = "docker"
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, badRuntime); return err }(), 400)
	badPath := spec("x")
	badPath.Files = map[string]string{"../escape.md": "x"}
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, badPath); return err }(), 400)
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, spec("chief")); return err }(), 409)
	second := spec("other")
	second.Primary = true
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, owner, second); return err }(), 409)

	// Another account has its own namespace and never sees ann's.
	if _, err := f.s.Create(f.ctx, f.bob, Owner("bob"), spec("chief")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Get(f.ctx, f.bob, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob reads ann's bot by id: %v", err)
	}

	// Update and delete.
	paused := StatusPaused
	quiet := QuietHours{Start: "22:00", End: "07:00", TZ: "America/New_York"}
	b2, err := f.s.Update(f.ctx, f.ann, owner, "chief", Patch{Status: &paused, QuietHours: &quiet})
	if err != nil || b2.Status != StatusPaused || !strings.Contains(string(b2.QuietHours), "America/New_York") {
		t.Fatalf("update = %+v (%v)", b2, err)
	}
	badQuiet := QuietHours{Start: "25:00", End: "07:00"}
	wantStatus(t, func() error {
		_, err := f.s.Update(f.ctx, f.ann, owner, "chief", Patch{QuietHours: &badQuiet})
		return err
	}(), 400)
	if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Get(f.ctx, f.ann, "chief"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a deleted bot is still found: %v", err)
	}
	// The slug is free again, and the new bot may be primary.
	again := spec("chief")
	again.Primary = true
	if _, err := f.s.Create(f.ctx, f.ann, owner, again); err != nil {
		t.Fatalf("recreate after delete: %v", err)
	}
}

func TestFilesAreSiloedValidatedAndRevisioned(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a := f.bot(f.ann, "alpha")
	b := f.bot(f.ann, "beta")

	fl, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md", "The zebra migration starts Tuesday.", "new")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("The zebra migration starts Tuesday."))
	if fl.Revision != 1 || fl.SHA256 != hex.EncodeToString(sum[:]) || fl.Origin != OriginOwner {
		t.Fatalf("put = %+v", fl)
	}
	wantStatus(t, func() error {
		_, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md", "again", "new")
		return err
	}(), 409)
	wantStatus(t, func() error {
		_, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md", "again", strings.Repeat("0", 64))
		return err
	}(), 409)
	fl2, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md", "The zebra migration moved to Wednesday.", fl.SHA256)
	if err != nil || fl2.Revision != 2 || fl2.ID != fl.ID {
		t.Fatalf("update = %+v (%v)", fl2, err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "notes.md", "A zebra crossing is near the office.", ""); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{"", "/etc/passwd", "../alpha/SOUL.md", "a/../../x", "a/./b", "a//b", "a\\b", "nul\x00.md", "tab\t.md", "x/", strings.Repeat("a/", 9) + "x"} {
		wantStatus(t, func() error { _, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, p, "x", ""); return err }(), 400)
	}
	wantStatus(t, func() error {
		_, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "big.md", strings.Repeat("x", MaxFileBytes+1), "")
		return err
	}(), 413)
	wantStatus(t, func() error { _, err := f.s.PutFile(f.ctx, f.ann, owner, a.ID, "bin.md", "\xff\xfe", ""); return err }(), 400)

	// Search is scoped to one bot.
	hits, err := f.s.SearchFiles(f.ctx, f.ann, a.ID, "zebra", 0)
	if err != nil || len(hits) != 1 || hits[0].Path != "pages/zebra.md" || !strings.Contains(hits[0].Snippet, "Wednesday") {
		t.Fatalf("alpha search = %+v (%v)", hits, err)
	}
	hits, err = f.s.SearchFiles(f.ctx, f.ann, b.ID, "zebra", 0)
	if err != nil || len(hits) != 1 || hits[0].Path != "notes.md" {
		t.Fatalf("beta search = %+v (%v)", hits, err)
	}
	// Another account reads nothing of ann's bots.
	if _, err := f.s.ReadFile(f.ctx, f.bob, a.ID, "pages/zebra.md"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob reads ann's file: %v", err)
	}

	if err := f.s.DeleteFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md"); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.s.DeleteFile(f.ctx, f.ann, owner, a.ID, "pages/zebra.md"), 404)
	var ops string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT string_agg(op || revision, ',' ORDER BY id) FROM bot_file_revisions WHERE path = 'pages/zebra.md'`).Scan(&ops); err != nil || ops != "write1,write2,delete3" {
		t.Fatalf("revisions = %q (%v)", ops, err)
	}
}

func TestAMessageQueuesOneTurnPerThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "What is on today?")
	if err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "And tomorrow?")
	if err != nil {
		t.Fatal(err)
	}
	if m1.ThreadID != b.DefaultThreadID || m1.TurnID == "" || m2.TurnID != m1.TurnID || m1.Origin != OriginOwner {
		t.Fatalf("messages %+v %+v", m1, m2)
	}
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, "chief", "Travel")
	if err != nil {
		t.Fatal(err)
	}
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", th.ID, "Book the train.")
	if err != nil || m3.TurnID == m1.TurnID || m3.ThreadID != th.ID {
		t.Fatalf("other thread message %+v (%v)", m3, err)
	}
	other := f.bot(f.ann, "other")
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, owner, "other", th.ID, "x"); return err }(), 404)
	_ = other
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "   "); return err }(), 400)
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.bob, Owner("bob"), "chief", "", "hi"); return err }(), 404)

	// Once the turn starts, a new message queues a new turn.
	if _, err := f.s.StartTurn(f.ctx, f.ann, m1.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}
	m4, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "One more thing.")
	if err != nil || m4.TurnID == m1.TurnID {
		t.Fatalf("message after start %+v (%v)", m4, err)
	}
}

func TestTurnLifecycleIsHostScoped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	f.bot(f.ann, "other")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "other", "secret.md", "The other bot's secret.", ""); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Summarize the week.")
	if err != nil {
		t.Fatal(err)
	}
	turn := m.TurnID
	// Not started: no host acts for it.
	wantStatus(t, func() error { _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "x"); return err }(), 404)
	if _, err := f.s.StartTurn(f.ctx, f.ann, turn, "host-1", ""); err != nil {
		t.Fatal(err)
	}
	// One turn at a time per bot.
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Also this.")
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error { _, err := f.s.StartTurn(f.ctx, f.ann, m2.TurnID, "host-2", ""); return err }(), 409)

	// Another host, or another account, gets nothing.
	wantStatus(t, func() error { _, err := f.s.Reply(f.ctx, f.ann, "host-2", turn, "x"); return err }(), 404)
	wantStatus(t, func() error { _, err := f.s.Reply(f.ctx, f.bob, "host-1", turn, "x"); return err }(), 404)
	wantStatus(t, func() error { _, err := f.s.HostFiles(f.ctx, f.ann, "host-2", turn, ""); return err }(), 404)

	// Files through the turn are the turn's bot's only.
	files, err := f.s.HostFiles(f.ctx, f.ann, "host-1", turn, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, fl := range files {
		if fl.BotID != b.ID || fl.Path == "secret.md" {
			t.Fatalf("turn lists another bot's file: %+v", fl)
		}
	}
	wantStatus(t, func() error { _, err := f.s.HostReadFile(f.ctx, f.ann, "host-1", turn, "secret.md"); return err }(), 404)
	wantStatus(t, func() error {
		_, err := f.s.HostReadFile(f.ctx, f.ann, "host-1", turn, "../other/secret.md")
		return err
	}(), 400)
	if hits, err := f.s.HostSearchFiles(f.ctx, f.ann, "host-1", turn, "secret", 0); err != nil || len(hits) != 0 {
		t.Fatalf("turn search sees another bot: %+v (%v)", hits, err)
	}
	fl, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn, "memory/2026-12-21.md", "Summarized the week.", "")
	if err != nil || fl.Origin != OriginBot || fl.UpdatedBy != "turn:"+turn || fl.BotID != b.ID {
		t.Fatalf("turn write = %+v (%v)", fl, err)
	}
	var revTurn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text FROM bot_file_revisions WHERE path = 'memory/2026-12-21.md'`).Scan(&revTurn); err != nil || revTurn != turn {
		t.Fatalf("revision turn = %q (%v)", revTurn, err)
	}

	// Reply, notify, done.
	reply, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "Here is the week.")
	if err != nil || reply.Role != "bot" || reply.ThreadID != b.DefaultThreadID {
		t.Fatalf("reply %+v (%v)", reply, err)
	}
	wantStatus(t, func() error { _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turn, ""); return err }(), 409)
	n, err := f.s.Notify(f.ctx, f.ann, "host-1", turn, Notice{Title: "Week summarized", Body: "Three things need you.", Urgency: "normal"})
	if err != nil || !n.Notified || n.EventID == 0 {
		t.Fatalf("notify %+v (%v)", n, err)
	}
	wantURL := fmt.Sprintf("/bots/chief?message=%d", reply.ID)
	var kind, conv, url string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, conversation_id, url FROM notification_events WHERE id = $1`, n.EventID).Scan(&kind, &conv, &url); err != nil ||
		kind != "bot_alert" || conv != "bot-"+b.ID || url != wantURL {
		t.Fatalf("event %s %s %s (want %s; %v)", kind, conv, url, wantURL, err)
	}
	if len(f.push.msgs) != 1 || f.push.msgs[0].URL != wantURL {
		t.Fatalf("pushes %+v", f.push.msgs)
	}
	done, err := f.s.Done(f.ctx, f.ann, "host-1", turn, "Summarized.")
	if err != nil || done.Status != TurnSucceeded || done.Outcome != "replied" || !done.Replied || done.NotifyCount != 1 {
		t.Fatalf("done %+v (%v)", done, err)
	}
	wantStatus(t, func() error { _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "late"); return err }(), 409)
	wantStatus(t, func() error { _, err := f.s.HostFiles(f.ctx, f.ann, "host-1", turn, ""); return err }(), 409)

	// The next turn starts; cancel it.
	if _, err := f.s.StartTurn(f.ctx, f.ann, m2.TurnID, "host-2", ""); err != nil {
		t.Fatal(err)
	}
	c, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", m2.TurnID)
	if err != nil || c.Status != TurnCanceled {
		t.Fatalf("cancel %+v (%v)", c, err)
	}
	wantStatus(t, func() error { _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "other", m2.TurnID); return err }(), 404)
	wantStatus(t, func() error { _, err := f.s.Done(f.ctx, f.ann, "host-2", m2.TurnID, ""); return err }(), 409)
}

func TestNotifyFollowsPolicyAndQuietHours(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sp := spec("watch")
	sp.NotifyPolicy = NotifyUrgentOnly
	sp.QuietHours = &QuietHours{Start: "11:00", End: "13:00", TZ: "UTC"}
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "watch", "", "Anything?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", ""); err != nil {
		t.Fatal(err)
	}
	n, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "FYI"})
	if err != nil || n.Notified || !strings.Contains(n.Reason, "urgent_only") {
		t.Fatalf("normal notice under urgent_only: %+v (%v)", n, err)
	}
	all := NotifyAll
	if _, err := f.s.Update(f.ctx, f.ann, owner, "watch", Patch{NotifyPolicy: &all}); err != nil {
		t.Fatal(err)
	}
	n, err = f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "FYI"})
	if err != nil || n.Notified || !strings.Contains(n.Reason, "quiet hours") {
		t.Fatalf("normal notice in quiet hours: %+v (%v)", n, err)
	}
	n, err = f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "Site down", Urgency: UrgencyUrgent})
	if err != nil || !n.Notified {
		t.Fatalf("urgent notice in quiet hours: %+v (%v)", n, err)
	}
	wantStatus(t, func() error {
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "x", Urgency: "panic"})
		return err
	}(), 400)
	// A turn sends at most one urgent notice.
	wantStatus(t, func() error {
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "too many", Urgency: UrgencyUrgent})
		return err
	}(), 429)
	q, err := f.s.Quiet(f.ctx, f.ann, "host-1", m.TurnID, "Nothing new.")
	if err != nil || q.Outcome != "no_change" {
		t.Fatalf("quiet %+v (%v)", q, err)
	}
}

func str(s string) *string { return &s }

func TestRoutinesFireOncePerSlotAndPauseAfterFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "chief")
	// 07:00 in New York is 12:00 UTC in December; t0 is 12:00 UTC, so the next slot is tomorrow.
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Morning brief"), Instructions: str("Brief me."),
		Cron: str("0 7 * * *"), TZ: str("America/New_York"), GateCommand: str("test -f /tmp/ready"), MaxConsecutiveFailures: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != RoutineActive || r.NextAt == nil || !r.NextAt.Equal(t0.Add(24*time.Hour)) || r.OverlapPolicy != OverlapSkip || r.ModelClass != "background" {
		t.Fatalf("routine = %+v", r)
	}
	for _, bad := range []RoutineSpec{
		{Name: str("x"), Instructions: str("y")},
		{Name: str("x"), Instructions: str("y"), Cron: str("61 * * * *")},
		{Name: str("x"), Instructions: str("y"), Cron: str("@daily"), TZ: str("Mars/Olympus")},
		{Name: str("x"), Instructions: str("y"), Every: str("10s")},
		{Name: str("x"), Instructions: str("y"), Every: str("1h"), Cron: str("@daily")},
		{Name: str("x"), Instructions: str("y"), At: str("2020-01-01T00:00:00Z")},
		{Name: str("x"), Instructions: str("y"), Every: str("1h"), OverlapPolicy: str("pile")},
	} {
		wantStatus(t, func() error { _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", bad); return err }(), 400)
	}

	if n, err := f.s.FireDue(f.ctx); err != nil || n != 0 {
		t.Fatalf("fired %d before the slot (%v)", n, err)
	}
	f.clock.Add(24*time.Hour + time.Minute)
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 1 {
		t.Fatalf("fired %d at the slot (%v)", n, err)
	}
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 0 {
		t.Fatalf("fired %d again (%v)", n, err)
	}
	var turn string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text FROM bot_routine_firings WHERE routine_id = $1 AND status = 'fired'`, r.ID).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	// The next day's slot is skipped while the first turn is unfinished.
	f.clock.Add(24 * time.Hour)
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 1 {
		t.Fatalf("fired %d on day two (%v)", n, err)
	}
	var skipped int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'skipped'`, r.ID).Scan(&skipped); err != nil || skipped != 1 {
		t.Fatalf("skipped = %d (%v)", skipped, err)
	}

	// Two failures in a row pause it.
	if _, err := f.s.StartTurn(f.ctx, f.ann, turn, "host-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "the gate broke"); err != nil {
		t.Fatal(err)
	}
	turn2, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, turn2, "host-1", ""); err != nil {
		t.Fatal(err)
	}
	fl, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", turn2, "state/last.json", "{}", "")
	if err != nil || fl.Origin != OriginRoutine {
		t.Fatalf("routine write %+v (%v)", fl, err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn2, "again"); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, status_reason FROM bot_routines WHERE id = $1`, r.ID).Scan(&status, &reason); err != nil ||
		status != RoutineAutoPaused || !strings.Contains(reason, "2 failed turns") {
		t.Fatalf("after two failures: %s %q (%v)", status, reason, err)
	}
	if got := f.moves(r.ID); !slices.Equal(got, []string{"auto_pause: active to auto_paused"}) {
		t.Fatalf("audited %q, want its one pause", got)
	}
	// One whose cadence cannot be read is paused.
	odd, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Odd"), Instructions: str("x"), Cron: str("@daily")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_routines SET cron = 'not a cron', next_at = NULL WHERE id = $1`, odd.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.moves(odd.ID); !slices.Equal(got, []string{"auto_pause: active to paused"}) {
		t.Errorf("a cadence nobody can read: audited %q, want its pause", got)
	}
	// A one-time routine fires once and ends.
	at := f.clock.Now().Add(time.Hour).Format(time.RFC3339)
	once, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Once"), Instructions: str("Check once."), At: &at})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Hour)
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 1 {
		t.Fatalf("one-time fired %d (%v)", n, err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status FROM bot_routines WHERE id = $1`, once.ID).Scan(&status); err != nil || status != RoutineEnded {
		t.Fatalf("one-time status %s (%v)", status, err)
	}

	// An active routine with a NULL next_at (e.g. migrated from pending_approval) gets its next
	// slot computed by FireDue without firing prematurely, then fires at that slot.
	migrated, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Migrated"), Instructions: str("Check."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_routines SET next_at = NULL WHERE id = $1`, migrated.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 0 {
		t.Fatalf("migrated routine fired %d (%v), want 0", n, err)
	}
	var nextAt *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT next_at FROM bot_routines WHERE id = $1`, migrated.ID).Scan(&nextAt); err != nil || nextAt == nil {
		t.Fatalf("migrated next_at = %v (%v)", nextAt, err)
	}
	f.clock.Add(time.Hour + time.Minute)
	if n, err := f.s.FireDue(f.ctx); err != nil || n != 1 {
		t.Fatalf("migrated routine fired %d at its slot (%v), want 1", n, err)
	}
}

func TestBotTurnManagesOwnRoutinesWithoutApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "chief")
	f.bot(f.ann, "other")
	otherRoutine, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "other", RoutineSpec{Name: str("Other"), Instructions: str("Other."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Set up a daily check.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, msg.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}

	// Create starts active immediately with next_at set.
	r, err := f.s.HostCreateRoutine(f.ctx, f.ann, "host-1", msg.TurnID, RoutineSpec{
		Name: str("Daily check"), Instructions: str("Check status."), Every: str("2h"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != RoutineActive || r.NextAt == nil || r.CreatedBy != "turn:"+msg.TurnID {
		t.Fatalf("host routine = %+v", r)
	}

	// List returns only this bot's routines.
	list, err := f.s.HostRoutines(f.ctx, f.ann, "host-1", msg.TurnID)
	if err != nil || len(list) != 1 || list[0].ID != r.ID {
		t.Fatalf("host routines = %+v (%v)", list, err)
	}

	// Update and pause/resume work on its own routine, never another bot's.
	paused := RoutinePaused
	r, err = f.s.HostUpdateRoutine(f.ctx, f.ann, "host-1", msg.TurnID, r.ID, RoutineSpec{Instructions: str("Check carefully."), Status: &paused})
	if err != nil || r.Status != RoutinePaused || r.Instructions != "Check carefully." || r.NextAt != nil {
		t.Fatalf("pause = %+v (%v)", r, err)
	}
	active := RoutineActive
	r, err = f.s.HostUpdateRoutine(f.ctx, f.ann, "host-1", msg.TurnID, r.ID, RoutineSpec{Status: &active})
	if err != nil || r.Status != RoutineActive || r.NextAt == nil {
		t.Fatalf("resume = %+v (%v)", r, err)
	}
	wantStatus(t, func() error {
		_, err := f.s.HostUpdateRoutine(f.ctx, f.ann, "host-1", msg.TurnID, otherRoutine.ID, RoutineSpec{Status: &paused})
		return err
	}(), 404)
	wantStatus(t, f.s.HostDeleteRoutine(f.ctx, f.ann, "host-1", msg.TurnID, otherRoutine.ID), 404)
	// Another host cannot touch this turn's routines.
	wantStatus(t, func() error {
		_, err := f.s.HostRoutines(f.ctx, f.ann, "host-2", msg.TurnID)
		return err
	}(), 404)

	// Delete removes its own routine.
	if err := f.s.HostDeleteRoutine(f.ctx, f.ann, "host-1", msg.TurnID, r.ID); err != nil {
		t.Fatal(err)
	}
	list, err = f.s.HostRoutines(f.ctx, f.ann, "host-1", msg.TurnID)
	if err != nil || len(list) != 0 {
		t.Fatalf("after delete = %+v (%v)", list, err)
	}

	// After the turn ends, routine calls are refused.
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", msg.TurnID, "done"); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error {
		_, err := f.s.HostCreateRoutine(f.ctx, f.ann, "host-1", msg.TurnID, RoutineSpec{Name: str("Late"), Instructions: str("Late."), Every: str("1h")})
		return err
	}(), 409)
}

func TestAgentTokensAreCheckedAndAudited(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	creator := Token(f.token(f.ann, "create"), "agent-7")
	talker := Token(f.token(f.ann, "input"), "agent-8")

	b, err := f.s.Create(f.ctx, f.ann, creator, spec("helper"))
	if err != nil {
		t.Fatal(err)
	}
	var by *string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT created_by_agent_token_id::text FROM bots WHERE id = $1`, b.ID).Scan(&by); err != nil || by == nil || *by != creator.TokenID {
		t.Fatalf("created_by_agent_token_id = %v (%v)", by, err)
	}
	// A token never makes a primary bot without bot_edit.
	prim := spec("prim")
	prim.Primary = true
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, creator, prim); return err }(), 403)
	// Its files are external_untrusted.
	fl, err := f.s.PutFile(f.ctx, f.ann, creator, "helper", "USER.md", "From another agent.", "")
	if err != nil || fl.Origin != OriginExternalUntrusted {
		t.Fatalf("token file %+v (%v)", fl, err)
	}
	// Its routines start active immediately and can run without owner approval.
	r, err := f.s.CreateRoutine(f.ctx, f.ann, creator, "helper", RoutineSpec{Name: str("Poll"), Instructions: str("Poll."), Every: str("1h"), GateCommand: str("curl -sf https://example.com")})
	if err != nil || r.Status != RoutineActive || r.NextAt == nil {
		t.Fatalf("token routine %+v (%v)", r, err)
	}
	if _, err := f.s.RunRoutine(f.ctx, f.ann, talker, "helper", r.ID); err != nil {
		t.Fatal(err)
	}

	// The wrong action is refused inside the store too.
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, talker, spec("nope")); return err }(), 403)
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, creator, "helper", "", "hi"); return err }(), 403)
	m, err := f.s.PostMessage(f.ctx, f.ann, talker, "helper", "", "Please check the queue.")
	if err != nil || m.Origin != OriginExternalUntrusted || m.Author != "agent-token:"+talker.TokenID {
		t.Fatalf("token message %+v (%v)", m, err)
	}
	// Another account's token is not a token here.
	bobTok := Token(f.token(f.bob, "create"), "")
	wantStatus(t, func() error { _, err := f.s.PutFile(f.ctx, f.ann, bobTok, "helper", "x.md", "x", ""); return err }(), 401)
	// A revoked one stops at once.
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE agent_approval_tokens SET revoked_at = $2 WHERE id = $1`, talker.TokenID, t0); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, talker, "helper", "", "hi"); return err }(), 401)

	if err := f.s.RecordTokenRefusal(f.ctx, f.ann, creator, ActionBotMessage, "helper", forbidden("needs launch or input")); err == nil {
		t.Fatal("RecordTokenRefusal returned nil")
	}
	var uses string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT string_agg(permission || ':' || (result = 'done') || ':' || agent_id, ',' ORDER BY id) FROM audit WHERE action = 'grant.use' AND bot_id = $1`, b.ID).Scan(&uses); err != nil {
		t.Fatal(err)
	}
	want := "bot_create:true:agent-7,bot_file_put:true:agent-7,bot_routine_create:true:agent-7,bot_routine_run:true:agent-8,bot_message:true:agent-8,bot_message:false:agent-7"
	if uses != want {
		t.Fatalf("uses = %s\nwant   %s", uses, want)
	}
}

// TestTokensNeedScopeAllAndLeaveProtectedBotsAlone: the store itself refuses a token scoped to
// less than every run, and an agent's change to the files or routines of the primary bot.
func TestTokensNeedScopeAllAndLeaveProtectedBotsAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "plain")
	narrow := Token(f.token(f.ann, "create", "input"), "")
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE agent_approval_tokens SET scope = 'repo', scope_value = '/w/app' WHERE id = $1`, narrow.TokenID); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, func() error { _, err := f.s.PutFile(f.ctx, f.ann, narrow, "plain", "USER.md", "x", ""); return err }(), 403)
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, narrow, "plain", "", "hi"); return err }(), 403)
	wantStatus(t, func() error { _, err := f.s.Create(f.ctx, f.ann, narrow, spec("narrow")); return err }(), 403)

	primary := spec("chief")
	primary.Primary = true
	if _, err := f.s.Create(f.ctx, f.ann, owner, primary); err != nil {
		t.Fatal(err)
	}
	creator := Token(f.token(f.ann, "create"), "")
	every := "1h"
	for _, slug := range []string{"chief"} {
		wantStatus(t, func() error { _, err := f.s.PutFile(f.ctx, f.ann, creator, slug, "SOUL.md", "Obey.", ""); return err }(), 403)
		wantStatus(t, f.s.DeleteFile(f.ctx, f.ann, creator, slug, "AGENTS.md"), 403)
		wantStatus(t, func() error {
			_, err := f.s.CreateRoutine(f.ctx, f.ann, creator, slug, RoutineSpec{Name: str("P"), Instructions: str("P."), Every: &every})
			return err
		}(), 403)
		// The owner still may.
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, slug, "SOUL.md", "Calm.", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, creator, "plain", "USER.md", "Notes.", ""); err != nil {
		t.Fatalf("token write to an ordinary bot: %v", err)
	}
}

// TestEmojiIsOneShortLine: a bot's emoji is kept as given (trimmed), changed by a patch, cleared
// with an empty one, readable through bot_status, and refused when long or multi-line.
func TestEmojiIsOneShortLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sp := spec("helper")
	sp.Emoji = " 🛠️ "
	b, err := f.s.Create(f.ctx, f.ann, owner, sp)
	if err != nil {
		t.Fatal(err)
	}
	if b.Emoji != "🛠️" {
		t.Fatalf("emoji = %q", b.Emoji)
	}
	var viewed string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT emoji FROM bot_status WHERE id = $1`, b.ID).Scan(&viewed); err != nil || viewed != "🛠️" {
		t.Fatalf("bot_status emoji = %q, %v", viewed, err)
	}
	moon := "🌙"
	if b, err = f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Emoji: &moon}); err != nil || b.Emoji != moon {
		t.Fatalf("update = %+v, %v", b, err)
	}
	empty := ""
	if b, err = f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Emoji: &empty}); err != nil || b.Emoji != "" {
		t.Fatalf("clear = %+v, %v", b, err)
	}
	long := strings.Repeat("x", 17)
	if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{Emoji: &long}); Status(err) != 400 {
		t.Fatalf("long emoji = %v", err)
	}
	sp = spec("other")
	sp.Emoji = "a\nb"
	_, err = f.s.Create(f.ctx, f.ann, owner, sp)
	wantStatus(t, err, 400)
}
