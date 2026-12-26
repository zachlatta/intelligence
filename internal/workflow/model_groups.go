package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// ModelGroup is a shared allowlist. Token stays when Name changes. A migration that changes a token
// keeps the old one in model_groups.token_aliases, which still names the group (modelGroupByToken).
type ModelGroup struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Token    string        `json:"token"`
	Revision int           `json:"revision"`
	Members  []ModelMember `json:"members"`
}

type ModelMember struct {
	Provider      string     `json:"provider"`
	Model         string     `json:"model"`
	Thinking      string     `json:"thinking"`
	Login         string     `json:"login"`
	LongWindow    string     `json:"longWindow"`
	EligibleUntil *time.Time `json:"eligibleUntil"`
	Enabled       bool       `json:"enabled"`
}

var tokenWords = regexp.MustCompile(`[^a-z0-9]+`)
var modelSetting = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,159}$`)

const maxModelMembers = 100

// GroupToken matches a model group's token in a step's text, such as {{s_tier_model}}; its submatch is the token
// without the braces.
var GroupToken = regexp.MustCompile(`\{\{([a-z][a-z0-9_]*_model)\}\}`)

func tokenBase(name string) string {
	s := strings.Trim(tokenWords.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if len(s) > 48 {
		s = strings.TrimRight(s[:48], "_")
	}
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "group_" + s
	}
	return strings.TrimRight(s, "_")
}

// SaveModelGroup creates or replaces a group. The account row serializes workflow references;
// the model lock serializes edits and allocations. An editor's revision protects its draft.
func (e *Engine) SaveModelGroup(ctx context.Context, account int64, id string, g ModelGroup) (ModelGroup, error) {
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var err error
		g, err = e.saveModelGroupTx(ctx, tx, account, id, g)
		return err
	})
	return g, err
}

func (e *Engine) saveModelGroupTx(ctx context.Context, tx pgx.Tx, account int64, id string, g ModelGroup) (ModelGroup, error) {
	g.Name = strings.TrimSpace(g.Name)
	if g.Name == "" || len(g.Name) > 100 {
		return g, bad("a model group needs a name, up to 100 characters")
	}
	if len(g.Members) > maxModelMembers {
		return g, bad("at most %d members per group", maxModelMembers)
	}
	if id != "" && !uuidRe.MatchString(id) {
		return g, ErrNotFound
	}
	err := func() error {
		var before ModelGroup
		if err := LockModelGroups(ctx, tx, account); err != nil {
			return err
		}
		var duplicate bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM model_groups
            WHERE account_id=$1 AND deleted_at IS NULL AND lower(name)=lower($2) AND id::text<>$3)`, account, g.Name, id).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			return conflict("A model group with this name already exists. Choose a different name.")
		}
		if id == "" {
			base := tokenBase(g.Name)
			for n := 1; ; n++ {
				g.Token = base + "_model"
				if n > 1 {
					g.Token = fmt.Sprintf("%s_%d_model", base, n)
				}
				var taken bool
				if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM model_groups WHERE account_id=$1 AND (token=$2 OR $2=ANY(token_aliases)))", account, g.Token).Scan(&taken); err != nil {
					return err
				}
				if !taken {
					break
				}
			}
			if err := tx.QueryRow(ctx, `INSERT INTO model_groups(account_id,name,token) VALUES($1,$2,$3) RETURNING id::text,revision`, account, g.Name, g.Token).Scan(&g.ID, &g.Revision); err != nil {
				return err
			}
		} else {
			var revision int
			if err := tx.QueryRow(ctx, `SELECT token,revision,name FROM model_groups WHERE id=$1 AND account_id=$2 AND deleted_at IS NULL`, id, account).Scan(&g.Token, &revision, &before.Name); errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
			if revision != g.Revision {
				return conflict("group changed; reload before saving")
			}
			g.ID = id
			g.Revision++
			if _, err := tx.Exec(ctx, "UPDATE model_groups SET name=$3,revision=$4 WHERE id=$1 AND account_id=$2", id, account, g.Name, g.Revision); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT provider,model,thinking,login,long_window,eligible_until,enabled FROM model_group_members WHERE group_id=$1 ORDER BY position`, id)
			if err != nil {
				return err
			}
			if before.Members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ModelMember]); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM model_group_members WHERE group_id=$1", id); err != nil {
				return err
			}
		}
		for i, m := range g.Members {
			if strings.TrimSpace(m.Login) == "" {
				return bad("Choose a plan/login for each model.")
			}
			if !modelSetting.MatchString(m.Provider) || !modelSetting.MatchString(m.Model) || (m.Thinking != "" && !modelSetting.MatchString(m.Thinking)) {
				return bad("invalid model launch settings")
			}
			var valid bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM provider_models p JOIN host_keys k ON k.host=p.host
     WHERE k.account_id=$1 AND p.provider=$2 AND p.id=$3 AND ((cardinality(p.thinking)=0 AND $4='') OR $4=ANY(p.thinking)))`, account, m.Provider, m.Model, m.Thinking).Scan(&valid)
			if err != nil {
				return err
			}
			if !valid {
				return bad("model or thinking level is not in an owned host's catalog")
			}
			// A gateway-only login has readings but no host source.
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_sources s JOIN host_keys k ON k.host=s.host
      JOIN usage_accounts a ON a.provider=s.provider AND a.account=s.account
      WHERE k.account_id=$1 AND s.provider=$2 AND s.account=$3)
      OR EXISTS(SELECT 1 FROM broker_provider_logins b JOIN usage_accounts a ON a.provider=b.provider AND a.account=b.login
      WHERE b.account_id=$1 AND b.provider=$2 AND b.login=$3)`, account, m.Provider, m.Login).Scan(&valid)
			if err != nil {
				return err
			}
			if !valid {
				return bad("plan login is not one of this account's observed logins")
			}
			if err := checkQuotaPool(ctx, tx, &m); err != nil {
				return err
			}
			g.Members[i] = m

			if _, err := tx.Exec(ctx, `INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window,eligible_until,enabled)
     VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, account, g.ID, i, m.Provider, m.Model, m.Thinking, m.Login, m.LongWindow, m.EligibleUntil, m.Enabled); err != nil {
				return err
			}
		}
		action, change := "model_group.create", modelGroupState(g)
		if id != "" {
			if err := excludeRemovedBrokerChoices(ctx, tx, account, before.Members, g); err != nil {
				return err
			}
			action = "model_group.update"
			change = map[string]any{"name": g.Name, "revision": g.Revision, "before": modelGroupState(before), "after": modelGroupState(g),
				"changed_fields": audit.ChangedFields(modelGroupState(before), modelGroupState(g))}
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  e.Now(),
			AccountID:  audit.AccountID(account),
			Action:     action,
			ObjectType: "model_group",
			ObjectID:   g.ID,
			Summary:    change,
		})
	}()
	return g, err
}

// modelGroupState is what of g its audit rows show: its name, and its members in order.
func modelGroupState(g ModelGroup) map[string]any {
	members := make([]string, len(g.Members))
	for i, m := range g.Members {
		members[i] = strings.TrimSpace(m.Provider+"/"+m.Model+" "+m.Thinking) + " on " + m.Login
		if m.EligibleUntil != nil {
			members[i] += " until " + m.EligibleUntil.UTC().Format(time.RFC3339)
		}
		if m.LongWindow != "" {
			members[i] += " (" + m.LongWindow + ")"
		}
		if !m.Enabled {
			members[i] += ", off"
		}
	}
	return map[string]any{"name": g.Name, "members": members}
}

// checkQuotaPool checks m's pool against usage, not model-name conventions: the user chooses the
// longest observed window of a pool, and the candidates view reads its shorter windows live.
// A disabled entry with no observed window is kept without one until usage is available.
func checkQuotaPool(ctx context.Context, tx pgx.Tx, m *ModelMember) error {
	rows, err := tx.Query(ctx, `SELECT window_id,coalesce(window_seconds,0) FROM usage_current
        WHERE provider=$1 AND account=$2`, m.Provider, m.Login)
	if err != nil {
		return err
	}
	type window struct {
		ID      string
		Seconds int
	}
	windows, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (window, error) {
		var w window
		err := row.Scan(&w.ID, &w.Seconds)
		return w, err
	})
	if err != nil {
		return err
	}
	seconds := 0
	for _, w := range windows {
		if w.ID == m.LongWindow {
			seconds = w.Seconds
		}
	}
	if seconds <= 0 {
		if !m.Enabled {
			m.LongWindow = ""
			return nil
		}
		return bad("Choose an observed quota pool, or disable this entry until usage is available.")
	}
	pool := func(id string) string { return id[:strings.LastIndexByte(id, '/')+1] }
	for _, w := range windows {
		if pool(w.ID) == pool(m.LongWindow) && w.Seconds > seconds {
			return bad("Choose the longest observed window in this quota pool.")
		}
	}
	return nil
}

func lockModels(ctx context.Context, tx pgx.Tx, account int64) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", account)
	return err
}

func (e *Engine) DeleteModelGroup(ctx context.Context, account int64, id string) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.deleteModelGroupTx(ctx, tx, account, id) })
}

func (e *Engine) deleteModelGroupTx(ctx context.Context, tx pgx.Tx, account int64, id string) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	if err := lockWorkflowAccount(ctx, tx, account); err != nil {
		return err
	}
	if err := lockModels(ctx, tx, account); err != nil {
		return err
	}
	var tokens []string
	var name string
	if err := tx.QueryRow(ctx, "SELECT token || token_aliases, name FROM model_groups WHERE id=$1 AND account_id=$2 AND deleted_at IS NULL", id, account).Scan(&tokens, &name); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	var used bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_versions v WHERE v.account_id=$1
    AND EXISTS(SELECT 1 FROM unnest($2::text[]) t WHERE position('{{'||t||'}}' in v.definition::text)>0 OR t=v.definition->'orchestrator'->>'modelGroup'
      OR (v.definition->'project'->>'mode'='match' AND t=v.definition->'project'->>'modelGroup'))
    AND (EXISTS(SELECT 1 FROM workflows w WHERE w.id=v.workflow_id AND w.version=v.version AND w.deleted_at IS NULL)
      OR EXISTS(SELECT 1 FROM workflow_runs r WHERE r.workflow_id=v.workflow_id AND r.version=v.version AND r.finished_at IS NULL)))`, account, tokens).Scan(&used); err != nil {
		return err
	}
	if used {
		return conflict("group token is used by a workflow or active run; remove those references first")
	}
	var schedule string
	err := tx.QueryRow(ctx, `SELECT name FROM workflow_schedules WHERE account_id=$1 AND status<>'ended' AND (orchestrator_model_group=ANY($2) OR pending_model->>'modelGroup'=ANY($2))
    ORDER BY name LIMIT 1`, account, tokens).Scan(&schedule)
	if err == nil {
		return conflict("group is the model of schedule “%s”; give that schedule another model first (/schedules)", schedule)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE account_id=$1 AND orchestrator_model_group=ANY($2) AND finished_at IS NULL)", account, tokens).Scan(&used); err != nil {
		return err
	}
	if used {
		return conflict("group is the orchestrator's model of an unfinished run; let it finish first")
	}
	var bot string
	err = tx.QueryRow(ctx, `SELECT slug FROM bots WHERE account_id=$1 AND deleted_at IS NULL AND (model_group_id=$2 OR bg_model_group_id=$2)
    ORDER BY slug LIMIT 1`, account, id).Scan(&bot)
	if err == nil {
		return conflict("group is the model of bot %s; give that bot another model first (/bots/%s, Soul & settings)", bot, bot)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE model_groups SET deleted_at=now() WHERE id=$1", id); err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt:  e.Now(),
		AccountID:  audit.AccountID(account),
		Action:     "model_group.delete",
		ObjectType: "model_group",
		ObjectID:   id,
		Summary:    map[string]any{"name": name},
	})
}

// modelGroupByToken is the account's live group that token names, now or before its token changed
// (token_aliases); pgx.ErrNoRows if none. SaveModelGroup never gives a group another's old token.
func modelGroupByToken(ctx context.Context, tx pgx.Tx, account int64, token string) (id string, revision int, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text,revision FROM model_groups
        WHERE account_id=$1 AND (token=$2 OR $2=ANY(token_aliases)) AND deleted_at IS NULL`, account, token).Scan(&id, &revision)
	return id, revision, err
}

// The caller holds the account row, as do group deletion and all workflow persistence paths.
// Run delivery only takes the model lock, so it can expand while holding a host's queue lock.
func validateModelTokens(ctx context.Context, tx pgx.Tx, account int64, d Definition) error {
	for _, n := range d.modelNeeds(account, true) {
		if n.Group != "" {
			if _, err := CheckModelGroup(ctx, tx, account, roleWords(n.Who), n.Group); err != nil {
				return err
			}
		}
	}
	for _, s := range d.Steps {
		for _, m := range GroupToken.FindAllStringSubmatch(s.Instructions, -1) {
			if _, _, err := modelGroupByToken(ctx, tx, account, m[1]); errors.Is(err, pgx.ErrNoRows) {
				return bad("unknown model token %s in step %s", m[0], s.Title)
			} else if err != nil {
				return err
			}
		}
	}
	return nil
}

// fillModels operates on saved instructions before user input is interpolated. A token
// in task text is literal; a group's tokens in one delivery, old or new, share a single allocation.
func (e *Engine) fillModels(ctx context.Context, tx pgx.Tx, r run, step int) (Definition, error) {
	d := r.Def
	d.Steps = append([]Step(nil), d.Steps...)
	text := d.Steps[step].Instructions
	suggested := map[string]modelSuggestion{} // by group id
	var notes []string
	for _, m := range GroupToken.FindAllStringSubmatch(text, -1) {
		group, _, err := modelGroupByToken(ctx, tx, r.Account, m[1])
		if err != nil && !errors.Is(err, pgx.ErrNoRows) { // suggestModel names an unknown token
			return d, err
		}
		msg, ok := suggested[group]
		if !ok {
			var exclude []string
			if r.quotaHeld() {
				if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(distinct x),'{}') FROM (
 SELECT unnest(exclude) x FROM workflow_model_suggestions WHERE run_id=$1 AND step=$2 AND group_id=$3 AND role=''
 UNION SELECT unnest(exclude) FROM workflow_model_waits WHERE run_id=$1 AND group_id=$3 AND resolved_at IS NULL
 ) routes`, r.ID, step, group).Scan(&exclude); err != nil {
					return d, err
				}
			}
			if msg, err = e.suggestModel(ctx, tx, r, step, m[1], exclude); err != nil {
				return d, err
			}
			suggested[group] = msg
			notes = append(notes, "- "+m[1]+": "+msg.Note)
		}
		text = strings.ReplaceAll(text, m[0], msg.Inline)
	}
	if len(notes) > 0 {
		text += "\n\nModel suggestions:\n" + strings.Join(notes, "\n")
	}
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return d, err
	}
	if rule := fleet.ProviderRule(disabled); rule != "" {
		text += "\n\n" + rule
	}
	d.Steps[step].Instructions = text
	return d, nil
}

// modelSuggestion is one allocation: Inline replaces the token; Note goes under Model suggestions.
type modelSuggestion struct {
	Inline, Note string
	Eligible     bool
	chosen       map[string]any
}

// suggestModel asks token's group for a model for one of step's workers.
func (e *Engine) suggestModel(ctx context.Context, tx pgx.Tx, r run, step int, token string, exclude []string) (modelSuggestion, error) {
	return e.suggestModelFor(ctx, tx, r, step, "", token, exclude)
}

// suggestModelFor asks token's group for a model for r's agent of role (startModel), or with none
// for one of step's workers, and records the answer.
func (e *Engine) suggestModelFor(ctx context.Context, tx pgx.Tx, r run, step int, role, token string, exclude []string) (modelSuggestion, error) {
	exclude = cleanExclude(exclude)
	if err := lockModels(ctx, tx, r.Account); err != nil {
		return modelSuggestion{}, err
	}
	group, revision, err := modelGroupByToken(ctx, tx, r.Account, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return modelSuggestion{}, bad("unknown model token %s", token)
	} else if err != nil {
		return modelSuggestion{}, err
	}
	candidates, err := groupCandidates(ctx, tx, r.Account, group, r.Host)
	if err != nil {
		return modelSuggestion{}, err
	}
	chosen, err := chooseCandidate(candidates, exclude)
	if err != nil {
		return modelSuggestion{}, err
	}
	switching, err := e.switchLogin(ctx, tx, r, candidates, exclude)
	if err != nil {
		return modelSuggestion{}, err
	}
	msg := "No eligible model in " + token + ". Do not ask Zach. Wait for model quota: poll " + suggestPollCommand(r.ID, token, exclude) + " every minute until an eligible model appears, or pause and Intelligence will resume this run when quota returns. Do not launch a worker on this suggestion."
	if switching != "" {
		msg = "No eligible model in " + token + " yet: " + switching + " Do not ask Zach. Refresh this suggestion in a minute with " + suggestPollCommand(r.ID, token, exclude) + ", or pause and Intelligence will resume this run when quota returns. Do not launch a worker on this suggestion."
	}
	inline := "no eligible model in " + token
	var provider, login, window any
	if chosen != nil {
		p := chosen["provider"].(string)
		inline = inlineChoice(chosen)
		msg = routeChoice(chosen) + ". Launch settings: " + launchSettings(chosen) + ". Ranked by available quota and time to reset; plan " + chosen["login"].(string) + "; " + meterRead(chosen) + ". Use these settings over generic model lists unless the task explicitly names another model."
		if role != "" {
			msg = fmt.Sprintf("The %s starts on %s, suggested by %s. Ranked by available quota and time to reset; plan %s; %s.",
				roleWords(role), routeChoice(chosen), token, candidateString(chosen, "login"), meterRead(chosen))
		}
		provider = p
		login = chosen["login"]
		window = chosen["long_window"]
	}
	snapshot, _ := json.Marshal(map[string]any{"candidates": candidates, "selected": chosen, "excluded": exclude})
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_model_suggestions(account_id,run_id,step,group_id,token,revision,provider,login,long_window,snapshot,message,exclude,host,role)
   VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id::text`, r.Account, r.ID, step, group, token, revision, provider, login, window, snapshot, msg, exclude, r.Host, role).Scan(&id); err != nil {
		return modelSuggestion{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text, suggestion_id)
		VALUES ($1, $2, $3, 'model_suggestion', $4, $5, $6)`, r.ID, r.Account, e.Now(), step, msg, id); err != nil {
		return modelSuggestion{}, err
	}
	if r.quotaHeld() && role == roleOrchestrator {
		// The replacement's own allocation must not close a worker's wait.
		return modelSuggestion{Inline: inline, Note: msg, Eligible: chosen != nil, chosen: chosen}, nil
	}
	if chosen == nil && len(candidates) > 0 {
		if err := e.openModelWaitFor(ctx, tx, r, step, role, group, token, exclude); err != nil {
			return modelSuggestion{}, err
		}
	} else if chosen != nil {
		resolved, err := e.resolveModelWait(ctx, tx, r.ID, "suggested")
		if err != nil {
			return modelSuggestion{}, err
		}
		if resolved {
			if err := e.refreshActivity(ctx, tx, r); err != nil {
				return modelSuggestion{}, err
			}
		}
	}
	return modelSuggestion{Inline: inline, Note: msg + " Suggestion " + id + ". Before another worker, refresh with intelligence workflow suggest --run " + r.ID + " " + token + ".", Eligible: chosen != nil, chosen: chosen}, nil
}

// SuggestModel records a new allocation without advancing the step.
func (e *Engine) SuggestModel(ctx context.Context, host, id, token string, exclude []string) (string, error) {
	if !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	var msg string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND r.host=$2 FOR UPDATE OF r", id, host))
		if err != nil {
			return err
		}
		if err := r.checkWriter(ctx); err != nil {
			return err
		}
		if r.Status != Running {
			return conflict("run is not running")
		}
		value, err := e.suggestModel(ctx, tx, r, r.Step, token, exclude)
		msg = value.Inline + "\n\n" + value.Note
		return err
	})
	return msg, err
}

// Login switches. cswap switches a host's Claude login for every Claude agent on it, so the
// server asks only when it clearly helps: the best candidate in the group needs a switch, and the
// host's active login has no eligible candidate within switchMargin points of it in any group.
// One request per host and provider per switchCooldown, which also stops two groups that prefer
// different logins from flapping. A switched-to login is handed out only once the host's usage
// report shows it active (the host sends one as soon as it switches).
const (
	switchMargin   = 30.0
	switchCooldown = "15 minutes"
	switchTTL      = 5 * time.Minute
)

// Broker-leased logins are all active at once (plan_host_auth), never needs_switch, so a host
// holding leases is never asked to switch.
//
// switchLogin requests a switch when it helps, and says what is pending for the group's best
// held login, or "" when nothing is.
func (e *Engine) switchLogin(ctx context.Context, tx pgx.Tx, r run, candidates []json.RawMessage, exclude []string) (string, error) {
	if r.Runtime == RuntimeContainer {
		// A V2 run's agents call through the gateway with its logins: switching its host's own
		// login would only disturb the host's other agents.
		return "", nil
	}
	var target map[string]any
	best := 0.0
	for _, raw := range candidates {
		var c map[string]any
		if err := json.Unmarshal(raw, &c); err != nil {
			return "", err
		}
		score, ok := c["score"].(float64)
		if !ok || (c["eligible"] != true && c["needs_switch"] != true) || slices.Contains(exclude, c["provider"].(string)+"/"+c["model"].(string)) {
			continue
		}
		if target == nil || score > best {
			target, best = c, score
		}
	}
	if target == nil || target["needs_switch"] != true {
		return "", nil
	}
	provider, login := target["provider"].(string), target["login"].(string)
	pending := func(id string) string {
		return fmt.Sprintf("Intelligence asked to switch %s's %s login to %s (command %s); a worker can use it once the host reports the switch.", r.Host, provider, login, id)
	}
	var recent, recentLogin, status, failure string
	err := tx.QueryRow(ctx, `SELECT id::text, args->>'login', status, error FROM commands WHERE host=$1 AND kind='switch_login' AND args->>'provider'=$2
        AND created_at > now() - interval '`+switchCooldown+`' ORDER BY created_at DESC LIMIT 1`, r.Host, provider).Scan(&recent, &recentLogin, &status, &failure)
	switch {
	case err == nil && recentLogin == login && (status == hostclient.CommandFailed || status == hostclient.CommandExpired):
		return fmt.Sprintf("Switching %s's %s login to %s failed (command %s: %s); Intelligence retries after %s.", r.Host, provider, login, recent, failure, switchCooldown), nil
	case err == nil && recentLogin == login:
		return pending(recent), nil
	case err == nil:
		return "", nil // cooling down after a switch to another login
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	var active string
	var activeBest *float64
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT account FROM usage_active WHERE host=$2 AND provider=$3 ORDER BY since DESC LIMIT 1),''),
        (SELECT max(score) FROM model_group_candidates WHERE account_id=$1 AND host=$2 AND provider=$3 AND eligible)`,
		r.Account, r.Host, provider).Scan(&active, &activeBest); err != nil {
		return "", err
	}
	if activeBest != nil && *activeBest > best-switchMargin {
		return "", nil
	}
	why := fmt.Sprintf("%s is the best choice for %s (score %.1f)", login, target["token"], best)
	if activeBest == nil {
		why += fmt.Sprintf("; the active login %s has no eligible model group entry", active)
	} else {
		why += fmt.Sprintf("; the active login %s scores at most %.1f", active, *activeBest)
	}
	args, _ := json.Marshal(hostclient.SwitchLoginArgs{Provider: provider, Login: login, From: active, Why: why})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.SwitchLoginKind, args, switchTTL, e.Now())
	if err != nil {
		return "", err
	}
	return pending(c.ID), nil
}
