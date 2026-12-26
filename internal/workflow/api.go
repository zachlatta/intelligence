package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/caller"
)

// AgentHeader names the calling Paseo agent (PASEO_AGENT_ID) on host-key CLI requests, and whoever uses
// or asks for an agent approval token (caller.FromEnv).
const AgentHeader = caller.Header

// HostKeyHeader and BotTurnHeader go with a message an agent sends a bot with its approval token
// (`intelligence bot message` in a bot's turn): this host's key and the turn, which show where it comes from.
const (
	HostKeyHeader = "X-Intelligence-Host-Key"
	BotTurnHeader = "X-Intelligence-Bot-Turn"
	// BotTurnKeyHeader proves that a request is from the turn BotTurnHeader (or the route) names: the key the
	// server gave the turn's host with its start, which the host keeps in that bot's folder (README, Bots: Turn keys).
	BotTurnKeyHeader = "X-Intelligence-Bot-Turn-Key"
)

// APIActor identifies the scoped workflow API key performing an action.
type APIActor struct {
	KeyID   string
	KeyName string
}

type apiActorKey struct{}

// WithAPIActor attaches an authenticated workflow API key to ctx so engine
// events, messages and run attributions record the acting key.
func WithAPIActor(ctx context.Context, actor APIActor) context.Context {
	if actor.KeyID == "" {
		return ctx
	}
	return context.WithValue(ctx, apiActorKey{}, actor)
}

func apiActorFrom(ctx context.Context) APIActor {
	actor, _ := ctx.Value(apiActorKey{}).(APIActor)
	return actor
}

// MCPActor identifies the MCP token sending mid-run guidance with the workflow_input tool.
type MCPActor struct {
	TokenID string
}

type mcpActorKey struct{}

// MaxMCPInputsPerRun is how many inputs MCP clients may send one run in MCPInputWindow, all
// tokens together, so a looping client cannot flood an orchestrator. Human input is not counted.
const MaxMCPInputsPerRun = 5

// MCPInputWindow is the trailing window MaxMCPInputsPerRun counts over.
const MCPInputWindow = time.Hour

// WithMCPActor attaches an MCP token to ctx so workflow_run_events record mcp_token_id and the
// orchestrator reads the input as an MCP client's, not the human's.
func WithMCPActor(ctx context.Context, actor MCPActor) context.Context {
	if actor.TokenID == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpActorKey{}, actor)
}

func mcpActorFrom(ctx context.Context) MCPActor {
	actor, _ := ctx.Value(mcpActorKey{}).(MCPActor)
	return actor
}

// HostActor identifies an agent on an enrolled host that sends a run input with the host's key
// (`intelligence workflow input`).
type HostActor struct {
	Host    string
	AgentID string // PASEO_AGENT_ID, when the CLI had one
}

type hostActorKey struct{}

// MaxHostInputsPerRun is how many inputs agents may send one run with host keys in
// HostInputWindow, all hosts together, so a looping agent cannot flood an orchestrator. Human
// input is not counted.
const MaxHostInputsPerRun = 10

// HostInputWindow is the trailing window MaxHostInputsPerRun counts over.
const HostInputWindow = time.Hour

// WithHostActor attaches a host's agent to ctx so workflow_run_events record actor_host and
// actor_agent_id, and the orchestrator reads the input as that agent's, not the human's.
func WithHostActor(ctx context.Context, actor HostActor) context.Context {
	if actor.Host == "" {
		return ctx
	}
	actor.AgentID = strings.TrimSpace(actor.AgentID)
	return context.WithValue(ctx, hostActorKey{}, actor)
}

func hostActorFrom(ctx context.Context) HostActor {
	actor, _ := ctx.Value(hostActorKey{}).(HostActor)
	return actor
}

// agentTokenActor is an agent acting on a run with an agent approval token the human granted
// (agent_tokens.go): workflow_run_events record agent_token_id and actor_agent_id, and the
// orchestrator reads what it sent as that agent's, on Zach's behalf, never as Zach's own.
type agentTokenActor struct {
	TokenID string
	AgentID string // PASEO_AGENT_ID of the agent using the token, when it sent one
	Deny    bool   // the reply denies what the run asked for
}

type agentTokenActorKey struct{}

func withAgentTokenActor(ctx context.Context, actor agentTokenActor) context.Context {
	if actor.TokenID == "" {
		return ctx
	}
	actor.AgentID = strings.TrimSpace(actor.AgentID)
	return context.WithValue(ctx, agentTokenActorKey{}, actor)
}

func agentTokenActorFrom(ctx context.Context) agentTokenActor {
	actor, _ := ctx.Value(agentTokenActorKey{}).(agentTokenActor)
	return actor
}

// actorAgentID is the agent an event came from: a host-key agent's, or an agent token user's.
func actorAgentID(ctx context.Context) string {
	if h := hostActorFrom(ctx); h.Host != "" {
		return h.AgentID
	}
	return agentTokenActorFrom(ctx).AgentID
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type callerAgentKey struct{}

// WithCallerAgentID attaches the caller's PASEO_AGENT_ID to ctx, so a gate review records
// which agent reviewed.
func WithCallerAgentID(ctx context.Context, agentID string) context.Context {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, callerAgentKey{}, agentID)
}

func callerAgentIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(callerAgentKey{}).(string)
	return id
}

func nullUUID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// APIAttachment is an inline file attached to an API-triggered run, reply or input.
type APIAttachment struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// APIRunRequest is what an API-key caller sends to trigger a workflow run.
type APIRunRequest struct {
	Title          string          `json:"title,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	Input          string          `json:"input"`
	Attachments    []APIAttachment `json:"attachments,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
	// WithoutEnvironment starts a V2 run without its repository's environment (WithoutEnvironment).
	WithoutEnvironment bool `json:"withoutEnvironment,omitempty"`
}

// MaxTaskSummaryLen is the maximum length (in Unicode runes) of workflow_runs.task_summary.
const MaxTaskSummaryLen = 280

type explicitTitleKey struct{}
type initialSummaryKey struct{}

func withExplicitTitle(ctx context.Context, title string) context.Context {
	if title == "" {
		return ctx
	}
	return context.WithValue(ctx, explicitTitleKey{}, title)
}

func explicitTitleFrom(ctx context.Context) string {
	t, _ := ctx.Value(explicitTitleKey{}).(string)
	return t
}

// WithInitialSummary attaches an initial task_summary to ctx for newly created runs.
func WithInitialSummary(ctx context.Context, summary string) context.Context {
	if summary == "" {
		return ctx
	}
	return context.WithValue(ctx, initialSummaryKey{}, summary)
}

func initialSummaryFrom(ctx context.Context) string {
	s, _ := ctx.Value(initialSummaryKey{}).(string)
	return s
}

func hasDisallowedSummaryRune(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r)
	})
}

// CleanOptionalRunSummary validates an optional caller-supplied run summary (0 or 1–280 runes, single line).
func CleanOptionalRunSummary(raw string) (string, error) {
	summary := strings.TrimSpace(raw)
	if summary == "" {
		return "", nil
	}
	if utf8.RuneCountInString(summary) > MaxTaskSummaryLen || hasDisallowedSummaryRune(raw) {
		return "", bad("summary must be one line of 1–%d characters", MaxTaskSummaryLen)
	}
	return summary, nil
}

// normalizeProposalSummary collapses a multi-line proposal summary into a single clean line
// fitting within MaxTaskSummaryLen runes for workflow_runs.task_summary.
func normalizeProposalSummary(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := true
	for _, r := range raw {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) <= MaxTaskSummaryLen {
		return s
	}
	runes := []rune(s)
	return strings.TrimRightFunc(string(runes[:MaxTaskSummaryLen-1]), unicode.IsSpace) + "…"
}

func cleanAPITitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", nil
	}
	if utf8.RuneCountInString(title) > 80 || strings.ContainsFunc(raw, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r)
	}) {
		return "", bad("title must be one line of 1–80 characters")
	}
	return title, nil
}

// APIRunResult distinguishes a newly started run from an idempotent replay (Replayed=true).
type APIRunResult struct {
	RunID    string
	Replayed bool
}

// MaxAPITextBytes caps text fields (input, reply/input text) at 1 MiB so no
// queued host command can exceed hostclient.MaxFrame.
const MaxAPITextBytes = 1 << 20

// CleanIdempotencyKey trims key and refuses one over 255 bytes or with anything but printable ASCII; "" stays "".
func CleanIdempotencyKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", nil
	}
	if len(key) > 255 {
		return "", bad("idempotency key must be at most 255 characters")
	}
	if strings.IndexFunc(key, func(r rune) bool { return unicode.IsControl(r) || r > 127 }) >= 0 {
		return "", bad("idempotency key must contain printable ASCII characters only")
	}
	return key, nil
}

func apiRequestHash(title, summary, input string, atts []APIAttachment) string {
	h := sha256.New()
	_, _ = h.Write([]byte(input))
	_, _ = h.Write([]byte{0})
	for _, a := range atts {
		_, _ = h.Write([]byte(strings.TrimSpace(a.Name)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(a.Data)
		_, _ = h.Write([]byte{0})
	}
	if title != "" {
		_, _ = h.Write([]byte("title"))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(title))
		_, _ = h.Write([]byte{0})
	}
	if summary != "" {
		_, _ = h.Write([]byte("summary"))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(summary))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AppendAttachments validates and stores inline attachments in tx, appending [attachment:<id>]
// references to text in the same format the web UI uses.
func AppendAttachments(ctx context.Context, tx pgx.Tx, account int64, text string, atts []APIAttachment) (string, error) {
	if len(atts) == 0 {
		return text, nil
	}
	if len(atts) > attachment.MaxCount {
		return "", bad("attach at most %d files, %d MiB total", attachment.MaxCount, attachment.MaxTotal>>20)
	}
	refs := make([]string, 0, len(atts))
	total := 0
	for _, a := range atts {
		name := strings.TrimSpace(a.Name)
		if name == "" || len(name) > 255 {
			return "", bad("attachment name must be 1–255 bytes")
		}
		total += len(a.Data)
		if total > attachment.MaxTotal {
			return "", bad("attach at most %d files, %d MiB total", attachment.MaxCount, attachment.MaxTotal>>20)
		}
		media, err := attachment.ValidateFile(name, a.Data)
		if err != nil {
			return "", bad("%s", err)
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO attachments(account_id,name,media_type,data) VALUES($1,$2,$3,$4) RETURNING id::text`,
			account, name, media, a.Data).Scan(&id); err != nil {
			return "", err
		}
		refs = append(refs, "[attachment:"+id+"]")
	}
	trimmed := strings.TrimRight(text, "\n")
	if trimmed == "" {
		return strings.Join(refs, "\n"), nil
	}
	return trimmed + "\n\n" + strings.Join(refs, "\n"), nil
}

// StartAPIRun triggers a run of workflowID using an authenticated API key. It enforces
// that the workflow's apiTrigger setting is enabled, stores optional attachments in the
// same transaction, records api_key_id, and supports idempotent retries via idempotencyKey.
func (e *Engine) StartAPIRun(ctx context.Context, account int64, workflowID, keyID string, req APIRunRequest) (APIRunResult, error) {
	if req.WithoutEnvironment {
		ctx = WithoutEnvironment(ctx)
	}
	title, err := cleanAPITitle(req.Title)
	if err != nil {
		return APIRunResult{}, err
	}
	summary, err := CleanOptionalRunSummary(req.Summary)
	if err != nil {
		return APIRunResult{}, err
	}
	idemKey, err := CleanIdempotencyKey(req.IdempotencyKey)
	if err != nil {
		return APIRunResult{}, err
	}
	if len(req.Input) > MaxAPITextBytes {
		return APIRunResult{}, bad("input exceeds 1 MiB limit")
	}
	if strings.ContainsRune(req.Input, 0) {
		return APIRunResult{}, bad("input cannot contain a NUL character")
	}
	if strings.TrimSpace(req.Input) == "" {
		return APIRunResult{}, bad("a run needs input: what should be done")
	}
	if !uuidRe.MatchString(workflowID) {
		return APIRunResult{}, ErrNotFound
	}
	var apiEnabledPre bool
	if err := e.p.QueryRow(ctx, `SELECT coalesce((v.definition->>'apiTrigger')::boolean, false)
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1 AND w.account_id = $2 AND w.deleted_at IS NULL`,
		workflowID, account).Scan(&apiEnabledPre); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return APIRunResult{}, ErrNotFound
		}
		return APIRunResult{}, err
	}
	if !apiEnabledPre {
		return APIRunResult{}, conflict("API trigger is disabled for this workflow")
	}
	reqHash := ""
	if idemKey != "" {
		reqHash = apiRequestHash(title, summary, req.Input, req.Attachments)
		if req.WithoutEnvironment {
			reqHash += " without_environment"
		}
		var existingID, existingHash string
		if qerr := e.p.QueryRow(ctx, `SELECT id::text, idempotency_hash FROM workflow_runs
			WHERE workflow_id = $1 AND idempotency_key = $2`, workflowID, idemKey).Scan(&existingID, &existingHash); qerr == nil {
			if existingHash != reqHash {
				return APIRunResult{}, conflict("idempotency key already used with different request parameters")
			}
			return APIRunResult{RunID: existingID, Replayed: true}, nil
		}
	}
	ctx, err = e.prepareVerifiedTree(ctx, account, workflowID, req.Input, "")
	if err != nil {
		return APIRunResult{}, err
	}
	ctx = e.checkSetupRepository(ctx, account, workflowID, req.Input, "")
	ctx, flushPushes := e.CollectPushes(ctx)
	var out APIRunResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		_, d, deleted, err := lockForStart(ctx, tx, account, workflowID)
		if err != nil {
			return err
		}
		if deleted {
			return ErrNotFound
		}
		if !d.APITrigger {
			return conflict("API trigger is disabled for this workflow")
		}
		if idemKey != "" {
			var existingID, existingHash string
			err := tx.QueryRow(ctx, `SELECT id::text, idempotency_hash FROM workflow_runs
				WHERE workflow_id = $1 AND idempotency_key = $2`, workflowID, idemKey).Scan(&existingID, &existingHash)
			if err == nil {
				if existingHash != reqHash {
					return conflict("idempotency key already used with different request parameters")
				}
				out = APIRunResult{RunID: existingID, Replayed: true}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		fullInput, err := AppendAttachments(ctx, tx, account, req.Input, req.Attachments)
		if err != nil {
			return err
		}
		runID, err := e.StartRunTx(WithInitialSummary(withExplicitTitle(ctx, title), summary), tx, account, workflowID, fullInput, time.Time{})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET api_key_id = $2, idempotency_key = $3, idempotency_hash = $4 WHERE id = $1`,
			runID, keyID, idemKey, reqHash); err != nil {
			return err
		}
		out = APIRunResult{RunID: runID, Replayed: false}
		return nil
	})
	if err != nil {
		var pg *pgconn.PgError
		if idemKey != "" && errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "workflow_runs_api_idempotency" {
			var existingID, existingHash string
			qerr := e.p.QueryRow(ctx, `SELECT id::text, idempotency_hash FROM workflow_runs
				WHERE workflow_id = $1 AND idempotency_key = $2`, workflowID, idemKey).Scan(&existingID, &existingHash)
			if qerr != nil {
				return APIRunResult{}, qerr
			}
			if existingHash != reqHash {
				return APIRunResult{}, conflict("idempotency key already used with different request parameters")
			}
			return APIRunResult{RunID: existingID, Replayed: true}, nil
		}
		return APIRunResult{}, err
	}
	if !out.Replayed {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return out, nil
}

// ReplyWithAttachments stores optional inline attachments and sends a reply in one transaction,
// so a refused reply (e.g. 409) leaves no orphaned attachments.
func (e *Engine) ReplyWithAttachments(ctx context.Context, account int64, runID, text string, atts []APIAttachment) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	if len(text) > MaxAPITextBytes {
		return bad("text exceeds 1 MiB limit")
	}
	if strings.ContainsRune(text, 0) {
		return bad("a reply cannot contain a NUL character")
	}
	if strings.TrimSpace(text) == "" {
		return bad("a reply needs text")
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		fullText, err := AppendAttachments(ctx, tx, account, text, atts)
		if err != nil {
			return err
		}
		return e.ReplyTx(ctx, tx, account, runID, fullText)
	})
}

// AddInputWithAttachments stores optional inline attachments and sends follow-up input in one
// transaction, so a refused request (e.g. 409) leaves no orphaned attachments.
// storedAsSecret is AddInput's.
func (e *Engine) AddInputWithAttachments(ctx context.Context, account int64, runID, text string, atts []APIAttachment) (storedAsSecret bool, _ error) {
	if !uuidRe.MatchString(runID) {
		return false, ErrNotFound
	}
	if len(text) > MaxAPITextBytes {
		return false, bad("text exceeds 1 MiB limit")
	}
	if strings.ContainsRune(text, 0) {
		return false, bad("additional input cannot contain a NUL character")
	}
	if strings.TrimSpace(text) == "" {
		return false, bad("additional input needs text")
	}
	err := e.forAccount(ctx, account, runID, func(tx pgx.Tx, r run) error {
		fullText, err := AppendAttachments(ctx, tx, account, text, atts)
		if err != nil {
			return err
		}
		storedAsSecret, err = e.addInputLocked(ctx, tx, account, r, fullText)
		return err
	})
	return storedAsSecret && err == nil, err
}
