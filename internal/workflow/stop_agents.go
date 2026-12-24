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
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// agentsStopped is the kind of the event that says what stop_run_agents did for a run.
const agentsStopped = "agents_stopped"

// stopRunAgents queues the end of what V1 run r has working on its host: its orchestrator or
// project finder, every agent started from one, and the commands they left running
// (hostclient.StopRunAgentsArgs). keep, if any, is the orchestrator ending its own run: it ends its
// own turn. The caller never waits for the host, which has commandTTL to come back; what came of it
// is the run's agents_stopped event. A container run's agents go with their container.
func (e *Engine) stopRunAgents(ctx context.Context, tx pgx.Tx, r run, keep string) error {
	if r.Runtime == RuntimeContainer {
		return nil
	}
	var roots []string
	for _, id := range []string{r.Orchestrator, r.ProjectAgent} {
		if id != "" {
			roots = append(roots, id)
		}
	}
	if len(roots) == 0 {
		return nil // none has started, or its start has yet to be reported (stopLateStart)
	}
	rows, err := tx.Query(ctx, `SELECT agent_id FROM workflow_run_agents WHERE run_id = $1 AND host = $2 AND NOT archived
		ORDER BY captured_at DESC, agent_id LIMIT 500`, r.ID, r.Host)
	if err != nil {
		return err
	}
	known, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	args, err := json.Marshal(hostclient.StopRunAgentsArgs{RunID: r.ID, AgentIDs: roots, KeepAgent: keep,
		WorkspaceID: r.WorkspaceID, KnownAgents: known})
	if err != nil {
		return err
	}
	_, err = fleet.EnqueueTx(ctx, tx, r.Host, hostclient.StopRunAgentsKind, args, commandTTL, e.Now())
	return err
}

// stopLateStart stops the agent that command c started for a V1 run that was canceled or failed
// before the host reported the start: the run never knew it.
func (e *Engine) stopLateStart(ctx context.Context, tx pgx.Tx, c fleet.Command, res hostclient.CommandResult) error {
	if res.AgentID == "" || c.Status != hostclient.CommandSucceeded {
		return nil
	}
	var labels map[string]string
	switch c.Kind {
	case hostclient.CreateAgentKind:
		var a hostclient.CreateAgentArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return nil // not one of ours
		}
		labels = a.Labels
	case hostclient.CreateWorkspaceKind:
		var a hostclient.CreateWorkspaceArgs
		if err := json.Unmarshal(c.Args, &a); err != nil || a.Agent == nil {
			return nil
		}
		labels = a.Agent.Labels
	}
	runID := labels["intelligence.run"]
	if !uuidRe.MatchString(runID) {
		return nil
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Status != Canceled && r.Status != Failed || r.Orchestrator == res.AgentID || r.ProjectAgent == res.AgentID {
		return nil
	}
	// The host may report a result more than once.
	var asked bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = $2 AND created_at >= $3
		AND args->'agentIds' ? $4)`, c.Host, hostclient.StopRunAgentsKind, c.CreatedAt, res.AgentID).Scan(&asked); err != nil || asked {
		return err
	}
	r.Host, r.Orchestrator, r.ProjectAgent, r.WorkspaceID = c.Host, res.AgentID, "", res.WorkspaceID
	return e.stopRunAgents(ctx, tx, r, "")
}

// runAgentsStopped records in its run's history what stop_run_agents command c did, or that it
// failed or expired: once for each outcome, however often it is heard of. A result that comes after
// its expiry was recorded is another outcome.
func (e *Engine) runAgentsStopped(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var a hostclient.StopRunAgentsArgs
	if err := json.Unmarshal(c.Args, &a); err != nil || !uuidRe.MatchString(a.RunID) {
		return nil
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", a.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var recorded bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $1 AND kind = $2 AND at >= $3)`,
			r.ID, agentsStopped, c.FinishedAt).Scan(&recorded); err != nil || recorded {
			return err
		}
		text := stoppedText(c, res)
		if c.Status == hostclient.CommandFailed && strings.Contains(c.Error, "unknown command kind") {
			n, err := e.cancelKnownAgents(ctx, tx, r, c.Host, a)
			if err != nil {
				return err
			}
			text = fmt.Sprintf("%s runs an older client, so only the agents Intelligence knew of were told to stop (%d). "+
				"One that started later, and any command they left running, may still work there.", c.Host, n)
		}
		return e.event(ctx, tx, r, agentsStopped, nil, nil, text)
	})
}

// cancelKnownAgents does what it can of command a on a host whose client does not know
// stop_run_agents: an ordinary cancel_agent for each agent that Intelligence itself can tell is the
// run's, by the parents the host last reported. An agent that another run uses now is not.
func (e *Engine) cancelKnownAgents(ctx context.Context, tx pgx.Tx, r run, host string, a hostclient.StopRunAgentsArgs) (int, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE tree AS (
			SELECT id FROM unnest($2::text[]) AS root (id) WHERE NOT EXISTS (SELECT 1 FROM workflow_runs o
				WHERE o.host = $1 AND o.id <> $3 AND o.finished_at IS NULL AND root.id IN (o.orchestrator_id, o.project_agent_id))
			UNION
			SELECT a.id FROM agents a JOIN tree t ON a.parent_id = t.id
			WHERE a.host = $1 AND NOT EXISTS (SELECT 1 FROM workflow_runs o
				WHERE o.host = $1 AND o.id <> $3 AND a.id IN (o.orchestrator_id, o.project_agent_id))
		) SELECT id FROM tree WHERE id <> $4 ORDER BY id`, host, a.AgentIDs, r.ID, a.KeepAgent)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		args, _ := json.Marshal(hostclient.AgentArgs{AgentID: id})
		if _, err := fleet.EnqueueTx(ctx, tx, host, hostclient.CancelAgentKind, args, commandTTL, e.Now()); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// stoppedText is the one plain line a run's history has for what became of command c.
func stoppedText(c fleet.Command, res hostclient.CommandResult) string {
	const still = "They may still be working there: look at this run's agents in Paseo."
	switch {
	case c.Status == hostclient.CommandExpired && c.SentAt.IsZero():
		return fmt.Sprintf("Could not stop this run's agents: %s did not connect within %s. %s", c.Host, ttlText(c), still)
	case c.Status == hostclient.CommandExpired:
		return fmt.Sprintf("%s did not say within %s whether it stopped this run's agents. %s", c.Host, ttlText(c), still)
	case c.Status != hostclient.CommandSucceeded || res.StopRun == nil:
		why := strings.TrimSuffix(strings.Join(strings.Fields(c.Error), " "), ".")
		if why == "" {
			why = "it gave no reason"
		}
		return fmt.Sprintf("%s could not stop this run's agents: %s. %s", c.Host, clipRunes(why, 300), still)
	}
	s := res.StopRun
	var b strings.Builder
	switch {
	case s.Agents == 0 && s.Processes == 0 && len(s.NotStopped) == 0:
		b.WriteString("None of this run's agents was still working.")
	case s.Agents > 0 && s.Processes > 0:
		fmt.Fprintf(&b, "Stopped %s and %s they left running.", count(s.Agents, "agent", "agents"), count(s.Processes, "process", "processes"))
	case s.Processes > 0:
		fmt.Fprintf(&b, "Stopped %s this run's agents left running.", count(s.Processes, "process", "processes"))
	default:
		fmt.Fprintf(&b, "Stopped %s.", count(s.Agents, "agent", "agents"))
	}
	if len(s.NotStopped) > 0 {
		b.WriteString(" Could not stop: " + few(s.NotStopped) + ".")
	}
	if len(s.LeftAlone) > 0 {
		b.WriteString(" Left alone: " + few(s.LeftAlone) + ".")
	}
	if s.ProcessesUnchecked {
		b.WriteString(" Commands they left running were not looked for on this host.")
	}
	return b.String()
}

func ttlText(c fleet.Command) string {
	if d := c.ExpiresAt.Sub(c.CreatedAt); d != time.Hour {
		return d.Round(time.Minute).String()
	}
	return "an hour"
}

func count(n int, one, many string) string { return fmt.Sprintf("%d %s", n, plural(n, one, many)) }

// few joins the first of list, and says how many more there are.
func few(list []string) string {
	const most = 6
	if len(list) <= most {
		return strings.Join(list, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(list[:most], "; "), len(list)-most)
}

// ReconcileAgentStops records the stops whose outcome no host reported (they expired) or that a
// server restart missed. Commands older than a few hours were reconciled long ago.
func (e *Engine) ReconcileAgentStops(ctx context.Context) error {
	at := e.Now()
	rows, err := e.p.Query(ctx, `SELECT c.id::text FROM hosts h JOIN commands c ON c.host = h.name AND c.created_at > $1::timestamptz - interval '3 hours'
		WHERE c.kind = $2 AND (c.finished_at IS NOT NULL OR c.expires_at <= $1)
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = (c.args->>'runId')::uuid AND e.kind = $3
		    AND e.at >= coalesce(c.finished_at, c.expires_at))
		ORDER BY c.created_at LIMIT 100`, at, hostclient.StopRunAgentsKind, agentsStopped)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := e.reg.ExpireCommands(ctx, ids, at); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := e.CommandUpdated(ctx, id); err != nil {
			failures = append(failures, fmt.Errorf("agent stop %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}
