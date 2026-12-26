package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/paseo"
)

const testOtherBotID = "99999999-2222-4333-8444-555555555555"

// botPDWRig is a host's relay with two bots' turns, in front of a gateway that answers as its
// handler says, and a PDW the host has a login of its own to.
type botPDWRig struct {
	*BotPDW
	relay *httptest.Server
	agent string // who the kernel says is calling
	why   string // and why it is none, for ""

	mu    sync.Mutex
	seen  []string // "<gateway|pdw> <method> <path> <authorization> <body>"
	mints []string // "<turn> <agent>"
}

func newBotPDWRig(t *testing.T, gateway http.HandlerFunc) *botPDWRig {
	t.Helper()
	g := &botPDWRig{agent: "agent-a", why: "it is no agent's process"}
	record := func(name string, next http.HandlerFunc) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			g.mu.Lock()
			g.seen = append(g.seen, strings.Join([]string{name, r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)}, " "))
			g.mu.Unlock()
			next(w, r)
		}))
		t.Cleanup(s.Close)
		return s
	}
	if gateway == nil {
		gateway = func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from the gateway") }
	}
	gw := record("gateway", gateway)
	pdw := record("pdw", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from pdw") })
	u, _ := url.Parse(gw.URL)
	owners := map[string]string{testTurnID: "agent-a", testLaneTurn: "agent-b"}
	g.BotPDW = &BotPDW{Gateway: u, Enabled: func(string) bool { return true }, BotsDir: t.TempDir(), Logf: t.Logf,
		Agent: func(*http.Request) (string, string, error) { return g.agent, g.why, nil },
		Login: func() (PDWLogin, error) {
			return PDWLogin{BaseURL: pdw.URL + "/base", Token: "host-login", Client: "host-1"}, nil
		},
		Mint: func(_ context.Context, turn, agent string) (string, time.Time, error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.mints = append(g.mints, turn+" "+agent)
			if owners[turn] != agent {
				return "", time.Time{}, errNotTurnsAgent
			}
			return "igt_" + agent, time.Now().Add(time.Hour), nil
		}}
	g.SetTurn(botLane{bot: testBotID}, testTurnID)
	g.SetTurn(botLane{bot: testOtherBotID}, testLaneTurn)
	g.relay = httptest.NewServer(&gatewayrelay.Relay{Gateway: u, BotPDW: g.Serve,
		Token: func(context.Context) (string, error) { return "igt_host", nil }})
	t.Cleanup(g.relay.Close)
	return g
}

func (g *botPDWRig) call(t *testing.T, bot, method, path, bearer, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, g.relay.URL+"/bot/"+bot+"/pdw"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (g *botPDWRig) saw() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.seen...)
}

const placeholderBearer = "intelligence-bot:" + GatewayRelayPlaceholder

// A bot's call goes through the gateway with the token of its own turn. An agent that calls on
// another bot's path is refused, and nothing is sent for it.
func TestBotPDWIsTheTurnsAgentsAlone(t *testing.T) {
	t.Parallel()
	g := newBotPDWRig(t, nil)
	if code, body := g.call(t, testBotID, "POST", "/api/tools/sql?x=1", placeholderBearer, `{"q":1}`); code != 200 || body != "from the gateway" {
		t.Fatalf("%d %s", code, body)
	}
	g.agent = "agent-b"
	if code, body := g.call(t, testBotID, "POST", "/api/tools/propose_mutation", placeholderBearer, `{}`); code != http.StatusForbidden || !strings.Contains(body, "not_your_turn") {
		t.Fatalf("on another bot's path: %d %s", code, body)
	}
	if code, _ := g.call(t, testOtherBotID, "GET", "/api/tools", placeholderBearer, ""); code != 200 {
		t.Fatalf("on its own: %d", code)
	}
	// a shell that dropped PDW_SECRET_TOKEN: pdw sends the host's login, and is the bot all the same
	if code, _ := g.call(t, testOtherBotID, "GET", "/api/tools", "host-1:host-login", ""); code != 200 {
		t.Fatalf("with the host's login: %d", code)
	}
	want := []string{`gateway POST /pdw/api/tools/sql?x=1 Bearer igt_agent-a {"q":1}`, `gateway GET /pdw/api/tools Bearer igt_agent-b `,
		`gateway GET /pdw/api/tools Bearer igt_agent-b `}
	if got := g.saw(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent %q, want %q", got, want)
	}
}

// notSentBy is a gateway that refuses with status before anything is sent, as its own does.
func notSentBy(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(gatewayrelay.NotSentHeader, "1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"no"}}`)
	}
}

const proposePath = "/api/tools/propose_mutation"

// approvalCalls ask for an approval token, claim it and take it back.
var approvalCalls = []string{"/api/approval-token-requests", "/api/approval-token-requests/req-1/claim", "/api/approval-token-requests/req-1/withdraw"}

// loseTurn is a restart that leaves the lane's folder, so whose it is, but not its turn.
func (g *botPDWRig) loseTurn() {
	g.turns = nil
	if err := os.MkdirAll(filepath.Join(g.BotsDir, testBotID), 0o700); err != nil {
		panic(err)
	}
}

// unattributed is each way a call of a bot turned on has no name to go by: how many times it reached
// the gateway, and how a proposal is answered.
var unattributed = map[string]struct {
	gateway http.HandlerFunc
	set     func(*botPDWRig)
	big     bool
	sent    int // to the gateway, which refused it
	status  int
	says    string
}{
	// passing
	"no token to be had":      {nil, func(g *botPDWRig) { g.Mint = failingMint(errors.New("the server is away")) }, false, 0, 503, notSentTryAgain},
	"no gateway":              {nil, func(g *botPDWRig) { g.Gateway = &url.URL{Scheme: "http", Host: "127.0.0.1:1"} }, false, 0, 503, notSentTryAgain},
	"the broker is down":      {notSentBy(503), nil, false, 1, 503, notSentTryAgain},
	"the token refused anew":  {notSentBy(401), nil, false, 2, 503, notSentTryAgain},
	"the agent not known yet": {nil, func(g *botPDWRig) { g.Mint = failingMint(errAgentNotKnown); g.AgentWait = time.Millisecond }, false, 0, 503, notSentTryAgain},
	"no Paseo daemon found":   {nil, func(g *botPDWRig) { g.agent, g.why = "", whyNoDaemon }, false, 0, 503, notSentTryAgain},
	"a lane not known":        {nil, func(g *botPDWRig) { g.turns = nil }, false, 0, 503, notSentTryAgain},
	"a turn not known":        {nil, (*botPDWRig).loseTurn, false, 0, 503, notSentTryAgain},
	// for good
	"a process of no agent":   {nil, func(g *botPDWRig) { g.agent = "" }, false, 0, 403, "run pdw directly from the bot's own turn"},
	"over 1 MiB":              {nil, nil, true, 0, 413, "split it"},
	"the turn over, no token": {nil, func(g *botPDWRig) { g.Mint = failingMint(errTurnOver) }, false, 0, 409, "next turn"},
	"the turn over, one held": {notSentBy(403), nil, false, 1, 409, "next turn"},
}

// A proposal PDW will not take in the bot's name is refused once, with the reason the broker gave,
// and never as a turn that is over or a thing to try again. So is a request for an approval token.
func TestBotPDWSaysWhyPDWTakesNoName(t *testing.T) {
	t.Parallel()
	for _, path := range []string{proposePath, "/api/tools/onepassword_request_credential", "/api/approval-token-requests"} {
		g := newBotPDWRig(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(gatewayrelay.NotSentHeader, "1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"`+gatewayrelay.NoBotNameError+`","message":"PDW's issuer may not assert bot:alpha-bot"}}`)
		})
		code, body := g.call(t, testBotID, "POST", path, placeholderBearer, `{}`)
		if code != http.StatusForbidden || !strings.Contains(body, "no_bot_name") || !strings.Contains(body, "not sent") || !strings.Contains(body, "may not assert bot:alpha-bot") {
			t.Errorf("%s: %d %s", path, code, body)
		}
		for _, wrong := range []string{"turn", "try again shortly"} {
			if strings.Contains(body, wrong) {
				t.Errorf("%s: says %q: %s", path, wrong, body)
			}
		}
		if got := g.saw(); len(got) != 1 || !strings.HasPrefix(got[0], "gateway ") {
			t.Errorf("%s: sent %q", path, got)
		}
	}
}

func callBody(big bool) string {
	if big {
		return strings.Repeat("x", botPDWMaxBody+10)
	}
	return `{"m":1}`
}

// A proposal of a bot turned on goes out with the bot's name or not at all: PDW could match one
// without a name to an approval token granted to the host's login. So does asking for, claiming or
// taking back an approval token, or the host would be granted it. The bot is told what to do.
func TestBotPDWNeverProposesNameless(t *testing.T) {
	t.Parallel()
	for name, c := range unattributed {
		for _, path := range append([]string{proposePath}, approvalCalls...) {
			t.Run(name+path, func(t *testing.T) {
				t.Parallel()
				g := newBotPDWRig(t, c.gateway)
				if c.set != nil {
					c.set(g)
				}
				code, body := g.call(t, testBotID, "POST", path, placeholderBearer, callBody(c.big))
				if code != c.status || !strings.Contains(body, c.says) || !strings.Contains(body, "not sent") {
					t.Errorf("answered %d %s, want %d saying %q", code, body, c.status, c.says)
				}
				if c.status != 503 && strings.Contains(body, "try again shortly") {
					t.Errorf("told to try again what can never go: %s", body)
				}
				got := g.saw()
				if len(got) != c.sent {
					t.Errorf("sent %d calls, want %d", len(got), c.sent)
				}
				for _, s := range got {
					if !strings.HasPrefix(s, "gateway ") {
						t.Errorf("sent with the host's login: %.200q", s)
					}
				}
			})
		}
	}
}

// After a restart that lost the turn, or the whole lane, no spelling of an approval token call gets
// to PDW, whatever login it carries. Reads go on with the host's login, and a command with a grant
// of its own with that, each once.
func TestBotPDWApprovalTokensAfterARestart(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(*botPDWRig){
		"the turn lost": (*botPDWRig).loseTurn,
		"the lane lost": func(g *botPDWRig) { g.turns = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newBotPDWRig(t, nil)
			lose(g)
			for _, path := range slices.Concat(approvalCalls, approvalSpellings) {
				for _, bearer := range []string{placeholderBearer, "host-1:host-login", "host-1:an-earlier-host-login"} {
					if code, body := g.call(t, testBotID, "POST", path, bearer, `{}`); code != 503 || !strings.Contains(body, notSentTryAgain) {
						t.Errorf("%s as %s: %d %s", path, bearer, code, body)
					}
				}
			}
			if got := g.saw(); len(got) != 0 {
				t.Errorf("sent %d: %q", len(got), got)
			}
			var want []string
			for _, c := range []struct{ method, path, bearer, as string }{
				{"GET", "/api/tools", placeholderBearer, "host-1:host-login"},
				{"POST", "/api/tools/sql", placeholderBearer, "host-1:host-login"},
				{"GET", "/api/approval-token-requests/req-1", placeholderBearer, "host-1:host-login"},
				{"GET", "/api/approval-token", "intelligence-bot:made-up-grant", "intelligence-bot:made-up-grant"},
				{"POST", "/api/approval-token/requests/mut-1/approve", "intelligence-bot:made-up-grant", "intelligence-bot:made-up-grant"},
			} {
				if code, body := g.call(t, testBotID, c.method, c.path, c.bearer, ""); code != 200 || body != "from pdw" {
					t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
				}
				want = append(want, "pdw "+c.method+" /base"+c.path+" Bearer "+c.as+" ")
			}
			if got := g.saw(); !slices.Equal(got, want) {
				t.Errorf("sent %q, want %q", got, want)
			}
		})
	}
}

// approvalSpellings all reach PDW as asking for an approval token.
var approvalSpellings = []string{
	"/api/approval-token-requests/", "/api//approval-token-requests", "/api/./approval-token-requests",
	"/api/x/%2e%2e/approval-token-requests", "/api/x/%252e%252e/approval-token-requests",
	"/api/%61pproval-token-requests", "/api/%2561pproval-token-requests", "/api/approval%2dtoken-requests",
}

// With its turn known, the same spellings go as the bot. What PDW has no such call for goes nowhere.
func TestBotPDWApprovalTokensByAnyOtherSpelling(t *testing.T) {
	t.Parallel()
	g := newBotPDWRig(t, nil)
	var want []string
	for _, path := range approvalSpellings {
		if code, body := g.call(t, testBotID, "POST", path, placeholderBearer, `{}`); code != 200 || body != "from the gateway" {
			t.Errorf("%s: %d %s", path, code, body)
		}
		want = append(want, "gateway POST /pdw/api/approval-token-requests Bearer igt_agent-a {}")
	}
	if code, body := g.call(t, testBotID, "POST", "/api/approval-token-requests/req-1/approve", placeholderBearer, `{}`); code != http.StatusForbidden || !strings.Contains(body, "not sent") {
		t.Errorf("no call of PDW's: %d %s", code, body)
	}
	if got := g.saw(); !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// Whatever else such a bot calls (reads, above all) goes with the host's login, and only once.
func TestBotPDWReadsFallBackToTheHostsLogin(t *testing.T) {
	t.Parallel()
	for name, c := range unattributed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newBotPDWRig(t, c.gateway)
			if c.set != nil {
				c.set(g)
			}
			sent := callBody(c.big)
			code, body := g.call(t, testBotID, "POST", "/api/tools/sql", placeholderBearer, sent)
			got := g.saw()
			if code != 200 || body != "from pdw" || len(got) != c.sent+1 || got[c.sent] != "pdw POST /base/api/tools/sql Bearer host-1:host-login "+sent {
				t.Errorf("%d %s, sent %d: %.300q", code, body, len(got), got)
			}
		})
	}
}

// A bot turned off, whose agent still has the relay's path, proposes with the host's login or the
// credential it carries as ever, whatever its size or process, and the gateway is never asked.
func TestBotPDWOffIsAsBefore(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set    func(*botPDWRig)
		bearer string
		big    bool
		want   string
	}{
		"off":                    {nil, placeholderBearer, false, "host-1:host-login"},
		"over 1 MiB":             {nil, placeholderBearer, true, "host-1:host-login"},
		"a process of no agent":  {func(g *botPDWRig) { g.agent = "" }, placeholderBearer, false, "host-1:host-login"},
		"a login of its own":     {nil, "other:made-up-login", false, "other:made-up-login"},
		"its folder has no turn": {(*botPDWRig).loseTurn, placeholderBearer, false, "host-1:host-login"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newBotPDWRig(t, nil)
			g.Enabled = func(id string) bool { return id == testOtherBotID }
			if c.set != nil {
				c.set(g)
			}
			sent := callBody(c.big)
			for i, path := range append([]string{proposePath}, approvalCalls...) {
				code, body := g.call(t, testBotID, "POST", path, c.bearer, sent)
				if got := g.saw(); code != 200 || body != "from pdw" || len(got) != i+1 || got[i] != "pdw POST /base"+path+" Bearer "+c.want+" "+sent {
					t.Errorf("%s: %d %s, sent %.300q", path, code, body, got)
				}
			}
			if len(g.mints) != 0 {
				t.Errorf("asked for tokens: %q", g.mints)
			}
		})
	}
}

// A proposal is one by the path it would reach PDW on, and whatever credential it carries.
func TestBotPDWProposalsByAnyOtherSpelling(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ path, bearer string }{
		{proposePath, "host-1:an-earlier-host-login"},
		{proposePath + "/", placeholderBearer},
		{"/api/tools//propose_mutation", placeholderBearer},
		{"/api/x/%2e%2e/tools/propose_mutation", placeholderBearer},
		{"/api/tools/%70ropose_mutation", placeholderBearer},
		{"/api/tools/%2570ropose_mutation", placeholderBearer},
	} {
		g := newBotPDWRig(t, nil)
		if code, body := g.call(t, testBotID, "POST", c.path, c.bearer, `{}`); code != 200 || body != "from the gateway" {
			t.Errorf("%v: %d %s", c, code, body)
		}
		if got := g.saw(); len(got) != 1 || got[0] != "gateway POST /pdw"+proposePath+" Bearer igt_agent-a {}" {
			t.Errorf("%v: sent %q", c, got)
		}
		g.agent = ""
		if code, _ := g.call(t, testBotID, "POST", c.path, c.bearer, `{}`); code != http.StatusForbidden || len(g.saw()) != 1 {
			t.Errorf("%v, of no agent: %d, sent %q", c, code, g.saw())
		}
	}
	g := newBotPDWRig(t, nil)
	g.agent = ""
	// PDW's other tool that makes a request for review, in the caller's name
	if code, body := g.call(t, testBotID, "POST", "/api/tools/onepassword_request_credential", placeholderBearer, `{}`); code != http.StatusForbidden || len(g.saw()) != 0 {
		t.Errorf("a request for a credential: %d %s, sent %q", code, body, g.saw())
	}
	if code, body := g.call(t, testBotID, "POST", "/api/tools/propose_mutation_help", placeholderBearer, `{}`); code != 200 || body != "from pdw" {
		t.Errorf("the help, a read: %d %s", code, body)
	}
}

func failingMint(err error) func(context.Context, string, string) (string, time.Time, error) {
	return func(context.Context, string, string) (string, time.Time, error) { return "", time.Time{}, err }
}

// An answer that is not a gateway's refusal is the answer, whatever it says: the call reached PDW.
func TestBotPDWNeverSendsACallTwice(t *testing.T) {
	t.Parallel()
	for _, path := range append([]string{proposePath}, approvalCalls...) {
		for _, status := range []int{400, 401, 403, 500, 502, 504} {
			g := newBotPDWRig(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
			if code, _ := g.call(t, testBotID, "POST", path, placeholderBearer, `{}`); code != status || len(g.saw()) != 1 {
				t.Errorf("%s, %d: answered %d, sent %q", path, status, code, g.saw())
			}
		}
		g := newBotPDWRig(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		if code, _ := g.call(t, testBotID, "POST", path, placeholderBearer, `{}`); code != http.StatusBadGateway || len(g.saw()) != 1 {
			t.Errorf("%s, cut off: answered %d, sent %q", path, code, g.saw())
		}
	}
}

// Commands beside the tools API work as before: with the host's login, or the credential they carry.
// A request for an approval token is the bot's or nothing: granted to the host it is no use.
func TestBotPDWOtherCommands(t *testing.T) {
	t.Parallel()
	g := newBotPDWRig(t, nil)
	for _, c := range []struct{ method, path, bearer, want string }{
		{"GET", "/api/notifications/mutes", placeholderBearer, "pdw GET /base/api/notifications/mutes Bearer host-1:host-login "},
		{"GET", "/api/approval-token", "intelligence-bot:made-up-grant", "pdw GET /base/api/approval-token Bearer intelligence-bot:made-up-grant "},
		{"POST", "/api/approval-token-requests", placeholderBearer, "gateway POST /pdw/api/approval-token-requests Bearer igt_agent-a "},
	} {
		if code, body := g.call(t, testBotID, c.method, c.path, c.bearer, ""); code != 200 {
			t.Errorf("%s: %d %s", c.path, code, body)
		}
		if got := g.saw(); got[len(got)-1] != c.want {
			t.Errorf("%s: sent %q, want %q", c.path, got[len(got)-1], c.want)
		}
	}
	n := len(g.saw())
	if code, _ := g.call(t, testBotID, "GET", "/api/tools", "", ""); code != http.StatusUnauthorized {
		t.Errorf("with no credential: %d", code)
	}
	g.agent = ""
	if code, body := g.call(t, testBotID, "POST", "/api/approval-token-requests", placeholderBearer, "{}"); code != http.StatusForbidden || !strings.Contains(body, "not sent") {
		t.Errorf("an approval token for nobody: %d %s", code, body)
	}
	g.Agent = func(*http.Request) (string, string, error) { return "", "", ErrForeignPeer }
	if code, _ := g.call(t, testBotID, "GET", "/api/tools", placeholderBearer, ""); code != http.StatusForbidden {
		t.Errorf("another user's process: %d", code)
	}
	if got := g.saw(); len(got) != n {
		t.Errorf("sent %q", got[n:])
	}
}

// A call that comes before the server has the turn's agent waits for it.
func TestBotPDWWaitsForTheTurnsAgent(t *testing.T) {
	t.Parallel()
	g := newBotPDWRig(t, nil)
	mint, tries := g.Mint, 0
	g.Mint = func(ctx context.Context, turn, agent string) (string, time.Time, error) {
		if tries++; tries < 3 {
			return "", time.Time{}, errAgentNotKnown
		}
		return mint(ctx, turn, agent)
	}
	for range 2 {
		if code, body := g.call(t, testBotID, "POST", "/api/tools/sql", placeholderBearer, `{}`); code != 200 || body != "from the gateway" {
			t.Fatalf("%d %s", code, body)
		}
	}
	if tries != 3 {
		t.Errorf("%d mints for two calls", tries)
	}
}

// After a restart the host reads each lane's turn, and whose it is, from its folder.
func TestBotPDWReadsTheTurnFromTheFolder(t *testing.T) {
	t.Parallel()
	g := newBotPDWRig(t, nil)
	g.turns = nil
	writeBot(t, testTurnID+"\n", g.BotsDir, testBotID, ".turn")
	writeBot(t, testLaneTurn+"\n", g.BotsDir, testBotID, "threads", testLane, ".turn")
	for key, want := range map[string]botTurnRef{testBotID: {testBotID, testTurnID}, (botLane{testBotID, testLane}).key(): {testBotID, testLaneTurn}} {
		if got, ok := g.turnOf(key); !ok || got != want {
			t.Errorf("%s: %+v %v", key, got, ok)
		}
	}
	if _, ok := g.turnOf(testOtherBotID); ok {
		t.Error("a bot with no folder has a turn")
	}
}

// Only a bot that is turned on has its agents' pdw pointed at the relay, with no secret in it.
func TestBotPDWAgentEnv(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := gatewayBotWatcher(t, d)
	enabled, err := ParseBotPDW(testBotID, "linux")
	if err != nil {
		t.Fatal(err)
	}
	w.BotPDW = &BotPDW{Enabled: enabled}
	if _, err := startTurn(t, w, botStartArgs(t, nil, map[string]any{"turnId": testLaneTurn, "laneId": testLane})); err != nil {
		t.Fatal(err)
	}
	if _, err := startTurn(t, w, botStartArgs(t, nil, map[string]any{"botId": testOtherBotID, "turnId": testLaneTurn2})); err != nil {
		t.Fatal(err)
	}
	ag := d.Requests("agent.create.request")
	if len(ag) != 2 {
		t.Fatalf("%d agents", len(ag))
	}
	env := map[string]string{}
	for k, v := range ag[0]["env"].(map[string]any) {
		env[k] = v.(string)
	}
	if env["PDW_API_URL"] != "http://127.0.0.1:13128/bot/"+(botLane{testBotID, testLane}).key()+"/pdw" || env["PDW_SECRET_TOKEN"] != GatewayRelayPlaceholder {
		t.Errorf("the bot turned on: %v", env)
	}
	if err := paseo.CheckEnv(env); err != nil {
		t.Error(err)
	}
	for k := range ag[1]["env"].(map[string]any) {
		if strings.HasPrefix(k, "PDW_") {
			t.Errorf("the other bot has %s", k)
		}
	}
	if turn, ok := w.BotPDW.turnOf((botLane{testBotID, testLane}).key()); !ok || turn != (botTurnRef{testBotID, testLaneTurn}) {
		t.Errorf("turn %+v %v", turn, ok)
	}
}

func TestParseBotPDW(t *testing.T) {
	t.Parallel()
	for v, want := range map[string][2]bool{"": {}, "off": {}, "on": {true, true}, testBotID: {true, false}, testBotID + " , " + testOtherBotID: {true, true}} {
		f, err := ParseBotPDW(v, "linux")
		if err != nil || f(testBotID) != want[0] || f(testOtherBotID) != want[1] {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, c := range [][2]string{{"alpha-bot", "linux"}, {testBotID + ",", "linux"}, {"on", "darwin"}} {
		if _, err := ParseBotPDW(c[0], c[1]); err == nil {
			t.Errorf("%v taken", c)
		}
	}
	if _, err := ParseBotPDW("off", "darwin"); err != nil {
		t.Error(err)
	}
}

func TestHostPDWLogin(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	read := HostPDWLogin(home)
	if _, err := read(); err == nil {
		t.Error("a login from nowhere")
	}
	p := filepath.Join(home, ".config", "pdw", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"base_url": "https://pdw.example.com", "token": "made-up", "client_name": "host-1"})
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if l, err := read(); err != nil || l != (PDWLogin{"https://pdw.example.com", "made-up", "host-1"}) {
		t.Errorf("%+v %v", l, err)
	}
}

// The server's answers to a mint: 403 is another agent's turn, 409 one that has ended, 425 one
// whose agent it has yet to hear of.
func TestMintBotTurnPDWToken(t *testing.T) {
	t.Parallel()
	status := http.StatusCreated
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "igt_x", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mint := MintBotTurnPDWToken(nil, srv.URL, &Keys{File: key})
	if tok, _, err := mint(t.Context(), testTurnID, "agent-a"); err != nil || tok != "igt_x" {
		t.Fatalf("%q %v", tok, err)
	}
	if body["agent_id"] != "agent-a" || len(body["routes"].([]any)) != 1 || body["providers"] != nil {
		t.Errorf("asked for %v", body)
	}
	for code, want := range map[int]error{403: errNotTurnsAgent, 409: errTurnOver, 425: errAgentNotKnown} {
		status = code
		if _, _, err := mint(t.Context(), testTurnID, "agent-a"); !errors.Is(err, want) {
			t.Errorf("%d: %v", code, err)
		}
	}
}
