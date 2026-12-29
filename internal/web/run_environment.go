package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// V2 run environments (README, Repository environments): the environment.yaml a run uses, as its
// host read it from origin before any agent of the run existed. The first one pinned is the run's
// for good: every later container of it, on any host, gets that one.

type runEnvironmentJSON struct {
	Pinned   bool    `json:"pinned"`
	Worked   bool    `json:"worked,omitempty"`
	Found    bool    `json:"found"`
	Commit   string  `json:"commit,omitempty"`
	Source   string  `json:"source,omitempty"`
	NoRoom   string  `json:"no_room,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int     `json:"memory_mb,omitempty"`
	// Without: the run was started without its environment.
	Without bool `json:"without,omitempty"`
}

// withoutEnvironment reports whether whoever started the run chose to start it without its
// repository's environment: its host then pins none, and looks for no file.
func withoutEnvironment(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, runID string) (without bool, err error) {
	err = q.QueryRow(ctx, `SELECT without_environment FROM workflow_runs WHERE id = $1`, runID).Scan(&without)
	return without, err
}

// The placement, including a refusal until the scheduler places the run again, is
// authoritative even when a host replays an older create command. The workspace
// and orchestrator survive a host loss even if its phase reports never arrived.
// A finder sets only project_agent_id and its container predates the pin.
const selectRunEnvironment = `SELECT true, e.found, e.commit_sha, e.source, coalesce(p.req_cpus, 0),
	coalesce(p.req_mem >> 20, 0), coalesce(p.queue_reason, ''),
	r.orchestrator_id <> '' OR r.workspace_id <> '' OR EXISTS (
		SELECT 1 FROM run_container_events c WHERE c.run_id = e.run_id
		AND c.at >= e.pinned_at AND c.phase IN ('setup', 'check', 'starting', 'ready'))
	FROM run_environments e JOIN workflow_runs r ON r.id = e.run_id
	LEFT JOIN run_placements p ON p.run_id = e.run_id AND p.host = $2
	WHERE e.run_id = $1`

func (e *runEnvironmentJSON) scan(row pgx.Row) error {
	return row.Scan(&e.Pinned, &e.Found, &e.Commit, &e.Source, &e.CPUs, &e.MemoryMB, &e.NoRoom, &e.Worked)
}

// pinnedRunEnvironment is POST /api/v2/runs/{id}/environment/pinned {"container_id"} with the
// container's run credential: {"pinned", "found", "commit", "source"}, pinned false for a run that
// has settled on none yet. A run started without its environment is settled on none.
func (a *app) pinnedRunEnvironment(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		without, err := withoutEnvironment(r.Context(), a.cfg.DB, runID)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if without {
			writeJSON(w, runEnvironmentJSON{Pinned: true, Without: true})
			return
		}
		var out runEnvironmentJSON
		if err := out.scan(a.cfg.DB.QueryRow(r.Context(), selectRunEnvironment, runID, host)); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, out)
	}
}

// pinRunEnvironment is POST /api/v2/runs/{id}/environment {"container_id", "generation", "found",
// "commit", "source"} with the container's run credential: the run uses source, the repository's
// environment.yaml at commit, or none (found false). A run that has one already keeps it, and the
// answer is always the one it has. Its services' memory is booked on the run's host with it;
// "no_room" says why that host cannot take them, and the run is then to be placed again. A file
// that does not parse is 400.
func (a *app) pinRunEnvironment(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			Found       bool   `json:"found"`
			Commit      string `json:"commit"`
			Source      string `json:"source"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) || (!in.Found && in.Source != "") {
			workflowMessage(w, http.StatusBadRequest, "want the full commit the environment was read at, and its source when it was found")
			return
		}
		env, err := runner.PinnedEnvironment{Found: in.Found, Commit: in.Commit, Source: in.Source}.Environment()
		if err != nil {
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return
		}
		runID := r.PathValue("id")
		cred, ok := a.runRoot(w, r, host, runID, in.ContainerID)
		if !ok {
			return
		}
		if cred.Generation != in.Generation {
			runCredentialError(w, runcreds.ErrStaleGeneration)
			return
		}
		definition, notApplied, mem := []byte("{}"), []string{}, int64(0)
		if env != nil {
			if definition, err = json.Marshal(env); err != nil {
				runCredentialError(w, err)
				return
			}
			notApplied = append(notApplied, env.NotApplied()...)
			mem = int64(env.ServicesMemoryMB()) << 20
		}
		var out runEnvironmentJSON
		err = pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			if without, err := withoutEnvironment(r.Context(), tx, runID); err != nil || without {
				out = runEnvironmentJSON{Pinned: true, Without: without}
				return err
			}
			made, err := tx.Exec(r.Context(), `INSERT INTO run_environments (run_id, account_id, found, commit_sha, source, definition, not_applied, services_mem, pinned_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (run_id) DO NOTHING`,
				runID, acct.ID, in.Found, in.Commit, in.Source, definition, notApplied, mem, a.now())
			if err != nil {
				return err
			}
			if made.RowsAffected() == 1 && env != nil && (mem > 0 || env.Resources != nil) {
				if err := scheduler.BookEnvironment(r.Context(), tx, runID, environmentRequest(*env), mem, a.now()); err != nil {
					return err
				}
			}
			return out.scan(tx.QueryRow(r.Context(), selectRunEnvironment, runID, host))
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		a.requestRepoSecrets(r.Context(), acct.ID, runID) // of the pinned file, whatever this container found
		writeJSON(w, out)
	}
}

func environmentRequest(env runner.Environment) scheduler.Request {
	if r := env.Resources; r != nil {
		return scheduler.Request{CPUs: r.CPUs, Mem: int64(r.MemoryMB) << 20, Disk: int64(r.DiskGB) << 30}
	}
	return scheduler.Request{}
}

// environmentPart is one part of a run's environment on its page: a service, the setup or the check.
type environmentPart struct{ Name, What, Took string }

// runEnvironmentView is a run's environment on its page, from what is recorded of it.
type runEnvironmentView struct {
	Commit     string
	Parts      []environmentPart
	NotApplied []string
	// Setup is where the newest container's setup started from, "from the saved copy: ..." or "from nothing:
	// ..." with why, as its setup phase has it (runner's startSetup); "" when that says nothing.
	Setup       string
	SetupReason string
	Secrets     []repositorySecret
	SecretsURL  string // where the owner grants them to the repository
}

// readRunCheckout is how run's newest container made its checkout, "from the saved copy in 14.2 s" say, as
// its ready phase has it (runner's checkoutDetail); "" when it says nothing.
func readRunCheckout(ctx context.Context, p *pgxpool.Pool, run string) (string, error) {
	var s string
	err := p.QueryRow(ctx, `SELECT substr(detail, length('checkout ') + 1) FROM run_container_events
		WHERE run_id = $1::uuid AND phase = 'ready' AND detail LIKE 'checkout %' ORDER BY id DESC LIMIT 1`, run).Scan(&s)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return s, err
}

// repositorySecret is one secret the run's environment asks for, and where it stands for the run
// (run_repository_secrets). It never has a value.
type repositorySecret struct {
	Name, Why, State string
	Requested        bool // the secret broker has the run's request
}

// Missing is whether the run gets nothing for it until the owner acts.
func (s repositorySecret) Missing() bool { return s.State != "granted" }

// Said is the state as the run's page shows it, on a badge.
func (s repositorySecret) Said() string {
	switch {
	case s.State == "not_registered":
		return "not registered yet"
	case s.State != "granted":
		return "not granted"
	case !s.Requested:
		return "granted, but this run did not get to ask for it"
	}
	return "granted"
}

// Missing are the environment's secrets that wait on the owner.
func (v runEnvironmentView) Missing() []repositorySecret {
	var out []repositorySecret
	for _, s := range v.Secrets {
		if s.Missing() {
			out = append(out, s)
		}
	}
	return out
}

func (v runEnvironmentView) MissingSecrets() int { return len(v.Missing()) }

// readRunEnvironment is run's environment as the page's reader may see it; nil for a run with none.
func readRunEnvironment(ctx context.Context, p *pgxpool.Pool, run string) (*runEnvironmentView, error) {
	var definition []byte
	v := &runEnvironmentView{}
	err := p.QueryRow(ctx, `SELECT commit_sha, definition, not_applied, coalesce(setup_build_reason, '') FROM run_environments WHERE run_id = $1::uuid AND found`, run).
		Scan(&v.Commit, &definition, &v.NotApplied, &v.SetupReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var e runner.Environment
	if err := json.Unmarshal(definition, &e); err != nil {
		return nil, err
	}
	// How long each part took in the run's newest container: to the phase after it.
	rows, err := p.Query(ctx, `SELECT phase, sum(extract(epoch FROM next - at))::float8 FROM (
			SELECT phase, at, lead(at) OVER (ORDER BY id) AS next, generation, max(generation) OVER () AS newest
			FROM run_container_events WHERE run_id = $1::uuid) e
		WHERE generation = newest AND phase IN ('services', 'setup', 'check') AND next IS NOT NULL GROUP BY phase`, run)
	if err != nil {
		return nil, err
	}
	took := map[string]string{}
	var phase string
	var seconds float64
	if _, err := pgx.ForEachRow(rows, []any{&phase, &seconds}, func() error {
		took[phase] = humanDuration(time.Duration(seconds * float64(time.Second)))
		return nil
	}); err != nil {
		return nil, err
	}
	err = p.QueryRow(ctx, `SELECT substr(detail, length('setup ') + 1) FROM run_container_events
		WHERE run_id = $1::uuid AND phase = 'setup' ORDER BY id DESC LIMIT 1`, run).Scan(&v.Setup)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	for i, s := range e.Services {
		part := environmentPart{Name: s.Name, What: fmt.Sprintf("service, up to %d MB", s.MemoryMB)}
		if i == 0 {
			part.Took = took[runner.PhaseServices] // they start together
		}
		v.Parts = append(v.Parts, part)
	}
	switch {
	case e.Setup != nil:
		v.Parts = append(v.Parts, environmentPart{"Setup", strings.Join(e.Setup.Run, "; "), took[runner.PhaseSetup]})
	case took[runner.PhaseSetup] != "":
		v.Parts = append(v.Parts, environmentPart{"Setup", runner.AgentsSetup, took[runner.PhaseSetup]})
	}
	if e.Check != nil {
		v.Parts = append(v.Parts, environmentPart{"Check", e.Check.Run, took[runner.PhaseCheck]})
	}
	repo := ""
	secrets, err := p.Query(ctx, `SELECT name, why, state, requested, coalesce(repo, '') FROM run_repository_secrets WHERE run_id = $1::uuid ORDER BY position`, run)
	if err != nil {
		return nil, err
	}
	var s repositorySecret
	if _, err := pgx.ForEachRow(secrets, []any{&s.Name, &s.Why, &s.State, &s.Requested, &repo}, func() error {
		v.Secrets = append(v.Secrets, s)
		return nil
	}); err != nil {
		return nil, err
	}
	v.SecretsURL = "/proxy-secrets#repos"
	if repo != "" {
		v.SecretsURL = "/proxy-secrets?repo=" + url.QueryEscape(repo) + "#repos"
	}
	return v, nil
}
