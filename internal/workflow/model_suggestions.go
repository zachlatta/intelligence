package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ModelRequest asks a model group for a model outside a workflow run (POST
// /api/model-suggestions, `intelligence workflow suggest <group>`, MCP suggest_model).
type ModelRequest struct {
	// Group is the group's token (s_tier_model, or one it had before, with or without {{ }}), its name
	// (ignoring case) or its id.
	Group string `json:"group"`
	// Host ranks that host's candidates; empty means the best candidate on any of the account's hosts.
	Host string `json:"host"`
	// Exclude skips provider/model routes.
	Exclude []string `json:"exclude"`
}

// ModelChoice is one recorded suggestion. When Eligible is false nothing was chosen and only the
// group fields, Host (if named) and Message are set.
type ModelChoice struct {
	SuggestionID string `json:"suggestionId"`
	GroupID      string `json:"groupId"`
	Group        string `json:"group"`
	Token        string `json:"token"`
	Eligible     bool   `json:"eligible"`
	Host         string `json:"host,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	Label        string `json:"label,omitempty"`
	Thinking     string `json:"thinking,omitempty"`
	Login        string `json:"login,omitempty"`
	// Launch is the agent launch flags, e.g. --provider claude/opus --mode bypassPermissions --thinking medium.
	Launch  string `json:"launch,omitempty"`
	Message string `json:"message"`
}

// groupCandidates reads a group's ranked candidates on host, or on every host of the account when
// host is empty, best first, with display labels for the model and login.
func groupCandidates(ctx context.Context, tx pgx.Tx, account int64, group, host string) ([]json.RawMessage, error) {
	rows, err := tx.Query(ctx, `SELECT to_jsonb(c) || jsonb_build_object(
        'model_label',coalesce(nullif(p.label,''),c.model), 'login_label',coalesce(nullif(a.label,''),c.login))
        FROM model_group_candidates c
        LEFT JOIN provider_models p ON p.host=c.host AND p.provider=c.provider AND p.id=c.model
        LEFT JOIN usage_accounts a ON a.provider=c.provider AND a.account=c.login
        WHERE c.account_id=$1 AND c.group_id=$2 AND ($3='' OR c.host=$3)
        ORDER BY c.eligible DESC,c.score DESC NULLS LAST,c.position,c.host,c.id`, account, group, host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
}

// chooseCandidate is the first eligible candidate whose route is not excluded, or nil.
func chooseCandidate(candidates []json.RawMessage, exclude []string) (map[string]any, error) {
	for _, raw := range candidates {
		var c map[string]any
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c["eligible"] == true && !slices.Contains(exclude, candidateRoute(c)) {
			return c, nil
		}
	}
	return nil, nil
}

func candidateString(c map[string]any, key string) string {
	s, _ := c[key].(string)
	return s
}

func candidateRoute(c map[string]any) string {
	return candidateString(c, "provider") + "/" + candidateString(c, "model")
}

// routeChoice is "provider/model (thinking)".
func routeChoice(c map[string]any) string {
	s := candidateRoute(c)
	if t := candidateString(c, "thinking"); t != "" {
		s += " (" + t + ")"
	}
	return s
}

// launchSettings is the chosen candidate's agent launch flags.
func launchSettings(c map[string]any) string {
	p := candidateString(c, "provider")
	s := "--provider " + candidateRoute(c) + " --mode " + agentMode(p)
	if t := candidateString(c, "thinking"); t != "" {
		s += " --thinking " + t
	}
	return s
}

// inlineChoice replaces a group token in step instructions:
// "Claude Opus 5.5 (Medium) via claude/opus --thinking medium on one".
func inlineChoice(c map[string]any) string {
	s := candidateString(c, "model_label")
	t := candidateString(c, "thinking")
	if t != "" {
		s += " (" + strings.ToUpper(t[:1]) + t[1:] + ")"
	}
	s += " via " + candidateRoute(c)
	if t != "" {
		s += " --thinking " + t
	}
	return s + " on " + candidateString(c, "login_label")
}

// SuggestGroupModel records a suggestion from a model group for an agent outside any run. It is
// charged to its quota pool like a run's, but opens no model wait, writes no run event and never
// asks a host to switch logins. requestedBy is host:<name>, session or mcp:<token id>.
func (e *Engine) SuggestGroupModel(ctx context.Context, account int64, requestedBy string, req ModelRequest) (ModelChoice, error) {
	var choice ModelChoice
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var err error
		choice, err = e.SuggestGroupModelTx(ctx, tx, account, requestedBy, req)
		return err
	})
	if err != nil {
		return ModelChoice{}, err
	}
	return choice, nil
}

// SuggestGroupModelTx is SuggestGroupModel in the caller's transaction tx, so the suggestion
// commits only with what it was for: a bot turn's start asks it (requestedBy bot:<bot id>) for the
// host it picked, and the suggestion is recorded only if the start is.
func (e *Engine) SuggestGroupModelTx(ctx context.Context, tx pgx.Tx, account int64, requestedBy string, req ModelRequest) (ModelChoice, error) {
	ref := strings.TrimSpace(req.Group)
	ref = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(ref, "{{"), "}}"))
	host := strings.TrimSpace(req.Host)
	exclude := cleanExclude(req.Exclude)
	if ref == "" {
		return ModelChoice{}, bad("group is required: a model group's token (such as s_tier_model), name or id")
	}
	if requestedBy == "" || requestedBy == "run" {
		return ModelChoice{}, errors.New("suggestion outside a run needs its requester")
	}
	var choice ModelChoice
	err := func() error {
		if host != "" {
			var owns bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_keys WHERE host=$1 AND account_id=$2)", host, account).Scan(&owns); err != nil {
				return err
			}
			if !owns {
				return bad("%s is not one of this account's hosts", host)
			}
		}
		if err := lockModels(ctx, tx, account); err != nil {
			return err
		}
		var revision int
		err := tx.QueryRow(ctx, `SELECT id::text, name, token, revision FROM model_groups
            WHERE account_id=$1 AND deleted_at IS NULL AND (token=$2 OR $2=ANY(token_aliases) OR lower(name)=lower($2) OR id::text=lower($2))
            ORDER BY (token=$2 OR $2=ANY(token_aliases)) DESC, (id::text=lower($2)) DESC LIMIT 1`, account, ref).Scan(&choice.GroupID, &choice.Group, &choice.Token, &revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return bad("no model group %q in this account: give a group's token, name or id (read model_groups)", ref)
		} else if err != nil {
			return err
		}
		candidates, err := groupCandidates(ctx, tx, account, choice.GroupID, host)
		if err != nil {
			return err
		}
		chosen, err := chooseCandidate(candidates, exclude)
		if err != nil {
			return err
		}
		choice.Host = host
		var provider, login, window any
		if chosen != nil {
			choice.Eligible = true
			choice.Host = candidateString(chosen, "host")
			choice.Provider = candidateString(chosen, "provider")
			choice.Model = candidateString(chosen, "model")
			choice.Label = candidateString(chosen, "model_label")
			choice.Thinking = candidateString(chosen, "thinking")
			choice.Login = candidateString(chosen, "login")
			choice.Launch = launchSettings(chosen)
			choice.Message = fmt.Sprintf("%s on %s, plan %s. Launch settings: %s. Ranked by available quota and time to reset; %s.",
				routeChoice(chosen), choice.Host, choice.Login, choice.Launch, meterRead(chosen))
			provider, login, window = choice.Provider, choice.Login, chosen["long_window"]
		} else {
			choice.Message = noEligibleModel(choice.Token, host, candidates, exclude)
		}
		snapshot, err := json.Marshal(map[string]any{"candidates": candidates, "selected": chosen, "excluded": exclude})
		if err != nil {
			return err
		}
		var recordedHost any
		if choice.Host != "" {
			recordedHost = choice.Host
		}
		return tx.QueryRow(ctx, `INSERT INTO workflow_model_suggestions(account_id,group_id,token,revision,provider,login,long_window,snapshot,message,exclude,host,requested_by)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id::text`,
			account, choice.GroupID, choice.Token, revision, provider, login, window, snapshot, choice.Message, exclude, recordedHost, requestedBy).Scan(&choice.SuggestionID)
	}()
	if err != nil {
		return ModelChoice{}, err
	}
	choice.Message += " Suggestion " + choice.SuggestionID + "."
	return choice, nil
}

// noEligibleModel says why nothing in the group can be suggested, naming up to three candidates'
// reasons.
func noEligibleModel(token, host string, candidates []json.RawMessage, exclude []string) string {
	where := "on any of this account's hosts"
	if host != "" {
		where = "on " + host
	}
	msg := "No eligible model in " + token + " " + where
	if len(candidates) == 0 {
		return msg + ": the group has no members a host reports. Add members in Plans → Model groups."
	}
	var reasons []string
	for _, m := range memberReasons(candidates, exclude) {
		reasons = append(reasons, fmt.Sprintf("%s on %s (%s): %s", m.route, m.login, m.host, m.why))
		if len(reasons) == 3 {
			break
		}
	}
	return msg + ": " + strings.Join(reasons, "; ") + ". Ask again in a few minutes; quota returns as windows reset."
}

// memberReason is why one candidate of a group (its provider/model, login and host) cannot be suggested.
type memberReason struct{ route, login, host, why string }

func memberReasons(candidates []json.RawMessage, exclude []string) []memberReason {
	var out []memberReason
	for _, raw := range candidates {
		var c map[string]any
		if json.Unmarshal(raw, &c) != nil {
			continue
		}
		why := candidateString(c, "reason")
		if slices.Contains(exclude, candidateRoute(c)) {
			why = "Excluded"
		} else if why == "" {
			why = "Not eligible"
		}
		out = append(out, memberReason{candidateRoute(c), candidateString(c, "login"), candidateString(c, "host"), why})
	}
	return out
}

// meterRead says when an eligible candidate's meter was read, and that it is a fallback when the
// group had only that old reading to go on.
func meterRead(c map[string]any) string {
	s := "meter read " + candidateString(c, "last_observed")
	if why := candidateString(c, "reason"); why != "" {
		s += " (" + strings.ToLower(why[:1]) + why[1:] + ": no newer reading, so its quota may be lower now)"
	}
	return s
}
