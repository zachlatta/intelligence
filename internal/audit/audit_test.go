package audit_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func insertTestAccount(t testing.TB, d dbtest.DB, id int64, username string) int64 {
	t.Helper()
	role := d.Role + "_a" + strings.TrimSpace(time.Duration(id).String())
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO accounts (id, username, password_hash, role_name, created_at, password_changed_at)
		VALUES ($1, $2, 'hash', $3, now(), now())`, id, username, role); err != nil {
		t.Fatalf("insert test account %s: %v", username, err)
	}
	return id
}

func TestSanitizeSummaryStripsSecretsAndBodies(t *testing.T) {
	t.Parallel()
	in := map[string]any{
		"host":           "host-alpha",
		"token_id":       "00000000-0000-4000-8000-000000000001",
		"token_prefix":   "isql_abcdefg",
		"cap_tokens":     50000,
		"changed_fields": []string{"password"},
		"password":       "super-secret-password",
		"token":          "imcp_secret_value_123",
		"key_hash":       "deadbeef",
		"cookie":         "session=abc",
		"content":        "private bot file body",
		"body":           "message text",
		"endpoint":       "https://push.example/secret-sub",
		"p256dh":         "rawkey",
		"auth":           "rawauth",
		"sneaky_field":   "leaked ibk_1234567890abcdef",
		"nested": map[string]any{
			"safe":          "ok",
			"claim_secret":  "hidden",
			"bearer_string": "Bearer supersecret",
		},
	}
	got := audit.SanitizeSummary(in)
	for _, forbidden := range []string{"password", "token", "key_hash", "cookie", "content", "body", "endpoint", "p256dh", "auth"} {
		if _, ok := got[forbidden]; ok {
			t.Errorf("forbidden key %q survived sanitization", forbidden)
		}
	}
	if got["host"] != "host-alpha" || got["token_id"] != "00000000-0000-4000-8000-000000000001" || got["token_prefix"] != "isql_abcdefg" {
		t.Errorf("safe metadata stripped: %#v", got)
	}
	if got["sneaky_field"] != "[redacted]" {
		t.Errorf("secret prefix in value not redacted: %#v", got["sneaky_field"])
	}
	nested, ok := got["nested"].(map[string]any)
	if !ok {
		t.Fatalf("nested map missing: %#v", got["nested"])
	}
	if _, has := nested["claim_secret"]; has {
		t.Error("nested claim_secret survived")
	}
	if nested["bearer_string"] != "[redacted]" {
		t.Errorf("nested bearer_string = %#v, want [redacted]", nested["bearer_string"])
	}
	if nested["safe"] != "ok" {
		t.Errorf("nested safe = %#v, want ok", nested["safe"])
	}
}

func TestParseDeviceAndClientAddr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36", "Chrome on Mac"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1", "Safari on iPhone"},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:132.0) Gecko/20100101 Firefox/132.0", "Firefox on Linux"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0", "Edge on Windows"},
		{"IntelligenceAndroid/1.0 (Pixel)", "Intelligence Android app"},
		{strings.Repeat("a", 79) + "é", strings.Repeat("a", 79)}, // never cut through a character
		{"", ""},
	}
	for _, tc := range cases {
		if got := audit.ParseDevice(tc.ua); got != tc.want {
			t.Errorf("ParseDevice(%q) = %q, want %q", tc.ua, got, tc.want)
		}
	}

	r := httptest.NewRequest(http.MethodPost, "/api/session", nil)
	r.RemoteAddr = "198.51.100.7:54321"
	if got := audit.ClientAddr(r); got != "198.51.100.7" {
		t.Errorf("ClientAddr(RemoteAddr) = %q, want 198.51.100.7", got)
	}
	r.Header.Set("X-Forwarded-For", "192.0.2.200, 203.0.113.42") // the caller sent the first itself
	if got := audit.ClientAddr(r); got != "203.0.113.42" {
		t.Errorf("ClientAddr(XFF) = %q, want 203.0.113.42", got)
	}
}

func TestRecordRefusalIsRateLimited(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	alice, bob := insertTestAccount(t, d, 1, "alice"), insertTestAccount(t, d, 2, "bob")

	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	lim := audit.NewRefusalLimiter(3, 10*time.Second, 5, time.Minute, 16, func() time.Time { return now })
	kind := audit.ActorAnonymous
	refuse := func(acct *int64, key string, times int) int {
		t.Helper()
		written := 0
		for range times {
			ok, err := audit.RecordRefusal(ctx, d.Owner, lim, key, audit.Entry{
				CreatedAt: now, AccountID: acct, Action: "session.sign_in", ObjectType: "session",
				Actor:   audit.Actor{Kind: kind, Device: "Chrome on Mac", ClientAddr: "192.0.2.9"},
				Summary: map[string]any{"reason": "bad_credentials"},
			})
			if err != nil {
				t.Fatalf("RecordRefusal: %v", err)
			}
			if ok {
				written++
			}
		}
		return written
	}

	if got := refuse(audit.AccountID(alice), "from 192.0.2.9", 10); got != 3 {
		t.Fatalf("burst of one caller wrote %d rows, want 3", got)
	}
	// A caller that changes its address each time still meets the account's own limit.
	got := 0
	for i := range 10 {
		got += refuse(audit.AccountID(alice), fmt.Sprintf("from 192.0.2.%d", 20+i), 1)
	}
	if got != 2 {
		t.Fatalf("other callers wrote %d rows, want the account's remaining 2", got)
	}
	// One account's flood, or an anonymous one, does not hide another account's refusals.
	refuse(nil, "anonymous", 20)
	if got := refuse(audit.AccountID(bob), "from 192.0.2.9", 1); got != 1 {
		t.Fatal("alice's flood kept bob's refusal out")
	}

	// Nor does a flood of failed sign-ins hide what the account's own callers are refused.
	kind = audit.ActorBrowser
	if got := refuse(audit.AccountID(alice), "alice's browser", 1); got != 1 {
		t.Fatal("failed sign-ins kept a signed-in caller's refusal out")
	}
	kind = audit.ActorAnonymous

	now = now.Add(time.Minute) // one row refills, and says how many were left out before it
	if got := refuse(audit.AccountID(alice), "from 192.0.2.9", 5); got != 1 {
		t.Fatalf("after a minute wrote %d rows, want 1", got)
	}
	var rows, left int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*), coalesce(sum((summary->>'left_out_before')::int), 0)
		FROM audit_events WHERE account_id = $1 AND result = 'refused'`, alice).Scan(&rows, &left); err != nil {
		t.Fatal(err)
	}
	if rows != 7 || left != 15 {
		t.Fatalf("alice has %d refused rows, %d left out; want 7 and 15", rows, left)
	}
}

// TestLongTextIsNeverCutThroughACharacter: Postgres refuses a row holding half a character, so a
// caller could keep its attempt out of the log with a long path of them.
func TestLongTextIsNeverCutThroughACharacter(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	acct := insertTestAccount(t, d, 1, "alice")
	for _, char := range []string{"é", "字", "🙂"} {
		for pad := range len(char) {
			text := strings.Repeat("x", pad) + strings.Repeat(char, 400)
			actor := audit.Actor{Kind: audit.ActorHostKey, ID: text, Device: text}
			if err := audit.Record(t.Context(), d.Owner, audit.Entry{AccountID: audit.AccountID(acct), Actor: actor,
				Action: "request.refused", ObjectType: "route", ObjectID: text, Summary: map[string]any{"name": text}}); err != nil {
				t.Errorf("%d bytes, then %s: %v", pad, char, err)
				continue
			}
			var kept string
			if err := d.Owner.QueryRow(t.Context(), `SELECT object_id FROM audit_events ORDER BY id DESC LIMIT 1`).Scan(&kept); err != nil {
				t.Fatal(err)
			}
			if body, cut := strings.CutSuffix(kept, "…"); !cut || !strings.HasPrefix(text, body) || len(body) <= 512-len(char) || len(body) > 512 {
				t.Errorf("%d bytes, then %s: kept %d bytes, want the first 512 or just under", pad, char, len(body))
			}
			if caller, _ := audit.Caller(audit.WithActor(t.Context(), actor)).(string); strings.Contains(caller, "\ufffd") || strings.Contains(caller, "\uFFFD") {
				t.Errorf("%d bytes, then %s: the caller holds half a character", pad, char)
			}
		}
	}
}

func TestRecordTxRollsBackTheChange(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	acctID := insertTestAccount(t, d, 1, "alice")

	// Prove that a failing audit insert rolls back the enclosing transaction.
	err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('rollback-host', now())`); err != nil {
			return err
		}
		// Empty action triggers audit error, forcing rollback.
		return audit.RecordTx(ctx, tx, audit.Entry{
			AccountID:  audit.AccountID(acctID),
			Action:     "",
			ObjectType: "host",
			ObjectID:   "rollback-host",
		})
	})
	if err == nil {
		t.Fatal("expected error from invalid audit entry")
	}
	var hostExists bool
	if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE name = 'rollback-host')`).Scan(&hostExists); err != nil {
		t.Fatal(err)
	}
	if hostExists {
		t.Fatal("host row committed despite audit failure; want rollback")
	}
}

func BenchmarkRecordTx(b *testing.B) {
	d := dbtest.New(b)
	ctx := b.Context()
	acctID := insertTestAccount(b, d, 1, "bench")
	entry := audit.Entry{
		AccountID:  audit.AccountID(acctID),
		Actor:      audit.Actor{Kind: audit.ActorBrowser, ID: "bench", Device: "Chrome on Mac", ClientAddr: "192.0.2.10"},
		Action:     "host.update",
		ObjectType: "host",
		ObjectID:   "host-alpha",
		Result:     audit.ResultDone,
		Summary:    map[string]any{"field": "intermittent", "before": false, "after": true},
	}
	b.ResetTimer()
	for range b.N {
		if err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
			return audit.RecordTx(ctx, tx, entry)
		}); err != nil {
			b.Fatal(err)
		}
	}
}
