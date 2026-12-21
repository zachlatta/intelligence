package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

// botStreamCard is one inline card attached to a bot chat message (an MCP App card or a Living
// Page preview card), hydrated on read for the signed-in owner. Presigned embedURLs live only in
// StructuredContent on the wire and are never persisted in Postgres.
type botStreamCard struct {
	ID                string          `json:"id"`
	Kind              string          `json:"kind"` // mcp_app or page
	Title             string          `json:"title"`
	ResourceURI       string          `json:"resourceUri,omitempty"`
	ToolName          string          `json:"toolName,omitempty"`
	AppURL            string          `json:"appUrl,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty" tstype:"Record<string, unknown> | undefined"`
	PagePath          string          `json:"pagePath,omitempty"`
	PageName          string          `json:"pageName,omitempty"`
	Excerpt           string          `json:"excerpt,omitempty"`
	URL               string          `json:"url,omitempty"`
}

// botStreamMessageCards is "cards": updated inline cards for an already-streamed message (for
// example after workspace collection attaches a Living Page card).
type botStreamMessageCards struct {
	MessageID int64           `json:"messageId"`
	Cards     []botStreamCard `json:"cards"`
}

// botTurnCard: POST /api/bot-turns/{id}/cards (bot.TurnCardInput): 201 the attached card.
func (a *app) botTurnCard(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in bot.TurnCardInput
		if !decodeBot(w, r, &in) {
			return
		}
		card, err := a.bots.AttachTurnCard(r.Context(), acct.ID, host, r.PathValue("id"), in)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, card)
	}
}

// botMCPAppCSP builds the strict Content-Security-Policy for GET /api/bots/mcp-app, matching
// mcpUIResourceMeta: no network fetches, no base-uri, no form submission, frame-ancestors 'self',
// and frame-src restricted to Intelligence's own embedOrigin (or 'none' when PUBLIC_URL is unset).
func (a *app) botMCPAppCSP(generic bool) string {
	frameSrc := "'none'"
	if !generic {
		if origin := embedOrigin(a.cfg); origin != "" {
			frameSrc = origin
		}
	}
	imgSrc := "data:"
	sandbox := ""
	if generic {
		imgSrc = "data: https:"
		// Opaque origin even on direct top-level navigation: no allow-same-origin.
		sandbox = "sandbox allow-scripts allow-forms; "
	}
	return sandbox + "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
		"img-src " + imgSrc + "; connect-src 'none'; base-uri 'none'; form-action 'none'; " +
		"frame-src " + frameSrc + "; frame-ancestors 'self'"
}

// botMCPApp is GET /api/bots/mcp-app?uri=... (or ?card=<uuid>): serves the sandboxed HTML for an
// inline MCP App card in bot chat, strictly for the signed-in owner.
func (a *app) botMCPApp(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		uri := strings.TrimSpace(r.URL.Query().Get("uri"))
		cardID := strings.TrimSpace(r.URL.Query().Get("card"))

		switch {
		case uri != "" && cardID != "":
			http.Error(w, "specify either uri or card, not both", http.StatusBadRequest)
			return
		case uri == mcpReviewAppURI:
			w.Header().Set("Content-Security-Policy", a.botMCPAppCSP(false))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mcpReviewAppDoc(a.cfg)))
			return
		case uri != "":
			http.NotFound(w, r)
			return
		case cardID != "":
			if !botIDRe.MatchString(cardID) {
				http.Error(w, "invalid card id", http.StatusBadRequest)
				return
			}
			var kind, resURI string
			var payload []byte
			err := v.pool.QueryRow(r.Context(), `SELECT kind, resource_uri, payload FROM bot_message_cards WHERE id = $1::uuid`, cardID).Scan(&kind, &resURI, &payload)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (kind != bot.CardKindMCPApp || resURI == mcpReviewAppURI)) {
				http.NotFound(w, r)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			var p struct {
				HTML string `json:"html"`
			}
			_ = json.Unmarshal(payload, &p)
			if strings.TrimSpace(p.HTML) == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Security-Policy", a.botMCPAppCSP(true))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(p.HTML))
			return
		default:
			http.Error(w, "uri or card is required", http.StatusBadRequest)
		}
	}
}

// hydrateBotMessageCards reads bot_message_cards for msgIDs through the signed-in owner's
// read-only role and mints fresh short-lived presigned embedURLs on read (never stored in DB).
func (a *app) hydrateBotMessageCards(ctx context.Context, r *http.Request, v viewer, msgIDs []int64) (map[int64][]botStreamCard, error) {
	out := map[int64][]botStreamCard{}
	if len(msgIDs) == 0 {
		return out, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, message_id, kind, title, resource_uri, tool_name, payload
		FROM bot_message_cards
		WHERE message_id = ANY($1::bigint[])
		ORDER BY created_at, id`, msgIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rawRow struct {
		id, kind, title, uri, tool string
		msgID                      int64
		payload                    []byte
	}
	var list []rawRow
	for rows.Next() {
		var row rawRow
		if err := rows.Scan(&row.id, &row.msgID, &row.kind, &row.title, &row.uri, &row.tool, &row.payload); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, row := range list {
		card, ok := a.hydrateOneCard(r, v.acct.ID, row.id, row.kind, row.title, row.uri, row.tool, row.payload)
		if ok {
			out[row.msgID] = append(out[row.msgID], card)
		}
	}
	return out, nil
}

func (a *app) hydrateOneCard(r *http.Request, accountID int64, id, kind, title, uri, tool string, payload []byte) (botStreamCard, bool) {
	c := botStreamCard{
		ID:          id,
		Kind:        kind,
		Title:       title,
		ResourceURI: uri,
		ToolName:    tool,
	}
	switch kind {
	case bot.CardKindPage:
		var p struct {
			Path     string `json:"path"`
			PageName string `json:"pageName"`
			Title    string `json:"title"`
			Excerpt  string `json:"excerpt"`
			URL      string `json:"url"`
		}
		if json.Unmarshal(payload, &p) != nil || p.Path == "" {
			return botStreamCard{}, false
		}
		if c.Title == "" {
			c.Title = p.Title
		}
		c.PagePath = p.Path
		c.PageName = p.PageName
		c.Excerpt = p.Excerpt
		c.URL = p.URL
		return c, true

	case bot.CardKindMCPApp:
		if uri == mcpReviewAppURI {
			var p struct {
				TargetKind string `json:"targetKind"`
				TargetID   string `json:"targetId"`
			}
			if json.Unmarshal(payload, &p) != nil || p.TargetID == "" {
				return botStreamCard{}, false
			}
			sc, ok := a.hydrateReviewTarget(r, accountID, p.TargetKind, p.TargetID)
			if !ok {
				return botStreamCard{}, false
			}
			c.AppURL = "/api/bots/mcp-app?uri=" + url.QueryEscape(mcpReviewAppURI)
			c.StructuredContent = sc
			return c, true
		}
		// Generic MCP App card (e.g. PDW MCP App).
		var p struct {
			ToolResult json.RawMessage `json:"toolResult"`
			HTML       string          `json:"html"`
		}
		_ = json.Unmarshal(payload, &p)
		if strings.TrimSpace(p.HTML) != "" {
			c.AppURL = "/api/bots/mcp-app?card=" + url.QueryEscape(id)
		}
		if len(p.ToolResult) > 0 && json.Valid(p.ToolResult) {
			c.StructuredContent = p.ToolResult
		} else {
			c.StructuredContent = json.RawMessage(`{}`)
		}
		return c, true
	}
	return botStreamCard{}, false
}

// hydrateReviewTarget resolves a ui://intelligence/review target for accountID and mints a fresh
// presigned embedURL (when PUBLIC_URL is configured and the target still awaits a decision).
// Cross-account targets return ok=false so nothing is ever leaked.
func (a *app) hydrateReviewTarget(r *http.Request, accountID int64, targetKind, targetID string) (json.RawMessage, bool) {
	switch targetKind {
	case "proposal":
		res, err := a.mcpShowProposal(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	case "signoff":
		res, err := a.mcpShowSignoff(r, accountID, targetID)
		if err != nil {
			// If the run moved past its sign-off step, check ownership and return a non-actionable
			// review link without an embedURL so the card still renders cleanly.
			var status string
			qerr := a.cfg.DB.QueryRow(r.Context(), `SELECT status FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`, accountID, targetID).Scan(&status)
			if qerr != nil {
				return nil, false
			}
			b, _ := json.Marshal(map[string]any{
				"id":            targetID,
				"status":        status,
				"needsDecision": false,
				"askEventId":    0,
				"signoffURL":    requestOrigin(a.cfg, r) + "/workflow-runs/" + targetID,
			})
			return b, true
		}
		b, _ := json.Marshal(res)
		return b, true
	case "schedule":
		res, err := a.mcpShowSchedule(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	case "agent_token":
		res, err := a.mcpShowAgentToken(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	}
	return nil, false
}
