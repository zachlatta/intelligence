package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans"
)

// OrchestratorOverride overrides a workflow version's orchestrator settings for a single run,
// persisted on workflow_runs so launches, queue checks and retries all honor it: a provider and
// model, or a model group's token.
type OrchestratorOverride struct {
	Group    string
	Provider string
	Model    string
	Thinking string
}

// IsZero reports whether no override is set.
func (o OrchestratorOverride) IsZero() bool {
	return strings.TrimSpace(o.Group) == "" && strings.TrimSpace(o.Provider) == "" && strings.TrimSpace(o.Model) == ""
}

// CatalogModel is one model entry reported by a host's Paseo daemon (provider_models).
type CatalogModel struct {
	Provider        string
	ID              string
	Label           string
	Default         bool
	Thinking        []string
	DefaultThinking string
}

// VariantAlias is a model-only workflow variant's name and orchestrator target.
type VariantAlias struct {
	Name     string
	Provider string
	Model    string
	Thinking string
}

// ModelMention is a model name detected in a message body.
type ModelMention struct {
	Matched    string
	Normalized string
	Provider   string
	Model      string
	Thinking   string
}

// ModelOverrideResolution is the result of checking a follow-up message body for a model override.
type ModelOverrideResolution struct {
	Found    bool
	Matched  string
	Applied  bool
	Override OrchestratorOverride
	Reason   string
}

var (
	urlStripRe       = regexp.MustCompile(`https?://\S+`)
	emailStripRe     = regexp.MustCompile(`\b[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}\b`)
	underscoreLineRe = regexp.MustCompile(`^_{10,}$`)
	// modelFamilyRe matches well-known model family or provider names (with optional version) at word boundaries.
	modelFamilyRe = regexp.MustCompile(`(?i)\b(?:claude(?:[\s\-]+(?:opus|sonnet|haiku|fable))?(?:[\s\-]+\d+(?:[.\-]\d+)*)?|(?:opus|sonnet|haiku|fable)(?:[\s\-]+\d+(?:[.\-]\d+)*)?|gpt(?:[\s\-]+\d+(?:[.\-]\d+)*(?:[\s\-]+[a-z0-9]+)?)*|codex|gemini(?:[\s\-]+\d+(?:[.\-]\d+)*)?(?:[\s\-]+(?:pro|flash|neon|argon|carbon|hydrogen))?|antigravity|muse|llama(?:[\s\-]+\d+(?:[.\-]\d+)*)?|deepseek(?:[\s\-]+[a-z0-9.]+)?|mistral|qwen(?:[\s\-]+\d+(?:[.\-]\d+)*)?|o4\-mini|o3)\b`)
	// explicitModelDirectiveRe captures arbitrary model names when the sender explicitly writes "use model <name>".
	explicitModelDirectiveRe = regexp.MustCompile(`(?i)\b(?:use|with|on|via|switch\s+to|try|run\s+on)\s+model\s+([a-zA-Z0-9][a-zA-Z0-9._/\-]{1,60})\b`)
	versionPartRe            = regexp.MustCompile(`\d+`)
	nonAlnumRe               = regexp.MustCompile(`[^a-z0-9]+`)
)

// StripQuotedReply removes quoted reply history (On ... wrote:, -----Original Message-----,
// Outlook From:/Sent: headers, and any '>' quoted lines) so only the new message body remains.
func StripQuotedReply(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "-----Original Message-----" ||
			t == "---------- Forwarded message ---------" ||
			underscoreLineRe.MatchString(t) ||
			(strings.HasPrefix(t, "On ") && strings.Contains(strings.Join(lines[i:min(i+3, len(lines))], " "), "wrote:")) {
			lines = lines[:i]
			break
		}
		if strings.HasPrefix(t, "From:") && i+1 < len(lines) {
			next := strings.Join(lines[i+1:min(i+3, len(lines))], "\n")
			if strings.Contains(next, "Sent:") || strings.Contains(next, "Date:") {
				lines = lines[:i]
				break
			}
		}
	}
	kept := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), ">") {
			continue
		}
		kept = append(kept, l)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// DetectModelMention scans only the new (unquoted) message body for a model name against the
// account's catalog, workflow variant names, and known model family names. Matching is
// case-insensitive and word-bounded; URLs and email addresses are ignored.
func DetectModelMention(body string, catalog []CatalogModel, variants []VariantAlias) (ModelMention, bool) {
	clean := StripQuotedReply(body)
	if clean == "" {
		return ModelMention{}, false
	}
	// Replace URLs and email addresses with spaces of equal length so word boundaries and offsets stay aligned.
	masked := maskRanges(clean, urlStripRe)
	masked = maskRanges(masked, emailStripRe)
	lower := strings.ToLower(masked)

	type hit struct {
		start, end int
		mention    ModelMention
	}
	var best *hit
	consider := func(start, end int, m ModelMention) {
		if best == nil || start < best.start || (start == best.start && end > best.end) {
			best = &hit{start: start, end: end, mention: m}
		}
	}

	// 1. Exact catalog model IDs and labels.
	for _, cm := range catalog {
		for _, candidate := range []string{cm.ID, cm.Label} {
			candidate = strings.TrimSpace(candidate)
			if len(candidate) < 3 {
				continue
			}
			if s, e, ok := findWordBounded(lower, strings.ToLower(candidate)); ok {
				consider(s, e, ModelMention{
					Matched:    strings.TrimSpace(clean[s:e]),
					Normalized: strings.ToLower(candidate),
					Provider:   cm.Provider,
					Model:      cm.ID,
				})
			}
		}
	}

	// 2. Workflow variant names.
	for _, v := range variants {
		name := strings.TrimSpace(v.Name)
		if len(name) < 3 {
			continue
		}
		if s, e, ok := findWordBounded(lower, strings.ToLower(name)); ok {
			consider(s, e, ModelMention{
				Matched:    strings.TrimSpace(clean[s:e]),
				Normalized: strings.ToLower(name),
				Provider:   v.Provider,
				Model:      v.Model,
				Thinking:   v.Thinking,
			})
		}
	}

	// 3. Well-known model family / provider keywords.
	if loc := modelFamilyRe.FindStringIndex(masked); loc != nil {
		matched := strings.TrimSpace(clean[loc[0]:loc[1]])
		consider(loc[0], loc[1], ModelMention{
			Matched:    matched,
			Normalized: strings.ToLower(matched),
		})
	}

	// 4. Explicit "use model <name>" directive for unknown model names.
	if loc := explicitModelDirectiveRe.FindStringSubmatchIndex(masked); len(loc) >= 4 {
		matched := strings.TrimSpace(clean[loc[2]:loc[3]])
		consider(loc[2], loc[3], ModelMention{
			Matched:    matched,
			Normalized: strings.ToLower(matched),
		})
	}

	if best == nil {
		return ModelMention{}, false
	}
	return best.mention, true
}

func maskRanges(s string, re *regexp.Regexp) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		return strings.Repeat(" ", len(m))
	})
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func findWordBounded(haystack, needle string) (int, int, bool) {
	if needle == "" {
		return 0, 0, false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return 0, 0, false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isWordByte(haystack[start-1])
		rightOK := end == len(haystack) || !isWordByte(haystack[end])
		if leftOK && rightOK {
			return start, end, true
		}
		offset = start + 1
	}
}

// ResolveEmailModelOverride detects any model named in newBody and resolves it against the
// account's launchable catalog, disabled-provider settings, and current quota on host.
func (e *Engine) ResolveEmailModelOverride(ctx context.Context, tx pgx.Tx, account int64, host, workflowID, newBody string) (ModelOverrideResolution, error) {
	catalog, err := loadAccountCatalog(ctx, tx, account, host)
	if err != nil {
		return ModelOverrideResolution{}, err
	}
	variants, err := loadWorkflowVariants(ctx, tx, account, workflowID)
	if err != nil {
		return ModelOverrideResolution{}, err
	}
	mention, ok := DetectModelMention(newBody, catalog, variants)
	if !ok {
		return ModelOverrideResolution{}, nil
	}
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return ModelOverrideResolution{}, err
	}
	groupModels, err := loadEnabledGroupModels(ctx, tx, account)
	if err != nil {
		return ModelOverrideResolution{}, err
	}

	matches := matchCatalogModels(mention, catalog)
	var enabledMatches, disabledMatches []CatalogModel
	for _, m := range matches {
		if plans.IsDisabled(disabled, m.Provider) {
			disabledMatches = append(disabledMatches, m)
		} else {
			enabledMatches = append(enabledMatches, m)
		}
	}

	if len(enabledMatches) == 0 {
		if len(disabledMatches) > 0 {
			return ModelOverrideResolution{
				Found:   true,
				Matched: mention.Matched,
				Reason:  fmt.Sprintf("provider %s is disabled", disabledMatches[0].Provider),
			}, nil
		}
		if dp := disabledProviderForMention(disabled, mention.Normalized); dp != "" {
			return ModelOverrideResolution{
				Found:   true,
				Matched: mention.Matched,
				Reason:  fmt.Sprintf("provider %s is disabled", dp),
			}, nil
		}
		return ModelOverrideResolution{
			Found:   true,
			Matched: mention.Matched,
			Reason:  "model not found in catalog",
		}, nil
	}

	native := nativeProviderFor(mention.Normalized)
	slices.SortStableFunc(enabledMatches, func(a, b CatalogModel) int {
		return compareCatalogCandidates(a, b, native, mention.Normalized, groupModels)
	})

	lastReason := "model unavailable"
	for _, cand := range enabledMatches {
		thinking, why, err := checkOverrideAvailability(ctx, tx, account, host, cand, mention.Thinking)
		if err != nil {
			return ModelOverrideResolution{}, err
		}
		if why == "" {
			return ModelOverrideResolution{
				Found:   true,
				Matched: mention.Matched,
				Applied: true,
				Override: OrchestratorOverride{
					Provider: cand.Provider,
					Model:    cand.ID,
					Thinking: thinking,
				},
			}, nil
		}
		lastReason = why
	}

	return ModelOverrideResolution{
		Found:   true,
		Matched: mention.Matched,
		Reason:  lastReason,
	}, nil
}

func loadAccountCatalog(ctx context.Context, tx pgx.Tx, account int64, host string) ([]CatalogModel, error) {
	query := `SELECT DISTINCT ON (p.provider, p.id) p.provider, p.id, p.label, p.is_default, p.thinking, p.default_thinking
		FROM provider_models p
		JOIN host_keys k ON k.host = p.host
		WHERE k.account_id = $1 AND ($2 = '' OR p.host = $2)
		ORDER BY p.provider, p.id, p.position`
	rows, err := tx.Query(ctx, query, account, host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (CatalogModel, error) {
		var m CatalogModel
		err := row.Scan(&m.Provider, &m.ID, &m.Label, &m.Default, &m.Thinking, &m.DefaultThinking)
		return m, err
	})
}

func loadWorkflowVariants(ctx context.Context, tx pgx.Tx, account int64, workflowID string) ([]VariantAlias, error) {
	if !uuidRe.MatchString(workflowID) {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `WITH base AS (
			SELECT coalesce(variant_of, id) AS root_id FROM workflows WHERE id = $1 AND account_id = $2
		)
		SELECT w.name, coalesce(v.definition->'orchestrator'->>'provider', ''),
		       coalesce(v.definition->'orchestrator'->>'model', ''),
		       coalesce(v.definition->'orchestrator'->>'thinking', '')
		FROM workflows w
		JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		JOIN base b ON w.variant_of = b.root_id
		WHERE w.account_id = $2 AND w.deleted_at IS NULL
		  AND coalesce(v.definition->'orchestrator'->>'modelGroup', '') = '' -- its name names no one model`, workflowID, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (VariantAlias, error) {
		var v VariantAlias
		err := row.Scan(&v.Name, &v.Provider, &v.Model, &v.Thinking)
		return v, err
	})
}

func loadEnabledGroupModels(ctx context.Context, tx pgx.Tx, account int64) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT provider || '/' || model FROM model_group_members WHERE account_id = $1 AND enabled`, account)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}
	return out, nil
}

func disabledProviderForMention(disabled []string, normalized string) string {
	tokens := nonAlnumRe.Split(normalized, -1)
	for _, t := range tokens {
		if t != "" && plans.IsDisabled(disabled, t) {
			return t
		}
	}
	return ""
}

func nativeProviderFor(normalized string) string {
	switch {
	case strings.Contains(normalized, "antigravity"):
		return "antigravity"
	case strings.Contains(normalized, "opus"), strings.Contains(normalized, "sonnet"), strings.Contains(normalized, "haiku"), strings.Contains(normalized, "fable"), strings.Contains(normalized, "claude"):
		return "claude"
	case strings.Contains(normalized, "gpt"), strings.Contains(normalized, "codex"):
		return "codex"
	case strings.Contains(normalized, "gemini"):
		return "antigravity"
	default:
		return ""
	}
}

func matchCatalogModels(mention ModelMention, catalog []CatalogModel) []CatalogModel {
	if mention.Provider != "" && mention.Model != "" {
		var exact []CatalogModel
		for _, m := range catalog {
			if m.Provider == mention.Provider && m.ID == mention.Model {
				exact = append(exact, m)
			}
		}
		if len(exact) > 0 {
			return exact
		}
	}

	norm := mention.Normalized
	normTokens := splitAlnumTokens(norm)
	wantFable := slices.Contains(normTokens, "fable")

	var out []CatalogModel
	for _, m := range catalog {
		idLower := strings.ToLower(m.ID)
		if !wantFable && strings.Contains(idLower, "fable") {
			continue
		}
		if strings.EqualFold(m.ID, norm) || strings.EqualFold(m.Label, norm) {
			out = append(out, m)
			continue
		}
		if catalogMatchesTokens(m, normTokens) {
			out = append(out, m)
		}
	}
	return out
}

func splitAlnumTokens(s string) []string {
	raw := nonAlnumRe.Split(strings.ToLower(s), -1)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func catalogMatchesTokens(m CatalogModel, want []string) bool {
	if len(want) == 0 {
		return false
	}
	hay := splitAlnumTokens(m.Provider + " " + m.ID + " " + m.Label)
	for _, w := range want {
		if !slices.Contains(hay, w) {
			return false
		}
	}
	return true
}

func compareCatalogCandidates(a, b CatalogModel, native, normalized string, groupModels map[string]bool) int {
	// 1. Native provider first.
	aNative := native != "" && a.Provider == native
	bNative := native != "" && b.Provider == native
	if aNative != bNative {
		if aNative {
			return -1
		}
		return 1
	}
	// 2. Enabled model group member first.
	aGroup := groupModels[a.Provider+"/"+a.ID]
	bGroup := groupModels[b.Provider+"/"+b.ID]
	if aGroup != bGroup {
		if aGroup {
			return -1
		}
		return 1
	}
	// 3. Base model (no [1m] or thinking suffix) unless explicitly requested.
	aSuffixed := isSuffixedModel(a.ID, normalized)
	bSuffixed := isSuffixedModel(b.ID, normalized)
	if aSuffixed != bSuffixed {
		if !aSuffixed {
			return -1
		}
		return 1
	}
	// 4. Higher version numbers first.
	if c := compareVersionNumbers(a.ID, b.ID); c != 0 {
		return -c
	}
	// 5. Provider default first.
	if a.Default != b.Default {
		if a.Default {
			return -1
		}
		return 1
	}
	return cmp.Compare(a.Provider+"/"+a.ID, b.Provider+"/"+b.ID)
}

func isSuffixedModel(id, normalized string) bool {
	lower := strings.ToLower(id)
	for _, suf := range []string{"[1m]", "-low", "-medium", "-high", "-xhigh"} {
		if strings.HasSuffix(lower, suf) && !strings.Contains(normalized, strings.TrimPrefix(suf, "-")) {
			return true
		}
	}
	return false
}

func compareVersionNumbers(a, b string) int {
	av := extractInts(a)
	bv := extractInts(b)
	for i := 0; i < min(len(av), len(bv)); i++ {
		if av[i] != bv[i] {
			return cmp.Compare(av[i], bv[i])
		}
	}
	return cmp.Compare(len(av), len(bv))
}

func extractInts(s string) []int {
	parts := versionPartRe.FindAllString(s, -1)
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if n, err := strconv.Atoi(p); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func checkOverrideAvailability(ctx context.Context, tx pgx.Tx, account int64, host string, cand CatalogModel, preferredThinking string) (string, string, error) {
	if host != "" {
		why, err := catalogReason(ctx, tx, host, []modelNeed{{Provider: cand.Provider, Model: cand.ID, Who: "orchestrator"}})
		if err != nil {
			return "", "", err
		}
		if why != "" {
			return "", why, nil
		}
	}

	// Check model_group_candidates if this model is tracked in any model group for the account.
	rows, err := tx.Query(ctx, `SELECT eligible, coalesce(reason, ''), coalesce(thinking, '')
		FROM model_group_candidates
		WHERE account_id = $1 AND ($2 = '' OR host = $2) AND provider = $3 AND model = $4
		ORDER BY eligible DESC, score DESC NULLS LAST`, account, host, cand.Provider, cand.ID)
	if err != nil {
		return "", "", err
	}
	type candRow struct {
		eligible bool
		reason   string
		thinking string
	}
	groupRows, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (candRow, error) {
		var r candRow
		err := row.Scan(&r.eligible, &r.reason, &r.thinking)
		return r, err
	})
	if err != nil {
		return "", "", err
	}
	if len(groupRows) > 0 {
		for _, gr := range groupRows {
			if gr.eligible {
				thinking := pickOverrideThinking(cand, preferredThinking, gr.thinking)
				return thinking, "", nil
			}
		}
		reason := groupRows[0].reason
		if reason == "" {
			reason = "out of quota"
		}
		return "", fmt.Sprintf("%s/%s is unavailable (%s)", cand.Provider, cand.ID, reason), nil
	}

	// Not in a model group: check active usage meters for this provider on the host.
	if host != "" {
		var exhausted bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1
			FROM usage_active a
			JOIN usage_current c ON c.provider = a.provider AND c.account = a.account
            LEFT JOIN plan_fees f ON f.account_id=$3 AND f.provider=a.provider AND f.login=a.account
			WHERE a.host = $1 AND a.provider = $2
              AND f.limit_pct IS NULL -- hostModelReason checked custom limits on the model's active logins
              AND NOT c.stale AND c.remaining_pct <= model_group_reserve_pct()
		)`, host, cand.Provider, account).Scan(&exhausted)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", "", err
		}
		if exhausted {
			return "", fmt.Sprintf("%s/%s is out of quota", cand.Provider, cand.ID), nil
		}
	}

	return pickOverrideThinking(cand, preferredThinking, ""), "", nil
}

func pickOverrideThinking(cand CatalogModel, preferred, groupThinking string) string {
	// Antigravity encodes thinking level in the model ID itself.
	if cand.Provider == "antigravity" || len(cand.Thinking) == 0 {
		return ""
	}
	if preferred != "" && slices.Contains(cand.Thinking, preferred) {
		return preferred
	}
	if groupThinking != "" && slices.Contains(cand.Thinking, groupThinking) {
		return groupThinking
	}
	if cand.DefaultThinking != "" && slices.Contains(cand.Thinking, cand.DefaultThinking) {
		return cand.DefaultThinking
	}
	return ""
}

// ValidateManualModelOverride checks that an explicitly chosen provider/model from the run page
// model picker is enabled and available in the account's catalog.
func (e *Engine) ValidateManualModelOverride(ctx context.Context, tx pgx.Tx, account int64, host, provider, model string) (OrchestratorOverride, error) {
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if provider == "" && model == "" {
		return OrchestratorOverride{}, nil
	}
	if provider == "" || model == "" {
		return OrchestratorOverride{}, bad("both provider and model are required for a model override")
	}
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return OrchestratorOverride{}, err
	}
	if plans.IsDisabled(disabled, provider) {
		return OrchestratorOverride{}, bad("provider %s is disabled", provider)
	}
	catalog, err := loadAccountCatalog(ctx, tx, account, host)
	if err != nil {
		return OrchestratorOverride{}, err
	}
	var matched *CatalogModel
	for i := range catalog {
		if catalog[i].Provider == provider && catalog[i].ID == model {
			matched = &catalog[i]
			break
		}
	}
	if matched == nil {
		return OrchestratorOverride{}, bad("%s/%s is not in this host's model catalog", provider, model)
	}
	thinking, why, err := checkOverrideAvailability(ctx, tx, account, host, *matched, "")
	if err != nil {
		return OrchestratorOverride{}, err
	}
	if why != "" {
		return OrchestratorOverride{}, conflict("%s", why)
	}
	return OrchestratorOverride{Provider: matched.Provider, Model: matched.ID, Thinking: thinking}, nil
}

// RecordModelOverrideTx records a model_override run event linking to previous (when non-empty).
func (e *Engine) RecordModelOverrideTx(ctx context.Context, tx pgx.Tx, account int64, runID, previous, text string) error {
	var prev any
	if uuidRe.MatchString(previous) {
		prev = previous
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events(run_id, account_id, at, kind, text, continued_run_id)
		VALUES($1, $2, $3, 'model_override', $4, $5)`, runID, account, e.Now(), text, prev); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(runID))
	return err
}
