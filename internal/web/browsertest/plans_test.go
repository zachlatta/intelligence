package browsertest

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestPlansBrowser(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SendReport(t, h, webtest.WorkflowReport())
	_, err := d.Owner.Exec(t.Context(), `
INSERT INTO usage_accounts (provider,account,label,plan,first_seen,last_seen)
VALUES ('claude','user@example.com','user@example.com','Max',now()-interval '7 days',now()),
       ('claude','host-only@example.com','host-only@example.com','',now(),now());
INSERT INTO usage_sources (host,provider,account,ok,auth_source,received_at,observed_at)
VALUES ('host-1','claude','user@example.com',true,'cswap',now(),now()),
       ('host-1','claude','host-only@example.com',true,'cswap',now(),now());
INSERT INTO usage_active (host,provider,account,since,until)
VALUES ('host-1','claude','host-only@example.com',now()-interval '4 hours',now());
INSERT INTO usage_readings (provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
VALUES ('claude','user@example.com','7d',604800,18.5,now()+interval '3 hours',now()-interval '1 hour',now());
INSERT INTO broker_provider_logins(account_id,provider,login,plan,sealed,access_expires_at,enrolled_at,updated_at,last_refreshed_at,status,refresh_failures,last_error)
SELECT account_id,'claude','user@example.com','Max','\x00',now()+interval '1 hour',now(),now(),now()-interval '3 hours','refresh_failing',2,'Provider unavailable'
FROM host_keys WHERE host='host-1';
INSERT INTO devbox_credential_leases(account_id,host,login_id,provider,login,issued_at,expires_at)
SELECT account_id,'host-1',id,provider,login,now(),now()+interval '3 hours' FROM broker_provider_logins;
INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at)
VALUES ('host-1','claude','user@example.com','login_expired','meter',now(),now());
INSERT INTO agent_interruptions(host,agent_id,seq,at,provider,title,reason,incident_id,detected_at)
SELECT host,'test-agent',1,now(),provider,'Test task',reason,id,now() FROM login_incidents;
INSERT INTO login_incidents(host,provider,login,reason,source,opened_at,last_seen_at)
VALUES ('host-1','claude','','logged_out','transcript',now(),now());
`)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	skipped, out, err := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}.Run(t.Context(), filepath.Join("testdata", "plans_browser.py"), srv.URL, h.Cookie.Name, h.Cookie.Value)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Log(out)
}
