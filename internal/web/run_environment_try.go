package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// Environment tries (README, Repository environments, Trying a file). A run's host calls these with
// its host key and the run credential, which the run's container never holds: its agents ask the host
// for a try and cannot say how one went.

// tryReportMargin is how much longer than its limit a try stays booked, for its host to remove it
// and say how it ended.
const tryReportMargin = 5 * time.Minute

// startEnvironmentTry is POST /api/v2/runs/{id}/environment/tries {"container_id", "generation",
// "commit", "source"}: the run's host is about to try commit, whose environment file is source. It
// records the try and books its memory, and answers {"id", "memory_mb", "cpus", "limit_seconds"};
// {"no_room"} says why the host cannot take it now, and nothing is booked. A host runs one try of a
// run at a time, so one still open is over.
func (a *app) startEnvironmentTry(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			Commit      string `json:"commit"`
			Source      string `json:"source"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) {
			workflowMessage(w, http.StatusBadRequest, "want the full id of the commit to try")
			return
		}
		env, err := runner.ParseEnvironment([]byte(in.Source))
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
		out := map[string]any{}
		err = pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			now := a.now()
			if _, err := tx.Exec(r.Context(), `UPDATE run_environment_tries SET result = 'interrupted', finished_at = $2, error = 'the host started another'
				WHERE run_id = $1 AND finished_at IS NULL`, runID, now); err != nil {
				return err
			}
			services := int64(env.ServicesMemoryMB()) << 20
			cpus, own, noRoom, err := scheduler.TryRoom(r.Context(), tx, runID, services, now)
			if err != nil || noRoom != "" {
				out["no_room"] = noRoom
				return err
			}
			limit := runner.TryLimit(env)
			var id string
			if err := tx.QueryRow(r.Context(), `INSERT INTO run_environment_tries (run_id, account_id, host, container_id, generation, commit_sha,
				fingerprint, mem, started_at, expires_at, source) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
				runID, acct.ID, host, in.ContainerID, in.Generation, in.Commit, runner.EnvironmentFingerprint(in.Source), own+services,
				now, now.Add(limit+tryReportMargin), in.Source).Scan(&id); err != nil {
				return err
			}
			out["id"], out["memory_mb"], out["cpus"], out["limit_seconds"] = id, own>>20, cpus, int64(limit/time.Second)
			return nil
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, out)
	}
}

// finishEnvironmentTry is POST /api/v2/runs/{id}/environment/tries/{try}/finish {"container_id",
// "result": "passed"|"failed"|"error"|"interrupted", "error", "phases"}: how the try ended, once. A
// try that is over already keeps what it has (409).
func (a *app) finishEnvironmentTry(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string            `json:"container_id"`
			Result      string            `json:"result"`
			Error       string            `json:"error"`
			Phases      []runner.TryPhase `json:"phases"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		try, known := r.PathValue("try"), false
		switch in.Result {
		case runner.TryPassed, runner.TryFailed, runner.TryError, runner.TryInterrupted:
			known = true
		}
		if !known || !uuidPattern.MatchString(try) || len(in.Phases) > 20 || len(in.Error) > 16<<10 {
			workflowMessage(w, http.StatusBadRequest, "want a try's id, its result and its phases")
			return
		}
		if err := agenttext.Validate(in.Error); err != nil {
			in.Error = "(withheld: " + err.Error() + ")"
		}
		if in.Phases == nil {
			in.Phases = []runner.TryPhase{}
		}
		phases, err := json.Marshal(in.Phases)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		done, err := a.cfg.DB.Exec(r.Context(), `UPDATE run_environment_tries SET result = $4, error = $5, phases = $6, finished_at = $7
			WHERE id = $1 AND run_id = $2 AND container_id = $3 AND finished_at IS NULL`, try, runID, in.ContainerID, in.Result, in.Error, phases, a.now())
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if done.RowsAffected() == 0 {
			workflowMessage(w, http.StatusConflict, "no such try of this container is running")
			return
		}
		writeJSON(w, map[string]string{"id": try, "result": in.Result})
	}
}

// passedEnvironmentTry is POST /api/v2/runs/{id}/environment/tries/passed {"container_id", "commit",
// "land_request"}: for a land of commit, the "fingerprint" of the environment file that passed a
// try of this run at exactly that commit ("" for none), and "revert" for a land that reverts a
// failed deploy, which may put an earlier file back untried.
func (a *app) passedEnvironmentTry(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Commit      string `json:"commit"`
			LandRequest int64  `json:"land_request"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) {
			workflowMessage(w, http.StatusBadRequest, "want a full commit id")
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		var out struct {
			Fingerprint string `json:"fingerprint"`
			Revert      bool   `json:"revert"`
		}
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT coalesce((SELECT fingerprint FROM run_environment_tries
				WHERE run_id = $1 AND commit_sha = $2 AND result = 'passed' ORDER BY started_at DESC LIMIT 1), ''),
			EXISTS (SELECT 1 FROM repo_land_requests WHERE id = $3 AND run_id = $1 AND sha = $2 AND kind = 'revert')`,
			runID, in.Commit, in.LandRequest).Scan(&out.Fingerprint, &out.Revert); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, out)
	}
}

// startEnvironmentChecks is POST /api/v2/runs/{id}/environment/checks {"container_id", "commit"}: the
// host is about to run the checks of commit in a run started without its environment. "source" is the
// environment file that passed a try of this run at exactly that commit, for the checks to have,
// its services' memory booked until .../checks/finish; "" when none did, or the run has its own.
// "no_room" says why the host cannot take the services now, and nothing is booked.
func (a *app) startEnvironmentChecks(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Commit      string `json:"commit"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) {
			workflowMessage(w, http.StatusBadRequest, "want a full commit id")
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		var out struct {
			Source string `json:"source"`
			NoRoom string `json:"no_room,omitempty"`
		}
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			err := tx.QueryRow(r.Context(), `SELECT t.source FROM run_environment_tries t JOIN workflow_runs r ON r.id = t.run_id
				WHERE t.run_id = $1 AND t.commit_sha = $2 AND t.result = 'passed' AND r.without_environment
				ORDER BY t.started_at DESC LIMIT 1`, runID, in.Commit).Scan(&out.Source)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			env, err := runner.ParseEnvironment([]byte(out.Source))
			if err != nil {
				return err
			}
			// What an earlier check's host did not give back is these services' now.
			if _, err := scheduler.BookServices(r.Context(), tx, runID, 0, a.now()); err != nil {
				return err
			}
			if mem := int64(env.ServicesMemoryMB()) << 20; mem > 0 {
				if out.NoRoom, err = scheduler.BookServices(r.Context(), tx, runID, mem, a.now()); err != nil || out.NoRoom == "" {
					return err
				}
				out.Source = ""
				_, err = scheduler.BookServices(r.Context(), tx, runID, 0, a.now())
			}
			return err
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, out)
	}
}

// finishEnvironmentChecks is POST /api/v2/runs/{id}/environment/checks/finish {"container_id"}: the
// services of the checks are gone, and what was booked for them is free.
func (a *app) finishEnvironmentChecks(_ accounts.Account, host string) http.HandlerFunc {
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
		if _, err := a.cfg.DB.Exec(r.Context(), `UPDATE run_placements p SET services_mem = 0 FROM workflow_runs r
			WHERE p.run_id = $1 AND r.id = p.run_id AND r.without_environment`, runID); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"finished": true})
	}
}

// environmentTry is one try on its run's page.
type environmentTry struct {
	Commit, Fingerprint, Result, Error, Took string
	Phases                                   []environmentPart
	StartedAt                                time.Time
}

// Badge is the colour of the try's result on the page.
func (t environmentTry) Badge() string {
	switch t.Result {
	case runner.TryPassed:
		return "green"
	case runner.TryFailed, runner.TryError:
		return "red"
	}
	return ""
}

// readEnvironmentTries is run's newest tries, newest first.
func readEnvironmentTries(ctx context.Context, p *pgxpool.Pool, run string) ([]environmentTry, error) {
	rows, err := p.Query(ctx, `SELECT commit_sha, fingerprint, result, error, phases, started_at,
			coalesce(extract(epoch FROM finished_at - started_at), 0)::float8
		FROM run_environment_tries WHERE run_id = $1::uuid ORDER BY started_at DESC, id LIMIT 5`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (environmentTry, error) {
		var t environmentTry
		var phases []byte
		var took float64
		if err := row.Scan(&t.Commit, &t.Fingerprint, &t.Result, &t.Error, &phases, &t.StartedAt, &took); err != nil {
			return t, err
		}
		seconds := func(s float64) string { return humanDuration(time.Duration(s * float64(time.Second))) }
		if t.Result != "running" {
			t.Took = seconds(took)
		}
		var ps []runner.TryPhase
		if err := json.Unmarshal(phases, &ps); err != nil {
			return t, errors.New("a try's phases are not a list")
		}
		for _, ph := range ps {
			t.Phases = append(t.Phases, environmentPart{Name: ph.Phase, Took: seconds(ph.Seconds)})
		}
		return t, nil
	})
}
