package bot

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Card kinds and limits for structured inline cards on bot messages.
const (
	CardKindMCPApp      = "mcp_app"
	CardKindPage        = "page"
	MCPReviewAppURI     = "ui://intelligence/review"
	MaxCardsPerMessage  = 6
	maxCardPayloadBytes = 256 << 10
	maxCardTitleRunes   = 200
	maxCardExcerptRunes = 180
)

// MessageCard is one structured card attached to a bot message (or staged on a turn until its
// reply is posted). Presigned embedURLs are never stored in Payload.
type MessageCard struct {
	ID          string          `json:"id"`
	Account     int64           `json:"-"`
	BotID       string          `json:"botId"`
	ThreadID    string          `json:"threadId"`
	MessageID   *int64          `json:"messageId,omitempty"`
	TurnID      string          `json:"turnId,omitempty"`
	Kind        string          `json:"kind"`
	Title       string          `json:"title"`
	ResourceURI string          `json:"resourceUri,omitempty"`
	ToolName    string          `json:"toolName,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"createdAt"`
}

// MCPAppCardInput attaches a generic MCP App card (for example a PDW MCP App tool result).
type MCPAppCardInput struct {
	ResourceURI string          `json:"resourceUri"`
	ToolName    string          `json:"toolName"`
	Title       string          `json:"title,omitempty"`
	ToolResult  json.RawMessage `json:"toolResult,omitempty"`
	HTML        string          `json:"html,omitempty"`
	Server      string          `json:"server,omitempty"`
}

// TurnCardInput is POST /api/bot-turns/{id}/cards: attach one MCP App review card, generic MCP App
// card, or Living Page preview card to the turn's message.
type TurnCardInput struct {
	ProposalID   string           `json:"proposalId,omitempty"`
	SignoffRunID string           `json:"signoffRunId,omitempty"`
	ScheduleID   string           `json:"scheduleId,omitempty"`
	AgentTokenID string           `json:"agentTokenId,omitempty"`
	MCPApp       *MCPAppCardInput `json:"mcpApp,omitempty"`
	PagePath     string           `json:"pagePath,omitempty"`
	Title        string           `json:"title,omitempty"`
}

const cardColumns = `id::text, account_id, bot_id::text, thread_id::text, message_id, coalesce(turn_id::text, ''), kind, title, resource_uri, tool_name, payload, created_at`

func scanCard(row pgx.Row) (MessageCard, error) {
	var c MessageCard
	err := row.Scan(&c.ID, &c.Account, &c.BotID, &c.ThreadID, &c.MessageID, &c.TurnID, &c.Kind, &c.Title, &c.ResourceURI, &c.ToolName, &c.Payload, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

var (
	refPrefixRe  = regexp.MustCompile(`^[0-9a-f-]{1,36}$`)
	pageSlugRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)
	mcpAppURIRe  = regexp.MustCompile(`^ui://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+$`)
	replyLinkRe  = regexp.MustCompile(`(?i)/(workflow-proposals|workflow-runs|schedules)/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})|/agent-tokens(?:#token-|/)([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)
	mdHeadingRe  = regexp.MustCompile(`^\s*#\s+(.+?)\s*#*\s*$`)
	mdSyntaxRe   = regexp.MustCompile("[`*_~\\[\\]]+")
	mdLinkTextRe = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
)

// LivingPageName returns the page slug when path is pages/<name>.md, else "".
func LivingPageName(path string) string {
	rest, ok := strings.CutPrefix(path, "pages/")
	if !ok {
		return ""
	}
	name, ok := strings.CutSuffix(rest, ".md")
	if !ok || !pageSlugRe.MatchString(name) {
		return ""
	}
	return name
}

func normalizePagePath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", bad("page path is required")
	}
	if !strings.Contains(raw, "/") {
		if !strings.HasSuffix(raw, ".md") {
			raw += ".md"
		}
		raw = "pages/" + raw
	}
	clean, err := CleanPath(raw)
	if err != nil {
		return "", err
	}
	if LivingPageName(clean) == "" {
		return "", bad("page must be under pages/<name>.md")
	}
	return clean, nil
}

// PageCardTitleAndExcerpt extracts a short display title (first # Heading or humanized page name)
// and a plain-text excerpt from a Living Page's Markdown content.
func PageCardTitleAndExcerpt(pageName, content string) (title, excerpt string) {
	var bodyLines []string
	inCode := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") {
			inCode = !inCode
			continue
		}
		if inCode || line == "" {
			continue
		}
		if title == "" {
			if m := mdHeadingRe.FindStringSubmatch(line); m != nil {
				title = clipRunes(cleanMarkdownLine(m[1]), maxCardTitleRunes)
				continue
			}
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		cleaned := cleanMarkdownLine(line)
		if cleaned != "" {
			bodyLines = append(bodyLines, cleaned)
			if utf8.RuneCountInString(strings.Join(bodyLines, " ")) >= maxCardExcerptRunes {
				break
			}
		}
	}
	if title == "" {
		title = strings.ReplaceAll(strings.ReplaceAll(pageName, "-", " "), "_", " ")
		title = clipRunes(strings.TrimSpace(title), maxCardTitleRunes)
	}
	excerpt = clipRunes(strings.Join(bodyLines, " "), maxCardExcerptRunes)
	return title, excerpt
}

func cleanMarkdownLine(s string) string {
	s = strings.TrimLeft(s, ">-*+ ")
	s = mdLinkTextRe.ReplaceAllString(s, "$1")
	s = mdSyntaxRe.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}

func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

// StripEmbedURLs removes any embedURL/embedUrl/embed_url fields recursively from JSON so
// presigned tokens are never persisted in Postgres.
func StripEmbedURLs(raw json.RawMessage) json.RawMessage {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return json.RawMessage(`{}`)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return json.RawMessage(`{}`)
	}
	cleaned := stripEmbedValue(v)
	b, err := json.Marshal(cleaned)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

func stripEmbedValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			lk := strings.ToLower(k)
			if lk == "embedurl" || lk == "embed_url" {
				continue
			}
			out[k] = stripEmbedValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = stripEmbedValue(val)
		}
		return out
	default:
		return v
	}
}

func pageCardPayload(botSlug, path, content string) (title string, payload json.RawMessage) {
	pageName := LivingPageName(path)
	title, excerpt := PageCardTitleAndExcerpt(pageName, content)
	b, _ := json.Marshal(map[string]any{
		"path":     path,
		"pageName": pageName,
		"title":    title,
		"excerpt":  excerpt,
		"url":      "/bots/" + botSlug + "/pages/" + pageName,
	})
	return title, b
}

// AttachTurnCard explicitly attaches a structured card (Intelligence review target, generic MCP
// App, or Living Page) to the turn host is running. If the turn has already posted a bot reply,
// the card attaches to that message; otherwise it is staged on the turn and bound when the reply
// is posted.
func (s *Store) AttachTurnCard(ctx context.Context, account int64, host, turnID string, in TurnCardInput) (MessageCard, error) {
	count := 0
	for _, set := range []bool{
		strings.TrimSpace(in.ProposalID) != "",
		strings.TrimSpace(in.SignoffRunID) != "",
		strings.TrimSpace(in.ScheduleID) != "",
		strings.TrimSpace(in.AgentTokenID) != "",
		in.MCPApp != nil,
		strings.TrimSpace(in.PagePath) != "",
	} {
		if set {
			count++
		}
	}
	if count != 1 {
		return MessageCard{}, bad("specify exactly one of proposalId, signoffRunId, scheduleId, agentTokenId, mcpApp or pagePath")
	}

	var out MessageCard
	_, err := s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		msgID, err := latestTurnBotMessageID(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		var spec cardInsertSpec
		switch {
		case strings.TrimSpace(in.ProposalID) != "":
			id, title, err := resolveAccountProposal(ctx, tx, account, in.ProposalID)
			if err != nil {
				return err
			}
			spec = reviewCardSpec("proposal", id, "show_proposal", firstNonEmpty(in.Title, title, "Workflow proposal"))
		case strings.TrimSpace(in.SignoffRunID) != "":
			id, title, err := resolveAccountRun(ctx, tx, account, in.SignoffRunID)
			if err != nil {
				return err
			}
			spec = reviewCardSpec("signoff", id, "show_signoff", firstNonEmpty(in.Title, title, "Run sign-off"))
		case strings.TrimSpace(in.ScheduleID) != "":
			id, title, err := resolveAccountSchedule(ctx, tx, account, in.ScheduleID)
			if err != nil {
				return err
			}
			spec = reviewCardSpec("schedule", id, "show_schedule", firstNonEmpty(in.Title, title, "Workflow schedule"))
		case strings.TrimSpace(in.AgentTokenID) != "":
			id, title, err := resolveAccountAgentToken(ctx, tx, account, in.AgentTokenID)
			if err != nil {
				return err
			}
			spec = reviewCardSpec("agent_token", id, "show_agent_token", firstNonEmpty(in.Title, title, "Agent token request"))
		case strings.TrimSpace(in.PagePath) != "":
			p, err := normalizePagePath(in.PagePath)
			if err != nil {
				return err
			}
			var content, slug string
			if err := tx.QueryRow(ctx, `SELECT f.content, b.slug FROM bot_files f JOIN bots b ON b.id = f.bot_id
				WHERE f.bot_id = $1 AND f.path = $2`, t.BotID, p).Scan(&content, &slug); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return err
			}
			title, payload := pageCardPayload(slug, p, content)
			if t := strings.TrimSpace(in.Title); t != "" {
				title = clipRunes(t, maxCardTitleRunes)
			}
			spec = cardInsertSpec{Kind: CardKindPage, Title: title, Payload: payload, DedupKey: "page:" + p}
		case in.MCPApp != nil:
			s, err := genericMCPAppSpec(*in.MCPApp, in.Title)
			if err != nil {
				return err
			}
			spec = s
		}
		card, err := insertCardTx(ctx, tx, account, *t, msgID, spec, now)
		if err != nil {
			return err
		}
		out = card
		return nil
	})
	return out, err
}

type cardInsertSpec struct {
	Kind        string
	Title       string
	ResourceURI string
	ToolName    string
	Payload     json.RawMessage
	DedupKey    string
}

func reviewCardSpec(targetKind, targetID, toolName, title string) cardInsertSpec {
	payload, _ := json.Marshal(map[string]any{
		"targetKind": targetKind,
		"targetId":   targetID,
	})
	return cardInsertSpec{
		Kind:        CardKindMCPApp,
		Title:       clipRunes(strings.TrimSpace(title), maxCardTitleRunes),
		ResourceURI: MCPReviewAppURI,
		ToolName:    toolName,
		Payload:     payload,
		DedupKey:    "review:" + targetKind + ":" + targetID,
	}
}

func genericMCPAppSpec(in MCPAppCardInput, fallbackTitle string) (cardInsertSpec, error) {
	uri := strings.TrimSpace(in.ResourceURI)
	if uri == "" || len(uri) > 500 || !mcpAppURIRe.MatchString(uri) {
		return cardInsertSpec{}, bad("mcpApp.resourceUri must be a valid ui:// URI")
	}
	if uri == MCPReviewAppURI {
		return cardInsertSpec{}, bad("use proposalId, signoffRunId, scheduleId or agentTokenId for %s cards", MCPReviewAppURI)
	}
	toolName := strings.TrimSpace(in.ToolName)
	if len(toolName) > 200 {
		return cardInsertSpec{}, bad("mcpApp.toolName is too long")
	}
	title := clipRunes(firstNonEmpty(in.Title, fallbackTitle, toolName, uri), maxCardTitleRunes)
	payloadMap := map[string]any{}
	if len(strings.TrimSpace(string(in.ToolResult))) > 0 {
		if !json.Valid(in.ToolResult) {
			return cardInsertSpec{}, bad("mcpApp.toolResult must be valid JSON")
		}
		payloadMap["toolResult"] = json.RawMessage(StripEmbedURLs(in.ToolResult))
	}
	if strings.TrimSpace(in.HTML) != "" {
		if !utf8Valid(in.HTML) {
			return cardInsertSpec{}, bad("mcpApp.html must be valid UTF-8")
		}
		payloadMap["html"] = in.HTML
	}
	if s := strings.TrimSpace(in.Server); s != "" {
		if len(s) > 100 {
			return cardInsertSpec{}, bad("mcpApp.server is too long")
		}
		payloadMap["server"] = s
	}
	b, err := json.Marshal(payloadMap)
	if err != nil {
		return cardInsertSpec{}, err
	}
	if len(b) > maxCardPayloadBytes {
		return cardInsertSpec{}, bad("card payload exceeds %d bytes", maxCardPayloadBytes)
	}
	return cardInsertSpec{
		Kind:        CardKindMCPApp,
		Title:       title,
		ResourceURI: uri,
		ToolName:    toolName,
		Payload:     b,
	}, nil
}

func latestTurnBotMessageID(ctx context.Context, tx pgx.Tx, turnID string) (*int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id DESC LIMIT 1`, turnID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func cardDedupKey(kind string, payload json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil {
		return ""
	}
	if kind == CardKindPage {
		if p, ok := m["path"].(string); ok && p != "" {
			return "page:" + p
		}
	}
	if kind == CardKindMCPApp {
		tk, _ := m["targetKind"].(string)
		tid, _ := m["targetId"].(string)
		if tk != "" && tid != "" {
			return "review:" + tk + ":" + tid
		}
	}
	return ""
}

// insertCardTx inserts a card (or updates an existing matching card for the same message/turn),
// capping at MaxCardsPerMessage.
func insertCardTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, msgID *int64, spec cardInsertSpec, now time.Time) (MessageCard, error) {
	spec.Payload = StripEmbedURLs(spec.Payload)
	var existing []MessageCard
	var rows pgx.Rows
	var err error
	if msgID != nil {
		rows, err = tx.Query(ctx, `SELECT `+cardColumns+` FROM bot_message_cards WHERE message_id = $1 ORDER BY created_at, id`, *msgID)
	} else {
		rows, err = tx.Query(ctx, `SELECT `+cardColumns+` FROM bot_message_cards WHERE turn_id = $1 AND message_id IS NULL ORDER BY created_at, id`, t.ID)
	}
	if err != nil {
		return MessageCard{}, err
	}
	existing, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (MessageCard, error) { return scanCard(r) })
	if err != nil {
		return MessageCard{}, err
	}
	if spec.DedupKey != "" {
		for _, c := range existing {
			if cardDedupKey(c.Kind, c.Payload) == spec.DedupKey {
				if spec.Kind == CardKindPage {
					return scanCard(tx.QueryRow(ctx, `UPDATE bot_message_cards SET title = $2, payload = $3 WHERE id = $1 RETURNING `+cardColumns,
						c.ID, spec.Title, spec.Payload))
				}
				return c, nil
			}
		}
	}
	if len(existing) >= MaxCardsPerMessage {
		return MessageCard{}, bad("a message can have at most %d cards", MaxCardsPerMessage)
	}
	return scanCard(tx.QueryRow(ctx, `INSERT INTO bot_message_cards (account_id, bot_id, thread_id, message_id, turn_id, kind, title, resource_uri, tool_name, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING `+cardColumns,
		account, t.BotID, t.ThreadID, msgID, t.ID, spec.Kind, spec.Title, spec.ResourceURI, spec.ToolName, spec.Payload, now))
}

// bindAndAutoAttachReplyCardsTx binds any staged cards from turn t to msgID, then scans body for
// pending Intelligence proposals, waiting sign-offs, pending schedules, and pending agent tokens
// belonging to the SAME account, attaching up to MaxCardsPerMessage total cards.
func bindAndAutoAttachReplyCardsTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, msgID int64, body string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_message_cards SET message_id = $1 WHERE turn_id = $2 AND message_id IS NULL`, msgID, t.ID); err != nil {
		return err
	}
	type candidate struct{ kind, id string }
	var cands []candidate
	seen := map[candidate]bool{}
	for _, m := range replyLinkRe.FindAllStringSubmatch(body, -1) {
		var c candidate
		if m[3] != "" {
			c = candidate{kind: "agent_token", id: strings.ToLower(m[3])}
		} else {
			id := strings.ToLower(m[2])
			switch strings.ToLower(m[1]) {
			case "workflow-proposals":
				c = candidate{kind: "proposal", id: id}
			case "workflow-runs":
				c = candidate{kind: "signoff", id: id}
			case "schedules":
				c = candidate{kind: "schedule", id: id}
			}
		}
		if c.kind != "" && !seen[c] {
			seen[c] = true
			cands = append(cands, c)
		}
	}
	for _, c := range cands {
		spec, ok, err := resolvePendingAutoTarget(ctx, tx, account, c.kind, c.id)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		_, err = insertCardTx(ctx, tx, account, t, &msgID, spec, now)
		if err != nil {
			if Status(err) == 400 {
				break // cap reached
			}
			return err
		}
	}
	return nil
}

// attachPageCardTx attaches (or updates) a Living Page preview card for path when path is
// pages/<name>.md. It silently stops if the message already has MaxCardsPerMessage cards.
func attachPageCardTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, msgID *int64, path, content string, now time.Time) (bool, error) {
	if LivingPageName(path) == "" {
		return false, nil
	}
	var slug string
	if err := tx.QueryRow(ctx, `SELECT slug FROM bots WHERE id = $1`, t.BotID).Scan(&slug); err != nil {
		return false, err
	}
	title, payload := pageCardPayload(slug, path, content)
	spec := cardInsertSpec{Kind: CardKindPage, Title: title, Payload: payload, DedupKey: "page:" + path}
	_, err := insertCardTx(ctx, tx, account, t, msgID, spec, now)
	if err != nil {
		if Status(err) == 400 {
			return false, nil // cap reached
		}
		return false, err
	}
	return true, nil
}

// resolvePendingAutoTarget checks whether id belongs to account AND is currently pending/waiting
// for a human decision. Cross-account IDs return ok=false without error.
func resolvePendingAutoTarget(ctx context.Context, tx pgx.Tx, account int64, kind, id string) (cardInsertSpec, bool, error) {
	switch kind {
	case "proposal":
		var summary string
		err := tx.QueryRow(ctx, `SELECT summary FROM workflow_proposal_status
			WHERE account_id = $1 AND id = $2::uuid AND effective_status = 'pending'`, account, id).Scan(&summary)
		if errors.Is(err, pgx.ErrNoRows) {
			return cardInsertSpec{}, false, nil
		}
		if err != nil {
			return cardInsertSpec{}, false, err
		}
		return reviewCardSpec("proposal", id, "show_proposal", firstNonEmpty(summary, "Workflow proposal")), true, nil
	case "signoff":
		var title string
		err := tx.QueryRow(ctx, `SELECT coalesce(nullif(r.task_summary, ''), r.title)
			FROM workflow_runs r
			LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
			WHERE r.account_id = $1 AND r.id = $2::uuid
			  AND (r.status = 'parked_signoff' OR (r.status = 'waiting' AND v.definition->'steps'->r.step->>'kind' = 'signoff'))`, account, id).Scan(&title)
		if errors.Is(err, pgx.ErrNoRows) {
			return cardInsertSpec{}, false, nil
		}
		if err != nil {
			return cardInsertSpec{}, false, err
		}
		return reviewCardSpec("signoff", id, "show_signoff", firstNonEmpty(title, "Run sign-off")), true, nil
	case "schedule":
		var name string
		err := tx.QueryRow(ctx, `SELECT name FROM workflow_schedules
			WHERE account_id = $1 AND id = $2::uuid AND (status = 'pending_approval' OR (status = 'paused' AND approved_at IS NULL))`, account, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return cardInsertSpec{}, false, nil
		}
		if err != nil {
			return cardInsertSpec{}, false, err
		}
		return reviewCardSpec("schedule", id, "show_schedule", firstNonEmpty(name, "Workflow schedule")), true, nil
	case "agent_token":
		var reason string
		err := tx.QueryRow(ctx, `SELECT reason FROM agent_approval_token_status
			WHERE account_id = $1 AND id = $2::uuid AND effective_status = 'pending'`, account, id).Scan(&reason)
		if errors.Is(err, pgx.ErrNoRows) {
			return cardInsertSpec{}, false, nil
		}
		if err != nil {
			return cardInsertSpec{}, false, err
		}
		return reviewCardSpec("agent_token", id, "show_agent_token", firstNonEmpty(reason, "Agent token request")), true, nil
	}
	return cardInsertSpec{}, false, nil
}

func resolveAccountTarget(ctx context.Context, tx pgx.Tx, query, label string, account int64, rawRef string) (string, string, error) {
	ref := strings.ToLower(strings.TrimSpace(rawRef))
	if !refPrefixRe.MatchString(ref) {
		return "", "", bad("%s id must be a UUID or prefix", label)
	}
	rows, err := tx.Query(ctx, query, account, ref)
	if err != nil {
		return "", "", err
	}
	type match struct{ id, title string }
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (match, error) {
		var m match
		return m, r.Scan(&m.id, &m.title)
	})
	if err != nil {
		return "", "", err
	}
	switch {
	case len(found) == 0:
		return "", "", ErrNotFound
	case len(found) > 1 && found[0].id != ref:
		return "", "", bad("%s id %q matches more than one item; use a longer prefix", label, ref)
	}
	return found[0].id, found[0].title, nil
}

func resolveAccountProposal(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, string, error) {
	return resolveAccountTarget(ctx, tx, `SELECT id::text, summary FROM workflow_proposal_status
		WHERE account_id = $1 AND id::text LIKE $2 || '%' ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, "proposal", account, ref)
}

func resolveAccountRun(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, string, error) {
	return resolveAccountTarget(ctx, tx, `SELECT id::text, coalesce(nullif(task_summary, ''), title) FROM workflow_runs
		WHERE account_id = $1 AND id::text LIKE $2 || '%' ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, "run", account, ref)
}

func resolveAccountSchedule(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, string, error) {
	return resolveAccountTarget(ctx, tx, `SELECT id::text, name FROM workflow_schedules
		WHERE account_id = $1 AND id::text LIKE $2 || '%' ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, "schedule", account, ref)
}

func resolveAccountAgentToken(ctx context.Context, tx pgx.Tx, account int64, ref string) (string, string, error) {
	return resolveAccountTarget(ctx, tx, `SELECT id::text, reason FROM agent_approval_token_status
		WHERE account_id = $1 AND id::text LIKE $2 || '%' ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, "agent token", account, ref)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
