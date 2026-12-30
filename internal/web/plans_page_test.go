package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
)

func TestPlansPageAccess(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	seedUsage(t, d)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	_, mcp := mintMCP(t, h)
	sendReport(t, h, wfReport())
	_, apiKey := issueAPIKey(t, h, createWorkflow(t, h, apiWorkflowDef("host-1")), "test")
	_, token := issueAgentToken(t, h, key, `{"scope":"all","actions":["plan_edit"],"ttl":"1h"}`)
	other := sessionFor(t, ts.store, extraAccountFor(t, ts, "other"))
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO broker_provider_logins (account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at)
 SELECT account_id,'claude','user@example.com','\x00',now(),now(),now() FROM host_keys WHERE host='host-1'`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/usage?days=30", "/credentials?days=30"} {
		for _, auth := range []string{"", key, token, mcp, apiKey} {
			var hdr map[string]string
			if auth != "" {
				hdr = map[string]string{"Authorization": "Bearer " + auth}
			}
			r := call(t, anon(h), http.MethodGet, path, "", hdr)
			if r.Code != 303 || r.Header().Get("Location") != "/login?next="+url.QueryEscape(path) || r.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("no session on %s: %d", path, r.Code)
			}
		}
		for _, cookie := range []*http.Cookie{ts.cookie, other} {
			r := call(t, h, http.MethodGet, path, "", nil, cookie)
			if strings.HasPrefix(path, "/credentials") {
				target := r.Header().Get("Location")
				if r.Code != 302 || target != "/usage?days=30&setup=1" || r.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("redirect: %d %q", r.Code, target)
					continue
				}
				r = call(t, h, http.MethodGet, target, "", nil, cookie)
			}
			if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || !strings.Contains(r.Body.String(), `href="/usage?days=30" class="on"`) {
				t.Errorf("%s: status, caching or days", path)
			}
			for _, want := range []string{"user@example.com", "ada@example.com", "host-1", "70% left"} {
				if strings.Contains(r.Body.String(), want) != (cookie == ts.cookie) {
					t.Errorf("wrong account visibility for %s on %s", want, path)
				}
			}
		}
	}
}

func TestPlansLoginCards(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	if _, err := d.Owner.Exec(t.Context(), `
 UPDATE usage_accounts SET label='user@example.com' WHERE account='grace@example.com';
 INSERT INTO broker_provider_logins (account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at,status,last_error)
 SELECT account_id,p,l,'\x00',now()+interval '1 hour',now(),now(),s,e FROM host_keys CROSS JOIN
 (VALUES ('claude','ada@example.com','refresh_failing','Refresh failed'),('codex','ada@example.com','active',''),('claude','user@example.com','active','')) AS b(p,l,s,e)
 WHERE host='host-1'`); err != nil {
		t.Fatal(err)
	}
	body := get(t, h, "/usage", nil).Body.String()
	if strings.Count(body, `class="card plan-card"`) != 4 {
		t.Errorf("want four distinct cards")
	}
	for _, tc := range []struct {
		provider, account string
		want              []string
		avoid             string
	}{
		{"claude", "ada@example.com", []string{"70% left", "Refresh failed", "Sign in again", "Weekly peaks", "host-1"}, "No matching saved login"},
		{"claude", "grace@example.com", []string{"No matching saved login", "Quota unknown", "expired"}, "Sign in again"},
		{"codex", "ada@example.com", []string{"Quota unknown", "Sign in again"}, "70% left"},
		{"claude", "user@example.com", []string{"Quota unknown", "Sign in again"}, "expired"},
	} {
		_, rest, ok := strings.Cut(body, `data-provider="`+tc.provider+`" data-account="`+tc.account+`"`)
		card, _, _ := strings.Cut(rest, "</section>")
		if !ok || strings.Contains(card, tc.avoid) {
			t.Errorf("missing or mismatched %s %s", tc.provider, tc.account)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(card, want) {
				t.Errorf("%s %s lacks %s", tc.provider, tc.account, want)
			}
		}
	}
}

func TestPlansPartialReads(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	seedUsage(t, d)
	for _, tc := range []struct{ sql, notice, keep string }{
		{"DROP VIEW broker_login_health", "Saved logins unavailable", "70% left"},
		{"DROP VIEW usage_cycles CASCADE", "Weekly peaks unavailable", "id=\"provider-claude\""},
		{"DROP VIEW plan_host_auth CASCADE", "Plan readings unavailable", "id=\"hosts\""},
	} {
		if _, err := d.Owner.Exec(t.Context(), tc.sql); err != nil {
			t.Fatal(err)
		}
		r := get(t, h, "/usage", nil)
		if r.Code != 200 || !strings.Contains(r.Body.String(), tc.notice) || !strings.Contains(r.Body.String(), tc.keep) || strings.Contains(r.Body.String(), "No matching saved login") || strings.Contains(r.Body.String(), "SQLSTATE") {
			t.Errorf("partial read: want %s and %s, got %d", tc.notice, tc.keep, r.Code)
		}
	}
}

func TestPlansUnknownStates(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	keyOf(t, h, "host-1")
	if _, err := d.Owner.Exec(t.Context(), `
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at)
 SELECT account_id,'claude',email,'\x00',expires,now(),now() FROM host_keys CROSS JOIN
 (VALUES ('first@example.com',now()-interval '1 hour'),('second@example.com',now()+interval '1 hour')) AS l(email,expires)
 WHERE host='host-1'`); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/usage", nil).Body.String()
	for _, text := range []string{"Login refresh is not configured", "Access expired", "Awaiting first refresh", "Quota unknown"} {
		if !strings.Contains(page, text) {
			t.Errorf("missing %q", text)
		}
	}
	if strings.Contains(page, "Refresh OK") {
		t.Error("unknown refresh reported as working")
	}
	for _, status := range []string{"inactive", "unexpected"} {
		label := hostAuthLabel(time.Now(), fleet.PlanHost{Host: "host-1", Status: status})
		if strings.Contains(label, "standby") {
			t.Errorf("%s host shown as standby", status)
		}
	}
}

func TestPlansAmbiguousIDs(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for _, id := range []string{"default", "slot-1", "account-abc", "@", "bad@@example.com", "not a valid@example.com"} {
		plans := fleet.PlansView{Plans: []fleet.Plan{{Provider: "claude", Account: id}}}
		logins := []credLogin{{ID: "1", Provider: "claude", Login: id}}
		cards := planCards(plans, logins, nil, nil, now, now)
		if len(cards) != 2 {
			t.Errorf("joined %q", id)
			continue
		}
		// logins.js attaches host repairs by provider and account. Only the
		// usage card can receive them when a saved login shares this alias.
		var page strings.Builder
		if err := usageTmpl.Execute(&page, map[string]any{"Now": now, "Days": 7, "Cards": cards}); err != nil {
			t.Fatal(err)
		}
		sections := strings.Split(page.String(), `class="card plan-card"`)[1:]
		if len(sections) != 2 {
			t.Fatalf("expected two separate cards for %q", id)
		}
		for _, section := range sections {
			card, _, _ := strings.Cut(section, "</section>")
			if strings.Contains(card, `class="repairs"`) == strings.Contains(card, `class="saved-login"`) {
				t.Errorf("host repairs must target only the usage card for %q", id)
			}
		}
	}
}

func TestPlansIncidentIDs(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	seedUsage(t, d)
	var id int64
	err := d.Owner.QueryRow(t.Context(), `INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at)
	VALUES ('host-1','claude','','login_expired','transcript',now(),now()) RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/usage", nil).Body.String()
	attr := fmt.Sprintf(`data-incident-id="%d"`, id)
	_, active, _ := strings.Cut(page, `data-account="ada@example.com"`)
	active, _, _ = strings.Cut(active, "</section>")
	if !strings.Contains(active, "login broken") || !strings.Contains(active, attr) || strings.Count(page, attr) != 1 {
		t.Error("only the active login should carry the unnamed incident")
	}
	api := get(t, h, "/api/usage", nil)
	if api.Code != http.StatusOK || !strings.Contains(api.Body.String(), "ada@example.com") || strings.Contains(strings.ToLower(api.Body.String()), `"incidentid"`) {
		t.Error("usage API should return the login without page incident IDs")
	}
	rec := call(t, h, http.MethodPost, fmt.Sprintf("/api/login-incidents/%d/resolve", id), `{"note":"fixed"}`, sameOriginFetch)
	if rec.Code != 204 || strings.Contains(get(t, h, "/usage", nil).Body.String(), attr) {
		t.Error("resolved incident still attached")
	}
}
