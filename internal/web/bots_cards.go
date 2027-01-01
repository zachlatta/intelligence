package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// botStreamCard is one standard MCP App (io.modelcontextprotocol/ui) invocation attached to a bot
// chat message, hydrated on read for the signed-in owner. Presigned embedURLs live only in
// server-issued result metadata on the wire and are never persisted in Postgres.
type botStreamCard struct {
	ID                string                       `json:"id"`
	Server            string                       `json:"server"`
	ResourceURI       string                       `json:"resourceUri"`
	ToolName          string                       `json:"toolName,omitempty"`
	AppURL            string                       `json:"appUrl"`
	Meta              map[string]map[string]string `json:"_meta,omitempty" tstype:"Record<string, Record<string, string>> | undefined"`
	StructuredContent json.RawMessage              `json:"structuredContent,omitempty" tstype:"Record<string, unknown> | undefined"`
}

// botStreamMessageCards is "cards": updated MCP App invocations for an already-streamed message
// (for example when trailing turn transcript entries settle after the reply was posted).
type botStreamMessageCards struct {
	MessageID int64           `json:"messageId"`
	Cards     []botStreamCard `json:"cards"`
}

// botMCPResourceCSP builds the strict Content-Security-Policy for GET /api/bots/mcp/resource.
// First-party ui://intelligence/review frames only Intelligence's own embedOrigin (PUBLIC_URL).
// PDW's review app frames only PDW's (PDW_REVIEW_ORIGIN). Both run in an opaque-origin sandbox (no
// allow-same-origin).
func botMCPResourceCSP(frameDomains []string) string {
	var validFrames []string
	for _, raw := range frameDomains {
		if o := validFrameOrigin(raw); o != "" && !slices.Contains(validFrames, o) {
			validFrames = append(validFrames, o)
		}
	}
	frameSrc := "'none'"
	if len(validFrames) > 0 {
		frameSrc = strings.Join(validFrames, " ")
	}
	sandbox := "sandbox allow-scripts allow-forms; "
	return sandbox + "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
		"img-src data:; connect-src 'none'; base-uri 'none'; form-action 'none'; " +
		"frame-src " + frameSrc + "; frame-ancestors 'self'"
}

// validFrameOrigin returns raw's origin, written one way, when a card may frame it: https, or http on
// this machine, and one exact host. A wildcard and a host a browser would read as another are refused.
func validFrameOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	host, port, ok := frameHost(u.Host)
	if !ok || u.Scheme == "http" && host != "127.0.0.1" && host != "localhost" && host != "[::1]" {
		return ""
	}
	if port != "" {
		host += ":" + port
	}
	return u.Scheme + "://" + host
}

var frameHostRe = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+)*$`)

// frameHost splits a host as browsers compare it: lower case, no dot at the end, an IP address in its
// shortest form, and no port when it is a default one.
func frameHost(raw string) (host, port string, ok bool) {
	u := url.URL{Host: strings.ToLower(raw)}
	host, port = u.Hostname(), u.Port()
	if strings.HasSuffix(u.Host, ":") || port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if port != "" && (err != nil || n == 0) {
			return "", "", false
		}
		port = strconv.FormatUint(n, 10)
		if port == "0" || port == "80" || port == "443" {
			port = ""
		}
	}
	host = strings.TrimSuffix(host, ".")
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		if addr = addr.Unmap(); addr.Is6() {
			return "[" + addr.String() + "]", port, true
		}
		return addr.String(), port, true
	}
	// A browser reads a last label that starts with a digit as a number, so as an address.
	last := host[strings.LastIndex(host, ".")+1:]
	if !frameHostRe.MatchString(host) || last[0] >= '0' && last[0] <= '9' {
		return "", "", false
	}
	return host, port, true
}

// The review card's reads (ts/mcp_app.ts), the only ones it can make in Bots: $ID stands for a UUID
// and $ASK for an event's number.
//
//go:embed ts/mcp_reads/*.sql
var reviewReadFiles embed.FS

const maxReviewReadRows = 5

var reviewReads = func() map[string]*regexp.Regexp {
	files, err := reviewReadFiles.ReadDir("ts/mcp_reads")
	if err != nil {
		panic(err)
	}
	reads := map[string]*regexp.Regexp{}
	for _, f := range files {
		b, err := reviewReadFiles.ReadFile("ts/mcp_reads/" + f.Name())
		if err != nil {
			panic(err)
		}
		re := regexp.QuoteMeta(strings.TrimSpace(string(b)))
		re = strings.Replace(re, `\$ID`, `[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`, 1)
		re = strings.Replace(re, `\$ASK`, `[0-9]{1,18}`, 1)
		reads[strings.TrimSuffix(f.Name(), ".sql")] = regexp.MustCompile(`\A` + re + `\z`)
	}
	return reads
}()

func isReviewRead(query string) bool {
	for _, re := range reviewReads {
		if re.MatchString(query) {
			return true
		}
	}
	return false
}

// botMCPResource is GET /api/bots/mcp/resource?server=...&uri=...: standard MCP resources/read
// endpoint for the Bot Chat MCP Apps Host, serving ui:// HTML strictly to the signed-in owner.
func (a *app) botMCPResource(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		framedHere(w)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		server := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("server")))
		uri := strings.TrimSpace(r.URL.Query().Get("uri"))
		if server == "" || !strings.HasPrefix(uri, "ui://") {
			http.Error(w, "server and ui:// uri are required", http.StatusBadRequest)
			return
		}

		switch server {
		case bot.MCPServerIntelligence:
			if uri != mcpReviewAppURI {
				http.NotFound(w, r)
				return
			}
			var frames []string
			if origin := embedOrigin(a.cfg); origin != "" {
				frames = []string{origin}
			}
			w.Header().Set("Content-Security-Policy", botMCPResourceCSP(frames))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mcpReviewAppDoc(a.cfg)))
			return

		case bot.MCPServerPDW:
			if origin := a.pdwReviewFor(v.acct); origin != "" && uri == pdwReviewAppURI {
				servePDWAppFrame(w, origin)
				return
			}
			http.NotFound(w, r)
			return

		default:
			http.NotFound(w, r)
		}
	}
}

// botMCPToolsCallRequest is POST /api/bots/mcp/tools/call: the tools/call of a card's app,
// which is only the review card's own reads.
type botMCPToolsCallRequest struct {
	Server    string          `json:"server"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func (a *app) botMCPToolsCall(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !requireJSON(w, r) {
			return
		}
		var req botMCPToolsCallRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		server := strings.ToLower(strings.TrimSpace(req.Server))
		name := strings.TrimSpace(req.Name)
		if server == "" || name == "" {
			http.Error(w, "server and name are required", http.StatusBadRequest)
			return
		}

		switch server {
		case bot.MCPServerIntelligence:
			// Only the app-visible read-only `query` tool is permitted, with the review card's own reads.
			if name != "query" && name != "intelligence__query" {
				http.Error(w, "only app-visible read-only query tool is allowed", http.StatusForbidden)
				return
			}
			var args struct {
				Query string `json:"query"`
			}
			if len(req.Arguments) > 0 && json.Unmarshal(req.Arguments, &args) != nil {
				http.Error(w, "invalid arguments", http.StatusBadRequest)
				return
			}
			q := strings.TrimSpace(args.Query)
			if !isReviewRead(q) {
				http.Error(w, "only the review card's own reads are allowed", http.StatusForbidden)
				return
			}
			pool, err := a.store.SQLReader(r.Context(), v.acct)
			if err != nil {
				http.Error(w, "reader unavailable", http.StatusInternalServerError)
				return
			}
			res, err := runReadonly(r.Context(), a.cfg, pool, sqlRequest{Query: q, Limit: maxReviewReadRows})
			if err != nil {
				writeJSON(w, map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				})
				return
			}
			b, _ := json.Marshal(res)
			writeJSON(w, map[string]any{
				"isError":           false,
				"structuredContent": res,
				"content":           []any{map[string]any{"type": "text", "text": string(b)}},
			})
			return

		default:
			http.Error(w, "unknown mcp server", http.StatusNotFound)
		}
	}
}

// hydrateBotMessageCards reads bot_mcp_app_invocations for msgIDs through the signed-in owner's
// read-only role and mints fresh short-lived presigned embedURLs on read for Intelligence MCP
// resources (never stored in DB). failed has the messages with a request that could not be read: what
// their cards are now is not known, so it is not that they have none.
func (a *app) hydrateBotMessageCards(ctx context.Context, r *http.Request, v viewer, msgIDs []int64) (out map[int64][]botStreamCard, failed map[int64]error, err error) {
	out, failed = map[int64][]botStreamCard{}, map[int64]error{}
	if len(msgIDs) == 0 {
		return out, failed, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, message_id, server, resource_uri, tool_name, tool_result
		FROM bot_mcp_app_invocations
		WHERE message_id = ANY($1::bigint[])
		ORDER BY created_at, id`, msgIDs)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type rawRow struct {
		id, server, uri, tool string
		msgID                 int64
		toolResult            []byte
	}
	var list []rawRow
	for rows.Next() {
		var row rawRow
		if err := rows.Scan(&row.id, &row.msgID, &row.server, &row.uri, &row.tool, &row.toolResult); err != nil {
			return nil, nil, err
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, row := range list {
		card, ok, err := a.hydrateOneMCPApp(r, v.acct, row.id, row.server, row.uri, row.tool, row.toolResult)
		switch {
		case err != nil:
			failed[row.msgID] = err
		case ok:
			out[row.msgID] = append(out[row.msgID], card)
		}
	}
	for id := range out {
		out[id] = oneCardPerPDWRequest(out[id])
	}
	if err := a.addPDWLinks(ctx, v, msgIDs, out); err != nil {
		return nil, nil, err
	}
	return out, failed, nil
}

func appCard(id, server, uri, tool string) botStreamCard {
	return botStreamCard{
		ID:          id,
		Server:      server,
		ResourceURI: uri,
		ToolName:    tool,
		AppURL:      "/api/bots/mcp/resource?server=" + url.QueryEscape(server) + "&uri=" + url.QueryEscape(uri),
	}
}

// hydrateOneMCPApp makes a stored invocation's card: false when it has none to show, an error when that
// could not be read.
func (a *app) hydrateOneMCPApp(r *http.Request, acct accounts.Account, id, server, uri, tool string, toolResult []byte) (botStreamCard, bool, error) {
	c := appCard(id, server, uri, tool)
	switch server {
	case bot.MCPServerIntelligence:
		if uri != mcpReviewAppURI {
			return botStreamCard{}, false, nil
		}
		kind, targetID := bot.ReviewTargetFromResult(toolResult)
		if kind == "" || targetID == "" {
			return botStreamCard{}, false, nil
		}
		if requestTools[kind] != "" {
			result, address, err := a.showRequest(r, acct.ID, kind, targetID)
			if err != nil {
				return botStreamCard{}, false, lookupFailure(err)
			}
			c.StructuredContent, _ = json.Marshal(result)
			c.setReviewAddress(address)
			return c, true, nil
		}
		sc, ok, err := a.hydrateReviewTarget(r, acct.ID, kind, targetID, bot.StripEmbedURLs(toolResult))
		if err != nil || !ok {
			return botStreamCard{}, false, err
		}
		return a.reviewResult(r, acct.ID, c, kind, targetID, sc)

	case bot.MCPServerPDW:
		var result struct {
			RequestID string `json:"request_id"`
		}
		if a.pdwReviewFor(acct) == "" || uri != pdwReviewAppURI || json.Unmarshal(toolResult, &result) != nil || !pdwRequestID.MatchString(result.RequestID) {
			return botStreamCard{}, false, nil
		}
		return pdwCard(id, result.RequestID), true, nil

	case bot.MCPServerOutliner:
		path := bot.OutlinerCardPath(toolResult)
		if a.cfg.OutlinerURL == "" || uri != bot.OutlinerProposalURI || path == "" {
			return botStreamCard{}, false, nil
		}
		c.AppURL = a.cfg.OutlinerURL + path // the Outliner's own page, framed as it is
		return c, true, nil

	default:
		// Never emit a dead 404 iframe for an MCP server this host cannot serve.
		return botStreamCard{}, false, nil
	}
}

// hydrateReviewTarget resolves a ui://intelligence/review target for accountID and mints a fresh
// presigned embedURL (when PUBLIC_URL is configured and the target still awaits a decision).
// A target that is gone, or another account's, returns ok=false so nothing is ever leaked; a read that
// failed returns its error.
func (a *app) hydrateReviewTarget(r *http.Request, accountID int64, targetKind, targetID string, stored []byte) (json.RawMessage, bool, error) {
	switch targetKind {
	case "proposal":
		res, err := a.mcpShowProposal(r, accountID, targetID)
		if err != nil {
			return nil, false, lookupFailure(err)
		}
		b, _ := json.Marshal(res)
		return b, true, nil
	case "signoff":
		var shown struct {
			AskEventID int64  `json:"askEventId"`
			Kind       string `json:"kind"`
		}
		_ = json.Unmarshal(stored, &shown)
		res, err := a.mcpShowSignoff(r, accountID, targetID)
		if err != nil && !isMissingTarget(err) && !errors.Is(err, workflow.ErrNotFound) {
			return nil, false, err
		}
		// A card stays with the question it was shown for: it never turns into a later one's, nor a
		// question's into a sign-off's or the other way round.
		other := err == nil && shown.AskEventID > 0 && res["askEventId"] != shown.AskEventID &&
			(shown.Kind == workflow.SignoffQuestion || res["kind"] == workflow.SignoffQuestion)
		if err != nil || other {
			// If the run moved past its ask, check ownership and return a non-actionable
			// review link without an embedURL so the card still renders cleanly.
			var status string
			qerr := a.cfg.DB.QueryRow(r.Context(), `SELECT status FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`, accountID, targetID).Scan(&status)
			if qerr != nil {
				return nil, false, lookupFailure(qerr)
			}
			// The ask the card was shown for, so it says how that one ended (0: the card reads the
			// run's newest ask).
			b, _ := json.Marshal(map[string]any{
				"id":            targetID,
				"status":        status,
				"needsDecision": false,
				"askEventId":    shown.AskEventID,
				"signoffURL":    requestOrigin(a.cfg, r) + "/workflow-runs/" + targetID,
			})
			return b, true, nil
		}
		b, _ := json.Marshal(res)
		return b, true, nil
	case "schedule":
		res, address, err := a.mcpShowSchedule(r, accountID, targetID)
		if err != nil {
			return nil, false, lookupFailure(err)
		}
		if address != "" {
			res["embedURL"] = address
		}
		b, _ := json.Marshal(res)
		return b, true, nil
	case "agent_token":
		res, err := a.mcpShowAgentToken(r, accountID, targetID)
		if err != nil {
			return nil, false, lookupFailure(err)
		}
		b, _ := json.Marshal(res)
		return b, true, nil
	case "ask":
		// Verify run ownership and pass through the sanitized prefill result with a reviewURL.
		var one int
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT 1 FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`, accountID, targetID).Scan(&one); err != nil {
			return nil, false, lookupFailure(err)
		}
		var m map[string]any
		if json.Unmarshal(stored, &m) != nil || m == nil {
			m = map[string]any{}
		}
		m["target"] = "ask"
		m["runId"] = targetID
		m["reviewURL"] = requestOrigin(a.cfg, r) + "/workflow-runs/" + targetID
		b, _ := json.Marshal(m)
		return b, true, nil
	}
	return nil, false, nil
}

// lookupFailure is err when a read failed, and nil when it found that the target is not there.
func lookupFailure(err error) error {
	if isMissingTarget(err) || errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// reviewResult constructs the entire metadata entry from the account's current request.
// A stored result can identify a request but cannot supply an address or review options.
func (a *app) reviewResult(r *http.Request, account int64, c botStreamCard, kind, id string, raw json.RawMessage) (botStreamCard, bool, error) {
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result == nil {
		return botStreamCard{}, false, nil
	}
	address, _ := result["embedURL"].(string)
	delete(result, "_meta")
	delete(result, "embedURL")
	if embedOrigin(a.cfg) != "" {
		switch kind {
		case "proposal":
			if result["status"] == "pending" {
				group, err := a.wf.BotChangeGroup(r.Context(), account, id)
				if err != nil {
					return botStreamCard{}, false, err
				}
				if len(group) > 1 {
					address = a.groupURL(r, account, id, group)
				}
			} else if result["status"] == "applied" {
				var operation string
				if err := a.cfg.DB.QueryRow(r.Context(), "SELECT operation FROM workflow_proposals WHERE account_id=$1 AND id=$2", account, id).Scan(&operation); lookupFailure(err) != nil {
					return botStreamCard{}, false, err
				} else if err == nil && panelCanUndo(operation) {
					address = a.embedProposalURL(r, account, id)
				}
			}
		case "agent_token":
			if result["status"] == "approved" || result["status"] == "active" {
				address = a.embedAgentTokenURL(r, account, id)
			}
		}
	}
	c.setReviewAddress(address)
	clean, _ := json.Marshal(result)
	c.StructuredContent = bot.StripEmbedURLs(clean)
	return c, true, nil
}

func (c *botStreamCard) setReviewAddress(address string) {
	if address != "" {
		c.Meta = map[string]map[string]string{"intelligence/review": {"embedURL": address}}
	}
}

// groupResults reads decisions made in this browser session during the last
// day. Reopening keeps the revision but ends that member's decision. Keep
// unchecked siblings for matching chat messages and current status for Undo.
func (a *app) groupResults(r *http.Request, v viewer) ([]botGroupResult, error) {
	rows, err := v.pool.Query(r.Context(), `WITH receipts AS MATERIALIZED (
   SELECT e.id,e.account_id,e.client->'bot_group'->'selected' AS selected,
     ARRAY(SELECT m.id FROM jsonb_array_elements_text(e.client->'bot_group'->'members') m(id)
       WHERE NOT (e.client->'bot_group'->'selected' ? m.id)
       OR NOT EXISTS (SELECT 1 FROM audit later
         WHERE later.account_id=e.account_id AND later.object_kind='workflow_proposal' AND later.object_id=m.id
           AND later.action='request.reopened' AND later.id>e.id)) AS members
   FROM audit e
   WHERE e.account_id=$1 AND e.at>now()-interval '1 day' AND e.object_kind='workflow_proposal' AND e.client ? 'bot_group'
     AND e.client->>'session_id'=$2 AND e.client->>'via'='bots_chat'
 )
 SELECT g.id,g.members,p.id::text,p.status
 FROM receipts g CROSS JOIN LATERAL unnest(g.members) m(id)
 JOIN workflow_proposals p ON p.account_id=g.account_id AND p.id=m.id::uuid AND p.revision=(g.selected->>m.id)::int
 WHERE p.operation='bot_update' AND p.status IN ('applied','undone','rejected')
 ORDER BY g.id DESC,lower(p.before_state->>'name'),p.id`, v.acct.ID, v.sessionID)
	if err != nil {
		return nil, err
	}
	var results []botGroupResult
	var current, event int64
	var members []string
	var id, status string
	_, err = pgx.ForEachRow(rows, []any{&event, &members, &id, &status}, func() error {
		if current != event {
			current = event
			results = append(results, botGroupResult{Members: slices.Clone(members)})
		}
		group := &results[len(results)-1]
		c := appCard(id, bot.MCPServerIntelligence, mcpReviewAppURI, "show_proposal")
		c.StructuredContent, _ = json.Marshal(map[string]string{"id": id, "status": status, "approvalURL": a.proposalURL(r, id)})
		group.Cards = append(group.Cards, c)
		return nil
	})
	return results, err
}

// withReviewCards adds addresses only to the stream copy. The previous value used to
// detect a change, and the initial page, contain no addresses.
func (a *app) withReviewCards(r *http.Request, v viewer, next needsYou) (needsYou, error) {
	next.GroupResults = slices.Clone(next.GroupResults)
	for i, group := range next.GroupResults {
		cards := slices.Clone(group.Cards)
		for j, c := range cards {
			// groupResults selects only this account's bot updates.
			var result struct{ Status string }
			if json.Unmarshal(c.StructuredContent, &result) == nil && result.Status == "applied" {
				cards[j].setReviewAddress(a.embedProposalURL(r, v.acct.ID, c.ID))
			}
		}
		next.GroupResults[i].Cards = cards
	}
	next.Items = slices.Clone(next.Items)
	for i := range next.Items {
		n := &next.Items[i]
		var kind string
		var raw map[string]any
		switch n.Kind {
		case "devbox", "standing_input", "run_access":
			kind = n.Kind
			raw = map[string]any{"id": n.ID, "requestKind": n.Kind}
		case "proposal":
			kind = "proposal"
			raw = map[string]any{"id": n.ID, "approvalURL": a.proposalURL(r, n.ID)}
		case "permission":
			kind = "agent_token"
			raw = map[string]any{"id": n.ID, "agentTokenURL": requestOrigin(a.cfg, r) + "/agent-tokens#token-" + n.ID}
		case "run":
			if n.Action != "review" {
				continue
			}
			kind = "signoff"
			raw = map[string]any{"id": n.ID, "signoffURL": requestOrigin(a.cfg, r) + "/workflow-runs/" + n.ID}
		case "schedule":
			kind = "schedule"
			raw = map[string]any{"id": n.ID, "scheduleURL": requestOrigin(a.cfg, r) + "/schedules/" + n.ID}
		default:
			continue
		}
		data, _ := json.Marshal(raw)
		card, ok, err := a.hydrateOneMCPApp(r, v.acct, n.ID, bot.MCPServerIntelligence, mcpReviewAppURI, "show_"+kind, data)
		if err != nil {
			return needsYou{}, err
		}
		if ok && (kind != "signoff" || card.Meta != nil) {
			n.Card = &card
		}
	}
	return next, nil
}
