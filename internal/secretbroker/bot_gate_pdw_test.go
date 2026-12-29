package secretbroker

import (
	"errors"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// A container bot's routine gate reaches PDW as its bot, but for approval tokens, and nothing else of
// the broker's; its reach ends with its command.
func TestGatePDW(t *testing.T) {
	t.Parallel()
	f := setupBotTurn(t)
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('host-a', now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var gate string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO commands (host, kind, args, status, created_at, expires_at)
		VALUES ('host-a', 'bot_gate_run', jsonb_build_object('botId', $1::text, 'container', '{}'::jsonb), 'running', now(), now() + interval '5 minutes')
		RETURNING id::text`, f.bot).Scan(&gate); err != nil {
		t.Fatal(err)
	}
	b := runcreds.Binding{Host: "host-a", ContainerID: "ir-g-g0"}
	tok, _, err := f.creds.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: b.Host, Owner: runcreds.Owner{GateID: gate}, ContainerID: b.ContainerID})
	if err != nil {
		t.Fatal(err)
	}
	gw, _, err := f.creds.MintGateway(ctx, tok.Reveal(), b, runcreds.GatewaySpec{Routes: []string{"pdw"}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.b.PDWToken(ctx, toolCall(gw.Reveal(), "sql"))
	if err != nil || got.ClientName != PDWBotChildPrefix+gate || got.Access != "write" {
		t.Fatalf("its PDW token: %+v %v", got, err)
	}
	var denied *DeniedError
	if _, err := f.b.PDWToken(ctx, PDWRequest{GatewayToken: gw.Reveal(), Host: "host-a", Method: http.MethodPost, Path: "/api/approval-token-requests"}); !errors.As(err, &denied) {
		t.Errorf("an approval token: %v", err)
	}
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok.Reveal(), Host: b.Host, ContainerID: b.ContainerID, Name: "example"}); !errors.Is(err, errGateRoot) {
		t.Errorf("a secret: %v", err)
	}
	if _, err := f.b.Proxy(ctx, ProxyRequest{GatewayToken: gw.Reveal(), Host: b.Host, Name: "example"}); !errors.Is(err, errGateRoot) {
		t.Errorf("a proxy secret: %v", err)
	}
	if _, err := f.b.liveGitHubRoot(ctx, `gate_command_id = $1::uuid`, gate); !errors.Is(err, errGateRoot) {
		t.Errorf("GitHub: %v", err)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE commands SET status = 'succeeded', finished_at = now() WHERE id = $1`, gate); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.PDWToken(ctx, toolCall(gw.Reveal(), "sql")); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after its command: %v", err)
	}
}
