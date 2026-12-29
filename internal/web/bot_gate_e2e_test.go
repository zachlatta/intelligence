package web

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// A container bot's routine gate, end to end: test-gate queues it, the host runs it in a container of
// its own with the bot's files, it reads the account with SQL through its agent socket and PDW through
// the gateway and the broker, and its verdict comes back with the container and its credential gone.
func TestV2BotGateEndToEnd(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	ctx := t.Context()
	acct := g.h.acct.ID
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	allowBotTurns(t, g.d, "host-a")
	if rec := call(t, g.h, http.MethodPost, "/api/bots", `{"slug":"alpha","name":"Alpha","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","runtime":"container"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	const script = `sock() { curl -s --unix-socket "$INTELLIGENCE_AGENT_SOCK" -o body -w '%{http_code} ' -H 'Content-Type: application/json' -d "$2" "http://agent$1"; cat body >>out; }
sock "/v2/bot-gates/$INTELLIGENCE_BOT_GATE_ID/sql" '{"query":"SELECT slug FROM bot_status"}'
sock "/v2/bot-gates/$INTELLIGENCE_BOT_GATE_ID/sql" '{"query":"DELETE FROM bots"}'
sock "/v2/bot-turns/$INTELLIGENCE_BOT_GATE_ID/reply" '{"text":"x"}'
sock /v2/git-credential '{}'
for tool in sql search; do
	curl -s -o /dev/null -w '%{http_code} ' -H "Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN" -H 'Content-Type: application/json' -d '{}' "$PDW_API_URL/api/tools/$tool"
done
echo; cat out; echo
echo '{"wakeAgent":true,"summary":"1 new"}'
`
	const file = hostclient.BotSkillsDir + "/watch/check.sh"
	body := `{"path":"` + file + `","content":` + mustJSON(t, script) + `}`
	if rec := call(t, g.h, http.MethodPut, "/api/bots/alpha/files", body, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("put the gate's script: %d %s", rec.Code, rec.Body)
	}
	g.h.srv.botEngine.GateTestWait = 30 * time.Second
	test := func(command string) bot.GateTest {
		t.Helper()
		answer := make(chan bot.GateTest, 1)
		go func() {
			var res bot.GateTest
			rec := call(t, g.h, http.MethodPost, "/api/bots/alpha/test-gate", `{"gateCommand":`+mustJSON(t, command)+`}`, sameOriginFetch)
			decodeBotBody(t, rec.Body.Bytes(), &res)
			answer <- res
		}()
		for {
			select {
			case res := <-answer:
				return res
			case <-time.After(20 * time.Millisecond):
				g.botDeliver()
			}
		}
	}
	res := test("sh " + file)
	if !res.OK || !res.WakeAgent || res.Summary != "1 new" || !strings.HasPrefix(res.Stdout, "200 400 403 403 200 200 \n") || !strings.Contains(res.Stdout, `"rows":[["alpha"]]`) ||
		!strings.Contains(res.Stdout, "read-only") {
		t.Fatalf("gate = %+v", res)
	}
	if got := ch.pdw.answered(); len(got) != 2 || got[0] != "sql "+secretbroker.PDWBotChildPrefix+res.CommandID {
		t.Fatalf("PDW answered %v", got)
	}
	bad := test("exit 4")
	if bad.OK || bad.WakeAgent || bad.ExitCode != 4 {
		t.Fatalf("a failing gate = %+v", bad)
	}
	var minted, live int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE revoked_at IS NULL) FROM run_credentials
		WHERE gate_command_id IN ($1, $2) AND gate_bot_id = (SELECT id FROM bots WHERE slug = 'alpha')`, res.CommandID, bad.CommandID).Scan(&minted, &live); err != nil || minted != 2 || live != 0 {
		t.Fatalf("credentials: %d, %d live (%v)", minted, live, err)
	}
	if left, err := os.ReadDir(g.state); err != nil || len(left) != 0 {
		t.Fatalf("left on the host: %v (%v)", left, err)
	}
}

// Only the gate container's own live token opens its SQL route.
func TestBotGateSQLRoute(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	foreign := joinHost(t, ts.store, extraAccountFor(t, h, "other"), "host-other")
	_, turn := startedBotTurn(t, h, "example-reader")
	needsExec(t, d, `UPDATE bots SET runtime = 'container' WHERE slug = 'example-reader'`)
	needsExec(t, d, `INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()) ON CONFLICT DO NOTHING`)
	gate := func() string {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO commands (host, kind, args, status, created_at, expires_at)
			SELECT 'host-1', 'bot_gate_run', jsonb_build_object('botId', id, 'container', '{}'::jsonb), 'running', now(), now() + interval '5 minutes'
			FROM bots WHERE slug = 'example-reader' RETURNING id::text`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second := gate(), gate()
	const container = "ir-example-g0"
	mint := func(id string) string {
		t.Helper()
		tok, _, err := ts.srv.runCreds.Mint(t.Context(), runcreds.MintRequest{AccountID: ts.acct.ID, Host: "host-1", Owner: runcreds.Owner{GateID: id}, ContainerID: container})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Reveal()
	}
	tok, other := mint(first), mint(second)
	read := q("SELECT host FROM host_keys ORDER BY host")
	post := func(path, hostKey, box, token, body string, want int) string {
		t.Helper()
		headers := hostJSON(hostKey)
		headers[runner.ContainerHeader], headers[runTokenHeader] = box, token
		rec := call(t, anon(h), http.MethodPost, path, body, headers)
		if rec.Code != want {
			t.Fatalf("%s: got %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	sql := "/api/bot-gates/" + first + "/sql"
	if body := post(sql, key, container, tok, read, http.StatusOK); !strings.Contains(body, `"rows":[["host-1"]]`) {
		t.Fatalf("not the account's rows alone: %s", body)
	}
	post(sql, key, container, tok, q("DELETE FROM host_keys"), http.StatusBadRequest)
	post(sql, key, container, "", read, http.StatusUnauthorized)
	post(sql, key, "ir-other-g0", tok, read, http.StatusForbidden)
	post(sql, foreign, container, tok, read, http.StatusForbidden)
	post(sql, key, container, other, read, http.StatusForbidden)
	post("/api/bot-gates/nope/sql", key, container, tok, read, http.StatusNotFound)
	// It speaks for no turn, and derives nothing but PDW.
	needsExec(t, d, `UPDATE bot_turns SET runtime = 'container', container_id = $1 WHERE id = $2`, container, turn)
	for _, p := range []string{"/sql", "/reply", "/done", "/files"} {
		post("/api/bot-turns/"+turn+p, key, container, tok, read, http.StatusForbidden)
	}
	post("/api/v2/run-credentials/gateway-tokens", key, container, tok, `{"container_id":"`+container+`","routes":["git"]}`, http.StatusBadRequest)
	// The end of its command is its own.
	needsExec(t, d, `UPDATE commands SET status = 'succeeded', finished_at = now() WHERE id = $1`, first)
	post(sql, key, container, tok, read, http.StatusUnauthorized)
	// So is its time.
	needsExec(t, d, `UPDATE run_credentials SET created_at = created_at - interval '3 minutes', last_used_at = last_used_at - interval '3 minutes',
		hard_expires_at = hard_expires_at - interval '3 minutes' WHERE gate_command_id = $1`, second)
	post("/api/bot-gates/"+second+"/sql", key, container, other, read, http.StatusUnauthorized)
}

var _ hostclient.BotGateContainers = (*runner.Manager)(nil)
