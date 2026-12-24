package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// BotSnapshot is the canonical bot state stored in workflow_proposals (before_state,
// proposed_state, after_state, undo_state) for bot_create, bot_update and bot_delete proposals.
type BotSnapshot struct {
	ID                    string            `json:"id,omitempty"`
	Slug                  string            `json:"slug"`
	Name                  string            `json:"name"`
	Emoji                 string            `json:"emoji,omitempty"`
	Role                  string            `json:"role,omitempty"`
	Primary               bool              `json:"primary"`
	Template              string            `json:"template,omitempty"`
	Status                string            `json:"status"`
	Provider              string            `json:"provider,omitempty"`
	Model                 string            `json:"model,omitempty"`
	Thinking              string            `json:"thinking,omitempty"`
	BGProvider            string            `json:"bgProvider,omitempty"`
	BGModel               string            `json:"bgModel,omitempty"`
	BGThinking            string            `json:"bgThinking,omitempty"`
	ModelGroupID          string            `json:"modelGroupId,omitempty"`
	ModelGroup            string            `json:"modelGroup,omitempty"`
	BGModelGroupID        string            `json:"bgModelGroupId,omitempty"`
	BGModelGroup          string            `json:"bgModelGroup,omitempty"`
	PreferModel           bool              `json:"preferModel,omitempty"`
	BGPreferModel         bool              `json:"bgPreferModel,omitempty"`
	LegacyPrompt          *bool             `json:"legacyPrompt,omitempty"` // nil in a snapshot from before it: the bot keeps what it has
	Runtime               string            `json:"runtime"`
	Host                  string            `json:"host,omitempty"`
	Repo                  string            `json:"repo,omitempty"`
	RepoURL               string            `json:"repoUrl,omitempty"`
	NotifyPolicy          string            `json:"notifyPolicy"`
	MaxTurns              int               `json:"maxTurns,omitempty"`
	OwnerMain             bool              `json:"ownerMain,omitempty"`
	AllowEmergencyNotices bool              `json:"allowEmergencyNotices,omitempty"`
	QuietHours            *QuietHours       `json:"quietHours,omitempty"`
	Deleted               bool              `json:"deleted"`
	UpdatedAt             *time.Time        `json:"updatedAt,omitempty"`
	Files                 map[string]string `json:"files,omitempty"`
	// PreviousPrimaryBotID records the bot demoted when a bot_update promoted this bot to primary,
	// so Undo restores it if it is still live and no other bot has since become primary.
	PreviousPrimaryBotID string `json:"previousPrimaryBotId,omitempty"`
	// EndedRoutines records routines ended by a bot_delete (routine id -> prior status), so Undo
	// restores their status and recomputes next_at for active routines.
	EndedRoutines map[string]string `json:"endedRoutines,omitempty"`
}

// ProposalPatch is the payload of a bot_update proposal: any Patch fields plus optional file
// upserts and deletes.
type ProposalPatch struct {
	Patch
	Files       map[string]string `json:"files,omitempty"`
	DeleteFiles []string          `json:"deleteFiles,omitempty"`
}

func (p ProposalPatch) empty() bool {
	return p.Name == nil && p.Emoji == nil && p.Role == nil && p.Primary == nil && p.Status == nil &&
		p.Provider == nil && p.Model == nil && p.Thinking == nil &&
		p.BGProvider == nil && p.BGModel == nil && p.BGThinking == nil &&
		p.ModelGroup == nil && p.BGModelGroup == nil && p.PreferModel == nil && p.BGPreferModel == nil && p.LegacyPrompt == nil &&
		p.Runtime == nil && p.Host == nil && p.Repo == nil && p.RepoURL == nil &&
		p.NotifyPolicy == nil && p.QuietHours == nil && p.MaxTurns == nil && p.OwnerMain == nil && p.CommsWakesEnabled == nil &&
		p.AllowEmergencyNotices == nil &&
		len(p.Files) == 0 && len(p.DeleteFiles) == 0
}

func toWorkflowErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNotFound) {
		return workflow.ErrNotFound
	}
	var e *Error
	if errors.As(err, &e) {
		switch e.Status {
		case 404:
			return workflow.ErrNotFound
		case 409:
			return &workflow.Refusal{Conflict: true, Msg: e.Msg}
		case 403:
			return &workflow.Refusal{Forbidden: true, Msg: e.Msg}
		default:
			return &workflow.Refusal{Msg: e.Msg}
		}
	}
	return err
}

func snapshotFromBot(b Bot, deleted bool, files map[string]string) BotSnapshot {
	var quiet *QuietHours
	if len(b.QuietHours) > 0 {
		var q QuietHours
		if json.Unmarshal(b.QuietHours, &q) == nil && q != (QuietHours{}) {
			quiet = &q
		}
	}
	snap := BotSnapshot{
		ID:                    b.ID,
		Slug:                  b.Slug,
		Name:                  b.Name,
		Emoji:                 b.Emoji,
		Role:                  b.Role,
		Primary:               b.Primary,
		Template:              b.Template,
		Status:                b.Status,
		Provider:              b.Provider,
		Model:                 b.Model,
		Thinking:              b.Thinking,
		BGProvider:            b.BGProvider,
		BGModel:               b.BGModel,
		BGThinking:            b.BGThinking,
		ModelGroupID:          b.ModelGroupID,
		ModelGroup:            b.ModelGroup,
		BGModelGroupID:        b.BGModelGroupID,
		BGModelGroup:          b.BGModelGroup,
		PreferModel:           b.PreferModel,
		BGPreferModel:         b.BGPreferModel,
		LegacyPrompt:          &b.LegacyPrompt,
		Runtime:               b.Runtime,
		Host:                  b.Host,
		Repo:                  b.Repo,
		RepoURL:               b.RepoURL,
		NotifyPolicy:          b.NotifyPolicy,
		MaxTurns:              b.MaxTurns,
		OwnerMain:             b.OwnerMain,
		AllowEmergencyNotices: b.AllowEmergencyNotices,
		QuietHours:            quiet,
		Deleted:               deleted,
	}
	if !b.UpdatedAt.IsZero() {
		u := b.UpdatedAt.UTC()
		snap.UpdatedAt = &u
	}
	if len(files) > 0 {
		snap.Files = make(map[string]string, len(files))
		for k, v := range files {
			snap.Files[k] = v
		}
	}
	return snap
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return bad("invalid bot payload: %v", err)
	}
	return nil
}

func checkBaseUpdatedAt(raw string, actual time.Time) error {
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return bad("baseUpdatedAt must be an RFC 3339 timestamp: %v", err)
	}
	if !parsed.UTC().Truncate(time.Microsecond).Equal(actual.UTC().Truncate(time.Microsecond)) {
		return conflict("bot changed; read its latest state and propose again")
	}
	return nil
}

func loadBotAnyTx(ctx context.Context, tx pgx.Tx, account int64, botID string) (Bot, bool, error) {
	if !uuidRe.MatchString(botID) {
		return Bot{}, false, ErrNotFound
	}
	var b Bot
	var quiet []byte
	var deleted bool
	err := tx.QueryRow(ctx, `SELECT `+botColumns+`, b.deleted_at IS NOT NULL FROM bots b
		WHERE b.account_id = $1 AND b.id = $2::uuid FOR UPDATE OF b`, account, botID).Scan(
		&b.ID, &b.Account, &b.Slug, &b.Name, &b.Role, &b.Primary, &b.Template, &b.Status, &b.Provider, &b.Model,
		&b.Thinking, &b.BGProvider, &b.BGModel, &b.BGThinking, &b.Runtime, &b.Host, &b.Repo, &b.RepoURL,
		&b.NotifyPolicy, &quiet, &b.CreatedBy, &b.CreatedByAgentTokenID, &b.CreatedAt, &b.UpdatedAt, &b.DefaultThreadID, &b.Emoji,
		&b.ModelGroupID, &b.ModelGroup, &b.BGModelGroupID, &b.BGModelGroup, &b.MaxTurns, &b.PreferModel, &b.BGPreferModel, &b.LegacyPrompt, &b.OwnerMain, &b.BackgroundThreadID, &b.CommsWakesEnabled, &b.AllowEmergencyNotices, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return Bot{}, false, ErrNotFound
	}
	if err != nil {
		return Bot{}, false, err
	}
	b.QuietHours = quiet
	return b, deleted, nil
}

func loadBotFileContentsTx(ctx context.Context, tx pgx.Tx, botID string, paths []string) (map[string]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT path, content FROM bot_files WHERE bot_id = $1 AND path = ANY($2)`, botID, paths)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, c string
		if err := rows.Scan(&p, &c); err != nil {
			return nil, err
		}
		out[p] = c
	}
	return out, rows.Err()
}

func touchedFilePaths(a, b map[string]string) []string {
	set := map[string]bool{}
	for p := range a {
		set[p] = true
	}
	for p := range b {
		set[p] = true
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func filesEqual(current, expected map[string]string, paths []string) bool {
	for _, p := range paths {
		cv, cok := current[p]
		ev, eok := expected[p]
		if cok != eok || cv != ev {
			return false
		}
	}
	return true
}

// PrepareProposalTx validates a bot_create, bot_update or bot_delete proposal and returns the
// target bot ID (empty for bot_create) and its before_state and proposed_state JSON snapshots.
func (s *Store) PrepareProposalTx(ctx context.Context, tx pgx.Tx, account int64, op, botRef, baseUpdatedAt string, rawBot json.RawMessage) (string, []byte, []byte, error) {
	switch op {
	case "bot_create":
		var spec Spec
		if err := decodeStrictJSON(rawBot, &spec); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		slug := strings.TrimSpace(spec.Slug)
		if !slugRe.MatchString(slug) {
			return "", nil, nil, toWorkflowErr(bad("slug %q: 1 to 48 lower-case letters, digits and -, starting with a letter or digit", slug))
		}
		if err := takenByChannels(slug); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		tmpl := strings.TrimSpace(spec.Template)
		if tmpl == "" {
			tmpl = TemplateBlank
		}
		if !slices.Contains(Templates, tmpl) {
			return "", nil, nil, toWorkflowErr(bad("template is %s, not %q", strings.Join(Templates, ", "), tmpl))
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bots WHERE account_id = $1 AND slug = $2 AND deleted_at IS NULL)`, account, slug).Scan(&exists); err != nil {
			return "", nil, nil, err
		}
		if exists {
			return "", nil, nil, toWorkflowErr(conflict("this account already has a bot named %s", slug))
		}
		b := Bot{Account: account, Slug: slug, Name: spec.Name, Emoji: spec.Emoji, Role: spec.Role, Primary: spec.Primary, Template: tmpl, Status: StatusActive,
			Provider: spec.Provider, Model: spec.Model, Thinking: spec.Thinking, BGProvider: spec.BGProvider, BGModel: spec.BGModel,
			BGThinking: spec.BGThinking, Runtime: strings.TrimSpace(spec.Runtime), Host: spec.Host, Repo: spec.Repo, RepoURL: spec.RepoURL,
			NotifyPolicy: strings.TrimSpace(spec.NotifyPolicy), PreferModel: spec.PreferModel, BGPreferModel: spec.BGPreferModel, LegacyPrompt: spec.LegacyPrompt,
			AllowEmergencyNotices: spec.AllowEmergencyNotices}
		if b.Runtime == "" {
			b.Runtime = RuntimePaseo
		}
		if b.NotifyPolicy == "" {
			b.NotifyPolicy = NotifyImportant
		}
		var err error
		if b.ModelGroupID, b.ModelGroup, err = resolveModelGroup(ctx, tx, account, spec.ModelGroup); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		if b.BGModelGroupID, b.BGModelGroup, err = resolveModelGroup(ctx, tx, account, spec.BGModelGroup); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		var quiet QuietHours
		if spec.QuietHours != nil {
			quiet = *spec.QuietHours
		}
		if err := normalize(&b, quiet); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		if len(spec.Files) > maxInitialFiles {
			return "", nil, nil, toWorkflowErr(bad("at most %d initial files", maxInitialFiles))
		}
		cleanFiles := map[string]string{}
		for p, content := range spec.Files {
			clean, err := CleanPath(p)
			if err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
			if err := checkContent(content); err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
			cleanFiles[clean] = content
		}
		proposed := snapshotFromBot(b, false, cleanFiles)
		pJSON, _ := json.Marshal(proposed)
		return "", []byte("null"), pJSON, nil

	case "bot_update":
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		if err := checkBaseUpdatedAt(baseUpdatedAt, b.UpdatedAt); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		var p ProposalPatch
		if err := decodeStrictJSON(rawBot, &p); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		if p.empty() {
			return "", nil, nil, toWorkflowErr(bad("bot_update requires at least one field or file change"))
		}
		if len(p.Files) > maxInitialFiles {
			return "", nil, nil, toWorkflowErr(bad("at most %d file updates per proposal", maxInitialFiles))
		}
		if len(p.DeleteFiles) > maxInitialFiles {
			return "", nil, nil, toWorkflowErr(bad("at most %d file deletes per proposal", maxInitialFiles))
		}
		cleanUpserts := map[string]string{}
		for rawPath, content := range p.Files {
			clean, err := CleanPath(rawPath)
			if err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
			if err := checkContent(content); err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
			cleanUpserts[clean] = content
		}
		cleanDeletes := map[string]bool{}
		for _, rawPath := range p.DeleteFiles {
			clean, err := CleanPath(rawPath)
			if err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
			if _, alsoUpsert := cleanUpserts[clean]; alsoUpsert {
				return "", nil, nil, toWorkflowErr(bad("file %q cannot be in both files and deleteFiles", clean))
			}
			cleanDeletes[clean] = true
		}
		allPaths := make([]string, 0, len(cleanUpserts)+len(cleanDeletes))
		for path := range cleanUpserts {
			allPaths = append(allPaths, path)
		}
		for path := range cleanDeletes {
			allPaths = append(allPaths, path)
		}
		slices.Sort(allPaths)
		beforeFiles, err := loadBotFileContentsTx(ctx, tx, b.ID, allPaths)
		if err != nil {
			return "", nil, nil, err
		}
		for path := range cleanDeletes {
			if _, exists := beforeFiles[path]; !exists {
				return "", nil, nil, toWorkflowErr(bad("file %q does not exist on bot %s", path, b.Slug))
			}
		}
		afterFiles := make(map[string]string, len(cleanUpserts))
		for path, content := range cleanUpserts {
			afterFiles[path] = content
		}

		if p.CommsWakesEnabled != nil {
			return "", nil, nil, toWorkflowErr(forbidden("a proposal cannot change commsWakesEnabled: the owner turns it on or off in the bot's settings"))
		}
		next := b
		var quiet QuietHours
		_ = json.Unmarshal(next.QuietHours, &quiet)
		set := func(dst *string, v *string) {
			if v != nil {
				*dst = strings.TrimSpace(*v)
			}
		}
		set(&next.Name, p.Name)
		set(&next.Emoji, p.Emoji)
		set(&next.Role, p.Role)
		set(&next.Status, p.Status)
		set(&next.Provider, p.Provider)
		set(&next.Model, p.Model)
		set(&next.Thinking, p.Thinking)
		set(&next.BGProvider, p.BGProvider)
		set(&next.BGModel, p.BGModel)
		set(&next.BGThinking, p.BGThinking)
		set(&next.Runtime, p.Runtime)
		set(&next.Host, p.Host)
		set(&next.Repo, p.Repo)
		set(&next.RepoURL, p.RepoURL)
		set(&next.NotifyPolicy, p.NotifyPolicy)
		if p.Primary != nil {
			next.Primary = *p.Primary
		}
		if p.LegacyPrompt != nil {
			next.LegacyPrompt = *p.LegacyPrompt
		}
		if p.MaxTurns != nil {
			next.MaxTurns = *p.MaxTurns
		}
		if p.OwnerMain != nil {
			next.OwnerMain = *p.OwnerMain
		}
		if p.AllowEmergencyNotices != nil {
			next.AllowEmergencyNotices = *p.AllowEmergencyNotices
		}
		if p.QuietHours != nil {
			quiet = *p.QuietHours
		}
		if p.ModelGroup != nil {
			if next.ModelGroupID, next.ModelGroup, err = resolveModelGroup(ctx, tx, account, *p.ModelGroup); err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
		}
		if p.BGModelGroup != nil {
			if next.BGModelGroupID, next.BGModelGroup, err = resolveModelGroup(ctx, tx, account, *p.BGModelGroup); err != nil {
				return "", nil, nil, toWorkflowErr(err)
			}
		}
		p.prefer(&next)
		if err := normalize(&next, quiet); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		beforeSnap := snapshotFromBot(b, false, beforeFiles)
		proposedSnap := snapshotFromBot(next, false, afterFiles)
		proposedSnap.UpdatedAt = nil
		bJSON, _ := json.Marshal(beforeSnap)
		pJSON, _ := json.Marshal(proposedSnap)
		return b.ID, bJSON, pJSON, nil

	case "bot_delete":
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		if err := checkBaseUpdatedAt(baseUpdatedAt, b.UpdatedAt); err != nil {
			return "", nil, nil, toWorkflowErr(err)
		}
		beforeSnap := snapshotFromBot(b, false, nil)
		proposedSnap := beforeSnap
		proposedSnap.Deleted = true
		proposedSnap.Status = StatusArchived
		proposedSnap.Primary = false
		proposedSnap.UpdatedAt = nil
		bJSON, _ := json.Marshal(beforeSnap)
		pJSON, _ := json.Marshal(proposedSnap)
		return b.ID, bJSON, pJSON, nil

	default:
		return "", nil, nil, toWorkflowErr(bad("unknown bot proposal operation %q", op))
	}
}

// archiveBot archives botID in tx: it takes no more turns, its queued and active turns are
// canceled, its routines end, and its agent session (README, Bots: Agent sessions) ends with it,
// with a request still waiting denied, so approving it later never revives an archived bot's
// reach. It answers the routines it ended with their prior status (nil when none), for Undo.
func archiveBot(ctx context.Context, tx pgx.Tx, account int64, botID, actorName string, now time.Time) (map[string]string, error) {
	var slug, name string
	if err := tx.QueryRow(ctx, `UPDATE bots SET status = 'archived', is_primary = false, deleted_at = $2, updated_at = $2 WHERE id = $1
		RETURNING slug, name`, botID, now).Scan(&slug, &name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3
		WHERE bot_id = $1 AND status IN ('queued', 'starting', 'running')`, botID, actorName, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = 'canceled', pause_reason = 'bot archived', next_round_after = NULL, updated_at = $2
		WHERE bot_id = $1 AND status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')`, botID, now); err != nil {
		return nil, err
	}
	rrows, err := tx.Query(ctx, `SELECT id::text, status FROM bot_routines WHERE bot_id = $1 AND status <> 'ended' FOR UPDATE`, botID)
	if err != nil {
		return nil, err
	}
	endedRoutines := map[string]string{}
	for rrows.Next() {
		var rid, st string
		if err := rrows.Scan(&rid, &st); err != nil {
			rrows.Close()
			return nil, err
		}
		endedRoutines[rid] = st
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET status = 'ended', status_reason = 'bot deleted', next_at = NULL, updated_at = $2
		WHERE bot_id = $1 AND status <> 'ended'`, botID, now); err != nil {
		return nil, err
	}
	revoked, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET revoked_at = $2, revoked_by = $3, revoke_reason = 'bot archived'
		WHERE bot_id = $1 AND status = 'approved' AND revoked_at IS NULL`, botID, now, actorName)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET status = 'denied', decided_at = $2, decided_by = $3, decision_note = 'bot archived'
		WHERE bot_id = $1 AND status = 'pending'`, botID, now, actorName); err != nil {
		return nil, err
	}
	if err := audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "bot.delete", ObjectType: "bot", ObjectID: botID,
		Summary: map[string]any{"slug": slug, "name": name, "ended_routines": len(endedRoutines), "revoked_agent_sessions": revoked.RowsAffected()},
	}); err != nil {
		return nil, err
	}
	if err := publish(ctx, tx, account, botID); err != nil {
		return nil, err
	}
	if len(endedRoutines) == 0 {
		return nil, nil
	}
	return endedRoutines, nil
}

// saveSnapshot writes s's settings to the bot id in tx (not its files, slug or template).
func saveSnapshot(ctx context.Context, tx pgx.Tx, id string, s BotSnapshot, now time.Time) error {
	quiet := QuietHours{}
	if s.QuietHours != nil {
		quiet = *s.QuietHours
	}
	quietJSON, _ := json.Marshal(quiet)
	var legacy bool
	if s.LegacyPrompt != nil {
		legacy = *s.LegacyPrompt
	} else if err := tx.QueryRow(ctx, `SELECT legacy_prompt FROM bots WHERE id = $1`, id).Scan(&legacy); err != nil {
		return err
	}
	return saveSettings(ctx, tx, Bot{ID: id, Name: s.Name, Role: s.Role, Primary: s.Primary, Status: s.Status, Provider: s.Provider,
		Model: s.Model, Thinking: s.Thinking, BGProvider: s.BGProvider, BGModel: s.BGModel, BGThinking: s.BGThinking, Runtime: s.Runtime,
		Host: s.Host, Repo: s.Repo, RepoURL: s.RepoURL, NotifyPolicy: s.NotifyPolicy, QuietHours: quietJSON, Emoji: s.Emoji,
		ModelGroupID: s.ModelGroupID, BGModelGroupID: s.BGModelGroupID, MaxTurns: s.MaxTurns, OwnerMain: s.OwnerMain,
		PreferModel: s.PreferModel, BGPreferModel: s.BGPreferModel, LegacyPrompt: legacy,
		AllowEmergencyNotices: s.AllowEmergencyNotices}, now)
}

// ApplyProposalTx applies an approved bot_create, bot_update or bot_delete proposal atomically.
func (s *Store) ApplyProposalTx(ctx context.Context, tx pgx.Tx, account int64, actorName, op, botID string, beforeJSON, proposedJSON []byte) (string, []byte, bool, error) {
	actor := Actor{Name: actorName, Origin: OriginOwner}
	now := s.now()
	switch op {
	case "bot_create":
		var proposed BotSnapshot
		if err := json.Unmarshal(proposedJSON, &proposed); err != nil {
			return "", nil, false, err
		}
		quiet := QuietHours{}
		if proposed.QuietHours != nil {
			quiet = *proposed.QuietHours
		}
		quietJSON, _ := json.Marshal(quiet)
		tmpl := proposed.Template
		if tmpl == "" {
			tmpl = TemplateBlank
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, role, is_primary, template, status, provider, model, thinking,
				bg_provider, bg_model, bg_thinking, runtime, host, repo, repo_url, notify_policy, quiet_hours,
				created_by, created_at, updated_at, emoji, model_group_id, bg_model_group_id, prefer_model, bg_prefer_model, legacy_prompt,
				allow_emergency_notices)
			VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $20, $21,
				nullif($22, '')::uuid, nullif($23, '')::uuid, $24, $25, $26, $27)
			RETURNING id::text`,
			account, proposed.Slug, proposed.Name, proposed.Role, proposed.Primary, tmpl,
			proposed.Provider, proposed.Model, proposed.Thinking, proposed.BGProvider, proposed.BGModel, proposed.BGThinking,
			proposed.Runtime, proposed.Host, proposed.Repo, proposed.RepoURL, proposed.NotifyPolicy, quietJSON,
			actorName, now, proposed.Emoji, proposed.ModelGroupID, proposed.BGModelGroupID, proposed.PreferModel, proposed.BGPreferModel, proposed.LegacyPrompt != nil && *proposed.LegacyPrompt,
			proposed.AllowEmergencyNotices).Scan(&id)
		switch {
		case isUnique(err, "bots_account_slug"):
			return "", nil, false, toWorkflowErr(conflict("this account already has a bot named %s", proposed.Slug))
		case isUnique(err, "bots_account_primary"):
			return "", nil, false, toWorkflowErr(conflict("this account already has a primary bot; make it not primary first"))
		case err != nil:
			return "", nil, false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by, created_at)
			VALUES ($1, $2, 'Main', true, $3, $4)`, account, id, actorName, now); err != nil {
			return "", nil, false, err
		}
		for _, f := range templateFiles(tmpl, proposed.Name, proposed.Role) {
			if _, given := proposed.Files[f.Path]; !given {
				a := Actor{Name: "template:" + tmpl, Origin: OriginSystem}
				if _, err := writeFile(ctx, tx, account, id, a, f.Path, f.Content, "", now); err != nil {
					return "", nil, false, err
				}
			}
		}
		paths := make([]string, 0, len(proposed.Files))
		for p := range proposed.Files {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		for _, p := range paths {
			if _, err := writeFile(ctx, tx, account, id, actor, p, proposed.Files[p], "", now); err != nil {
				return "", nil, false, toWorkflowErr(err)
			}
		}
		if err := publish(ctx, tx, account, id); err != nil {
			return "", nil, false, err
		}
		created, err := loadBot(ctx, tx, account, id, false)
		if err != nil {
			return "", nil, false, err
		}
		if err := auditBot(ctx, tx, "bot.create", nil, created, now); err != nil {
			return "", nil, false, err
		}
		afterSnap := snapshotFromBot(created, false, proposed.Files)
		afterJSON, _ := json.Marshal(afterSnap)
		return id, afterJSON, false, nil

	case "bot_update":
		var before, proposed BotSnapshot
		if err := json.Unmarshal(beforeJSON, &before); err != nil {
			return "", nil, false, err
		}
		if err := json.Unmarshal(proposedJSON, &proposed); err != nil {
			return "", nil, false, err
		}
		b, err := loadBot(ctx, tx, account, botID, true)
		if errors.Is(err, ErrNotFound) {
			return "", nil, true, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		if before.UpdatedAt == nil || !b.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(before.UpdatedAt.UTC().Truncate(time.Microsecond)) {
			return "", nil, true, nil
		}
		paths := touchedFilePaths(before.Files, proposed.Files)
		curFiles, err := loadBotFileContentsTx(ctx, tx, b.ID, paths)
		if err != nil {
			return "", nil, false, err
		}
		if !filesEqual(curFiles, before.Files, paths) {
			return "", nil, true, nil
		}
		var demotedPrimaryID string
		if proposed.Primary {
			if demotedPrimaryID, err = demoteOtherPrimary(ctx, tx, account, b.ID, now); err != nil {
				return "", nil, false, err
			}
		}
		if err := saveSnapshot(ctx, tx, b.ID, proposed, now); err != nil {
			return "", nil, false, err
		}
		for _, p := range paths {
			if content, ok := proposed.Files[p]; ok {
				if _, err := writeFile(ctx, tx, account, b.ID, actor, p, content, "", now); err != nil {
					return "", nil, false, toWorkflowErr(err)
				}
			} else if _, had := before.Files[p]; had {
				if err := deleteFile(ctx, tx, account, b.ID, actor, p, now); err != nil {
					return "", nil, false, toWorkflowErr(err)
				}
			}
		}
		if err := publish(ctx, tx, account, b.ID); err != nil {
			return "", nil, false, err
		}
		updated, err := loadBot(ctx, tx, account, b.ID, false)
		if err != nil {
			return "", nil, false, err
		}
		if err := auditBot(ctx, tx, "bot.update", &b, updated, now); err != nil {
			return "", nil, false, err
		}
		afterSnap := snapshotFromBot(updated, false, proposed.Files)
		afterSnap.PreviousPrimaryBotID = demotedPrimaryID
		afterJSON, _ := json.Marshal(afterSnap)
		return b.ID, afterJSON, false, nil

	case "bot_delete":
		var before, proposed BotSnapshot
		if err := json.Unmarshal(beforeJSON, &before); err != nil {
			return "", nil, false, err
		}
		if err := json.Unmarshal(proposedJSON, &proposed); err != nil {
			return "", nil, false, err
		}
		b, err := loadBot(ctx, tx, account, botID, true)
		if errors.Is(err, ErrNotFound) {
			return "", nil, true, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		if before.UpdatedAt == nil || !b.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(before.UpdatedAt.UTC().Truncate(time.Microsecond)) {
			return "", nil, true, nil
		}
		endedRoutines, err := archiveBot(ctx, tx, account, b.ID, actorName, now)
		if err != nil {
			return "", nil, false, err
		}
		u := now.UTC()
		proposed.UpdatedAt = &u
		proposed.EndedRoutines = endedRoutines
		afterJSON, _ := json.Marshal(proposed)
		return b.ID, afterJSON, false, nil

	default:
		return "", nil, false, toWorkflowErr(bad("unknown bot proposal operation %q", op))
	}
}

// UndoProposalTx reverts an applied bot_create, bot_update or bot_delete proposal if the bot has
// not changed since approval.
func (s *Store) UndoProposalTx(ctx context.Context, tx pgx.Tx, account int64, actorName, op, botID string, beforeJSON, afterJSON []byte) ([]byte, error) {
	actor := Actor{Name: actorName, Origin: OriginOwner}
	now := s.now()
	var after BotSnapshot
	if err := json.Unmarshal(afterJSON, &after); err != nil {
		return nil, err
	}
	cur, deleted, err := loadBotAnyTx(ctx, tx, account, botID)
	if err != nil {
		return nil, toWorkflowErr(err)
	}
	if deleted != after.Deleted || after.UpdatedAt == nil || !cur.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(after.UpdatedAt.UTC().Truncate(time.Microsecond)) {
		return nil, toWorkflowErr(conflict("bot changed after approval; cannot undo"))
	}
	switch op {
	case "bot_create":
		if _, err := archiveBot(ctx, tx, account, cur.ID, actorName, now); err != nil {
			return nil, err
		}
		undoSnap := after
		undoSnap.Deleted = true
		undoSnap.Status = StatusArchived
		undoSnap.Primary = false
		u := now.UTC()
		undoSnap.UpdatedAt = &u
		b, _ := json.Marshal(undoSnap)
		return b, nil

	case "bot_update":
		var before BotSnapshot
		if err := json.Unmarshal(beforeJSON, &before); err != nil {
			return nil, err
		}
		paths := touchedFilePaths(before.Files, after.Files)
		curFiles, err := loadBotFileContentsTx(ctx, tx, cur.ID, paths)
		if err != nil {
			return nil, err
		}
		if !filesEqual(curFiles, after.Files, paths) {
			return nil, toWorkflowErr(conflict("bot files changed after approval; cannot undo"))
		}
		if before.Primary {
			if _, err := demoteOtherPrimary(ctx, tx, account, cur.ID, now); err != nil {
				return nil, err
			}
		}
		if err := saveSnapshot(ctx, tx, cur.ID, before, now); err != nil {
			return nil, err
		}
		if !before.Primary && after.PreviousPrimaryBotID != "" && uuidRe.MatchString(after.PreviousPrimaryBotID) {
			var hasPrimary bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bots WHERE account_id = $1 AND is_primary AND deleted_at IS NULL)`, account).Scan(&hasPrimary); err != nil {
				return nil, err
			}
			if !hasPrimary {
				var restoredID string
				rerr := tx.QueryRow(ctx, `UPDATE bots SET is_primary = true, updated_at = $3
					WHERE id = $1::uuid AND account_id = $2 AND deleted_at IS NULL RETURNING id::text`,
					after.PreviousPrimaryBotID, account, now).Scan(&restoredID)
				if rerr != nil && !errors.Is(rerr, pgx.ErrNoRows) {
					return nil, rerr
				}
				if restoredID != "" {
					restored, err := loadBot(ctx, tx, account, restoredID, false)
					if err != nil {
						return nil, err
					}
					was := restored
					was.Primary = false
					if err := auditBot(ctx, tx, "bot.update", &was, restored, now); err != nil {
						return nil, err
					}
					if err := publish(ctx, tx, account, restoredID); err != nil {
						return nil, err
					}
				}
			}
		}
		for _, p := range paths {
			if content, ok := before.Files[p]; ok {
				if _, err := writeFile(ctx, tx, account, cur.ID, actor, p, content, "", now); err != nil {
					return nil, toWorkflowErr(err)
				}
			} else if _, added := after.Files[p]; added {
				if err := deleteFile(ctx, tx, account, cur.ID, actor, p, now); err != nil {
					return nil, toWorkflowErr(err)
				}
			}
		}
		if err := publish(ctx, tx, account, cur.ID); err != nil {
			return nil, err
		}
		restored, err := loadBot(ctx, tx, account, cur.ID, false)
		if err != nil {
			return nil, err
		}
		if err := auditBot(ctx, tx, "bot.update", &cur, restored, now); err != nil {
			return nil, err
		}
		undoSnap := snapshotFromBot(restored, false, before.Files)
		b, _ := json.Marshal(undoSnap)
		return b, nil

	case "bot_delete":
		var before BotSnapshot
		if err := json.Unmarshal(beforeJSON, &before); err != nil {
			return nil, err
		}
		if before.Primary {
			if _, err := demoteOtherPrimary(ctx, tx, account, cur.ID, now); err != nil {
				return nil, err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE bots SET deleted_at = NULL, status = $2, is_primary = $3, updated_at = $4 WHERE id = $1`,
			cur.ID, before.Status, before.Primary, now)
		if isUnique(err, "bots_account_slug") {
			return nil, toWorkflowErr(conflict("another live bot already uses slug %s; cannot undo delete", before.Slug))
		}
		if err != nil {
			return nil, err
		}
		if len(after.EndedRoutines) > 0 {
			rids := make([]string, 0, len(after.EndedRoutines))
			for rid := range after.EndedRoutines {
				rids = append(rids, rid)
			}
			slices.Sort(rids)
			for _, rid := range rids {
				priorStatus := after.EndedRoutines[rid]
				if priorStatus != RoutineActive && priorStatus != RoutinePaused {
					continue
				}
				r, rerr := lockRoutine(ctx, tx, account, cur.ID, rid)
				if errors.Is(rerr, ErrNotFound) {
					continue
				}
				if rerr != nil {
					return nil, rerr
				}
				if r.Status != RoutineEnded || r.StatusReason != "bot deleted" {
					continue
				}
				r.Status = priorStatus
				r.StatusReason = ""
				r.NextAt = nil
				if r.Status == RoutineActive {
					activate(&r, now)
				}
				if err := saveRoutine(ctx, tx, r, now); err != nil {
					return nil, err
				}
			}
		}
		if err := publish(ctx, tx, account, cur.ID); err != nil {
			return nil, err
		}
		restored, err := loadBot(ctx, tx, account, cur.ID, false)
		if err != nil {
			return nil, err
		}
		if err := auditBot(ctx, tx, "bot.restore", &cur, restored, now); err != nil {
			return nil, err
		}
		undoSnap := snapshotFromBot(restored, false, nil)
		b, _ := json.Marshal(undoSnap)
		return b, nil

	default:
		return nil, toWorkflowErr(bad("unknown bot proposal operation %q", op))
	}
}

// CheckProposalFreshTx reports whether a rejected bot proposal is still fresh enough to reopen.
func (s *Store) CheckProposalFreshTx(ctx context.Context, tx pgx.Tx, account int64, op, botID string, beforeJSON []byte) (bool, error) {
	if op == "bot_create" {
		return true, nil
	}
	var before BotSnapshot
	if err := json.Unmarshal(beforeJSON, &before); err != nil {
		return false, err
	}
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if before.UpdatedAt == nil || !b.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(before.UpdatedAt.UTC().Truncate(time.Microsecond)) {
		return false, nil
	}
	if op == "bot_update" && len(before.Files) > 0 {
		paths := touchedFilePaths(before.Files, nil)
		curFiles, err := loadBotFileContentsTx(ctx, tx, b.ID, paths)
		if err != nil {
			return false, err
		}
		if !filesEqual(curFiles, before.Files, paths) {
			return false, nil
		}
	}
	return true, nil
}
