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
// host: the plan's orchestrator, and its project finder while the run has no project.
type modelNeed struct{ Provider, Model, Who string }

// modelNeeds are what a host needs to start a run of d: its orchestrator, and with finder its
// project finder (a matched project not chosen yet).
func (d Definition) modelNeeds(finder bool) []modelNeed {
	var needs []modelNeed
	if p := strings.TrimSpace(d.Orchestrator.Provider); p != "" {
		needs = append(needs, modelNeed{Provider: p, Model: strings.TrimSpace(d.Orchestrator.Model), Who: "orchestrator"})
	}
	if finder && d.Project.Mode == ProjectMatch {
		if p := strings.TrimSpace(d.Project.Provider); p != "" {
			needs = append(needs, modelNeed{Provider: p, Model: strings.TrimSpace(d.Project.Model), Who: "project finder"})
		}
	}
	return needs
}

// runModelNeeds are what r's host needs to start r: none once its orchestrator exists (an answer
// resuming it, or an email continuing it).
func runModelNeeds(r run) []modelNeed {
	if r.ResumeQueuedAt != nil || r.ContinuedRun != "" && r.Orchestrator != "" {
		return nil
	}
	return r.Def.normalized().modelNeeds(!r.ProjectSelected)
}

// catalogReason says why host cannot start an agent of needs ("" when it can): its daemon refused
// the provider (host_provider_refusals, until the daemon restarts or reports that provider
// differently), its reported provider catalog (provider_models) lacks the model, or it has
// reported no catalog yet (a fresh host, before its daemon lists its providers).
func catalogReason(ctx context.Context, tx pgx.Tx, host string, needs []modelNeed) (string, error) {
	if len(needs) == 0 {
		return "", nil
	}
	// A provider the deployment disables (provider_plan_settings) is refused at launch, failing the
	// run at once (DisabledProviderError): no host is waited for.
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return "", err
	}
	var known bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1)", host).Scan(&known); err != nil || !known {
		return "", err // a host that has never reported is refused where the run is made (ErrUnknownHost)
	}
	for _, n := range needs {
		if plans.IsDisabled(disabled, n.Provider) {
			continue
		}
		var refusal *string
		var listed, catalog bool
		err := tx.QueryRow(ctx, `SELECT
			(SELECT f.error FROM host_provider_refusals f JOIN hosts h ON h.name = f.host
				WHERE f.host = $1 AND f.provider = $2 AND `+refusalStands+`),
			EXISTS (SELECT 1 FROM provider_models p WHERE p.host = $1 AND p.provider = $2 AND ($3 = '' OR p.id = $3)),
			EXISTS (SELECT 1 FROM provider_models p WHERE p.host = $1)`, host, n.Provider, n.Model).Scan(&refusal, &listed, &catalog)
		if err != nil {
			return "", err
		}
		if refusal != nil {
			return fmt.Sprintf("%s refused provider %s for this run's %s (%s): waiting for a host that has it", host, n.Provider, n.Who, oneLine(*refusal)), nil
		}
		what := "provider " + n.Provider
		if n.Model != "" {
			what = fmt.Sprintf("provider %s model %s", n.Provider, n.Model)
		}
		if !catalog {
			return fmt.Sprintf("%s has not reported its providers yet, so it cannot show it has %s, which this run's %s uses: waiting for a host that has it", host, what, n.Who), nil
		}
		if !listed {
			return fmt.Sprintf("%s does not report %s, which this run's %s uses: waiting for a host that has it", host, what, n.Who), nil
		}
	}
	return "", nil
}

// HostsWithModel are those of hosts (in order) that can start an agent of provider and model, by the
// rule runs are placed by (catalogReason).
func HostsWithModel(ctx context.Context, tx pgx.Tx, hosts []string, provider, model string) ([]string, error) {
	return capableHosts(ctx, tx, hosts, []modelNeed{{Provider: provider, Model: model}})
}

// refusalStands is the SQL condition (over f, a host_provider_refusals row, and h, its host) that
// the refusal still holds: the host's Paseo daemon has not restarted and reports f's provider as
// it did when it refused it.
const refusalStands = `f.daemon_started_at IS NOT DISTINCT FROM h.started_at
	AND f.catalog_entry IS NOT DISTINCT FROM (SELECT p FROM jsonb_array_elements(coalesce(h.providers, '[]'::jsonb)) p WHERE p ->> 'name' = f.provider LIMIT 1)`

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
// provider now, so placement and admission pass the host over for it (catalogReason).
func recordProviderRefusal(ctx context.Context, tx pgx.Tx, host, provider, msg string, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO host_provider_refusals (host, provider, error, at, daemon_started_at, catalog_entry)
		SELECT h.name, $2, $3, $4, h.started_at,
			(SELECT p FROM jsonb_array_elements(coalesce(h.providers, '[]'::jsonb)) p WHERE p ->> 'name' = $2 LIMIT 1)
		FROM hosts h WHERE h.name = $1
		ON CONFLICT (host, provider) DO UPDATE SET error = EXCLUDED.error, at = EXCLUDED.at,
			daemon_started_at = EXCLUDED.daemon_started_at, catalog_entry = EXCLUDED.catalog_entry`,
		host, provider, oneLine(msg), at)
	return err
}

// providerRefused ends a start that failed because r's host has no usable provider (its daemon
// said so: missingProvider): a retry there cannot help, so there is none. The refusal is
// remembered for the host. A run for host auto goes back into the queue, which places it on
// another host that can run its models (replaceQueued, even when it was started by hand); with no such host, or on a named host,
// handled is false and msg is the one-line reason the caller fails the run with. The caller holds
// the host's queue lock and r's row.
func (e *Engine) providerRefused(ctx context.Context, tx pgx.Tx, r run, provider, what, startErr, workspaceID string, at time.Time) (handled bool, msg string, _ error) {
	if err := recordProviderRefusal(ctx, tx, r.Host, provider, startErr, at); err != nil {
		return true, "", err
	}
	refused := fmt.Sprintf("%s: %s refused provider %s (%s)", what, r.Host, provider, oneLine(startErr))
	if !r.HostAuto {
		return false, refused + "; not retried: install or enable it there, or run this on another host", nil
	}
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil {
		return true, "", err
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.Account, repos)
	if err != nil {
		return true, "", err
	}
	others := slices.DeleteFunc(hosts, func(h string) bool { return h == r.Host })
	if others, err = finderRunHosts(ctx, tx, r, repos, others); err != nil {
		return true, "", err
	}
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
