package webtest

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

func TestClockAdvancesAndSets(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	c := NewClock(start)
	if !c.Now().Equal(start) {
		t.Fatalf("Now = %v, want %v", c.Now(), start)
	}
	c.Add(5 * time.Minute)
	if want := start.Add(5 * time.Minute); !c.Now().Equal(want) {
		t.Fatalf("after Add: %v, want %v", c.Now(), want)
	}
	later := start.Add(2 * time.Hour)
	c.Set(later)
	if !c.Now().Equal(later) {
		t.Fatalf("after Set: %v, want %v", c.Now(), later)
	}
}

func TestHTTPAndSQLHelpers(t *testing.T) {
	t.Parallel()
	if got := SQLQuery("SELECT 1"); got != `{"query":"SELECT 1"}` {
		t.Fatalf("SQLQuery = %s", got)
	}
	if got := JSONQuote("a\"b"); got != `"a\"b"` {
		t.Fatalf("JSONQuote = %s", got)
	}
	rep := HostReport("host-2", "/w/other")
	if rep.Name != "host-2" || len(rep.Paseo.Workspaces) == 0 || rep.Paseo.Workspaces[0].ProjectRoot != "/w/other" {
		t.Fatalf("HostReport = %+v", rep)
	}
	var gotHeader, gotField string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Test")
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			gotField = r.FormValue("k")
		}
		_, _ = w.Write([]byte("ok"))
	})
	if body := OKPage(t, h, "/demo"); body != "ok" {
		t.Fatalf("OKPage = %q", body)
	}
	if rec := Get(t, h, "/demo", map[string]string{"X-Test": "v1"}); rec.Code != http.StatusOK || gotHeader != "v1" {
		t.Fatalf("Get = %d header=%q", rec.Code, gotHeader)
	}
	if rec := PostForm(t, h, "/submit", url.Values{"k": {"val"}}, SameOriginFetch); rec.Code != http.StatusOK || gotField != "val" {
		t.Fatalf("PostForm = %d field=%q", rec.Code, gotField)
	}
}

// TestJoinHostFastMatchesEnrollment checks that Fixture.HostKey's single-transaction fast path
// writes the same host_keys state, no enrollment left, and audit_log actions/summaries as
// JoinHost's full Enroll + Claim + Collect flow.
func TestJoinHostFastMatchesEnrollment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	d1 := dbtest.New(t)
	f1 := FixtureFor(t, d1)
	k1 := JoinHost(t, f1.Store, f1.Account, "host-a")
	if ok, err := f1.Store.HostKey(ctx, "host-a", k1); err != nil || !ok {
		t.Fatalf("JoinHost key rejected: ok=%v err=%v", ok, err)
	}

	d2 := dbtest.New(t)
	f2 := FixtureFor(t, d2)
	k2 := f2.HostKey(t, "host-a")
	if ok, err := f2.Store.HostKey(ctx, "host-a", k2); err != nil || !ok {
		t.Fatalf("HostKey fast key rejected: ok=%v err=%v", ok, err)
	}

	snapshot := func(d dbtest.DB) []string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `
			SELECT 'enroll:' || count(*)::text FROM credentials WHERE kind = 'enrollment'
			UNION ALL
			SELECT 'key:' || host || ':' || account_id::text FROM host_keys ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		arows, err := d.Owner.Query(ctx, `
			SELECT action || '|' || actor_kind || '|' || actor_id || '|' || object_kind || '|' || object_id || '|' || data::text
			FROM audit WHERE action IN ('host.claim', 'host_key.create', 'host_key.replace') ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		aud, err := pgx.CollectRows(arows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return append(out, aud...)
	}

	got1, got2 := snapshot(d1), snapshot(d2)
	if len(got1) != len(got2) {
		t.Fatalf("mismatch:\nJoinHost: %v\nHostKey:  %v", got1, got2)
	}
	for i := range got1 {
		if got1[i] != got2[i] {
			t.Errorf("row %d: JoinHost=%q HostKey=%q", i, got1[i], got2[i])
		}
	}
}

const playwrightShortHelperEnv = "INTELLIGENCE_WEBTEST_SHORT_HELPER"

func TestPlaywrightShortModeHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv(playwrightShortHelperEnv) != "1" {
		t.Skip("only invoked by TestPlaywrightRunnerSkipsInShortMode")
	}
	if !testing.Short() {
		t.Fatal("helper expects -test.short")
	}
	// Default runner skips in -short mode even when Require is true and uv is absent.
	r := PlaywrightRunner{Require: true}
	if skipped, reason, err := r.Check(t.Context()); err != nil || !skipped || reason == "" {
		t.Fatalf("Check in -short mode = (skipped=%v, reason=%q, err=%v), want skipped=true err=nil", skipped, reason, err)
	}
	if skipped, out, err := r.RunDriver(t.Context(), "driver.py"); err != nil || !skipped || out == "" {
		t.Fatalf("RunDriver in -short mode = (skipped=%v, out=%q, err=%v), want skipped=true err=nil", skipped, out, err)
	}
	// Explicit UVBin/Env runners (used by unit tests of PlaywrightRunner itself) still execute.
	missing := filepath.Join(t.TempDir(), "no-such-uv")
	if skipped, _, err := (PlaywrightRunner{UVBin: missing, Require: true}).Check(t.Context()); skipped || err == nil {
		t.Fatalf("explicit UVBin Check in -short mode = (skipped=%v, err=%v), want skipped=false err!=nil", skipped, err)
	}
}

func TestPlaywrightRunnerSkipsInShortMode(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.short", "-test.run=^TestPlaywrightShortModeHelper$", "-test.v")
	cmd.Env = append(os.Environ(), playwrightShortHelperEnv+"=1", "PATH="+t.TempDir(), BrowserEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("PlaywrightRunner -short helper failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestPlaywrightShortModeHelper") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
