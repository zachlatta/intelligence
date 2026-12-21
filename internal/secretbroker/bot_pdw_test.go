package secretbroker

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// botTurnFixture is a container bot of account 1 with capabilities caps and one running turn on
// host-a, its run credential bound to container ib-1-g0, and a gateway token with the pdw route.
type botTurnFixture struct {
	pdwFixture
	bot, turn, root, gw string
}

func setupBotTurn(t *testing.T, caps string) botTurnFixture {
	t.Helper()
	f := botTurnFixture{pdwFixture: setupPDW(t, "")}
	f.bot, f.turn = f.botTurn(t, "helper", caps)
	f.root, f.gw = f.botGateway(t, f.turn, "ib-1-g0")
	return f
}

func (f botTurnFixture) botTurn(t *testing.T, slug, caps string) (string, string) {
	t.Helper()
	var bot, thread, turn string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime, pdw_capabilities)
		VALUES (1, $1, $1, 'claude', 'm', 'claude', 'm', 'container', $2::jsonb) RETURNING id::text`, slug, caps).Scan(&bot); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, pdw_capabilities, started_at)
		VALUES (1, $1, $2, 'message', 'running', 'host-a', 'container', $3::jsonb, now()) RETURNING id::text`, bot, thread, caps).Scan(&turn); err != nil {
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

// A bot turn's PDW reach is exactly its capability profile: the shared skill library's writes are
// refused (403, a deny event) though everything the profile lists goes through.
func TestBotTurnPDWEnforcesItsCapabilities(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t, `["pdw_read", "skills_read", "pdw_propose_mutation", "pdw_notify"]`)
	for _, tool := range []string{"sql", "search", "skills__skill_read", "skills__knowledge_search", "propose_mutation", "notify"} {
		tok, err := f.b.PDWToken(ctx, toolCall(f.gw, tool))
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if tok.Access != "capabilities" || strings.Join(tok.Capabilities, ",") != "pdw_notify,pdw_propose_mutation,pdw_read,skills_read" {
			t.Fatalf("%s: token %+v", tool, tok)
		}
	}
	var denied *DeniedError
	for _, tool := range []string{"skills__skill_write", "skills__skill_edit", "skills__skill_delete", "skills__skill_reindex",
		"connection_call", "github__create_issue", "feed_push"} {
		if _, err := f.b.PDWToken(ctx, toolCall(f.gw, tool)); !errors.As(err, &denied) {
			t.Fatalf("%s allowed: %v", tool, err)
		}
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM secret_events WHERE kind = 'deny' AND detail LIKE '%skills__skill_write%skills_write%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("skill_write deny events %d (%v)", n, err)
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
	f := setupBotTurn(t, `["pdw_read", "pdw_propose_mutation"]`)
	f.pdw.set(func(p *fakePDW) { p.botPrincipals, p.allowed = true, append(p.allowed, "bot:"+f.bot) })
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "propose_mutation")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "bot:"+f.bot {
		t.Fatalf("principal %q", m.ParentPrincipal)
	}
	// Another bot the issuer may not assert gets a plain child (403, then no principal).
	other, turn := f.botTurn(t, "other", `["pdw_read"]`)
	_, gw := f.botGateway(t, turn, "ib-2-g0")
	if _, err := f.b.PDWToken(ctx, toolCall(gw, "sql")); err != nil {
		t.Fatal(err)
	}
	if m := f.pdw.lastMint(); m.ParentPrincipal != "" || m.Labels["workflow_id"] != "bot-"+other {
		t.Fatalf("other bot's mint %+v", m)
	}
}

// Narrowing a bot reaches its running turn at once; widening it waits for the next turn; a turn
// that ended reaches nothing.
func TestBotTurnPDWFollowsTheBotAndTheTurn(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t, `["pdw_read", "pdw_notify"]`)
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "notify")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bots SET pdw_capabilities = '["pdw_read", "skills_write"]' WHERE id = $1`, f.bot); err != nil {
		t.Fatal(err)
	}
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "notify")); !errors.As(err, &denied) {
		t.Fatalf("narrowed notify: %v", err)
	}
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "skills__skill_write")); !errors.As(err, &denied) {
		t.Fatalf("widened mid-turn: %v", err)
	}
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); err != nil {
		t.Fatalf("still read: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, f.turn); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, toolCall(f.gw, "sql")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("after the turn: %v", err)
	}
}
