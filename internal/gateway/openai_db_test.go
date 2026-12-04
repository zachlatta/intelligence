package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestLoginsCarryTheCodexAccountID(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	login, access := f.enrollCodex(t, "c@example.com", codexAccountID, f.clk.now().Add(10*24*time.Hour))
	l := &Logins{DB: f.pool(t), Box: f.box, Now: f.clk.now}
	up, err := l.Current(context.Background(), 1, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if up.LoginID != login.ID || up.AccessToken != access || up.AccountID != codexAccountID {
		t.Fatalf("got login %s account %q: want %s's token and ChatGPT account", up.LoginID, up.AccountID, login.ID)
	}
	if s := fmt.Sprintf("%v %+v %#v", up, up, up); strings.Contains(s, access) || strings.Contains(s, codexAccountID) {
		t.Errorf("a printed Upstream shows its token or account id: %s", s)
	}
}

// codexQuota is the recorded exchange's quota headers, as the OpenAI adapter keeps them.
func codexQuota(t *testing.T, used string) map[string]string {
	t.Helper()
	h := http.Header{}
	for k, v := range readExchange(t, "openai/responses-base-url-env-key.exchange.json").ResponseHeaders {
		h.Set(k, v)
	}
	if used != "" {
		h.Set("X-Codex-Primary-Used-Percent", used)
	}
	return OpenAI(nil).quota(h)
}

func codexRecord(login string, at time.Time, quota map[string]string) Record {
	ttfb, dur := 40, 1000
	return Record{AccountID: 1, Host: "host-a", Provider: "codex", LoginID: login, Path: "/backend-api/codex/responses", Status: 200,
		Usage:     Usage{Model: "gpt-6.2-sol", InputTokens: 2981, CacheReadTokens: 10368, OutputTokens: 51},
		StartedAt: at, TTFB: &ttfb, Duration: &dur, Quota: quota}
}

type reading struct {
	used         float64
	seconds      int
	resets       time.Time
	first, last  time.Time
	observations int
	source       string
}

func codexReadings(t *testing.T, f dbFixture, login string) []reading {
	t.Helper()
	rows, err := f.d.Owner.Query(context.Background(), `SELECT used_pct, coalesce(window_seconds, 0), coalesce(resets_at, 'epoch'), first_observed, last_observed,
		observations, source FROM usage_readings WHERE provider = 'codex' AND account = $1 AND window_id = '7d' ORDER BY first_observed`, login)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []reading
	for rows.Next() {
		var r reading
		if err := rows.Scan(&r.used, &r.seconds, &r.resets, &r.first, &r.last, &r.observations, &r.source); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCodexQuotaBecomesLoginStateAndUsageReadings(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	login, _ := f.enrollCodex(t, "c@example.com", codexAccountID, f.clk.now().Add(10*24*time.Hour))
	store := &DBStore{DB: f.pool(t)}
	t0 := time.Now().UTC().Truncate(time.Millisecond)
	write := func(recs ...Record) {
		t.Helper()
		if dropped, err := store.Write(ctx, recs); err != nil || dropped != 0 {
			t.Fatalf("write: dropped %d, %v", dropped, err)
		}
	}
	write(codexRecord(login.ID, t0, codexQuota(t, "")))

	var used, plan string
	if err := f.d.Owner.QueryRow(ctx, `SELECT last_headers->>'x-codex-primary-used-percent', last_headers->>'x-codex-plan-type'
		FROM gateway_login_state WHERE login_id = $1`, login.ID).Scan(&used, &plan); err != nil {
		t.Fatal(err)
	}
	if used != "14" || plan != "pro" {
		t.Errorf("login state %q %q", used, plan)
	}
	seen := t0.Add(time.Second) // the response's end
	reset := time.Unix(1796888245, 0).UTC().Round(time.Minute)
	rs := codexReadings(t, f, "c@example.com")
	if len(rs) != 1 || rs[0].used != 14 || rs[0].seconds != 604800 || !rs[0].resets.Equal(reset) || !rs[0].first.Equal(seen) ||
		rs[0].observations != 1 || rs[0].source != "gateway" {
		t.Fatalf("readings %+v", rs)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT plan FROM usage_accounts WHERE provider = 'codex' AND account = 'c@example.com'`).Scan(&plan); err != nil || plan != "pro" {
		t.Errorf("usage account plan %q: %v", plan, err)
	}

	// The same value later extends the reading; a new value starts the next; an older record
	// (replayed from the spool) changes nothing.
	write(codexRecord(login.ID, t0.Add(time.Minute), codexQuota(t, "")))
	write(codexRecord(login.ID, t0.Add(2*time.Minute), codexQuota(t, "15")))
	write(codexRecord(login.ID, t0.Add(-time.Hour), codexQuota(t, "9")))
	rs = codexReadings(t, f, "c@example.com")
	if len(rs) != 2 || rs[0].used != 14 || rs[0].observations != 2 || !rs[0].last.Equal(seen.Add(time.Minute)) ||
		rs[1].used != 15 || rs[1].source != "gateway" || !rs[1].first.Equal(seen.Add(2*time.Minute)) {
		t.Fatalf("readings %+v", rs)
	}
	// A response without quota headers, or a refused one, adds no reading.
	write(codexRecord(login.ID, t0.Add(3*time.Minute), nil))
	if rs := codexReadings(t, f, "c@example.com"); len(rs) != 2 || rs[1].observations != 1 {
		t.Fatalf("readings %+v", rs)
	}

	// The account reads its gateway readings with the SQL API's read-only role, as current usage;
	// another account does not.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('ann-host', 1, md5(random()::text), now())`); err != nil {
		t.Fatal(err)
	}
	var current float64
	if err := dbtest.Reader(t, f.d, "ann-host").QueryRow(ctx, `SELECT used_pct FROM usage_current
		WHERE provider = 'codex' AND account = 'c@example.com' AND window_id = '7d'`).Scan(&current); err != nil || current != 15 {
		t.Errorf("account 1 reads current %v: %v", current, err)
	}
	// The fixture made account 1 by hand: the next account Reader makes must not reuse its id.
	if _, err := f.d.Owner.Exec(ctx, `SELECT setval(pg_get_serial_sequence('accounts', 'id'), 1)`); err != nil {
		t.Fatal(err)
	}
	var others int
	if err := dbtest.Reader(t, f.d, "someone-elses-host").QueryRow(ctx, `SELECT count(*) FROM usage_readings`).Scan(&others); err != nil || others != 0 {
		t.Errorf("another account reads %d readings: %v", others, err)
	}
}

func TestHostReadingsKeepTheirSource(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	// V1 writes as it always has, naming no source.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO usage_accounts (provider, account, label, plan, first_seen, last_seen) VALUES ('codex', 'h@example.com', '', '', $1, $1)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO usage_readings (provider, account, window_id, used_pct, first_observed, last_observed)
		VALUES ('codex', 'h@example.com', '7d', 3, $1, $1)`, now); err != nil {
		t.Fatal(err)
	}
	if rs := codexReadings(t, f, "h@example.com"); len(rs) != 1 || rs[0].source != "host" {
		t.Fatalf("readings %+v: want source host", rs)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE usage_readings SET source = 'elsewhere'`); err == nil {
		t.Error("source took a value outside host and gateway")
	}
}
