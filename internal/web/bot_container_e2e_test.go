package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// botDeliver plays host-a for the bot engine: it runs every queued command (bot turns in run
// containers through the runner), reports how it went and lets the bot engine follow it, until
// none is left. It returns the kinds it ran, in order.
func (g *v2Rig) botDeliver() []string {
	g.t.Helper()
	ctx := g.t.Context()
	var kinds []string
	for range 10 {
		if err := g.h.srv.botEngine.Pass(ctx); err != nil {
			g.t.Fatal(err)
		}
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil {
			g.t.Fatal(err)
		}
		if len(cmds) == 0 {
			return kinds
		}
		for _, c := range cmds {
			kinds = append(kinds, c.Kind)
			res, err := g.w.Execute(ctx, hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args})
			u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
			u.Result, _ = json.Marshal(res)
			if err != nil {
				u.Status, u.Error = hostclient.CommandFailed, err.Error()
			}
			if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
				g.t.Fatal(err)
			}
			if err := g.h.srv.botEngine.CommandUpdated(ctx, c.ID); err != nil {
				g.t.Fatal(err)
			}
		}
	}
	g.t.Fatal("host-a never ran out of commands")
	return nil
}

// botSock is a call from inside turn's container through its agent socket, as `intelligence bot`
// makes it: the socket adds the host's key and the container's run token.
func (g *v2Rig) botSock(turn, method, path, body string) (int, string) {
	g.t.Helper()
	sock := filepath.Join(g.state, strings.ReplaceAll(turn, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := http.NewRequestWithContext(g.t.Context(), method, "http://agent"+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// botPDW is turn's agent calling a PDW tool with its pdw CLI, through the runner's relay, the
// gateway and the broker: the status, the body and a gateway refusal's error type.
func (g *v2Rig) botPDW(container, tool, body string) (int, string, string) {
	g.t.Helper()
	g.eng.mu.Lock()
	env := map[string]string{}
	for _, kv := range g.eng.agentEnv[container] {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	g.eng.mu.Unlock()
	if env["PDW_API_URL"] == "" {
		g.t.Fatalf("container %s's agents have no PDW_API_URL", container)
	}
	req, err := http.NewRequestWithContext(g.t.Context(), http.MethodPost, env["PDW_API_URL"]+"/api/tools/"+tool, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env["PDW_CLIENT_NAME"]+":"+env["PDW_SECRET_TOKEN"])
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var refusal struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &refusal)
	return resp.StatusCode, string(b), refusal.Error.Type
}

func (g *v2Rig) botTurnRow(turn string) (status, container, agent string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT status, container_id, agent_id FROM bot_turns WHERE id = $1`, turn).
		Scan(&status, &container, &agent); err != nil {
		g.t.Fatal(err)
	}
	return status, container, agent
}

func (g *v2Rig) botFile(slug, path string) string {
	g.t.Helper()
	var content string
	err := g.d.Owner.QueryRow(g.t.Context(), `SELECT f.content FROM bot_files f JOIN bots b ON b.id = f.bot_id
		WHERE b.slug = $1 AND f.path = $2`, slug, path).Scan(&content)
	if err != nil {
		return "(none: " + err.Error() + ")"
	}
	return content
}

// waitTurn waits for turn to end (the host's watcher finishing it) and returns its status.
func (g *v2Rig) waitTurn(turn string) string {
	g.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _, _ := g.botTurnRow(turn)
		if st == bot.TurnSucceeded || st == bot.TurnFailed || st == bot.TurnCanceled || time.Now().After(deadline) {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBotTurnSQL(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	foreign := joinHost(t, ts.store, extraAccountFor(t, h, "other"), "host-other")
	_, turn := startedBotTurn(t, h, "example-reader")
	_, other := startedBotTurn(t, h, "example-other")
	container, err := runner.ContainerName(turn, 0)
	if err != nil {
		t.Fatal(err)
	}
	post := func(id, hostKey, box, token, body string, want int) string {
		t.Helper()
		headers := hostJSON(hostKey)
		headers[runner.ContainerHeader], headers[runTokenHeader] = box, token
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+id+"/sql", body, headers)
		if rec.Code != want {
			t.Fatalf("turn SQL: got %d %s, want %d", rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	read := q("SELECT host, current_setting('application_name') FROM host_keys ORDER BY host")
	// A Paseo turn has no container credential. It still reads through /api/sql.
	post(turn, key, "", "", read, http.StatusForbidden)
	needsExec(t, d, `UPDATE bot_turns SET runtime = 'container', container_id = $1 WHERE id IN ($2, $3)`, container, turn, other)
	mint := func(owner runcreds.Owner) string {
		t.Helper()
		token, _, err := ts.srv.runCreds.Mint(t.Context(), runcreds.MintRequest{
			AccountID: ts.acct.ID, Host: "host-1", Owner: owner, ContainerID: container,
		})
		if err != nil {
			t.Fatal(err)
		}
		return token.Reveal()
	}
	old := mint(runcreds.Owner{BotTurnID: turn})
	token := mint(runcreds.Owner{BotTurnID: turn})
	post(turn, key, container, old, read, http.StatusUnauthorized)
	var result sqlResult
	body := post(turn, key, container, token, read, http.StatusOK)
	if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Rows) != 1 ||
		result.Rows[0][0] != "host-1" || result.Rows[0][1] != "intelligence-sql" {
		t.Fatalf("account SQL pool: %s", body)
	}
	if body := post(turn, key, container, token, q("DELETE FROM host_keys"), http.StatusBadRequest); !strings.Contains(body, "read-only") {
		t.Fatalf("write refusal: %s", body)
	}
	// Even with the same host and container, only this turn's credential works.
	post(turn, foreign, container, token, read, http.StatusNotFound)
	post(other, key, container, token, read, http.StatusForbidden)
	post(turn, key, "other-container", token, read, http.StatusForbidden)
	post(turn, key, container, "", read, http.StatusForbidden)
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	var run string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES ($1, $2, 1, 'host-1', 'Example', 'in', 'running', now(), now(), 'container') RETURNING id::text`, ts.acct.ID, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	post(turn, key, container, mint(runcreds.Owner{RunID: run}), read, http.StatusForbidden)
	needsExec(t, d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn)
	post(turn, key, container, token, read, http.StatusForbidden)
}

// V2 Bot Container: a bot whose runtime is container runs each turn in a fenced V2 run container
// of its own. Its files are materialized in /work/bot, apart from any checkout and from every
// other bot's; its agent reaches its own turn's routes only, through its agent socket with the
// container's run credential; its PDW goes through the gateway and the broker with exactly its
// capabilities (skill writes and arbitrary connections refused); its answer becomes its reply; the
// files it changed come back to bot_files; and the container goes, its credential with it.
func TestV2BotContainerTurnEndToEnd(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	g.w.BotContainerPoll = 20 * time.Millisecond
	g.h.srv.botEngine.Settle = time.Millisecond
	ctx := t.Context()
	acct := g.h.acct.ID
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"alpha", "beta"} {
		body := `{"slug":"` + slug + `","name":"` + slug + `","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","runtime":"container"}`
		if rec := call(t, g.h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", slug, rec.Code, rec.Body)
		}
	}
	for slug, content := range map[string]string{"alpha": "Alpha's plan.", "beta": "Beta's own notes."} {
		body, _ := json.Marshal(map[string]string{"path": "memory/" + slug + ".md", "content": content})
		if rec := call(t, g.h, http.MethodPut, "/api/bots/"+slug+"/files", string(body), sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("put %s's file: %d %s", slug, rec.Code, rec.Body)
		}
	}

	// Alpha's turn starts in a container of its own on host-a, which may run bots.
	allowBotTurns(t, g.d, "host-a")
	rec := call(t, g.h, http.MethodPost, "/api/bots/alpha/messages", `{"text":"Plan my week."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message alpha: %d %s", rec.Code, rec.Body)
	}
	var msg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	turn := msg.TurnID
	if kinds := g.botDeliver(); !contains(kinds, hostclient.BotTurnStartKind) {
		var st, host, e string
		_ = g.d.Owner.QueryRow(ctx, `SELECT status, host, error FROM bot_turns WHERE id = $1`, turn).Scan(&st, &host, &e)
		t.Fatalf("host-a ran %v, want a bot turn start (turn %s on %q: %s)", kinds, st, host, e)
	}
	st, container, agent := g.botTurnRow(turn)
	if want, _ := runner.ContainerName(turn, 0); st != bot.TurnRunning || container != want || agent == "" {
		t.Fatalf("alpha's turn = %s in %q with agent %q", st, container, agent)
	}

	// Materialization: alpha's files, and only alpha's, in /work/bot; the agent works there.
	dir, err := g.m.BotDir(turn)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "memory", "alpha.md")); err != nil || string(b) != "Alpha's plan." {
		t.Fatalf("alpha's file in /work/bot: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory", "beta.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("beta's file is in alpha's container: %v", err)
	}
	creates := g.daemon.Requests("agent.create.request")
	if len(creates) == 0 {
		t.Fatal("no agent was created")
	}
	cfg, _ := creates[len(creates)-1]["config"].(map[string]any)
	if cfg["cwd"] != runner.BotWorkDir {
		t.Fatalf("the agent works in %v, want %s", cfg["cwd"], runner.BotWorkDir)
	}

	// Its own turn's routes through the agent socket; nothing else.
	if code, body := g.botSock(turn, http.MethodPost, "/v2/bot-turns/"+turn+"/sql", `{"query":"SELECT slug FROM bot_status ORDER BY slug","limit":1}`); code != http.StatusOK || !strings.Contains(body, `"rows":[["alpha"]]`) || !strings.Contains(body, `"truncated":true`) {
		t.Fatalf("turn SQL through its socket: %d %s", code, body)
	}
	if code, body := g.botSock(turn, http.MethodPost, "/v2/bot-turns/"+turn+"/reply", `{"text":"Here is your week."}`); code != http.StatusCreated {
		t.Fatalf("alpha's reply through its socket: %d %s", code, body)
	}
	other := "00000000-0000-4000-8000-000000000001"
	for _, path := range []string{"/v2/bot-turns/" + other + "/reply", "/v2/runs/" + turn + "/moves", "/v2/git-credential", "/v2/bot-turns/" + turn + "/finish"} {
		if code, body := g.botSock(turn, http.MethodPost, path, `{"text":"x"}`); code != http.StatusForbidden {
			t.Fatalf("alpha's socket on %s: %d %s", path, code, body)
		}
	}
	// A host key alone does not speak for a container turn: only its container's run token does.
	if rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+turn+"/notify", `{"text":"x"}`, hostJSON(g.key)); rec.Code != http.StatusForbidden {
		t.Fatalf("host key alone on a container turn: %d %s", rec.Code, rec.Body)
	}

	// PDW: full write access to PDW's tools API (including shared skill writes, proposals, feeds and notifications).
	for _, c := range [][2]string{{"sql", `{"query":"SELECT 1"}`}, {"search", `{"q":"week"}`}, {"skills__skill_read", startHereCall},
		{"skills__knowledge_search", `{"q":"x"}`}, {"skills__skill_write", `{"name":"x"}`}, {"propose_mutation", `{}`}, {"notify", `{"text":"x"}`},
		{"feed_push", `{}`}, {"connection_call", `{}`}} {
		if code, body, _ := g.botPDW(container, c[0], c[1]); code != http.StatusOK {
			t.Fatalf("alpha's %s: %d %s", c[0], code, body)
		}
	}

	// The agent changes its files, then stops: the host's watcher ends the turn, and its reply
	// (already posted) is not posted twice.
	if err := os.WriteFile(filepath.Join(dir, "memory", "alpha.md"), []byte("Alpha's plan, revised."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory", "week.md"), []byte("Monday: review."), 0o600); err != nil {
		t.Fatal(err)
	}
	g.daemon.SetAgents(paseotest.Agent(agent, "wks", "idle"))
	g.daemon.SetTimeline(agent, "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "Here is your week.")))
	if st := g.waitTurn(turn); st != bot.TurnSucceeded {
		t.Fatalf("alpha's turn = %s", st)
	}
	var replies int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, turn).Scan(&replies); err != nil || replies != 1 {
		t.Fatalf("alpha's replies = %d %v", replies, err)
	}

	// Sync-back and cleanup: the changed files come back, the container and its credential go.
	if kinds := g.botDeliver(); !contains(kinds, hostclient.BotWorkspaceCollectKind) {
		t.Fatalf("host-a ran %v, want a workspace collect", kinds)
	}
	if got := g.botFile("alpha", "memory/alpha.md"); got != "Alpha's plan, revised." {
		t.Fatalf("alpha's synced file = %q", got)
	}
	if got := g.botFile("alpha", "memory/week.md"); got != "Monday: review." {
		t.Fatalf("alpha's new file = %q", got)
	}
	if got := g.botFile("beta", "memory/week.md"); !strings.HasPrefix(got, "(none") {
		t.Fatalf("alpha's file reached beta: %q", got)
	}
	if _, err := g.m.BotDir(turn); !errors.Is(err, runner.ErrNoRun) {
		t.Fatalf("alpha's container after collect: %v", err)
	}
	var live int
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE bot_turn_id = $1 AND revoked_at IS NULL`, turn).Scan(&live); err != nil || live != 0 {
		t.Fatalf("alpha's live credentials = %d %v", live, err)
	}
	// An ended turn mints nothing more, for its container or another.
	for _, c := range []string{container, "ir-000000000000-g0"} {
		body := `{"container_id":"` + c + `","generation":1,"image_digest":"` + testImageDigest + `"}`
		if rec := call(t, anon(g.h), http.MethodPost, "/api/v2/bot-turns/"+turn+"/credentials", body, hostJSON(g.key)); rec.Code != http.StatusConflict {
			t.Fatalf("a credential for ended turn's container %s: %d %s", c, rec.Code, rec.Body)
		}
	}

	// Beta's turn: a container of its own, with beta's files only; alpha's old turn is out of its
	// reach; its agent's last message becomes its reply.
	rec = call(t, g.h, http.MethodPost, "/api/bots/beta/messages", `{"text":"Anything new?"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message beta: %d %s", rec.Code, rec.Body)
	}
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	bturn := msg.TurnID
	g.botDeliver()
	_, bcontainer, bagent := g.botTurnRow(bturn)
	if bcontainer == container || bcontainer == "" {
		t.Fatalf("beta's container = %q", bcontainer)
	}
	bdir, err := g.m.BotDir(bturn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bdir, "memory", "alpha.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("alpha's file is in beta's container: %v", err)
	}
	if code, body := g.botSock(bturn, http.MethodPost, "/v2/bot-turns/"+turn+"/reply", `{"text":"x"}`); code != http.StatusForbidden {
		t.Fatalf("beta's socket on alpha's turn: %d %s", code, body)
	}
	g.daemon.SetAgents(paseotest.Agent(bagent, "wks", "idle"))
	g.daemon.SetTimeline(bagent, "e1", paseotest.Entry(1, 1, paseotest.Message("user_message", "Anything new?")),
		paseotest.Entry(2, 2, paseotest.Message("assistant_message", "Nothing new since Friday.")))
	if st := g.waitTurn(bturn); st != bot.TurnSucceeded {
		t.Fatalf("beta's turn = %s", st)
	}
	var reply string
	if err := g.d.Owner.QueryRow(ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, bturn).Scan(&reply); err != nil || reply != "Nothing new since Friday." {
		t.Fatalf("beta's reply = %q %v", reply, err)
	}
	g.botDeliver()
	if got := g.botFile("beta", "memory/beta.md"); got != "Beta's own notes." {
		t.Fatalf("beta's file = %q", got)
	}

	// Canceling a running container turn removes its container and its agent with it; what the
	// agent left in /work/bot is not synced back, and the turn's credential is revoked.
	rec = call(t, g.h, http.MethodPost, "/api/bots/alpha/messages", `{"text":"Start something long."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message alpha again: %d %s", rec.Code, rec.Body)
	}
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	cturn := msg.TurnID
	g.botDeliver()
	st, ccontainer, _ := g.botTurnRow(cturn)
	if st != bot.TurnRunning || ccontainer == "" {
		t.Fatalf("alpha's long turn = %s in %q", st, ccontainer)
	}
	cdir, err := g.m.BotDir(cturn)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cdir, "memory", "alpha.md"), []byte("Half-written."), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/bots/alpha/turns/"+cturn+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("cancel alpha's turn: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.botDeliver(); !contains(kinds, hostclient.BotWorkspaceCollectKind) {
		t.Fatalf("host-a ran %v after the cancel, want the container's removal", kinds)
	}
	if _, err := g.m.BotDir(cturn); !errors.Is(err, runner.ErrNoRun) {
		t.Fatalf("the canceled turn's container: %v, want ErrNoRun", err)
	}
	if running, _ := g.eng.Running(ctx, ccontainer); running {
		t.Fatalf("the canceled turn's container %s still runs", ccontainer)
	}
	if got := g.botFile("alpha", "memory/alpha.md"); got != "Alpha's plan, revised." {
		t.Fatalf("a canceled turn's file was synced back: %q", got)
	}
	if err := g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM run_credentials WHERE bot_turn_id = $1 AND revoked_at IS NULL`, cturn).Scan(&live); err != nil || live != 0 {
		t.Fatalf("the canceled turn's live credentials = %d %v", live, err)
	}
	if st, _, _ := g.botTurnRow(cturn); st != bot.TurnCanceled {
		t.Fatalf("alpha's canceled turn = %s", st)
	}
}
