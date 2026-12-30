package web

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
)

const feeRoute = "/api/usage/fees"
const sampleFees = `{"fees":[{"provider":"claude","login":"ada@example.com","monthly":"12.34","currency":"USD","renewal":"2032-03-04"},{"provider":"claude","login":"grace@example.com","monthly":"8","currency":"EUR","renewal":""}]}`

func TestPlanFees(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	ts := h.(*testServer)
	other := sessionFor(t, ts.store, extraAccountFor(t, h, "other"))
	key := keyOf(t, h, "host-1")
	sendReport(t, h, wfReport())
	_, api := issueAPIKey(t, h, createWorkflow(t, h, apiWorkflowDef("host-1")), "test")
	_, agent := issueAgentToken(t, h, key, `{"scope":"all","actions":["plan_edit"],"ttl":"1h"}`)
	for _, token := range []string{key, api, agent, botToken(t, h, ts.acct.ID, "create")} {
		hdr := maps.Clone(sameOriginFetch)
		hdr["Authorization"] = "Bearer " + token
		for _, target := range []http.Handler{anon(h), h} {
			if r := call(t, target, "PUT", feeRoute, sampleFees, hdr); r.Code != 403 {
				t.Errorf("token: %d", r.Code)
			}
		}
	}
	if r := call(t, anon(h), "PUT", feeRoute, sampleFees, sameOriginFetch); r.Code != 401 {
		t.Errorf("anonymous: %d", r.Code)
	}
	if r := call(t, h, "PUT", feeRoute, sampleFees, map[string]string{"Origin": "https://other.example.com"}); r.Code != 403 {
		t.Errorf("origin: %d", r.Code)
	}
	if r := call(t, h, "PUT", feeRoute, sampleFees, sameOriginFetch, other); r.Code != 404 {
		t.Errorf("other: %d", r.Code)
	}
	save := func(body string, status int) {
		t.Helper()
		if r := call(t, h, "PUT", feeRoute, body, sameOriginFetch); r.Code != status {
			t.Fatalf("save: %d %s", r.Code, r.Body)
		}
	}
	for _, bad := range []string{"-3", "12.345", "1e6", "NaN", "1000000000"} {
		save(strings.Replace(sampleFees, "12.34", bad, 1), 400)
	}
	save(strings.Replace(sampleFees, "USD", "US1", 1), 400)
	save(strings.Replace(sampleFees, "2032-03-04", "2032-02-31", 1), 400)
	save(strings.Replace(sampleFees, "grace", "ada", 1), 400)
	save(strings.Replace(sampleFees, "grace", "absent", 1), 404)
	const query = "select monthly::text,currency,renewal::text from plan_fees order by login"
	if len(runSQLAPI(t, h, nil, query).Rows) != 0 {
		t.Fatal("partial save")
	}
	save(sampleFees, 204)
	rows := runSQLAPI(t, h, nil, query).Rows
	if len(rows) != 2 || rows[0][0] != "12.34" || rows[0][1] != "USD" || rows[0][2] != "2032-03-04" || rows[1][2] != nil {
		t.Fatalf("fees: %v", rows)
	}
	if len(runSQLAPI(t, h, other, query).Rows) != 0 {
		t.Fatal("fees visible across accounts")
	}
	if len(runSQLAPI(t, h, nil, "select action from audit_log where action='plan_fees.save' and actor_kind='browser' and session_id is not null").Rows) != 1 {
		t.Fatal("missing audit")
	}
	save(strings.NewReplacer("12.34", "", "2032-03-04", "", "\"8\"", "\"0\"").Replace(sampleFees), 204)
	rows = runSQLAPI(t, h, nil, query).Rows
	if len(rows) != 2 || rows[0][0] != nil || rows[0][2] != nil || rows[1][0] != "0.00" {
		t.Fatalf("clear: %v", rows)
	}
	if err := db.CheckContract(t.Context(), d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}

func TestPlanSubscriptionScope(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	_, err := d.Owner.Exec(t.Context(), `
 INSERT INTO usage_accounts(provider,account,plan,first_seen,last_seen)
 SELECT 'claude',login,tier,now()-interval '30 days',now() FROM (VALUES ('default',''),('gone@example.com',''),('free@example.com','Free'),('off@example.com','')) f(login,tier);
 INSERT INTO usage_sources(host,provider,account,ok,received_at)
 SELECT 'host-1',provider,account,true,case when account='gone@example.com' then now()-interval '20 days' else now() end FROM usage_accounts ON CONFLICT DO NOTHING;
 INSERT INTO broker_provider_logins(account_id,provider,login,enabled,sealed,access_expires_at,enrolled_at,updated_at)
 SELECT account_id,'claude',l,onoff,'\x00',now(),now(),now() FROM host_keys CROSS JOIN (VALUES ('off@example.com',false),('only@example.com',true),('ada@example.com',true)) f(l,onoff) WHERE host='host-1';
 INSERT INTO model_prices(provider,model,effective_from,input_usd_per_mtok) VALUES ('claude','test-model',now()-interval '2 days',3);
 INSERT INTO gateway_requests(account_id,host,provider,login_id,model,status,input_tokens,started_at)
 SELECT account_id,'host-1',provider,id,case when login='only@example.com' then 'unpriced' else 'test-model' end,200,1000000,date_trunc('hour',now())-interval '5 minutes' FROM broker_provider_logins;`)
	if err != nil {
		t.Fatal(err)
	}
	rows := runSQLAPI(t, h, nil, `select s.login,v.est_cost_usd::text,v.est_cost_usd is not distinct from h.est_cost_usd
 from plan_subscriptions s left join plan_hour_value v using(provider,login)
 left join login_llm_usage_hourly h using(provider,login) order by s.login`).Rows
	if len(rows) != 3 || rows[0][1] != "3.000000" || rows[0][2] != true || rows[1][0] != "grace@example.com" || rows[2][0] != "only@example.com" || rows[2][1] != nil || rows[2][2] != true {
		t.Fatalf("subscriptions: %v", rows)
	}
}
