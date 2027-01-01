package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// The models a run's own agents start on. A workflow (or a schedule, for its runs) gives its
// orchestrator, and its project finder, a fixed model or a model group. A group is asked each time
// that agent starts (startModel), as a step's token is for its workers. While it has no eligible
// model on the run's host the agent is not started: a V1 run waits in its host's queue, as for a
// provider its host lacks (catalogReason), and a V2 run waits in its container
// (startWaitingContainers). Either way a workflow_model_waits row of the agent's role is open.

// The agents of a run that start on a model of their own (workflow_model_suggestions.role).
const (
	roleOrchestrator  = "orchestrator"
	roleProjectFinder = "project_finder"
)

func roleWords(role string) string { return strings.ReplaceAll(role, "_", " ") }

// GroupRef is the token in a definition's or a schedule's modelGroup: a step's {{token}} names the same group.
func GroupRef(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "{{"), "}}"))
}

// checkOneModel refuses a model group beside any fixed model setting.
func checkOneModel(who, group, provider, model, thinking, tier string) error {
	if GroupRef(group) == "" || strings.TrimSpace(provider+model+thinking+tier) == "" {
		return nil
	}
	return fmt.Errorf("%s: give a modelGroup or a provider, model, thinking and serviceTier, not both", who)
}

// CheckModelGroup refuses a token that names none of account's model groups, and gives the group's
// token now for one it had before; who says what would use it.
func CheckModelGroup(ctx context.Context, tx pgx.Tx, account int64, who, token string) (now string, err error) {
	id, _, err := modelGroupByToken(ctx, tx, account, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", bad("unknown model group %q for the %s: give a group's token, such as s_tier_model (read model_groups)", token, who)
	}
	if err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx, "SELECT token FROM model_groups WHERE id=$1", id).Scan(&now)
	return now, err
}

type candidateMemoKey struct{}

// withCandidateMemo has placement and admission checks under ctx read each model group's candidates
// once: a pass asks for every queued run, on every host it may use. What a start is given is always
// read afresh (suggestModelFor).
func withCandidateMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, candidateMemoKey{}, map[string][]json.RawMessage{})
}

// hostCandidates are group's candidates on host, best first.
func hostCandidates(ctx context.Context, tx pgx.Tx, account int64, group, host string) ([]json.RawMessage, error) {
	memo, _ := ctx.Value(candidateMemoKey{}).(map[string][]json.RawMessage)
	all, ok := memo[group]
	if !ok {
		only := host
		if memo != nil {
			only = ""
		}
		var err error
		if all, err = groupCandidates(ctx, tx, account, group, only); err != nil {
			return nil, err
		}
		if memo != nil {
			memo[group] = all
		}
	}
	var out []json.RawMessage
	for _, raw := range all {
		var c struct{ Host string }
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c.Host == host {
			out = append(out, raw)
		}
	}
	return out, nil
}

// groupState is how need's model group stands on a host.
type groupState struct {
	id      string
	refused []string // members' routes the host cannot start (hostModelReason)
	members int      // members the host can start, whatever their quota
	why     string   // why no member can start there now; "" when one can
	raw     []json.RawMessage
}

// groupOnHost says whether host can start an agent of n's group now, and if not why.
func groupOnHost(ctx context.Context, tx pgx.Tx, host string, n modelNeed) (groupState, error) {
	var g groupState
	var name string
	err := tx.QueryRow(ctx, "SELECT id::text, name FROM model_groups WHERE account_id=$1 AND (token=$2 OR $2=ANY(token_aliases)) AND deleted_at IS NULL", n.Account, n.Group).Scan(&g.id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		g.why = fmt.Sprintf("model group %s, which this run's %s uses, no longer exists", n.Group, roleWords(n.Who))
		return g, nil
	}
	if err != nil {
		return g, err
	}
	if g.raw, err = hostCandidates(ctx, tx, n.Account, g.id, host); err != nil {
		return g, err
	}
	var reasons []string
	for _, raw := range g.raw {
		var c map[string]any
		if err := json.Unmarshal(raw, &c); err != nil {
			return g, err
		}
		why := ""
		if !n.InContainer { // a V2 run's container has a Paseo daemon of its own
			if why, err = hostModelReason(ctx, tx, host, modelNeed{Group: n.Group, Provider: candidateString(c, "provider"), Model: candidateString(c, "model"), Who: n.Who}); err != nil {
				return g, err
			}
		}
		switch {
		case why != "":
			g.refused = append(g.refused, candidateRoute(c))
			why = "the host does not have it"
		case c["eligible"] == true:
			return g, nil // the first eligible one is what a start is given
		default:
			g.members++
			why = candidateString(c, "reason")
		}
		if len(reasons) < 3 {
			reasons = append(reasons, fmt.Sprintf("%s on %s: %s", candidateRoute(c), candidateString(c, "login"), why))
		}
	}
	if len(g.raw) == 0 {
		reasons = []string{"the group has no models"}
	}
	g.why = fmt.Sprintf("waiting for model quota: no eligible model in %s on %s for this run's %s (%s)", name, host, roleWords(n.Who), strings.Join(reasons, "; "))
	return g, nil
}

// noModelError says a run's agent was not started because its model group has nothing eligible.
type noModelError struct {
	need  modelNeed
	group groupState
}

func (e *noModelError) Error() string { return e.group.why }

// launchModel is what one of a run's own agents is started on.
type launchModel struct{ Provider, Model, Thinking, ServiceTier string }

// startModel is the model r's agent of role starts on now: the fixed one its workflow gives it, or
// what its group suggests, recorded on the run. With nothing eligible it is a noModelError, for the
// caller to roll back and wait on (startAttempt, startInContainer).
func (e *Engine) startModel(ctx context.Context, tx pgx.Tx, r run, role string) (launchModel, error) {
	group, fixed := GroupRef(r.Def.Orchestrator.ModelGroup), launchModel{r.Def.Orchestrator.Provider, r.Def.Orchestrator.Model, r.Def.Orchestrator.Thinking, r.Def.Orchestrator.ServiceTier}
	if role == roleProjectFinder {
		p := r.Def.Project
		group, fixed = GroupRef(p.ModelGroup), launchModel{p.Provider, p.Model, p.Thinking, p.ServiceTier}
	}
	if group == "" {
		return fixed, nil
	}
	if err := lockModels(ctx, tx, r.Account); err != nil {
		return launchModel{}, err
	}
	need := modelNeed{Group: group, Who: role, Account: r.Account, InContainer: r.Runtime == RuntimeContainer}
	g, err := groupOnHost(withCandidateMemo(ctx), tx, r.Host, need) // a memo of its own: nothing read before the lock
	if err != nil {
		return launchModel{}, err
	}
	if g.why != "" {
		return launchModel{}, &noModelError{need, g}
	}
	s, err := e.suggestModelFor(ctx, tx, r, max(r.Step, 0), role, group, g.refused)
	if err != nil {
		return launchModel{}, err
	}
	if !s.Eligible {
		g.why = "waiting for model quota: " + s.Inline
		return launchModel{}, &noModelError{need, g}
	}
	return launchModel{Provider: candidateString(s.chosen, "provider"), Model: candidateString(s.chosen, "model"), Thinking: candidateString(s.chosen, "thinking")}, nil
}

// checkStartModels keeps r's start wait in step with its model groups as the queue looks at it: one
// is open while a group r needs has nothing on its host (and the host is asked to switch login when
// that helps), and none once it does. It returns why r waits for a model, or "".
func (e *Engine) checkStartModels(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	grouped := false
	for _, n := range runModelNeeds(r) {
		if n.Group == "" {
			continue
		}
		grouped = true
		g, err := groupOnHost(ctx, tx, r.Host, n)
		if err != nil {
			return "", err
		}
		if g.why != "" {
			return e.waitForStartModel(ctx, tx, r, n, g)
		}
	}
	if !grouped {
		return "", nil
	}
	tag, err := tx.Exec(ctx, `UPDATE workflow_model_waits SET resolved_at=$2, resolved_reason='eligible' WHERE run_id=$1 AND resolved_at IS NULL AND role<>''`, r.ID, e.Now())
	if err != nil || tag.RowsAffected() == 0 {
		return "", err
	}
	return "", e.refreshActivity(ctx, tx, r)
}

// waitForStartModel opens (or keeps) r's wait for n's group, which stands as g on its host, asks that
// host to switch login when that helps, and returns why r waits.
func (e *Engine) waitForStartModel(ctx context.Context, tx pgx.Tx, r run, n modelNeed, g groupState) (string, error) {
	if g.id == "" {
		return g.why, nil
	}
	switching, err := e.switchLogin(ctx, tx, r, g.raw, g.refused)
	if err != nil {
		return g.why, err
	}
	if switching != "" {
		g.why += ". " + switching
	}
	return g.why, e.openModelWaitFor(ctx, tx, r, max(r.Step, 0), n.Who, g.id, n.Group, g.refused)
}

// holdForModel has r, whose start was rolled back for want of a model, wait in its host's queue: a
// start retry unspent and due again now, any other run queued. The caller holds the host's queue
// lock and r's row.
func (e *Engine) holdForModel(ctx context.Context, tx pgx.Tx, r run, no *noModelError) error {
	why, err := e.waitForStartModel(ctx, tx, r, no.need, no.group)
	if err != nil {
		return err
	}
	if r.StartRetryAt != nil {
		return e.holdRetryForModel(ctx, tx, r, why, e.Now())
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2, queue_reason=$3, admission_reason='', pending_command=NULL, launch_command=NULL,
		launched_at=NULL, dequeued_at=NULL, updated_at=$4 WHERE id=$1`, r.ID, Queued, why, e.Now()); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "queued", nil, nil, why)
}

// holdRetryForModel keeps r's due start retry in the queue, unspent, while its group has no model:
// due again at, so it never counts as overdue for want of quota.
func (e *Engine) holdRetryForModel(ctx context.Context, tx pgx.Tx, r run, why string, at time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_queued=true, start_retry_at=$3, queue_reason=$2 WHERE id=$1`, r.ID, why, at)
	return err
}

// startInContainer starts V2 run r's next agent in its ready container: the project finder while it
// has no project, else the orchestrator. With no eligible model in that agent's group the run waits
// there, and startWaitingContainers starts it.
func (e *Engine) startInContainer(ctx context.Context, tx pgx.Tx, r run) error {
	status := StartingOrchestrator
	if !r.ProjectSelected {
		status = FindingProject
	}
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		if !r.ProjectSelected {
			return e.startFinder(ctx, sp, r)
		}
		if r.Def.IsDirect() {
			return e.startDirectRun(ctx, sp, r)
		}
		return e.startOrchestrator(ctx, sp, r, r.Repo)
	})
	var no *noModelError
	if !errors.As(err, &no) {
		return err
	}
	waiting, err := hasOpenModelWait(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	why, err := e.waitForStartModel(ctx, tx, r, no.need, no.group)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2, pending_command=NULL, updated_at=$3 WHERE id=$1`, r.ID, status, e.Now()); err != nil {
		return err
	}
	if waiting {
		return nil
	}
	return e.event(ctx, tx, r, "model_wait", nil, nil, "Its container is ready; "+why)
}

// startWaitingContainers starts the agents of V2 runs that wait in their ready containers for a
// model, now that their group has one.
func (e *Engine) startWaitingContainers(ctx context.Context) error {
	const waits = `r.runtime='container' AND r.status IN ('finding_project','starting') AND r.pending_command IS NULL
		AND EXISTS (SELECT 1 FROM workflow_model_waits w WHERE w.run_id=r.id AND w.role<>'' AND w.resolved_at IS NULL)
		AND EXISTS (SELECT 1 FROM containers rc WHERE rc.run_id=r.id AND rc.current AND rc.host=r.host AND rc.status='ready')`
	rows, err := e.p.Query(ctx, "SELECT r.id::text FROM workflow_runs r WHERE "+waits+" ORDER BY r.created_at, r.id LIMIT 100")
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND "+waits+" FOR UPDATE OF r SKIP LOCKED", id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := e.startInContainer(ctx, tx, r); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
			return err
		}); err != nil {
			failures = append(failures, fmt.Errorf("start waiting container run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}
