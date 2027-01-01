package whatsnew

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/whatsnew/notes"
)

// Every release that ships something people can see adds a note in entries/ (an older one is in
// entries.json): notes.Load refuses a bad one, and this keeps each one's demo a page can show.
func TestEntriesAreValid(t *testing.T) {
	t.Parallel()
	entries, err := Entries()
	if err != nil {
		t.Fatal(err)
	}
	hasWhatsNew := false
	for _, e := range entries {
		hasWhatsNew = hasWhatsNew || e.ID == "whats-new"
		file := notes.Dir + "/" + e.ID + ".json"
		if _, err := fs.Stat(entriesFS, file); err != nil {
			file = notes.ListFile
		}
		// every entry shows the feature: a GIF of it in use, or a screenshot of where it shows
		if e.Media == "" {
			t.Errorf("%s: entry %s has no demo: add a GIF (or a screenshot) to media/ and name it in media", file, e.ID)
			continue
		}
		info, err := fs.Stat(Media, "media/"+e.Media)
		if err != nil {
			t.Errorf("%s: entry %s: media %q is not in media/: %v", file, e.ID, e.Media, err)
		} else if info.Size() > maxMedia {
			t.Errorf("%s: entry %s: media %q is %d bytes; keep a demo under %d (fewer frames, smaller, fewer colours)", file, e.ID, e.Media, info.Size(), maxMedia)
		}
		if MediaType(e.Media) == "" {
			t.Errorf("%s: entry %s: media %q is not a .gif, .png, .jpg, .webp or .mp4", file, e.ID, e.Media)
		}
	}
	if !hasWhatsNew {
		t.Error("the What's New feature itself has no entry")
	}
}

// maxMedia is the most a demo may weigh: every one is built into the binary.
const maxMedia = 1536 << 10

// Every file in media/ is shown by some entry: an unused one is dead weight in the binary.
func TestMediaIsUsed(t *testing.T) {
	t.Parallel()
	entries, err := Entries()
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for _, e := range entries {
		used["media/"+e.Media] = true
	}
	files, err := fs.Glob(Media, "media/*")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !used[f] {
			t.Errorf("%s is in no entry", f)
		}
	}
}

// withAccounts is a database with the accounts ann and dan: release notes are each account's own.
func withAccounts(t *testing.T) dbtest.DB {
	t.Helper()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(t.Context(), "INSERT INTO accounts (username, password_hash, role_name) VALUES ('ann', 'x', 'ann_role'), ('dan', 'x', 'dan_role')"); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSync(t *testing.T) {
	t.Parallel()
	d := withAccounts(t)
	ctx := context.Background()
	v1 := []Entry{
		{ID: "b", Released: "2026-11-02", Title: "B", Summary: "second"},
		{ID: "a", Released: "2026-11-01", Title: "A", Summary: "first", Media: "a.gif", MediaAlt: "a demo"},
	}
	if err := Sync(ctx, d.Owner, v1); err != nil {
		t.Fatal(err)
	}
	if got := rows(t, d.Owner); got != "b 2026-11-02 B second  |a 2026-11-01 A first /whats-new/media/a.gif a demo|" {
		t.Fatalf("after first sync: %q", got)
	}
	// an edited entry changes in place, a removed one goes, a new one comes, and syncing twice is a no-op
	v2 := []Entry{
		{ID: "c", Released: "2026-11-03", Title: "C", Summary: "third"},
		{ID: "b", Released: "2026-11-02", Title: "B2", Summary: "second, edited"},
	}
	for range 2 {
		if err := Sync(ctx, d.Owner, v2); err != nil {
			t.Fatal(err)
		}
	}
	if got := rows(t, d.Owner); got != "c 2026-11-03 C third  |b 2026-11-02 B2 second, edited  |" {
		t.Fatalf("after second sync: %q", got)
	}
	if err := Sync(ctx, d.Owner, []Entry{{ID: "x", Released: "nope", Title: "X", Summary: "x"}}); err == nil {
		t.Fatal("a bad date synced")
	}
}

// Notes with a file each join those in entries.json without losing who had seen what: the older ones
// keep their rows, which Sync deletes only with a note that is gone.
func TestSyncKeepsWhatWasSeen(t *testing.T) {
	t.Parallel()
	d := withAccounts(t)
	ctx := context.Background()
	note := func(id, released string) string {
		return `{"id":"` + id + `","released":"` + released + `","title":"T","summary":"S"}`
	}
	files := fstest.MapFS{"entries.json": {Data: []byte("[" + note("b", "2026-01-02") + "," + note("a", "2026-01-02") + "," + note("c", "2026-01-01") + "]")}}
	sync := func() {
		t.Helper()
		entries, err := notes.Load(files)
		if err != nil {
			t.Fatal(err)
		}
		if err := Sync(ctx, d.Owner, entries); err != nil {
			t.Fatal(err)
		}
	}
	list := func(query string) string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(ctx, query).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const (
		order = "SELECT string_agg(data->>'note', ' ' ORDER BY created_at DESC, (data->>'position')::int, data->>'note') FROM notices WHERE account_id = (SELECT max(id) FROM accounts)"
		seen  = "SELECT string_agg(concat_ws(' ', account_id, data->>'note', read_at), ', ' ORDER BY id) FROM notices WHERE read_at IS NOT NULL"
	)
	sync()
	if got := list(order); got != "b a c" {
		t.Fatalf("before: %q", got)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE notices SET read_at = now()"); err != nil {
		t.Fatal(err)
	}
	before := list(seen)
	if n := list("SELECT count(*)::text FROM notices WHERE read_at IS NOT NULL"); n != "6" {
		t.Fatalf("%s seen rows, want 6: three notes for each of two accounts", n)
	}
	files["entries/new.json"] = &fstest.MapFile{Data: []byte(note("new", "2026-01-02"))}
	files["entries/late.json"] = &fstest.MapFile{Data: []byte(note("late", "2025-12-31"))}
	sync()
	if got := list(order); got != "new late b a c" { // a typed day long past does not bury a note that is new here
		t.Errorf("after: %q", got)
	}
	if after := list(seen); after != before {
		t.Errorf("seen rows changed:\n before %s\n after  %s", before, after)
	}
}

// A note is published when Sync first adds it, whatever day its author typed, and stays so.
func TestSyncKeepsWhenEachWasPublished(t *testing.T) {
	t.Parallel()
	d := withAccounts(t)
	ctx := context.Background()
	sync := func(entries ...Entry) {
		t.Helper()
		if err := Sync(ctx, d.Owner, entries); err != nil {
			t.Fatal(err)
		}
	}
	text := func(query string) string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(ctx, query).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const published = "SELECT string_agg(account_id || (data->>'note') || ' ' || created_at, ', ' ORDER BY id) FROM notices WHERE data->>'note' IN ('b', 'a')"
	a, b := Entry{ID: "a", Title: "A", Summary: "a"}, Entry{ID: "b", Title: "B", Summary: "b", Released: "2026-01-02"}
	sync(b, a) // one deploy
	if got := text("SELECT count(DISTINCT created_at)::text || ' ' || bool_and(created_at > now() - interval '1 hour') FROM notices"); got != "1 true" {
		t.Fatalf("notes of one deploy: %s, want one time, now", got)
	}
	// both have been out for a while
	if _, err := d.Owner.Exec(ctx, "UPDATE notices SET created_at = created_at - interval '3 days'"); err != nil {
		t.Fatal(err)
	}
	was := text(published)

	a.Title, b.Released = "A, edited", "2026-05-06"
	z := Entry{ID: "z", Released: "2025-01-01", Title: "Z", Summary: "z"}
	for range 2 { // the deploy that edits both and adds z, and a restart
		sync(b, a, z)
		if got := text(published); got != was {
			t.Fatalf("published times moved:\n%s\nwas:\n%s", got, was)
		}
	}
	if got := text("SELECT string_agg(DISTINCT title, ', ') FROM notices WHERE data->>'note' = 'a'"); got != "A, edited" {
		t.Errorf("the edited note is %q, want its new title", got)
	}
	// newest first; b and a, of one deploy, stay in the order they were listed in
	if got := rows(t, d.Owner); !strings.HasPrefix(got, "z 2025-01-01") || strings.Index(got, "|b ") > strings.Index(got, "|a ") {
		t.Errorf("order: %q", got)
	}
}

// The embedded entries sync into a fresh database.
func TestSyncEmbedded(t *testing.T) {
	t.Parallel()
	d := withAccounts(t)
	entries, err := Entries()
	if err != nil {
		t.Fatal(err)
	}
	if err := Sync(context.Background(), d.Owner, entries); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.Owner.QueryRow(context.Background(), "SELECT count(*) FROM notices WHERE kind = 'release_note'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2*len(entries) {
		t.Fatalf("%d rows for %d entries and two accounts", n, len(entries))
	}
}

// An account made later has the notes that are out, each with the time it was published here, and has seen none.
func TestGiveANewAccount(t *testing.T) {
	t.Parallel()
	d := withAccounts(t)
	ctx := context.Background()
	notes := []Entry{{ID: "b", Title: "B", Summary: "b"}, {ID: "a", Title: "A", Summary: "a"}}
	if err := Sync(ctx, d.Owner, notes); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE notices SET created_at = '2026-01-02', read_at = '2026-01-03'"); err != nil {
		t.Fatal(err)
	}
	notes = append([]Entry{{ID: "c", Title: "C", Summary: "c"}}, notes...)
	if err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
		var eve int64
		if err := tx.QueryRow(ctx, "INSERT INTO accounts (username, password_hash, role_name) VALUES ('eve', 'x', 'eve_role') RETURNING id").Scan(&eve); err != nil {
			return err
		}
		return Give(ctx, tx, eve, notes)
	}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(a.username || ' ' || (n.data->>'note') || CASE WHEN n.created_at > now() - interval '1 hour' THEN ' now' ELSE ' ' || n.created_at::date END ||
		CASE WHEN n.read_at IS NULL THEN '' ELSE ' read' END, ', ' ORDER BY a.id, n.created_at DESC, (n.data->>'position')::int) FROM notices n JOIN accounts a ON a.id = n.account_id`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "ann b 2026-01-02 read, ann a 2026-01-02 read, dan b 2026-01-02 read, dan a 2026-01-02 read, eve c now, eve b 2026-01-02, eve a 2026-01-02"; got != want {
		t.Errorf("notes:\n%s\nwant:\n%s", got, want)
	}
}

func rows(t *testing.T, p interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) string {
	t.Helper()
	r, err := p.Query(context.Background(), `SELECT data->>'note', coalesce(data->>'released_on', '-'), title, body, data->>'media_url', data->>'media_alt' FROM notices
		WHERE account_id = (SELECT min(id) FROM accounts) ORDER BY created_at DESC, (data->>'position')::int, data->>'note'`)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for r.Next() {
		var id, rel, title, summary, media, alt string
		if err := r.Scan(&id, &rel, &title, &summary, &media, &alt); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.Join([]string{id, rel, title, summary, media, alt}, " ") + "|")
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Builders write mock-ups when they have no way to capture a real demo: AGENTS.md names the
// helper next to the rule, and the Makefile has it.
func TestDemoCaptureHelperIsDocumented(t *testing.T) {
	t.Parallel()
	for file, want := range map[string]string{
		"../../AGENTS.md": "make whatsnew-shot PAGE=",
		"../../Makefile":  "\nwhatsnew-shot:",
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s does not name the demo capture helper (%q)", file, strings.TrimSpace(want))
		}
	}
}
