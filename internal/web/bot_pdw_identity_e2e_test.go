package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// pdwCallerEnv makes the test binary (TestMain) one command of an agent: it proposes a mutation as
// the pdw CLI does, with the PDW_ settings of its environment.
const pdwCallerEnv = "INTELLIGENCE_TEST_PDW_CALLER"

func pdwCaller() int {
	req, err := http.NewRequest(http.MethodPost, os.Getenv("PDW_API_URL")+"/api/tools/propose_mutation", strings.NewReader(`{"mutations":[]}`))
	if err != nil {
		fmt.Println(err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("PDW_CLIENT_NAME")+":"+os.Getenv("PDW_SECRET_TOKEN"))
	res, err := (&http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	fmt.Println(res.StatusCode, string(b))
	return 0
}

// Two bots on one Paseo host: what each one's agent proposes reaches PDW with that bot's own
// principal, through every real part between them (the relay asking the kernel who calls, the
// server's token for the turn's agent, the gateway, the secret broker as its own database role). An
// agent that takes the other's address, turn or agent id is refused, and so is one whose turn is
// over: nothing goes to PDW with the host's login, so with no principal.
func TestTwoPaseoBotsOnOneHostHavePDWPrincipalsOfTheirOwn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the relay asks /proc who calls")
	}
	g, ch := newPDWRig(t)
	ctx := t.Context()
	acct := g.h.acct.ID
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(anon(g.h))
	t.Cleanup(server.Close)

	bots := t.TempDir()
	addBot := func(slug, agent string) (bot, turn string) {
		t.Helper()
		var thread string
		for _, q := range []struct {
			into *string
			sql  string
			args []any
		}{
			{&bot, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
				VALUES ($1, $2, $2, 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`, []any{acct, slug}},
			{&thread, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES ($1, $2, true) RETURNING id::text`, []any{acct, &bot}},
			{&turn, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, agent_id, started_at)
				VALUES ($1, $2, $3, 'message', 'running', 'host-a', 'paseo', $4, now()) RETURNING id::text`, []any{acct, &bot, &thread, agent}},
		} {
			if err := g.d.Owner.QueryRow(ctx, q.sql, q.args...).Scan(q.into); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(bots, bot), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bots, bot, ".turn"), []byte(turn+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return bot, turn
	}
	alpha, alphaTurn := addBot("alpha-bot", "agent-a")
	beta, _ := addBot("beta-bot", "agent-b")

	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(g.key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gw, err := url.Parse(g.cfg.GatewayURL)
	if err != nil {
		t.Fatal(err)
	}
	daemon := os.Getpid() // every agent below is this process's child, as Paseo's are its daemon's
	peers := &hostclient.PeerAgent{Daemon: func() (int, error) { return daemon, nil }}
	var nameless atomic.Int32
	hostPDW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nameless.Add(1)
		_, _ = io.WriteString(w, "with the host's login")
	}))
	t.Cleanup(hostPDW.Close)
	pdw := &hostclient.BotPDW{Gateway: gw, Enabled: func(string) bool { return true }, Agent: peers.Agent, BotsDir: bots, Logf: t.Logf,
		Mint: hostclient.MintBotTurnPDWToken(nil, server.URL, &hostclient.Keys{File: keyFile}),
		Login: func() (hostclient.PDWLogin, error) {
			return hostclient.PDWLogin{BaseURL: hostPDW.URL, Token: "x", Client: "host-a"}, nil
		}}
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gw, BotPDW: pdw.Serve,
		Token: func(context.Context) (string, error) { return "", gatewayrelay.ErrNoBotTurn }})
	t.Cleanup(relay.Close)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// propose is a command of agent's, on bot's address; prefix changes the command's environment.
	propose := func(agent, bot, prefix string) string {
		t.Helper()
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(cctx, "sh", "-c", prefix+` "$CALL"; true`)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CALL=" + exe, pdwCallerEnv + "=1", "PASEO_AGENT_ID=" + agent,
			"PDW_API_URL=" + relay.URL + "/bot/" + bot + "/pdw", "PDW_SECRET_TOKEN=" + hostclient.GatewayRelayPlaceholder, "PDW_CLIENT_NAME=intelligence-bot"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	principals := func() []string {
		ch.pdw.mu.Lock()
		defer ch.pdw.mu.Unlock()
		return slices.Clone(ch.pdw.proposed)
	}

	for _, c := range []struct{ agent, bot string }{{"agent-a", alpha}, {"agent-b", beta}, {"agent-a", alpha}} {
		if out := propose(c.agent, c.bot, ""); !strings.HasPrefix(out, "200 ") || strings.Contains(out, "host's login") {
			t.Fatalf("%s: %s", c.agent, out)
		}
	}
	want := []string{"bot:alpha-bot", "bot:beta-bot", "bot:alpha-bot"}
	if got := principals(); !slices.Equal(got, want) {
		t.Fatalf("requested_by_principal %q, want %q", got, want)
	}

	if out := propose("agent-b", alpha, ""); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent on alpha's address: %s", out)
	}
	if out := propose("agent-b", alpha, "PASEO_AGENT_ID=agent-a"); !strings.HasPrefix(out, "403 ") || !strings.Contains(out, "no_agent") {
		t.Errorf("beta's agent as alpha's: %s", out)
	}
	if out := propose("agent-b", alpha, "PDW_CLIENT_NAME=intelligence-bot-"+alphaTurn+" PDW_SECRET_TOKEN="+hostclient.GatewayRelayPlaceholder); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent by alpha's client name: %s", out)
	}
	if err := os.WriteFile(filepath.Join(bots, beta, ".turn"), []byte(alphaTurn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted := &hostclient.BotPDW{Gateway: gw, Enabled: pdw.Enabled, Agent: peers.Agent, BotsDir: bots, Logf: t.Logf, Mint: pdw.Mint, Login: pdw.Login}
	again := httptest.NewServer(&gatewayrelay.Relay{Gateway: gw, BotPDW: restarted.Serve})
	t.Cleanup(again.Close)
	if out := propose("agent-b", beta, "PDW_API_URL="+again.URL+"/bot/"+beta+"/pdw"); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent with alpha's turn in its folder: %s", out)
	}
	if got := principals(); !slices.Equal(got, want) {
		t.Errorf("after the attempts PDW has %q, want %q", got, want)
	}

	// The turn over, its agent has no identity left.
	if _, err := g.d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, alphaTurn); err != nil {
		t.Fatal(err)
	}
	if out := propose("agent-a", alpha, ""); !strings.HasPrefix(out, "409 ") || !strings.Contains(out, "turn_over") || !slices.Equal(principals(), want) {
		t.Errorf("after the turn: %s, PDW has %q", out, principals())
	}
	if n := nameless.Load(); n != 0 {
		t.Errorf("%d proposals went with the host's login", n)
	}
}
