package workflow

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans"
)

// modelNeed is a provider (and model, "" for its default) an agent a run starts must have on its
// host: the plan's orchestrator, and its project finder while the run has no project. With Group (a
// model group's token, of Account's) it is any model of that group that is eligible there.
type modelNeed struct {
	Provider, Model, Who, Group string
	Account                     int64
	InContainer                 bool // a V2 run's: its container's own daemon starts it
}

// modelNeeds are what a host needs to start a run of d: its orchestrator, and with finder its
// project finder (a matched project not chosen yet). account owns their model groups.
func (d Definition) modelNeeds(account int64, finder bool) []modelNeed {
	var needs []modelNeed
	need := func(who, group, provider, model string) {
		n := modelNeed{Provider: strings.TrimSpace(provider), Model: strings.TrimSpace(model), Who: who, Group: GroupRef(group), Account: account}
		if n.Provider != "" || n.Group != "" {
			needs = append(needs, n)
		}
	}
	need(roleOrchestrator, d.Orchestrator.ModelGroup, d.Orchestrator.Provider, d.Orchestrator.Model)
	if finder && d.Project.Mode == ProjectMatch {
		need(roleProjectFinder, d.Project.ModelGroup, d.Project.Provider, d.Project.Model)
	}
	return needs
}

// runModelNeeds are what r's host needs to start r: none once its orchestrator exists (an answer
// resuming it, or an email continuing it).
func runModelNeeds(r run) []modelNeed {
	if r.ResumeQueuedAt != nil || r.ContinuedRun != "" && r.Orchestrator != "" {
		return nil
	}
	return r.Def.normalized().modelNeeds(r.Account, !r.ProjectSelected)
}

// startingNeed is what the agent r is starting needs: its project finder or its orchestrator.
func (r run) startingNeed() (modelNeed, bool) {
	who := roleOrchestrator
	if r.Status == FindingProject {
		who = roleProjectFinder
	}
	for _, n := range r.Def.normalized().modelNeeds(r.Account, r.Status == FindingProject) {
		if n.Who == who {
			return n, true
		}
	}
	return modelNeed{}, false
}

// catalogReason says why host cannot start an agent of needs ("" when it can): its daemon refused
// the provider (provider_refusals of hosts.state, until the daemon restarts or reports that provider
// differently), its reported provider catalog (provider_models) lacks the model, or it has
// reported no catalog yet (a fresh host, before its daemon lists its providers). A need for a model
// group is a host with an eligible model of it.
func catalogReason(ctx context.Context, tx pgx.Tx, host string, needs []modelNeed) (string, error) {
	if len(needs) == 0 {
		return "", nil
	}
	for _, n := range needs {
		if n.Group == "" {
			if why, err := hostModelReason(ctx, tx, host, n); err != nil || why != "" {
				return why, err
			}
			continue
		}
		if g, err := groupOnHost(ctx, tx, host, n); err != nil || g.why != "" {
			return g.why, err
		}
	}
	return "", nil
}

// hostModelReason is catalogReason for one provider and model.
func hostModelReason(ctx context.Context, tx pgx.Tx, host string, n modelNeed) (string, error) {
	// A provider the deployment disables (settings.Provider) is refused at launch, failing the
	// run at once (DisabledProviderError): no host is waited for.
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return "", err
	}
	var known bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1)", host).Scan(&known); err != nil || !known {
		return "", err // a host that has never reported is refused where the run is made (ErrUnknownHost)
	}
	if plans.IsDisabled(disabled, n.Provider) {
		return "", nil
	}
	who := roleWords(n.Who)
	var refusal *string
	var listed, catalog bool
	var limitedAccount int64
	err = tx.QueryRow(ctx, `SELECT
		(SELECT f->>'error' FROM hosts h, LATERAL (SELECT h.state->'provider_refusals'->$2::text) r(f)
			WHERE h.name = $1 AND f IS NOT NULL AND `+refusalStands+`),
		EXISTS (SELECT 1 FROM provider_models p WHERE p.host = $1 AND p.provider = $2 AND ($3 = '' OR p.id = $3)),
		EXISTS (SELECT 1 FROM provider_models p WHERE p.host = $1),
        coalesce((SELECT k.account_id FROM host_keys k WHERE k.host=$1 AND EXISTS (
            SELECT FROM plan_fees f WHERE f.account_id=k.account_id AND f.provider=$2 AND f.limit_pct IS NOT NULL)),0)`, host, n.Provider, n.Model).Scan(&refusal, &listed, &catalog, &limitedAccount)
	if err != nil {
		return "", err
	}
	if refusal != nil {
		return fmt.Sprintf("%s refused provider %s for this run's %s (%s): waiting for a host that has it", host, n.Provider, who, oneLine(*refusal)), nil
	}
	what := "provider " + n.Provider
	if n.Model != "" {
		what = fmt.Sprintf("provider %s model %s", n.Provider, n.Model)
	}
	if !catalog {
		return fmt.Sprintf("%s has not reported its providers yet, so it cannot show it has %s, which this run's %s uses: waiting for a host that has it", host, what, who), nil
	}
	if !listed {
		return fmt.Sprintf("%s does not report %s, which this run's %s uses: waiting for a host that has it", host, what, who), nil
	}
	// Group candidates already check each login's windows. A capped
	// active login must not rule out the same model on a standby slot.
	if limitedAccount != 0 && n.Group == "" {
		return loginRefusal(ctx, tx, limitedAccount, host, n.Provider, n.Model, false, true)
	}
	return "", nil
}

// HostsWithModel are those of hosts (in order) that can start an agent of provider and model, by the
// rule runs are placed by (catalogReason).
func HostsWithModel(ctx context.Context, tx pgx.Tx, hosts []string, provider, model string) ([]string, error) {
	return capableHosts(ctx, tx, hosts, []modelNeed{{Provider: provider, Model: model}})
}

// refusalStands is the SQL condition that f, a refusal of provider $2 in the state of host h, still
// holds: the host's Paseo daemon has not restarted and reports the provider as it did when it refused it.
const refusalStands = `(f->>'daemon_started_at')::timestamptz IS NOT DISTINCT FROM h.started_at
	AND nullif(f->'catalog_entry', 'null') IS NOT DISTINCT FROM (SELECT p FROM jsonb_array_elements(h.providers) p WHERE p ->> 'name' = $2 LIMIT 1)`

// capableHosts are those of hosts (in order) that can start an agent of needs (catalogReason).
func capableHosts(ctx context.Context, tx pgx.Tx, hosts []string, needs []modelNeed) ([]string, error) {
	var out []string
	for _, h := range hosts {
		why, err := catalogReason(ctx, tx, h, needs)
		if err != nil {
			return nil, err
		}
		if why == "" {
			out = append(out, h)
		}
	}
	return out, nil
}

// missingProviderRe matches a start error that says the host's Paseo daemon has no usable provider
// by that name: one a retry there cannot fix.
var missingProviderRe = regexp.MustCompile(`(?i)provider\s+['"]?([a-z0-9._-]+)['"]?\s+is\s+(?:disabled|not\s+installed|not\s+enabled|not\s+found|not\s+configured|missing|unknown)|unknown\s+provider\s+['"]?([a-z0-9._-]+)`)

// missingProvider is the provider a start error says its host lacks, or "".
func missingProvider(msg string) string {
	m := missingProviderRe.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + m[2])
}

// recordProviderRefusal remembers that host's daemon refused provider with msg, as it reports that
// provider now, so placement and admission pass the host over for it (catalogReason). The caller
// locked the host's row before any run's: a report of the host takes them in that order.
func recordProviderRefusal(ctx context.Context, tx pgx.Tx, host, provider, msg string, at time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE hosts h SET state = h.state || jsonb_build_object('provider_refusals',
			coalesce(h.state->'provider_refusals', '{}') || jsonb_build_object($2::text, jsonb_build_object(
				'error', $3::text, 'at', $4::timestamptz, 'daemon_started_at', h.started_at,
				'catalog_entry', (SELECT p FROM jsonb_array_elements(h.providers) p WHERE p ->> 'name' = $2 LIMIT 1))))
		WHERE h.name = $1`, host, provider, oneLine(msg), at)
	return err
}

// providerRefused ends a start that failed because r's host has no usable provider (its daemon
// said so: missingProvider): a retry there cannot help, so there is none. The refusal is
// remembered for the host. A run for host auto goes back into the queue, which places it on
// another host that can run its models (replaceQueued, even when it was started by hand); with no such host, or on a named host,
// handled is false and msg is the one-line reason the caller fails the run with (empty when the
// agent's model group has another model for that host: the caller retries). The caller holds
// the host's row, its queue lock and r's row.
func (e *Engine) providerRefused(ctx context.Context, tx pgx.Tx, r run, provider, what, startErr, workspaceID string, at time.Time) (handled bool, msg string, _ error) {
	if err := recordProviderRefusal(ctx, tx, r.Host, provider, startErr, at); err != nil {
		return true, "", err
	}
	refused := fmt.Sprintf("%s: %s refused provider %s (%s)", what, r.Host, provider, oneLine(startErr))
	// A model group may have another member the host can start, now or when its quota returns.
	if n, ok := r.startingNeed(); ok && n.Group != "" {
		g, err := groupOnHost(ctx, tx, r.Host, n)
		if err != nil {
			return true, "", err
		}
		if g.why == "" || g.members > 0 {
			return false, "", nil
		}
	}
	if !r.HostAuto {
		return false, refused + "; not retried: install or enable it there, or run this on another host", nil
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return true, "", err
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.work(repos))
	if err != nil {
		return true, "", err
	}
	others := slices.DeleteFunc(hosts, func(h string) bool { return h == r.Host })
	if others, err = capableHosts(ctx, tx, others, runModelNeeds(r)); err != nil {
		return true, "", err
	}
	if len(others) == 0 {
		return false, refused + "; not retried: no other connected host of this account's can run it", nil
	}
	// Back into the queue, unstarted, so the queue may move it: whatever the host made goes.
	r.WorkspaceID = workspaceID
	if err := e.archiveRun(ctx, tx, r); err != nil {
		return true, "", err
	}
	reason := refused + "; not retried there: back in the queue for a host that has it"
	if err := e.event(ctx, tx, r, "requeued", nil, nil, reason); err != nil {
		return true, "", err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, queue_reason = $3, error = '', pending_command = NULL,
		launch_command = NULL, launched_at = NULL, dequeued_at = NULL, workspace_id = '', start_retries = 0,
		start_retry_at = NULL, start_retry_queued = false, updated_at = $4 WHERE id = $1`, r.ID, Queued, reason, at)
	return true, "", err
}
