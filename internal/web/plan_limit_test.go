package web

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/usage"
)

func TestPlanUsageLimit(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	now := seedUsage(t, d)
	ts := h.(*testServer)
	other := sessionFor(t, ts.store, extraAccountFor(t, h, "other"))
	const route = "/api/usage/limit"
	const prefix = `{"provider":"claude","login":"ada@example.com","limitPct":`
	const body = prefix + "25}"
	if r := call(t, anon(h), "PUT", route, body, sameOriginFetch); r.Code != 401 {
		t.Fatalf("anonymous: %d", r.Code)
	}
	if r := call(t, h, "PUT", route, body, map[string]string{"Origin": "https://other.example.com"}); r.Code != 403 {
		t.Fatalf("cross-origin: %d", r.Code)
	}
	if r := call(t, h, "PUT", route, body, sameOriginFetch, other); r.Code != 404 {
		t.Fatalf("other owner: %d", r.Code)
	}
	save := func(raw string, code int) {
		t.Helper()
		if r := call(t, h, "PUT", route, raw, sameOriginFetch); r.Code != code {
			t.Fatalf("%s: %d %s", raw, r.Code, r.Body)
		}
	}
	save(strings.Replace(body, "ada", "absent", 1), 404)
	save(`{"provider":"claude","login":"ada@example.com"}`, 400)
	save(body+"{}", 400)
	const query = "select limit_pct::text from plan_fees where login='ada@example.com'"
	check := func(want any) {
		t.Helper()
		if rows := runSQLAPI(t, h, nil, query).Rows; len(rows) != 1 || rows[0][0] != want {
			t.Fatalf("want %v, got %v", want, rows)
		}
	}
	for _, v := range []string{"0", "1", "95", "100", "25"} {
		save(prefix+v+"}", 204)
		check(v)
	}
	for _, bad := range []string{"-1", "101", "1.5", `"25"`, "true", "[]", "{}", "1e3"} {
		save(prefix+bad+"}", 400)
	}
	if len(runSQLAPI(t, h, other, query).Rows) != 0 {
		t.Fatal("limit visible to another account")
	}
	if _, err := d.Owner.Exec(t.Context(), "update plan_fees set limit_pct=101"); err == nil {
		t.Fatal("invalid limit stored")
	}
	if r := call(t, h, "PUT", feeRoute, sampleFees, sameOriginFetch); r.Code != 204 {
		t.Fatal(r.Body)
	}
	at := now.Add(time.Minute)
	report := usage.Report{CollectedAt: at, Sources: []usage.Source{{Provider: usage.Claude, Accounts: []usage.Account{{ID: "ada@example.com", Active: true, ObservedAt: at, Windows: []usage.Window{{ID: "7d", Seconds: usage.Week, UsedPct: 25, ResetsAt: at.Add(time.Hour)}}}}}}}
	if err := fleet.New(d.Owner).RecordUsage(t.Context(), "host-1", report, at); err != nil {
		t.Fatal(err)
	}
	check("25")
	if b := get(t, h, "/api/usage", nil).Body.String(); !strings.Contains(b, `"limitPct":25`) {
		t.Fatal(b)
	}
	save(prefix+"null}", 204)
	check(nil)
	if rows := runSQLAPI(t, h, nil, "select monthly::text from plan_fees where login='ada@example.com'").Rows; rows[0][0] != "12.34" {
		t.Fatal(rows)
	}
	const history = `SELECT (data->'limitPct')::text FROM audit
		WHERE action='plan_limit.save' AND actor_kind='browser' AND result='done'
		AND object_kind='plan' AND object_id='claude/ada@example.com' ORDER BY id`
	if rows := runSQLAPI(t, h, nil, history).Rows; len(rows) != 6 || rows[4][0] != "25" || rows[5][0] != "null" {
		t.Fatal(rows)
	}
	// Saved logins can be configured before any meter has reported them.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at)
 VALUES ($1,'codex','plan-a@example.com','\x00',now(),now(),now())`, ts.acct.ID); err != nil {
		t.Fatal(err)
	}
	save(`{"provider":"codex","login":"plan-a@example.com","limitPct":1}`, 204)
	if page := get(t, h, "/usage", nil).Body.String(); !strings.Contains(page, "Custom limit · 1%") || !strings.Contains(page, "No reading yet") {
		t.Error("saved plan has no visible limit before the first reading")
	}
}

func TestPlanLimitConcurrentEdits(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	results := make(chan int, 2)
	go func() { results <- call(t, h, "PUT", feeRoute, sampleFees, sameOriginFetch).Code }()
	go func() {
		results <- call(t, h, "PUT", "/api/usage/limit", `{"provider":"claude","login":"ada@example.com","limitPct":0}`, sameOriginFetch).Code
	}()
	for range 2 {
		if code := <-results; code != 204 {
			t.Errorf("save returned %d", code)
		}
	}
	rows := runSQLAPI(t, h, nil, "select monthly::text,limit_pct::text from plan_fees where login='ada@example.com'").Rows
	if len(rows) != 1 || rows[0][0] != "12.34" || rows[0][1] != "0" {
		t.Fatal(rows)
	}
	if page := get(t, h, "/usage", nil).Body.String(); !strings.Contains(page, "Custom limit · 0%") {
		t.Fatal("zero shown as default")
	}
}

func TestPlanUsageLimitMeter(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	for _, limit := range []int{30, 40} {
		r := call(t, h, "PUT", "/api/usage/limit", fmt.Sprintf(`{"provider":"claude","login":"ada@example.com","limitPct":%d}`, limit), sameOriginFetch)
		if r.Code != 204 {
			t.Fatal(r.Code)
		}
		for _, path := range []string{"/usage", "/hosts"} {
			body := get(t, h, path, nil).Body.String()
			if !strings.Contains(body, fmt.Sprintf("%d%% limit", limit)) || !strings.Contains(body, "70% left") || strings.Contains(body, "Plan limit reached") != (limit == 30) || limit == 40 && !strings.Contains(body, "May reach limit in 1d 4h") {
				t.Errorf("incorrect %d%% meter on %s", limit, path)
			}
		}
	}
}

func TestPlanLimitGatewayDisplay(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'claude','ada@example.com','USD',31);
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at)
 VALUES (1,'claude','ada@example.com','\x00',now(),now(),now());
 INSERT INTO gateway_login_state(login_id,account_id,last_headers,last_seen_at)
 SELECT id,account_id,jsonb_build_object('anthropic-ratelimit-unified-5h-utilization','0.31',
 'anthropic-ratelimit-unified-5h-reset',extract(epoch from now()+interval '1 hour')::bigint::text),now() FROM broker_provider_logins`); err != nil {
		t.Fatal(err)
	}
	check := func(used string) {
		t.Helper()
		body := get(t, h, "/api/usage", nil).Body.String()
		if !strings.Contains(body, `"usedPct":`+used) || strings.Count(body, `"id":"5h"`) != 1 {
			t.Errorf("expected one 5h window at %s: %s", used, body)
		}
	}
	check("31")
	if _, err := d.Owner.Exec(t.Context(), "UPDATE gateway_login_state SET last_seen_at=now()-interval '1 hour'"); err != nil {
		t.Fatal(err)
	}
	check("12")
}
