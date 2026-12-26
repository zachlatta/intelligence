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
// the pdw CLI does, or makes the call on the PDW path that the variable names, with the PDW_ settings
// of its environment.
const pdwCallerEnv = "INTELLIGENCE_TEST_PDW_CALLER"

func pdwCaller() int {
	path := os.Getenv(pdwCallerEnv)
	if !strings.HasPrefix(path, "/") {
		path = "/api/tools/propose_mutation"
	}
	req, err := http.NewRequest(http.MethodPost, os.Getenv("PDW_API_URL")+path, strings.NewReader(`{"mutations":[]}`))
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

// paseoPDWRig is a Paseo host with two bots' turns running (alpha's agent is agent-a, beta's agent-b)
// and every real part between their agents and PDW. nameless counts what went with the host's login.
type paseoPDWRig struct {
	g                      *v2Rig
	ch                     *pdwChain
	bots                   string // the bots' folder
	alpha, alphaTurn, beta string
	gw                     *url.URL
	peers                  *hostclient.PeerAgent
	pdw                    *hostclient.BotPDW
	relay                  string
	nameless               atomic.Int32
}

func newPaseoPDWRig(t *testing.T) *paseoPDWRig {
	t.Helper()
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
	r := &paseoPDWRig{g: g, ch: ch, bots: bots}
	r.alpha, r.alphaTurn = addBot("alpha-bot", "agent-a")
	r.beta, _ = addBot("beta-bot", "agent-b")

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
	hostPDW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.nameless.Add(1)
		_, _ = io.WriteString(w, "with the host's login")
	}))
	t.Cleanup(hostPDW.Close)
	r.gw, r.peers = gw, peers
	r.pdw = &hostclient.BotPDW{Gateway: gw, Enabled: func(string) bool { return true }, Agent: peers.Agent, BotsDir: bots, Logf: t.Logf,
		Mint: hostclient.MintBotTurnPDWToken(nil, server.URL, &hostclient.Keys{File: keyFile}),
		Login: func() (hostclient.PDWLogin, error) {
			return hostclient.PDWLogin{BaseURL: hostPDW.URL, Token: "x", Client: "host-a"}, nil
		}}
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: gw, BotPDW: r.pdw.Serve,
		Token: func(context.Context) (string, error) { return "", gatewayrelay.ErrNoBotTurn }})
	t.Cleanup(relay.Close)

	r.relay = relay.URL
	return r
}

// call is a command of agent's on bot's address, a POST of path; prefix changes its environment.
func (r *paseoPDWRig) call(t *testing.T, agent, bot, path, prefix string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", prefix+` "$CALL"; true`)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CALL=" + exe, pdwCallerEnv + "=" + path, "PASEO_AGENT_ID=" + agent,
		"PDW_API_URL=" + r.relay + "/bot/" + bot + "/pdw", "PDW_SECRET_TOKEN=" + hostclient.GatewayRelayPlaceholder, "PDW_CLIENT_NAME=intelligence-bot"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func (r *paseoPDWRig) propose(t *testing.T, agent, bot, prefix string) string {
	t.Helper()
	return r.call(t, agent, bot, "/api/tools/propose_mutation", prefix)
}

// principals are whose the proposals PDW has are, in order.
func (r *paseoPDWRig) principals() []string {
	r.ch.pdw.mu.Lock()
	defer r.ch.pdw.mu.Unlock()
	return slices.Clone(r.ch.pdw.proposed)
}

// Two bots on one Paseo host: what each one's agent proposes reaches PDW with that bot's own
// principal, through every real part between them (the relay asking the kernel who calls, the
// server's token for the turn's agent, the gateway, the secret broker as its own database role). An
// agent that takes the other's address, turn or agent id is refused, and so is one whose turn is
// over: nothing goes to PDW with the host's login, so with no principal.
func TestTwoPaseoBotsOnOneHostHavePDWPrincipalsOfTheirOwn(t *testing.T) {
	t.Parallel()
	r := newPaseoPDWRig(t)
	alpha, alphaTurn, beta := r.alpha, r.alphaTurn, r.beta
	for _, c := range []struct{ agent, bot string }{{"agent-a", alpha}, {"agent-b", beta}, {"agent-a", alpha}} {
		if out := r.propose(t, c.agent, c.bot, ""); !strings.HasPrefix(out, "200 ") || strings.Contains(out, "host's login") {
			t.Fatalf("%s: %s", c.agent, out)
		}
	}
	want := []string{"bot:alpha-bot", "bot:beta-bot", "bot:alpha-bot"}
	if got := r.principals(); !slices.Equal(got, want) {
		t.Fatalf("requested_by_principal %q, want %q", got, want)
	}

	if out := r.propose(t, "agent-b", alpha, ""); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent on alpha's address: %s", out)
	}
	if out := r.propose(t, "agent-b", alpha, "PASEO_AGENT_ID=agent-a"); !strings.HasPrefix(out, "403 ") || !strings.Contains(out, "no_agent") {
		t.Errorf("beta's agent as alpha's: %s", out)
	}
	if out := r.propose(t, "agent-b", alpha, "PDW_CLIENT_NAME=intelligence-bot-"+alphaTurn+" PDW_SECRET_TOKEN="+hostclient.GatewayRelayPlaceholder); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent by alpha's client name: %s", out)
	}
	if err := os.WriteFile(filepath.Join(r.bots, beta, ".turn"), []byte(alphaTurn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted := &hostclient.BotPDW{Gateway: r.gw, Enabled: r.pdw.Enabled, Agent: r.peers.Agent, BotsDir: r.bots, Logf: t.Logf, Mint: r.pdw.Mint, Login: r.pdw.Login}
	again := httptest.NewServer(&gatewayrelay.Relay{Gateway: r.gw, BotPDW: restarted.Serve})
	t.Cleanup(again.Close)
	if out := r.propose(t, "agent-b", beta, "PDW_API_URL="+again.URL+"/bot/"+beta+"/pdw"); !strings.HasPrefix(out, "403 ") {
		t.Errorf("beta's agent with alpha's turn in its folder: %s", out)
	}
	if got := r.principals(); !slices.Equal(got, want) {
		t.Errorf("after the attempts PDW has %q, want %q", got, want)
	}

	// The turn over, its agent has no identity left.
	if _, err := r.g.d.Owner.Exec(t.Context(), `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, alphaTurn); err != nil {
		t.Fatal(err)
	}
	if out := r.propose(t, "agent-a", alpha, ""); !strings.HasPrefix(out, "409 ") || !strings.Contains(out, "turn_over") || !slices.Equal(r.principals(), want) {
		t.Errorf("after the turn: %s, PDW has %q", out, r.principals())
	}
	if n := r.nameless.Load(); n != 0 {
		t.Errorf("%d proposals went with the host's login", n)
	}
}

// PDW will not take a bot's name: its issuer may not assert it (403), or it is from before bots had
// names (400). Through every real part, what the bot proposes is refused with that reason and reaches
// PDW by no way, in the broker's children or the host's login; what it reads goes on, before and
// after.
func TestAPaseoBotPDWWillNotNameReadsButDoesNotPropose(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusForbidden, http.StatusBadRequest} {
		for _, readFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d, read first %v", status, readFirst), func(t *testing.T) {
				t.Parallel()
				r := newPaseoPDWRig(t)
				r.ch.pdw.mu.Lock()
				r.ch.pdw.refuseBots = status
				r.ch.pdw.mu.Unlock()
				read := func() {
					t.Helper()
					if out := r.call(t, "agent-a", r.alpha, "/api/tools/sql", ""); !strings.HasPrefix(out, "200 ") || strings.Contains(out, "host's login") {
						t.Errorf("a read: %s", out)
					}
				}
				reads := 1
				if readFirst {
					reads++
					read()
				}
				for _, path := range []string{"/api/tools/propose_mutation", "/api/tools/onepassword_request_credential", "/api/approval-token-requests"} {
					out := r.call(t, "agent-a", r.alpha, path, "")
					if !strings.HasPrefix(out, "403 ") || !strings.Contains(out, "no_bot_name") || !strings.Contains(out, "not sent") || !strings.Contains(out, "bot:alpha-bot") {
						t.Errorf("%s: %s", path, out)
					}
					if strings.Contains(out, "turn") || strings.Contains(out, "try again shortly") {
						t.Errorf("%s: misleads: %s", path, out)
					}
				}
				read()
				got := r.ch.pdw.answered()
				if len(got) != reads || slices.ContainsFunc(got, func(c string) bool { return !strings.HasPrefix(c, "sql ") }) {
					t.Errorf("PDW answered %q, want %d reads alone", got, reads)
				}
				if n := r.nameless.Load(); n != 0 || len(r.principals()) != 0 {
					t.Errorf("%d calls went with the host's login; proposals of %q", n, r.principals())
				}
			})
		}
	}
}
