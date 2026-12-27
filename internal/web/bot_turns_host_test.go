package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Whether bots may run on a host is set from the account page's session or with a host key of the account, is off for a new
// host, and each change of it is audited.
func TestAHostIsAllowedToRunBotTurns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	allowed := func(want bool) {
		t.Helper()
		if code, r := sqlPost(t, h, q("SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != want {
			t.Fatalf("bot_turns_allowed = %d %+v, want %v", code, r, want)
		}
		page := get(t, h, "/account", nil).Body.String()
		if !strings.Contains(page, `data-bot-turns-host="host-1"`) || strings.Contains(page, `data-bot-turns-host="host-1" checked`) != want {
			t.Fatalf("the account page should show host-1's bot turns as %v", want)
		}
	}
	const path = "/api/hosts/host-1/bot-turns"
	allowed(false)
	for _, on := range []string{"true", "true", "false"} { // the second changes nothing
		if rec := call(t, h, http.MethodPost, path, `{"allowed":`+on+`}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("allowed %s = %d %s", on, rec.Code, rec.Body)
		}
		allowed(on == "true")
	}
	var changes int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action = 'host.update' AND object_id = 'host-1' AND summary->>'field' = 'bot_turns_allowed'`).Scan(&changes); err != nil || changes != 2 {
		t.Fatalf("%d changes audited (%v), want 2", changes, err)
	}

	bearer := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-2")}
	ownerExec(t, d, "INSERT INTO hosts (name, last_seen) VALUES ('elsewhere', now())")
	for name, c := range map[string]struct {
		h          http.Handler
		path, body string
		header     map[string]string
		want       int
	}{
		"another account's host":        {h, "/api/hosts/elsewhere/bot-turns", `{"allowed":true}`, sameOriginFetch, http.StatusNotFound},
		"another account's host by key": {anon(h), "/api/hosts/elsewhere/bot-turns", `{"allowed":true}`, bearer, http.StatusNotFound},
		"not a yes or no":               {h, path, `{"allowed":"yes"}`, sameOriginFetch, http.StatusBadRequest},
		"nothing said":                  {h, path, `{}`, sameOriginFetch, http.StatusBadRequest},
		"null":                          {h, path, `{"allowed":null}`, sameOriginFetch, http.StatusBadRequest},
		"another field":                 {h, path, `{"intermittent":true}`, sameOriginFetch, http.StatusBadRequest},
		"a field too many":              {h, path, `{"allowed":true,"other":true}`, sameOriginFetch, http.StatusBadRequest},
		"another site":                  {h, path, `{"allowed":true}`, map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"nobody":                        {anon(h), path, `{"allowed":true}`, nil, http.StatusUnauthorized},
		"a key that is none":            {anon(h), path, `{"allowed":true}`, map[string]string{"Authorization": "Bearer not-a-key"}, http.StatusUnauthorized},
	} {
		if rec := call(t, c.h, http.MethodPost, c.path, c.body, c.header); rec.Code != c.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, c.want)
		}
	}
	allowed(false)
}

// allowBotTurns allows host, which has reported, to run bots.
func allowBotTurns(t *testing.T, d dbtest.DB, host string) {
	t.Helper()
	if tag, err := d.Owner.Exec(t.Context(), "UPDATE hosts SET bot_turns_allowed = true WHERE name = $1", host); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("allow %s: %v %v", host, tag, err)
	}
}

// `intelligence hosts bot-turns <host> on|off` on any enrolled host sets it with that host's key.
func TestTheHostsCLIAllowsBotTurns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	sendReport(t, h, hostReport("host-2", "/w/app"))
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, h, "host-2")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "HOME": t.TempDir()}
	run := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := workflow.HostsCLI(t.Context(), args, func(k string) string { return env[k] }, &out, &errOut, srv.Client())
		return code, out.String() + errOut.String()
	}
	for _, c := range []struct {
		state, says string
		want        bool
	}{{"on", "bots may run on host-1", true}, {"off", "no bot turn starts on host-1 any more", false}} {
		if code, out := run("bot-turns", "host-1", c.state); code != 0 || !strings.Contains(out, c.says) {
			t.Fatalf("%s = %d %q", c.state, code, out)
		}
		if code, r := sqlPost(t, h, q("SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'")); code != http.StatusOK || r.Rows[0][0] != c.want {
			t.Fatalf("%s: bot_turns_allowed = %d %+v", c.state, code, r)
		}
	}
	if code, out := run("bot-turns", "nobody", "on"); code == 0 || !strings.Contains(out, "no such host") {
		t.Errorf("an unknown host = %d %q", code, out)
	}
	if code, _ := run("bot-turns", "host-1", "maybe"); code != 2 {
		t.Errorf("maybe = %d, want 2", code)
	}
}
