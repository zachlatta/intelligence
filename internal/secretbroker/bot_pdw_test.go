package secretbroker

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// botTurnFixture is a container bot of account 1 with one running turn on host-a, its run
// credential bound to container ib-1-g0, and a gateway token with the pdw route.
type botTurnFixture struct {
	pdwFixture
	bot, turn, root, gw string
}

func setupBotTurn(t *testing.T) botTurnFixture {
	t.Helper()
	f := botTurnFixture{pdwFixture: setupPDW(t, "")}
	f.bot, f.turn = f.botTurn(t, "helper")
	f.root, f.gw = f.botGateway(t, f.turn, "ib-1-g0")
	return f
}

func (f botTurnFixture) botTurn(t *testing.T, slug string) (string, string) {
	t.Helper()
	var bot, thread, turn string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, $1, $1, 'claude', 'm', 'claude', 'm', 'container') RETURNING id::text`, slug).Scan(&bot); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'message', 'running', 'host-a', 'container', now()) RETURNING id::text`, bot, thread).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	return bot, turn
}

func (f botTurnFixture) botGateway(t *testing.T, turn, container string) (string, string) {
	t.Helper()
	tok, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{BotTurnID: turn}, ContainerID: container})
	if err != nil {
		t.Fatal(err)
	}
	gw, _, err := f.creds.MintGateway(ctx, tok.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: container},
		runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"pdw", "secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Reveal(), gw.Reveal()
}

func toolCall(gw, tool string) PDWRequest {
	return PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: "/api/tools/" + tool}
}

// Every bot turn gets full PDW write access (PDW's tools API; PDW's own review gate still governs
// mutations) and reaches nothing outside PDW's tools API or catalog secrets.
func TestBotTurnPDWGrantsFullWriteAccess(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	if tok, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: f.gw, Host: "host-a", Method: http.MethodGet, Path: "/api/tools"}); err != nil || tok.Access != "write" {
		t.Fatalf("GET /api/tools: %+v %v", tok, err)
	}
	for _, tool := range []string{"sql", "search", "skills__skill_read", "skills__skill_write", "skills__skill_edit",
		"skills__skill_delete", "skills__skill_reindex", "propose_mutation", "notify", "feed_push", "connection_call", "any_future_tool"} {
		tok, err := f.b.PDWToken(ctx, toolCall(f.gw, tool))
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if tok.Access != "write" {
			t.Fatalf("%s: access = %q, want write", tool, tok.Access)
		}
	}
	var denied *DeniedError
	for _, bad := range [][2]string{{"GET", "/api/auth/tokens"}, {"POST", "/api/tokens/children"}, {"DELETE", "/api/tools/sql"},
		{"POST", "/api/tools/../auth/tokens"}, {"POST", "/mcp"}} {
		if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: f.gw, Host: "host-a", Method: bad[0], Path: bad[1]}); !errors.As(err, &denied) {
			t.Fatalf("%s %s allowed: %v", bad[0], bad[1], err)
		}
	}
	// The issuer may not assert this bot (403): the child is a plain agent token, its proposals
	// reviewed, still named and labelled for the bot's turn.
	if f.pdw.mintCount() != 1 {
		t.Fatalf("%d mints", f.pdw.mintCount())
	}
	m := f.pdw.lastMint()
	if m.ParentPrincipal != "" || m.Name != "intelligence-bot-"+f.turn || m.Labels["turn_id"] != f.turn ||
		m.Labels["bot_id"] != "helper" || m.Labels["host"] != "host-a" {
		t.Fatalf("mint %+v", m)
	}
	// A bot turn's credential reaches nothing but PDW: no catalog secret.
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: f.gw, Host: "host-a", Name: "api"}); !errors.As(err, &denied) {
		t.Fatalf("proxy secret: %v", err)
	}
}

// PDW gets the principal bot:<slug>, so a mutation policy grant or approval token can name the bot.
func TestBotTurnPDWAssertsTheBotPrincipal(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	f.pdw.set(func(p *fakePDW) { p.allowed = append(p.allowed, "bot:helper") })
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "propose_mutation")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "bot:helper" {
		t.Fatalf("principal %q", m.ParentPrincipal)
	}
	// Another bot the issuer may not assert gets a plain child (403, then no principal).
	_, turn := f.botTurn(t, "other")
	_, gw := f.botGateway(t, turn, "ib-2-g0")
	if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "" || m.Labels["bot_id"] != "other" {
		t.Fatalf("other bot's mint %+v", m)
	}
}

// A turn that ended or a bot that is archived reaches nothing.
func TestBotTurnPDWRefusesEndedTurnAndArchivedBot(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bots SET status = 'archived', deleted_at = now() WHERE id = $1`, f.bot); err != nil {
		t.Fatal(err)
	}
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); !errors.As(err, &denied) {
		t.Fatalf("archived bot: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bots SET status = 'active', deleted_at = NULL WHERE id = $1`, f.bot); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, f.turn); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("after the turn: %v", err)
	}
}

// A PDW from before bot children refuses their shape (400): the turn gets a plain run-shaped child.
func TestBotTurnPDWBeforeBotChildren(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	f.pdw.set(func(p *fakePDW) { p.beforeBots, p.allowed = true, append(p.allowed, "bot:helper") })
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "" || m.Name != "intelligence-run-bot-"+f.turn || m.Labels["workflow_id"] != "bot-helper" {
		t.Fatalf("mint %+v", m)
	}
}

// paseoTurn is a running turn of a new Paseo bot on host-a, given to agent, and its PDW-only gateway token.
func (f botTurnFixture) paseoTurn(t *testing.T, slug, agent string) (turn, gw string) {
	t.Helper()
	bot, turn := f.botTurn(t, slug)
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bots SET runtime = 'paseo' WHERE id = $1`, bot); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET runtime = 'paseo', agent_id = $2 WHERE id = $1`, turn, agent); err != nil {
		t.Fatal(err)
	}
	sec, _, err := f.creds.MintBotTurnGateway(ctx, 1, "host-a", turn, runcreds.GatewaySpec{Routes: []string{"pdw"}, AgentID: agent})
	if err != nil {
		t.Fatal(err)
	}
	return turn, sec.Reveal()
}

// Two Paseo bots on one host each get a PDW child of their own, asserting their own principal, and
// a token of one never yields the other's.
func TestPaseoBotTurnsHavePrincipalsOfTheirOwn(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	f.pdw.set(func(p *fakePDW) { p.allowed = append(p.allowed, "bot:alpha-bot", "bot:beta-bot") })
	alphaTurn, alpha := f.paseoTurn(t, "alpha-bot", "agent-a")
	betaTurn, beta := f.paseoTurn(t, "beta-bot", "agent-b")
	seen := map[string]string{}
	for _, c := range []struct{ gw, slug, turn string }{{alpha, "alpha-bot", alphaTurn}, {beta, "beta-bot", betaTurn}, {alpha, "alpha-bot", alphaTurn}} {
		tok, err := f.b.PDWToken(ctx, toolCall(c.gw, "propose_mutation"))
		if err != nil {
			t.Fatal(err)
		}
		if tok.Access != "write" || tok.ClientName != "intelligence-bot-"+c.turn {
			t.Fatalf("%s: %+v", c.slug, tok)
		}
		f.pdw.set(func(p *fakePDW) { seen[c.slug] = p.children[tok.TokenID].principal })
	}
	if seen["alpha-bot"] != "bot:alpha-bot" || seen["beta-bot"] != "bot:beta-bot" || f.pdw.mintCount() != 2 {
		t.Fatalf("principals %v from %d mints", seen, f.pdw.mintCount())
	}
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: alpha, Host: "host-b", Method: http.MethodPost, Path: "/api/tools/sql"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("from another host: %v", err)
	}
	var denied *DeniedError
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: alpha, Host: "host-a", Name: "api"}); !errors.As(err, &denied) {
		t.Fatalf("a catalog secret: %v", err)
	}
}

// A Paseo turn's child is revoked in PDW as soon as the turn ends, however it ends: PDW lets an
// issuer have few live children, and a host runs many turns a day.
func TestPaseoBotTurnPDWEndsWithTheTurn(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	for i, status := range []string{"succeeded", "failed", "canceled"} {
		turn, gw := f.paseoTurn(t, "bot-"+status, "agent-"+status)
		tok, err := f.b.PDWToken(ctx, toolCall(gw, "sql"))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := f.b.Sweep(ctx); err != nil || n != 0 {
			t.Fatalf("sweep while running: %d %v", n, err)
		}
		if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = $2, finished_at = now() WHERE id = $1`, turn, status); err != nil {
			t.Fatal(err)
		}
		if n, err := f.b.Sweep(ctx); err != nil || n != 1 || !f.pdw.revoked(tok.TokenID) {
			t.Fatalf("%s: swept %d, revoked %v, %v", status, n, f.pdw.revoked(tok.TokenID), err)
		}
		if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); err == nil {
			t.Fatalf("%s: a token after the end", status)
		}
		if got := f.pdw.mintCount(); got != i+1 {
			t.Fatalf("%s: %d mints", status, got)
		}
	}
}

// A bot may ask for an approval token, take its request back and claim it as itself, so the grant
// is bound to its principal. A workflow run may not, and a bot reaches nothing beside that.
func TestBotTurnPDWApprovalTokenRequests(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/api/approval-token-requests", true},
		{"GET", "/api/approval-token-requests/abcdefghij234567", true},
		{"POST", "/api/approval-token-requests/abcdefghij234567/claim", true},
		{"POST", "/api/approval-token-requests/abcdefghij234567/withdraw", true},
		{"POST", "/api/approval-token-requests/abcdefghij234567/approve", false},
		{"DELETE", "/api/approval-token-requests/abcdefghij234567", false},
		{"POST", "/api/approval-token-requests/../auth/tokens", false},
		{"GET", "/api/mutations/approval-tokens", false},
		{"POST", "/api/mutations/policies", false},
	} {
		_, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: f.gw, Host: "host-a", Method: c.method, Path: c.path})
		var denied *DeniedError
		if c.want && err != nil || !c.want && !errors.As(err, &denied) {
			t.Errorf("%s %s: %v, want allowed %v", c.method, c.path, err, c.want)
		}
	}
	if err := PDWAllows("write", "POST", "/api/approval-token-requests"); err == nil {
		t.Error("a workflow run may ask for approval tokens")
	}
}

// A child recorded just as its turn ended is retired by the next sweep, not kept until it expires.
func TestSweepRetiresAPDWChildRecordedAfterItsTurnEnded(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	turn, gw := f.paseoTurn(t, "alpha-bot", "agent-a")
	tok, err := f.b.PDWToken(ctx, toolCall(gw, "sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`,
		`UPDATE derived_credentials SET revoked_at = NULL WHERE bot_turn_id = $1 AND kind = 'pdw_token'`,
	} {
		if _, err := f.d.Owner.Exec(ctx, q, turn); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := f.b.Sweep(ctx); err != nil || n != 1 || !f.pdw.revoked(tok.TokenID) {
		t.Fatalf("swept %d, revoked %v, %v", n, f.pdw.revoked(tok.TokenID), err)
	}
}

// A broker released before the server has migrated may not write bot_turn_id yet: workflow runs
// still get their PDW children.
func TestRunPDWBeforeTheBotTurnGrant(t *testing.T) {
	t.Parallel()
	f := setupPDW(t, "")
	t.Cleanup(func() { // the next test to get this database needs the grant
		if _, err := f.d.Owner.Exec(ctx, `GRANT INSERT (bot_turn_id) ON derived_credentials TO intelligence_secret_broker`); err != nil {
			t.Error(err)
		}
	})
	if _, err := f.d.Owner.Exec(ctx, `REVOKE INSERT (bot_turn_id) ON derived_credentials FROM intelligence_secret_broker`); err != nil {
		t.Fatal(err)
	}
	_, _, gw := f.gateway(t, 0, "pdw")
	if _, err := f.b.PDWToken(ctx, sqlCall(gw)); err != nil {
		t.Fatal(err)
	}
}

// noNames is each way PDW refuses a child the principal bot:<slug>, and what a bot is told of it.
var noNames = map[string]struct {
	set  func(*fakePDW)
	says string
}{
	"403, the issuer may not": {func(*fakePDW) {}, "may not assert bot:alpha-bot"},
	"400, an older PDW":       {func(p *fakePDW) { p.beforeBots = true }, "bot:alpha-bot"},
}

// namedCalls are the calls a Paseo bot makes in its own name or not at all.
var namedCalls = []string{"/api/tools/propose_mutation", "/api/tools/onepassword_request_credential",
	"/api/approval-token-requests", "/api/approval-token-requests/abcdefghij234567/claim", "/api/approval-token-requests/abcdefghij234567/withdraw"}

func botPost(gw, path string) PDWRequest {
	return PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodPost, Path: path}
}

// When PDW will not take a Paseo bot's name, what the bot proposes is refused, saying why, and gets
// no child; its reads go on with a child that has no principal. So it is in either order.
func TestPaseoBotTurnPDWProposesByNameOrNotAtAll(t *testing.T) {
	t.Parallel()
	for name, c := range noNames {
		for _, readFirst := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", a read first", false: ", a proposal first"}[readFirst], func(t *testing.T) {
				t.Parallel()
				f := setupBotTurn(t)
				f.pdw.set(c.set)
				turn, gw := f.paseoTurn(t, "alpha-bot", "agent-a")
				client := serveBroker(t, f.b)
				read := func() PDWToken {
					t.Helper()
					tok, err := client.PDW(ctx, toolCall(gw, "sql"))
					if err != nil || !f.pdw.use(tok.Authorization()) {
						t.Fatalf("a read: %v", err)
					}
					f.pdw.set(func(p *fakePDW) {
						if who := p.children[tok.TokenID].principal; who != "" {
							t.Errorf("a read as %q", who)
						}
					})
					return tok
				}
				refused := func(mints int) {
					t.Helper()
					for _, path := range namedCalls {
						tok, err := client.PDW(ctx, botPost(gw, path))
						var denied *DeniedError
						if !errors.As(err, &denied) || denied.Code != DeniedNoBotName || !strings.Contains(denied.Reason, c.says) || tok.Token.Reveal() != "" {
							t.Errorf("%s: %+v %v", path, tok, err)
						}
					}
					if got := f.pdw.mintCount(); got != mints {
						t.Errorf("%d children after the proposals, want %d", got, mints)
					}
				}
				if !readFirst {
					refused(0)
				}
				first := read()
				refused(1)
				if again := read(); again.TokenID != first.TokenID {
					t.Error("a refused proposal cost the turn's reads their child")
				}
				var n int
				if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE action = 'secret.deny' AND data->>'detail' LIKE '%bot:alpha-bot%'`).Scan(&n); err != nil || n < len(namedCalls) {
					t.Errorf("%d refusals in the audit, %v", n, err)
				}
				if _, err := client.PDW(ctx, PDWRequest{GatewayToken: gw, Host: "host-a", Method: http.MethodGet, Path: "/api/approval-token-requests/abcdefghij234567"}); err != nil {
					t.Errorf("reading a request: %v", err)
				}

				// Once PDW takes the name, the same turn proposes with it, and its nameless child ends.
				f.pdw.set(func(p *fakePDW) { p.beforeBots, p.allowed = false, append(p.allowed, "bot:alpha-bot") })
				tok, err := client.PDW(ctx, toolCall(gw, "propose_mutation"))
				if err != nil {
					t.Fatal(err)
				}
				if m := f.pdw.lastMint(); m.ParentPrincipal != "bot:alpha-bot" || tok.ClientName != "intelligence-bot-"+turn {
					t.Errorf("proposes with %+v", m)
				}
				if n, err := f.b.Sweep(ctx); err != nil || n != 1 || !f.pdw.revoked(first.TokenID) {
					t.Errorf("the nameless child: swept %d, %v", n, err)
				}
				if again, err := client.PDW(ctx, toolCall(gw, "sql")); err != nil || again.TokenID != tok.TokenID {
					t.Errorf("a read after it: %v", err)
				}
			})
		}
	}
}

// PDW refuses a named child in use (401), and then the name: the retried proposal gets no other.
func TestPaseoBotTurnPDWLosesItsNameAtARetry(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	f.pdw.set(func(p *fakePDW) { p.allowed = append(p.allowed, "bot:alpha-bot") })
	_, gw := f.paseoTurn(t, "alpha-bot", "agent-a")
	tok, err := f.b.PDWToken(ctx, toolCall(gw, "propose_mutation"))
	if err != nil {
		t.Fatal(err)
	}
	f.pdw.set(func(p *fakePDW) { p.allowed = nil })
	retry := toolCall(gw, "propose_mutation")
	retry.Rejected = tok.CredentialID
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, retry); !errors.As(err, &denied) || denied.Code != DeniedNoBotName || f.pdw.mintCount() != 1 {
		t.Fatalf("%v, %d children", err, f.pdw.mintCount())
	}
}

// PDW failing is not PDW refusing the name: the proposal may be tried again.
func TestPaseoBotTurnPDWFailureIsNoRefusal(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	_, gw := f.paseoTurn(t, "alpha-bot", "agent-a")
	f.pdw.set(func(p *fakePDW) { p.refuseAll = true })
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, toolCall(gw, "propose_mutation")); !errors.Is(err, ErrPDW) || errors.As(err, &denied) {
		t.Fatalf("%v, want ErrPDW", err)
	}
}

// A container bot and a workflow run are as ever when PDW will not take their name: a nameless
// child serves both reads and proposals. Only a run's 400 is a failure, since no PDW gives it for
// a run's shape.
func TestOtherPDWCallersProposeNameless(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set   func(*fakePDW)
		run   bool
		fails bool
	}{
		"a container bot, 403": {func(p *fakePDW) { p.refuseNames = http.StatusForbidden }, false, false},
		"a container bot, 400": {func(p *fakePDW) { p.beforeBots = true }, false, false},
		"a workflow run, 403":  {func(p *fakePDW) { p.refuseNames = http.StatusForbidden }, true, false},
		"a workflow run, 400":  {func(p *fakePDW) { p.refuseNames = http.StatusBadRequest }, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setupBotTurn(t)
			gw := f.gw
			if c.run {
				_, _, gw = f.gateway(t, 0, "pdw")
			}
			f.pdw.set(c.set)
			for _, tool := range []string{"propose_mutation", "sql", "onepassword_request_credential", "propose_mutation"} {
				tok, err := f.b.PDWToken(ctx, toolCall(gw, tool))
				if c.fails {
					var pe *pdwError
					if !errors.As(err, &pe) || pe.status != http.StatusBadRequest {
						t.Errorf("%s: %v, want PDW's 400", tool, err)
					}
					continue
				}
				if err != nil || !f.pdw.use(tok.Authorization()) {
					t.Fatalf("%s: %v", tool, err)
				}
			}
			want := 1
			if c.fails {
				want = 0
			}
			if got := f.pdw.mintCount(); got != want {
				t.Fatalf("%d children, want %d", got, want)
			}
			if want == 1 && f.pdw.lastMint().ParentPrincipal != "" {
				t.Errorf("mint %+v", f.pdw.lastMint())
			}
		})
	}
}
