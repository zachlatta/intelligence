package secretbroker

import (
	"errors"
	"net/http"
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
	// Today's PDW refuses the bot:<id> spelling (400): the child is a plain agent token, its
	// proposals reviewed, named and labelled for the bot's turn.
	if f.pdw.mintCount() != 1 {
		t.Fatalf("%d mints", f.pdw.mintCount())
	}
	m := f.pdw.lastMint()
	if m.ParentPrincipal != "" || m.Name != "intelligence-run-bot-"+f.turn+"-0" || m.Labels["run_id"] != "bot-"+f.turn ||
		m.Labels["workflow_id"] != "bot-"+f.bot || m.Labels["host"] != "host-a" {
		t.Fatalf("mint %+v", m)
	}
	// A bot turn's credential reaches nothing but PDW: no catalog secret.
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: f.gw, Host: "host-a", Name: "api"}); !errors.As(err, &denied) {
		t.Fatalf("proxy secret: %v", err)
	}
}

// A PDW that knows bot principals gets bot:<id>, so a mutation policy grant can name the bot.
func TestBotTurnPDWAssertsTheBotPrincipal(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	f.pdw.set(func(p *fakePDW) { p.botPrincipals, p.allowed = true, append(p.allowed, "bot:"+f.bot) })
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "propose_mutation")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "bot:"+f.bot {
		t.Fatalf("principal %q", m.ParentPrincipal)
	}
	// Another bot the issuer may not assert gets a plain child (403, then no principal).
	other, turn := f.botTurn(t, "other")
	_, gw := f.botGateway(t, turn, "ib-2-g0")
	if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "" || m.Labels["workflow_id"] != "bot-"+other {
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
