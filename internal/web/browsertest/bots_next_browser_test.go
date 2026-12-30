package browsertest

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// botsNextDemo is a server with a few throwaway bots, and what a browser driver needs to play the
// bots' host and a bad connection (botsNextDemo.control, at /__test/).
type botsNextDemo struct {
	URL, CookieName, CookieValue string

	h          *testServer
	d          dbtest.DB
	srv        *httptest.Server
	watched    *webtest.WatchedServer // what srv serves, demo itself
	hostKey    string
	transcript *webtest.RunPageDemo
	workflow   string // that bots propose runs of
	outliner   *fakeOutliner

	connsMu     sync.Mutex
	conns       map[net.Conn]struct{} // the open connections to srv
	mu          sync.Mutex            // the transcript, and one control call at a time
	hitsMu      sync.Mutex
	navHits     map[string]int
	agents      int
	down        atomic.Bool
	oldPages    atomic.Bool  // Bots pages are what an older version sent (oldPage)
	slow        atomic.Int64 // ms each posted message waits before it is handled
	refuse      atomic.Int64 // posted messages to answer 400, refused
	unavailable atomic.Int64 // posted messages to answer 503, server restarting
	lose        atomic.Int64 // posted messages to handle and then drop the connection of
	lag         atomic.Int64 // ms each request waits before it is handled
	deployed    atomic.Int64 // the version of the app's script and styles now; 0: as they are
}

const botsNextAgents = 12

// newBotsNextDemo seeds webtest.SeedBotPages' bots and Scout: Chief's main thread has 40 older messages and
// Scout's an MCP App.
func newBotsNextDemo(t *testing.T) *botsNextDemo {
	t.Helper()
	demo := &botsNextDemo{}
	// Its address is known from the start, and it serves once the demo is complete.
	demo.watched = webtest.WatchServer(t, demo)
	demo.srv = httptest.NewUnstartedServer(demo.watched)
	demo.conns = map[net.Conn]struct{}{}
	demo.srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, demoConn{}, c) }
	demo.srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		demo.connsMu.Lock()
		defer demo.connsMu.Unlock()
		switch state {
		case http.StateNew:
			demo.conns[c] = struct{}{}
		case http.StateClosed, http.StateHijacked:
			delete(demo.conns, c)
		case http.StateActive, http.StateIdle:
		}
	}
	t.Cleanup(func() {
		demo.srv.CloseClientConnections()
		demo.srv.Close()
	})
	if at := os.Getenv("BOTS_NEXT_ADDR"); at != "" {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", at)
		if err != nil {
			t.Fatal(err)
		}
		_ = demo.srv.Listener.Close()
		demo.srv.Listener = l
	}
	demo.URL = "http://" + demo.srv.Listener.Addr().String()
	demo.outliner = newFakeOutliner(t, demo.URL)
	aai := webtest.FakeAssemblyAI(t, "throwaway", "temp-token")
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.Version, c.PublicURL = "test", demo.URL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
		c.AssemblyAIKey, c.AssemblyAITokenURL = "throwaway", aai.URL
		c.OutlinerURL = cmp.Or(os.Getenv("BOTS_NEXT_OUTLINER"), demo.outliner.URL)
	})
	ctx := t.Context()
	chief := webtest.SeedBotPages(t, h)
	rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"scout","name":"Scout","emoji":"🔭","role":"Watches the example feeds.","ownerMain":false,"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("scout = %d %s", rec.Code, rec.Body)
	}
	var scout bot.Bot
	webtest.Decode(t, rec.Body.Bytes(), &scout)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		SELECT $1, $2, $3, CASE WHEN n % 2 = 0 THEN 'bot' ELSE 'user' END, CASE WHEN n % 2 = 0 THEN 'bot' ELSE 'owner' END, 'seed',
			CASE WHEN n % 2 = 0 THEN 'Answer ' || n || E'. The example launch has three parts.\n\n- Draft the notes\n- Check the dates\n- Tell the vendor\n\nNothing else is due today.' ELSE 'Question ' || n END,
			now() + n * interval '1 second' - interval '2 hours'
		FROM generate_series(1, 40) n`, h.Account.ID, chief.ID, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	_, _, _, tokID := webtest.SeedCardTestTargets(t, h, h.Account.ID)
	if _, err := d.Owner.Exec(ctx, `WITH m AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
			VALUES ($1, $2, $3, 'bot', 'bot', 'seed', 'Please review this example token request.', now() - interval '1 hour') RETURNING *)
		INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
		SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', $4::jsonb FROM m`,
		h.Account.ID, scout.ID, scout.DefaultThreadID, `{"id":"`+tokID+`","agentTokenURL":"`+demo.URL+`/agent-tokens#token-`+tokID+`"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE bot_id = $1`, chief.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO model_groups (account_id, name, token, token_aliases) VALUES ($1, 'Another group', 'another_model', '{}'), ($1, 'S Tier', 's_tier_model', '{frontier_models_model}')`, h.Account.ID); err != nil {
		t.Fatal(err)
	}
	report := webtest.WorkflowReport()
	for i := 1; i <= botsNextAgents; i++ {
		report.Paseo.Agents = append(report.Paseo.Agents, hostclient.Agent{ID: fmt.Sprintf("bot-agent-%d", i), WorkspaceID: "w-docs", Cwd: "/w/docs",
			Title: "Bot", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: time.Now()})
	}
	if ack := webtest.OpenStream(t, h, "host-1").Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	demo.CookieName, demo.CookieValue = h.Cookie.Name, h.Cookie.Value
	demo.h, demo.d, demo.hostKey = h, d, webtest.KeyOf(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	demo.workflow = webtest.CreateWorkflow(t, h, def)
	demo.transcript = &webtest.RunPageDemo{Host: "host-1", Reg: fleet.New(d.Owner), Seq: map[string]int{}}
	demo.srv.Start()
	return demo
}

// ServeHTTP is the app behind a connection the driver can break.
func (demo *botsNextDemo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if action, ok := strings.CutPrefix(r.URL.Path, "/__test/"); ok {
		demo.mu.Lock()
		out, err := demo.control(r.Context(), action, r.FormValue)
		demo.mu.Unlock()
		if err != nil {
			http.Error(w, action+": "+err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"out": out})
		return
	}
	if demo.down.Load() {
		panic(http.ErrAbortHandler)
	}
	select {
	case <-time.After(time.Duration(demo.lag.Load()) * time.Millisecond):
	case <-r.Context().Done():
		return
	}
	if v := demo.deployed.Load(); v > 0 && demo.serveDeployed(w, r, v) {
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages") {
		select {
		case <-time.After(time.Duration(demo.slow.Load()) * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		if demo.refuse.Add(-1) >= 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"message refused by the example server"}`))
			return
		}
		if demo.unavailable.Add(-1) >= 0 {
			http.Error(w, "the example server is restarting", http.StatusServiceUnavailable)
			return
		}
		if demo.lose.Add(-1) >= 0 {
			webtest.Anon(demo.h).ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
	}
	if demo.oldPages.Load() && r.Method == http.MethodGet && (r.URL.Path == "/bots" || strings.HasPrefix(r.URL.Path, "/bots/")) {
		demo.oldPage(w, r)
		return
	}
	if r.Method == http.MethodGet {
		demo.hitsMu.Lock()
		if demo.navHits == nil {
			demo.navHits = map[string]int{}
		}
		demo.navHits[r.URL.Path]++
		demo.hitsMu.Unlock()
	}
	webtest.Anon(demo.h).ServeHTTP(w, r)
}

// serveDeployed answers for the app's script, styles and static page as a server would that has another version
// of them, which says so in the page: it has other hashes, and only its own.
func (demo *botsNextDemo) serveDeployed(w http.ResponseWriter, r *http.Request, version int64) bool {
	added := map[string]string{
		"/bots_next.js":  fmt.Sprintf(";document.documentElement.dataset.js = '%d';", version),
		"/bots_next.css": fmt.Sprintf("html { --css: %d; }", version),
	}
	hash := func(name string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(name+added[name])))[:16] }
	if r.URL.Path != "/bots-shell" && added[r.URL.Path] == "" {
		return false
	}
	want := r.URL.Query().Get("shell")
	if want != "" && want != hash(r.URL.Path) {
		http.Error(w, "another version of this file is served now", http.StatusNotFound)
		return true
	}
	rec := httptest.NewRecorder()
	plain := r.Clone(r.Context())
	plain.Header.Del("Accept-Encoding")
	plain.Header.Del("If-None-Match")
	plain.URL.RawQuery = ""
	webtest.Anon(demo.h).ServeHTTP(rec, plain)
	body := rec.Body.String()
	if r.URL.Path == "/bots-shell" {
		for name := range added {
			body = regexp.MustCompile(regexp.QuoteMeta(name)+`\?shell=[0-9a-f]+`).ReplaceAllString(body, name+"?shell="+hash(name))
		}
	} else {
		body += added[r.URL.Path]
	}
	w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(body))
	return true
}

var bootScript = regexp.MustCompile(`(<script type="application/json" id="bots-next-data">)(.*?)(</script>)`)

// oldPage answers with a Bots page as a version before most of its data sent it: its data has only
// the version and the bots, without what a bot's row got later, and a browser may keep the page.
func (demo *botsNextDemo) oldPage(w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	r.Header.Del("Accept-Encoding") // its page is rewritten below, so not gzipped
	webtest.Anon(demo.h).ServeHTTP(rec, r)
	page := bootScript.ReplaceAllFunc(rec.Body.Bytes(), func(m []byte) []byte {
		parts := bootScript.FindSubmatch(m)
		var boot struct {
			Version string `json:"version"`
			Roster  struct {
				Bots []map[string]any `json:"bots"`
			} `json:"roster"`
		}
		if err := json.Unmarshal(parts[2], &boot); err != nil {
			return []byte(err.Error())
		}
		boot.Version = "older"
		for _, b := range boot.Roster.Bots {
			for _, later := range []string{"waiting", "waitingGoals", "openGoals", "sender", "fromOwner"} {
				delete(b, later)
			}
		}
		data, err := json.Marshal(boot)
		if err != nil {
			return []byte(err.Error())
		}
		return slices.Concat(parts[1], data, parts[3])
	})
	w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
	w.Header().Set("X-Intelligence-App", "1")
	w.WriteHeader(rec.Code)
	_, _ = w.Write(page)
}

// asHost posts body to path with the host's key, as the intelligence CLI does.
func (demo *botsNextDemo) asHost(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(string(b)))
	for name, value := range webtest.HostJSON(demo.hostKey) {
		req.Header.Set(name, value)
	}
	if turn, ok := strings.CutPrefix(path, "/api/bot-turns/"); ok { // the turn's own agent runs it
		var agent string
		if err := demo.d.Owner.QueryRow(ctx, `SELECT agent_id FROM bot_turns WHERE id = $1`, turn[:36]).Scan(&agent); err != nil {
			return err
		}
		req.Header.Set(workflow.AgentHeader, agent)
	}
	rec := httptest.NewRecorder()
	webtest.Anon(demo.h).ServeHTTP(rec, req)
	if rec.Code/100 != 2 {
		return fmt.Errorf("%d %s", rec.Code, rec.Body)
	}
	return nil
}

// demoConn is the key of a request's connection in its context.
type demoConn struct{}

// cut closes every connection but the one of ctx's own request, and answers once what they asked for has ended.
func (demo *botsNextDemo) cut(ctx context.Context) error {
	own := ctx.Value(demoConn{})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	demo.connsMu.Lock()
	others := slices.DeleteFunc(slices.Collect(maps.Keys(demo.conns)), func(c net.Conn) bool { return c == own })
	demo.connsMu.Unlock()
	for _, c := range others {
		_ = c.Close()
	}
	for wait := time.NewTicker(5 * time.Millisecond); ; {
		held := demo.watched.Held()
		if held == "" {
			wait.Stop()
			return nil
		}
		select {
		case <-wait.C:
		case <-ctx.Done():
			return fmt.Errorf("still open: %s", held)
		}
	}
}

// control does one thing a bot's host, or the connection, would; turns are named by their id.
func (demo *botsNextDemo) control(ctx context.Context, action string, v func(string) string) (string, error) {
	db := demo.d.Owner
	number := func(name string) int64 {
		n, _ := strconv.ParseInt(v(name), 10, 64)
		return n
	}
	wake := func(botID string) error {
		if _, err := db.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(botID)); err != nil {
			return err
		}
		_, err := db.Exec(ctx, fleet.NotifySQL, fleet.BotsTopic(demo.h.Account.ID))
		return err
	}
	switch action {
	case "down":
		demo.down.Store(true)
		return "", demo.cut(ctx)
	case "up":
		demo.down.Store(false)
		return "", nil
	case "lag": // how long each request waits
		demo.lag.Store(number("ms"))
		return "", nil
	case "deploy": // another version of the app is served from now on
		demo.deployed.Store(number("version"))
		return "", nil
	case "other": // another account signs in: its session cookie
		acct, err := demo.h.Store.Create(ctx, "other", "a long enough password")
		if err != nil {
			return "", err
		}
		token, _, err := demo.h.Store.StartSession(ctx, acct, accounts.SessionMetadata{})
		return token, err
	case "oldpages": // whether Bots pages are an older version's
		demo.oldPages.Store(v("on") != "")
		return "", nil
	case "navhits": // server GET request count per path (or reset)
		demo.hitsMu.Lock()
		defer demo.hitsMu.Unlock()
		if v("reset") != "" {
			demo.navHits = map[string]int{}
			return "", nil
		}
		return strconv.Itoa(demo.navHits[v("path")]), nil
	case "held": // the requests that have not ended
		return demo.watched.Held(), nil
	case "outliner": // whether the Outliner can be reached
		demo.outliner.down.Store(v("down") != "")
		return demo.outliner.URL, nil
	case "pass": // the engine's next pass, which nothing here runs by itself
		return "", demo.h.App.PassBots(ctx)
	case "posts": // how the next posted messages fare
		demo.slow.Store(number("slow"))
		demo.refuse.Store(number("refuse"))
		demo.unavailable.Store(number("unavailable"))
		demo.lose.Store(number("lose"))
		return "", nil
	case "container":
		var turn, botID string
		err := db.QueryRow(ctx, `UPDATE bot_turns SET status='running',host='host-1',runtime='container',container_id='box',agent_id='orchard',transcript_seq=-1,started_at=now(),running_at=now()
 WHERE id=(SELECT id FROM bot_turns WHERE thread_id=$1 AND status='queued' ORDER BY created_at LIMIT 1)
 RETURNING id::text,bot_id::text`, v("thread")).Scan(&turn, &botID)
		if err != nil {
			return "", err
		}
		return turn, wake(botID)
	case "containerSteps":
		items := []string{webtest.DemoText("user_message", "Check the build."), webtest.DemoTool("Bash", "completed", map[string]any{"type": "shell", "command": "make test", "output": "All checks passed."})}
		if v("answer") != "" {
			items = append(items, webtest.DemoText("assistant_message", v("answer")))
		}
		s := runner.BotTranscript{AgentID: "orchard", Epoch: "one"}
		for i, item := range items {
			s.Entries = append(s.Entries, paseo.TimelineEntry{SeqStart: i + 1, SeqEnd: i + 1, Provider: "claude", Timestamp: time.Now(), Item: json.RawMessage(item)})
		}
		err := demo.transcript.Reg.StoreBotTranscript(ctx, demo.h.Account.ID, "host-1", v("turn"), "box", "", s, time.Now())
		if err == nil && v("answer") != "" {
			_, err = (&bot.Store{DB: db}).FinishContainer(ctx, demo.h.Account.ID, "host-1", v("turn"), runner.BotTurnFinish{Answer: v("answer")})
		}
		return "", err
	case "start": // the oldest queued turn of a thread starts, with an agent of its own
		demo.agents++
		if demo.agents > botsNextAgents {
			return "", fmt.Errorf("out of agents")
		}
		var turn, botID string
		if err := db.QueryRow(ctx, `UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = $2, transcript_seq = 0, started_at = now(), running_at = now()
			WHERE id = (SELECT id FROM bot_turns WHERE thread_id = $1 AND status = 'queued' ORDER BY created_at LIMIT 1)
			RETURNING id::text, bot_id::text`, v("thread"), fmt.Sprintf("bot-agent-%d", demo.agents)).Scan(&turn, &botID); err != nil {
			return "", err
		}
		return turn, wake(botID)
	case "write", "rewrite", "tool", "retool": // the turn's agent adds to its transcript, or changes what it last added
		var agent, botID string
		if err := db.QueryRow(ctx, `SELECT agent_id, bot_id::text FROM bot_turns WHERE id = $1`, v("turn")).Scan(&agent, &botID); err != nil {
			return "", err
		}
		item := webtest.DemoText(cmp.Or(v("kind"), "assistant_message"), v("text"))
		if strings.HasSuffix(action, "tool") {
			detail := map[string]any{"type": "shell", "command": v("text")}
			if raw := v("detail"); raw != "" { // any other call, or what a command answered
				detail = map[string]any{}
				if err := json.Unmarshal([]byte(raw), &detail); err != nil {
					return "", err
				}
			}
			item = webtest.DemoTool(cmp.Or(v("name"), "Bash"), v("status"), detail)
		}
		var err error
		if strings.HasPrefix(action, "re") {
			err = demo.transcript.Replace(ctx, agent, time.Now(), item)
		} else {
			err = demo.transcript.Add(ctx, agent, time.Now(), item)
		}
		return "", err
	case "mcp": // the turn's agent called a tool of an MCP server, which answered result
		var agent string
		if err := db.QueryRow(ctx, `SELECT agent_id FROM bot_turns WHERE id = $1`, v("turn")).Scan(&agent); err != nil {
			return "", err
		}
		item, err := json.Marshal(map[string]any{"type": "tool_call", "name": "mcp__" + v("server") + "__" + v("tool"), "status": "completed",
			"mcp":    map[string]string{"server": v("server"), "tool": v("tool")},
			"detail": map[string]any{"type": "unknown", "output": map[string]any{"output": json.RawMessage(v("result"))}}})
		if err != nil {
			return "", err
		}
		return "", demo.transcript.Add(ctx, agent, time.Now(), string(item))
	case "reply": // the turn posts its reply, as intelligence bot reply does
		return "", demo.asHost(ctx, "/api/bot-turns/"+v("turn")+"/reply", map[string]string{"text": v("text")})
	case "host": // the turn's agent runs another of intelligence bot's commands: delegate, notify
		return "", demo.asHost(ctx, "/api/bot-turns/"+v("turn")+"/"+v("path"), json.RawMessage(v("body")))
	case "comms": // the turn posts in a topic of Channels
		return "", demo.asHost(ctx, "/api/bot-turns/"+v("turn")+"/comms/post", map[string]any{"channel": v("channel"), "topic": v("topic"), "text": v("text"),
			"refs": json.RawMessage(cmp.Or(v("refs"), "[]")), "new": true, "kind": "cannot_be_undone"}) // what it asks the owner, if it does
	case "propose_bot": // an agent proposes a change to a bot
		return "", demo.asHost(ctx, "/api/workflow-proposals", json.RawMessage(v("body")))
	case "propose": // a bot proposes a run
		return "", demo.asHost(ctx, "/api/workflow-proposals", map[string]string{"operation": "run", "workflowId": demo.workflow,
			"summary": v("summary"), "input": cmp.Or(v("input"), "Do the made-up job"), "proposedBy": "bot:" + v("bot")})
	case "finish":
		var botID string
		if err := db.QueryRow(ctx, `UPDATE bot_turns SET status = $2, error = $3, finished_at = now() WHERE id = $1 RETURNING bot_id::text`,
			v("turn"), v("status"), v("error")).Scan(&botID); err != nil {
			return "", err
		}
		return "", wake(botID)
	case "say": // a bot writes in a thread on its own
		var botID string
		if err := db.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
			SELECT account_id, bot_id, id, 'bot', 'bot', 'turn:x', $2, now() FROM bot_threads WHERE id = $1 RETURNING bot_id::text`, v("thread"), v("text")).Scan(&botID); err != nil {
			return "", err
		}
		if _, err := db.Exec(ctx, `UPDATE bot_threads SET last_message_at = now() WHERE id = $1`, v("thread")); err != nil {
			return "", err
		}
		return "", wake(botID)
	case "wake": // a thread's bot has news
		var botID string
		if err := db.QueryRow(ctx, `SELECT bot_id::text FROM bot_threads WHERE id = $1`, v("thread")).Scan(&botID); err != nil {
			return "", err
		}
		return "", wake(botID)
	case "sql": // anything else a part needs in place
		_, err := db.Exec(ctx, v("q"))
		return "", err
	case "file": // the bot writes one of its files
		var botID string
		if err := db.QueryRow(ctx, `SELECT id::text FROM bots WHERE slug = $1 AND deleted_at IS NULL`, v("bot")).Scan(&botID); err != nil {
			return "", err
		}
		body, _ := json.Marshal(map[string]string{"path": v("path"), "content": v("content")})
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/bots/"+botID+"/files", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(demo.h.Cookie)
		rec := httptest.NewRecorder()
		webtest.Anon(demo.h).ServeHTTP(rec, req)
		if rec.Code >= 300 {
			return "", fmt.Errorf("%d %s", rec.Code, rec.Body)
		}
		return "", nil
	}
	return "", fmt.Errorf("no such control")
}

// botsNextWorker holds one warm uv+Python+Playwright+Chromium process shared across subtests
// of TestBotsNextBrowser so 63 parts reuse a few browsers instead of cold-launching Chromium 63 times.
type botsNextWorker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr strings.Builder
	errMu  sync.Mutex
}

func startBotsNextWorker(ctx context.Context, script string) (*botsNextWorker, bool, string, error) {
	uvPath, err := exec.LookPath("uv")
	if err != nil {
		return nil, true, "uv not available", nil
	}
	cmd := exec.CommandContext(ctx, uvPath, "run", "--offline", "--no-python-downloads", "--with", "playwright", "python", script, "--worker")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, false, "", err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, "", err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, false, "", err
	}
	w := &botsNextWorker{cmd: cmd, stdin: stdin, stdout: bufio.NewReaderSize(stdoutPipe, 1<<20)}
	if err := cmd.Start(); err != nil {
		return nil, false, "", err
	}
	go func() {
		buf, _ := io.ReadAll(stderrPipe)
		w.errMu.Lock()
		w.stderr.Write(buf)
		w.errMu.Unlock()
	}()
	line, err := w.stdout.ReadString('\n')
	if err != nil {
		waitErr := cmd.Wait()
		var exitErr *exec.ExitError
		w.errMu.Lock()
		stderrText := strings.TrimSpace(w.stderr.String())
		w.errMu.Unlock()
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 77 {
			return nil, true, strings.TrimSpace(line + "\n" + stderrText), nil
		}
		return nil, false, "", fmt.Errorf("bots_next worker startup failed: %w (wait: %v)\nstdout: %s\nstderr: %s", err, waitErr, line, stderrText)
	}
	var ready struct {
		Ready bool `json:"ready"`
	}
	if err := json.Unmarshal([]byte(line), &ready); err != nil || !ready.Ready {
		w.close()
		return nil, false, "", fmt.Errorf("unexpected bots_next worker handshake: %q", strings.TrimSpace(line))
	}
	return w, false, "", nil
}

func (w *botsNextWorker) runPart(suite, url, cookieName, cookieValue, part string) (botsPartRun, error) {
	req, err := json.Marshal(map[string]string{
		"suite":        suite,
		"url":          url,
		"cookie_name":  cookieName,
		"cookie_value": cookieValue,
		"part":         part,
	})
	if err != nil {
		return botsPartRun{}, err
	}
	if _, err := w.stdin.Write(append(req, '\n')); err != nil {
		return botsPartRun{}, err
	}
	line, err := w.stdout.ReadString('\n')
	if err != nil {
		return botsPartRun{}, err
	}
	var resp struct {
		OK             bool   `json:"ok"`
		Out            string `json:"out"`
		Err            string `json:"err"`
		NetworkChanged bool   `json:"networkChanged"`
	}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return botsPartRun{}, fmt.Errorf("decode worker response %q: %w", strings.TrimSpace(line), err)
	}
	run := botsPartRun{out: resp.Out, networkChanged: resp.NetworkChanged}
	if !resp.OK {
		run.failure = cmp.Or(resp.Err, "it failed and did not say why")
	}
	return run, nil
}

func (w *botsNextWorker) close() {
	if w == nil {
		return
	}
	_ = w.stdin.Close()
	_ = w.cmd.Wait()
}

type botsNextPool struct {
	ctx     context.Context
	script  string
	require bool
	slots   chan struct{}
	idle    chan *botsNextWorker
	mu      sync.Mutex
	all     []*botsNextWorker
}

func newBotsNextPool(ctx context.Context, script string, maxWorkers int, require bool) *botsNextPool {
	return &botsNextPool{
		ctx:     ctx,
		script:  script,
		require: require,
		slots:   make(chan struct{}, maxWorkers),
		idle:    make(chan *botsNextWorker, maxWorkers),
	}
}

func (p *botsNextPool) acquire() (*botsNextWorker, bool, string, error) {
	select {
	case w := <-p.idle:
		return w, false, "", nil
	default:
	}
	select {
	case w := <-p.idle:
		return w, false, "", nil
	case p.slots <- struct{}{}:
		w, skipped, reason, err := startBotsNextWorker(p.ctx, p.script)
		if err != nil || skipped {
			<-p.slots
			if skipped && p.require {
				return nil, false, "", fmt.Errorf("playwright/chromium unavailable (%s set): %s", webtest.BrowserEnv, reason)
			}
			return nil, skipped, reason, err
		}
		p.mu.Lock()
		p.all = append(p.all, w)
		p.mu.Unlock()
		return w, false, "", nil
	}
}

func (p *botsNextPool) release(w *botsNextWorker, healthy bool) {
	if healthy {
		p.idle <- w
		return
	}
	w.close()
	<-p.slots
}

func (p *botsNextPool) closeAll() {
	p.mu.Lock()
	all := p.all
	p.all = nil
	p.mu.Unlock()
	for _, w := range all {
		w.close()
	}
}

var (
	sharedPoolMu sync.Mutex
	sharedPool   *botsNextPool
)

// sharedBotsPool returns a package-wide warm Chromium worker pool shared by
// TestBotsNextBrowser and TestChannelsBrowser so both suites reuse the same browsers
// instead of cold-launching Chromium per subtest or per test.
func sharedBotsPool(require bool) *botsNextPool {
	sharedPoolMu.Lock()
	defer sharedPoolMu.Unlock()
	if sharedPool == nil {
		maxWorkers := min(max(runtime.GOMAXPROCS(0)/2, 2), maxBrowsers)
		sharedPool = newBotsNextPool(context.Background(), filepath.Join("testdata", "bots_next_browser.py"), maxWorkers, require)
	} else if require {
		sharedPool.require = true
	}
	return sharedPool
}

func closeSharedBotsPool() {
	sharedPoolMu.Lock()
	p := sharedPool
	sharedPool = nil
	sharedPoolMu.Unlock()
	if p != nil {
		p.closeAll()
	}
}

// A botsPartRun is one run of a part, on a demo server of its own and in new browser contexts.
type botsPartRun struct {
	out            string
	failure        string // empty when it passed
	skipped        string // why it could not run
	networkChanged bool   // the browser dropped a request of it because the computer's network changed
}

// playBotsPart runs a part and gives the run that counts. When a part fails and the computer's network changed during
// it, that may be all that is wrong: Chromium drops each request under way then, also those that the page itself
// starts. So the whole part runs once more, and say tells of it with the first failure. Any other failure stands,
// and so does the second run, whatever it gives.
func playBotsPart(say func(...any), play func() botsPartRun) botsPartRun {
	first := play()
	if first.failure == "" || !first.networkChanged {
		return first
	}
	say("NETWORK CHANGED during this part, which failed. It runs once more from the start. The first failure:\n" + first.failure)
	second := play()
	if second.skipped != "" {
		return botsPartRun{failure: "it could not run once more: " + second.skipped}
	}
	return second
}

// play runs a part once, on a new demo server.
func (p *botsNextPool) play(t *testing.T, suite, part string) botsPartRun {
	t.Helper()
	demo := newBotsNextDemo(t)
	w, skipped, reason, err := p.acquire()
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		return botsPartRun{skipped: cmp.Or(reason, "no browser")}
	}
	run, ioErr := w.runPart(suite, demo.URL, demo.CookieName, demo.CookieValue, part)
	p.release(w, ioErr == nil)
	if ioErr != nil {
		t.Fatalf("bots_next browser worker failed: %v\n%s", ioErr, demo.watched.Said())
	}
	if run.failure != "" {
		run.failure = fmt.Sprintf("bot chat MCP app browser test failed:\n%s\n%s\n%s", run.out, run.failure, demo.watched.Said())
	}
	return run
}

func runPooledBotsPart(t *testing.T, pool *botsNextPool, suite, part string) {
	t.Helper()
	run := playBotsPart(t.Log, func() botsPartRun { return pool.play(t, suite, part) })
	if run.skipped != "" {
		t.Skip(run.skipped)
	}
	if run.failure != "" {
		t.Fatal(run.failure)
	}
	t.Log(strings.TrimSpace(run.out))
}

// TestBotsNextBrowser runs testdata/bots_next_browser.py in headless Chromium against the Bots
// app: each part on a server of its own, with throwaway bots, reusing a small pool of warm
// Chromium workers so every part starts in a fresh BrowserContext without cold-launching uv or
// Chromium. It is skipped, or required, as TestBotChatMCPAppApprovalBrowser is (BOT_CHAT_MCP_APP_BROWSER=1).
func TestBotsNextBrowser(t *testing.T) {
	t.Parallel()
	require := webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))
	runner := webtest.PlaywrightRunner{Require: require}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	pool := sharedBotsPool(require)
	// Longest parts first (LPT) so slow tests start at t=0 and do not stretch the tail.
	parts := []string{
		"device", "needs_phone", "needs_desktop", "work_cut_desktop", "work_cut_phone",
		"openings", "notice", "search", "stored", "needs_fold", "needs_cut", "older",
		"outliner_password_desktop", "outliner_password_phone",
		"typed_card", "instant", "work_scroll",
		"contrast_dark", "contrast_light",
		"outliner", "lightbox", "picked_picture", "requests", "arriving",
		"reply_details_phone", "reply_details_desktop", "reply_details_saved",
		"jumps", "archived", "thousand", "workspace", "live",
		"reconnecting", "owner_main", "quick_replies", "unread", "folds",
		"copying_desktop", "copying_phone",
		"waiting_message", "phone", "scrolling", "offline", "work", "container_work", "ahead",
		"questions", "sending", "edit_files", "switching", "creating", "studio", "about",
		"edit_interrupted", "edit_full", "edit_missing", "draft_retry",
		"details", "reading", "tabs", "starts", "threads", "reply", "addresses",
		"waiting", "two_goals", "senders", "following", "saved_cards", "saved_posts",
		"dropped", "deployed", "newest_first", "broken", "stopped", "streaming", "coloured", "refused_files",
	}
	for _, part := range parts {
		t.Run(part, func(t *testing.T) {
			t.Parallel()
			runPooledBotsPart(t, pool, "", part)
		})
	}
}

// TestBotsNextScript serves the same throwaway bots to BOTS_NEXT_SCRIPT (a Python browser driver),
// for the What's New demo, measurements and reviews: BOTS_NEXT_SCRIPT=driver.py BOTS_NEXT_OUT=dir
// go test -run TestBotsNextScript ./internal/web/browsertest. The script gets the URL, the session cookie's
// name and value, and the output directory. BOTS_NEXT_ADDR is where it serves (any free port unless
// set) and BOTS_NEXT_OUTLINER the origin of an Outliner to use instead of the stand-in.
func TestBotsNextScript(t *testing.T) {
	t.Parallel()
	script := os.Getenv("BOTS_NEXT_SCRIPT")
	if script == "" {
		t.Skip("BOTS_NEXT_SCRIPT not set")
	}
	out := os.Getenv("BOTS_NEXT_OUT")
	if out == "" {
		out = t.TempDir()
	}
	demo := newBotsNextDemo(t)
	_, log, err := webtest.PlaywrightRunner{Require: true}.RunDriver(t.Context(), script, demo.URL, demo.CookieName, demo.CookieValue, out)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(log)
}
