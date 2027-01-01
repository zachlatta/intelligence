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
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Environment tries (README, Repository environments, Trying a file). A run's host calls these with
// its host key and the run credential, which the run's container never holds: its agents ask the host
// for a try and cannot say how one went.

const (
	tryPurpose = "try" // containers.kind of an agent's own try
	// tryReportMargin is how much longer than its limit a try stays booked, for its host to remove it
	// and say how it ended.
	tryReportMargin = 5 * time.Minute
)

// A separate setup takes its floor from the workflow version that started the run.
// Its own commit can ask for more, independently of the run's pinned environment.
func setupRequest(ctx context.Context, tx pgx.Tx, run string, env runner.Environment) (scheduler.Request, error) {
	var d workflow.Definition
	if err := tx.QueryRow(ctx, `SELECT v.definition FROM workflow_runs r JOIN workflow_versions v USING (workflow_id, version)
		WHERE r.id = $1`, run).Scan(&d); err != nil {
		return scheduler.Request{}, err
	}
	base, file := d.EffectiveResources(), environmentRequest(env)
	return scheduler.Request{
		CPUs: max(base.CPUs, file.CPUs),
		Mem:  max(int64(base.MemoryMB)<<20, file.Mem),
		Disk: max(int64(base.DiskGB)<<30, file.Disk),
	}, nil
}

// startEnvironmentTry is POST /api/v2/runs/{id}/environment/tries {"container_id", "generation",
// "commit", "source"}: the run's host is about to try commit, whose environment file is source. It
// records the try and books its memory, and answers {"id", "memory_mb", "cpus", "limit_seconds"};
// {"no_room"} says why the host cannot take it now, and nothing is booked. A host runs one try of a
// run at a time, so one still open is over.
//
// With "purpose" gate or land the host starts the environment again for that commit's checks, which may
// take "checks_seconds" more. Only a commit that passed a try of this run with this very file has them (409).
func (a *app) startEnvironmentTry(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			Commit      string `json:"commit"`
			Source      string `json:"source"`
			Purpose     string `json:"purpose"`
			Checks      int    `json:"checks_seconds"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) {
			workflowMessage(w, http.StatusBadRequest, "want the full id of the commit to try")
			return
		}
		if in.Purpose == "" {
			in.Purpose = tryPurpose
		}
		checks := time.Duration(in.Checks) * time.Second
		if (in.Purpose != tryPurpose && in.Purpose != "gate" && in.Purpose != "land") || in.Checks < 0 || checks > runner.MaxGateTotal ||
			(in.Purpose == tryPurpose && in.Checks != 0) {
			workflowMessage(w, http.StatusBadRequest, "want a purpose, try, gate or land, and how long its checks may take")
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
		out, tried := map[string]any{}, in.Purpose == tryPurpose
		err = pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			fingerprint := runner.EnvironmentFingerprint(in.Source)
			if in.Purpose != tryPurpose {
				if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM containers
					WHERE run_id = $1 AND commit_sha = $2 AND fingerprint = $3 AND kind = 'try' AND status = 'passed')`,
					runID, in.Commit, fingerprint).Scan(&tried); err != nil || !tried {
					return err
				}
			}
			now := a.now()
			if _, err := tx.Exec(r.Context(), `UPDATE containers SET status = 'interrupted', finished_at = $2, updated_at = $2, detail = 'the host started another'
				WHERE run_id = $1 AND kind IN ('try', 'gate', 'land') AND finished_at IS NULL`, runID, now); err != nil {
				return err
			}
			size, err := setupRequest(r.Context(), tx, runID, env)
			if err != nil {
				return err
			}
			services := int64(env.ServicesMemoryMB()) << 20
			cpus, own, noRoom, err := scheduler.TryRoom(r.Context(), tx, runID, size, services, now)
			if err != nil || noRoom != "" {
				out["no_room"] = noRoom
				return err
			}
			limit := runner.TryLimit(env) + checks
			var id string
			if err := tx.QueryRow(r.Context(), `INSERT INTO containers (run_id, account_id, host, container_id, generation, commit_sha,
				fingerprint, mem, created_at, updated_at, expires_at, source, kind, status) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10, $11, $12, 'running') RETURNING id::text`,
				runID, acct.ID, host, in.ContainerID, in.Generation, in.Commit, fingerprint, own+services,
				now, now.Add(limit+tryReportMargin), in.Source, in.Purpose).Scan(&id); err != nil {
				return err
			}
			out["id"], out["memory_mb"], out["cpus"], out["limit_seconds"] = id, own>>20, cpus, int64(limit/time.Second)
			return nil
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if !tried {
			workflowMessage(w, http.StatusConflict, runner.RunTheTryFirst+": this commit has no passing try with this file in this run")
			return
		}
		writeJSON(w, out)
	}
}

// tryEnd is how a host says that a try, or the making of a saved setup, ended.
type tryEnd struct {
	Result string            `json:"result"`
	Error  string            `json:"error"`
	Phases []runner.TryPhase `json:"phases"`
}

// recorded is the phases as they are kept, with Error made fit to keep; ok false when either is too long.
func (e *tryEnd) recorded() (phases []byte, ok bool) {
	if len(e.Phases) > 20 || len(e.Error) > 16<<10 {
		return nil, false
	}
	if err := agenttext.Validate(e.Error); err != nil {
		e.Error = "(withheld: " + err.Error() + ")"
	}
	if e.Phases == nil {
		e.Phases = []runner.TryPhase{}
	}
	phases, err := json.Marshal(e.Phases)
	return phases, err == nil
}

// finishEnvironmentTry is POST /api/v2/runs/{id}/environment/tries/{try}/finish {"container_id",
// "result": "passed"|"failed"|"error"|"interrupted", "error", "phases"}: how the try ended, once. A
// try that is over already keeps what it has (409).
func (a *app) finishEnvironmentTry(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			tryEnd
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		try, known := r.PathValue("try"), false
		switch in.Result {
		case runner.TryPassed, runner.TryFailed, runner.TryError, runner.TryInterrupted:
			known = true
		}
		phases, ok := in.recorded()
		if !known || !uuidPattern.MatchString(try) || !ok {
			workflowMessage(w, http.StatusBadRequest, "want a try's id, its result and its phases")
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		done, err := a.cfg.DB.Exec(r.Context(), `UPDATE containers SET status = $4, detail = $5, phases = $6, finished_at = $7, updated_at = $7
			WHERE id = $1 AND run_id = $2 AND container_id = $3 AND kind IN ('try', 'gate', 'land') AND finished_at IS NULL`, try, runID, in.ContainerID, in.Result, in.Error, phases, a.now())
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
// failed deploy, which may put an earlier file back untried. "signoff" is what the run's last sign-off
// before it showed of the file: "needed" is false when no person signs the run's change, and "from" and
// "to" name the change of it that was shown, both "" unless all of one was.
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
			Signoff     struct {
				Needed bool   `json:"needed"`
				From   string `json:"from"`
				To     string `json:"to"`
			} `json:"signoff"`
		}
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT coalesce((SELECT fingerprint FROM containers
				WHERE run_id = $1 AND commit_sha = $2 AND kind = 'try' AND status = 'passed' ORDER BY created_at DESC LIMIT 1), ''),
			EXISTS (SELECT 1 FROM repo_land_requests WHERE id = $3 AND run_id = $1 AND sha = $2 AND kind = 'revert')`,
			runID, in.Commit, in.LandRequest).Scan(&out.Fingerprint, &out.Revert); err != nil {
			runCredentialError(w, err)
			return
		}
		// A policy of none approves with nobody looking: it decides nothing here.
		var from, to string
		var shown bool
		err := a.cfg.DB.QueryRow(r.Context(), `SELECT environment_state = 'changed' AND environment_full, environment_from, environment_fingerprint
			FROM signoff_reviews WHERE run_id = $1 AND decision IN ('auto', 'human') AND NOT (decision = 'auto' AND policy = 'none')
			ORDER BY id DESC LIMIT 1`, runID).Scan(&shown, &from, &to)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			runCredentialError(w, err)
			return
		}
		if out.Signoff.Needed = err == nil; shown {
			out.Signoff.From, out.Signoff.To = from, to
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
			err := tx.QueryRow(r.Context(), `SELECT t.source FROM containers t JOIN workflow_runs r ON r.id = t.run_id
				WHERE t.run_id = $1 AND t.commit_sha = $2 AND t.kind = 'try' AND t.status = 'passed' AND r.without_environment
				ORDER BY t.created_at DESC LIMIT 1`, runID, in.Commit).Scan(&out.Source)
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
	For                                      string // gate or land: started again for its checks; "" for a try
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

func readEnvironmentTries(ctx context.Context, p *pgxpool.Pool, run string) ([]environmentTry, error) {
	rows, err := p.Query(ctx, `SELECT commit_sha, fingerprint, status, detail, phases, created_at, CASE kind WHEN 'try' THEN '' ELSE kind END,
			coalesce(extract(epoch FROM finished_at - created_at), 0)::float8
		FROM containers WHERE run_id = $1::uuid AND kind IN ('try', 'gate', 'land') ORDER BY created_at DESC, id LIMIT 5`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (environmentTry, error) {
		var t environmentTry
		var phases []byte
		var took float64
		if err := row.Scan(&t.Commit, &t.Fingerprint, &t.Result, &t.Error, &phases, &t.StartedAt, &t.For, &took); err != nil {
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

// The making of saved setups (README, Saved setups). A host asks for one with the credential of the run whose
// start found none, which shows that the run is there and whose it is. After that it is the host's own:
// it goes on when that run ends, and the host key alone says that it lives and how it ended.

// startSetupBuild is POST /api/v2/runs/{id}/environment/setup-builds {"container_id", "commit", "source"}: the
// run's host is about to set up commit, the default branch's, whose environment file is source, to
// save what that makes. It records it, books its memory and mints the gateway token its setup downloads with,
// which opens tunnels and nothing else, and answers {"id", "memory_mb", "cpus", "limit_seconds", "token",
// "expires_at"}; {"no_room"} says why not now, and nothing is booked. A host makes one at a time.
// An active booking makes another ask wait.
func (a *app) startSetupBuild(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Commit      string `json:"commit"`
			Source      string `json:"source"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !gitSHARE.MatchString(in.Commit) {
			workflowMessage(w, http.StatusBadRequest, "want the full id of the commit to set up")
			return
		}
		env, err := runner.ParseEnvironment([]byte(in.Source))
		if err != nil {
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		limit := runner.TryLimit(env)
		var id, noRoom string
		var room scheduler.BuildRoom
		err = pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) (bookingErr error) {
			// The reason and the booking become visible together, including refusals
			// that book nothing.
			defer func() {
				if bookingErr == nil {
					bookingErr = recordSetupAsk(r.Context(), tx, runID, id, noRoom)
				}
			}()
			if err := setupRunActive(r.Context(), tx, runID); err != nil {
				return err
			}
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			size, err := setupRequest(r.Context(), tx, runID, env)
			if err != nil {
				return err
			}
			// Before the rows of the makings there, as a pass that places a run does (scheduler, claim).
			if err := scheduler.LockRunPool(r.Context(), tx, runID); err != nil {
				return err
			}
			now := a.now()
			var busy bool
			if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM containers
				WHERE kind = 'build' AND host = $1 AND finished_at IS NULL AND expires_at > $2)`, host, now).Scan(&busy); err != nil {
				return err
			}
			if busy {
				noRoom = setupBusy
				return nil
			}
			if _, err := tx.Exec(r.Context(), `UPDATE containers SET removed_at = $2, updated_at = $2, finished_at = coalesce(finished_at, $2),
					status = CASE WHEN finished_at IS NULL THEN 'interrupted' ELSE status END,
					detail = CASE WHEN finished_at IS NULL THEN 'the host started another' ELSE detail END
				WHERE kind = 'build' AND host = $1 AND removed_at IS NULL`, host, now); err != nil {
				return err
			}
			services := int64(env.ServicesMemoryMB()) << 20
			if room, noRoom, err = scheduler.SetupBuildRoom(r.Context(), tx, runID, size, services, now); err != nil || noRoom != "" {
				return err
			}
			return tx.QueryRow(r.Context(), `INSERT INTO containers (kind, status, account_id, host, run_id, repo, commit_sha, fingerprint, mem, created_at, updated_at, expires_at)
				SELECT 'build', 'running', account_id, host, id, repo, $2, $3, $4, $5, $5, $6 FROM workflow_runs WHERE id = $1::uuid RETURNING id::text`,
				runID, in.Commit, runner.EnvironmentFingerprint(in.Source), room.Mem+services, now, now.Add(limit+tryReportMargin)).Scan(&id)
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if noRoom != "" {
			writeJSON(w, map[string]string{"no_room": noRoom})
			return
		}
		tok, g, err := a.runCreds.MintHostGateway(r.Context(), acct.ID, host, runcreds.GatewaySpec{Routes: []string{runner.SetupRoute}, TTL: limit + tryReportMargin})
		if err == nil {
			_, err = a.cfg.DB.Exec(r.Context(), `UPDATE containers SET credential_id = $2::uuid WHERE id = $1::uuid`, id, g.ID)
		}
		if err != nil {
			_, _ = a.cfg.DB.Exec(r.Context(), `UPDATE containers SET status = 'error', finished_at = $2, updated_at = $2, detail = 'it got no gateway token'
				WHERE id = $1::uuid AND finished_at IS NULL`, id, a.now())
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "memory_mb": room.Mem >> 20, "cpus": room.CPUs, "limit_seconds": int64(limit / time.Second),
			"token": tok.Reveal(), "expires_at": g.ExpiresAt})
	}
}

// setupBuildAlive is POST /api/v2/setup-builds/{build}/alive {"memory_bytes"}: what its container and services
// use now, when the host could read it. {"over": true} when the host is to stop making it, for a run needs
// its room or its time is up.
func (a *app) setupBuildAlive(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Memory *int64 `json:"memory_bytes"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.Memory != nil && *in.Memory < 0 {
			workflowMessage(w, http.StatusBadRequest, "memory_bytes is below 0")
			return
		}
		id, over, now := r.PathValue("build"), false, a.now()
		err := pgx.ErrNoRows
		if uuidPattern.MatchString(id) {
			err = a.cfg.DB.QueryRow(r.Context(), `SELECT finished_at IS NOT NULL OR expires_at <= $4 FROM containers
				WHERE kind = 'build' AND id = $1::uuid AND account_id = $2 AND host = $3`, id, acct.ID, host, now).Scan(&over)
		}
		if err == nil && in.Memory != nil {
			_, err = a.cfg.DB.Exec(r.Context(), `UPDATE containers SET state = state || jsonb_build_object('mem_minutes', (
					SELECT jsonb_agg(jsonb_build_array(minute, mem) ORDER BY minute DESC) FROM (
						SELECT minute, max(mem) AS mem FROM (
							SELECT (x ->> 0)::timestamptz AS minute, (x ->> 1)::bigint AS mem FROM jsonb_array_elements(state -> 'mem_minutes') x
							UNION ALL SELECT date_trunc('minute', $2::timestamptz), $3::bigint) said
						GROUP BY minute) most))
				WHERE id = $1::uuid`, id, now, *in.Memory)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			err = runcreds.ErrNotFound
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"over": over})
	}
}

// finishSetupBuild is POST /api/v2/setup-builds/{build}/finish {"result":
// "saved"|"failed"|"error"|"interrupted"|"yielded", "error", "bytes", "phases", "removed"}: how it ended,
// and its gateway token ends with it. One that is over already keeps the result it has. "removed" says that its
// container and services are gone.
func (a *app) finishSetupBuild(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			tryEnd
			Bytes   int64 `json:"bytes"`
			Removed bool  `json:"removed"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		id, known := r.PathValue("build"), false
		switch in.Result {
		case runner.SetupSaved, runner.SetupFailed, runner.SetupError, runner.SetupInterrupted, runner.SetupYielded:
			known = true
		}
		phases, ok := in.recorded()
		if !known || !uuidPattern.MatchString(id) || !ok || in.Bytes < 0 {
			workflowMessage(w, http.StatusBadRequest, "want the id of the making of a saved setup, its result, size and phases")
			return
		}
		var credential string
		err := a.cfg.DB.QueryRow(r.Context(), `UPDATE containers SET bytes = $4, phases = $5, updated_at = $8,
				status = CASE WHEN finished_at IS NULL THEN $6 ELSE status END,
				detail = CASE WHEN finished_at IS NULL THEN $7 ELSE detail END,
				finished_at = coalesce(finished_at, $8),
				removed_at = coalesce(removed_at, CASE WHEN $9 THEN $8::timestamptz END)
			WHERE kind = 'build' AND id = $1::uuid AND account_id = $2 AND host = $3
			RETURNING coalesce(credential_id::text, ''), status`, id, acct.ID, host, in.Bytes, phases, in.Result, in.Error, a.now(), in.Removed).Scan(&credential, &in.Result)
		if errors.Is(err, pgx.ErrNoRows) {
			err = runcreds.ErrNotFound
		}
		if err == nil && credential != "" {
			if err = a.runCreds.RevokeHostGateway(r.Context(), acct.ID, host, credential); errors.Is(err, runcreds.ErrNotFound) {
				err = nil // it ended already
			}
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]string{"id": id, "result": in.Result})
	}
}

// readSignoffEnvironment is what the sign-off a V2 run waits on knows of the change to the environment
// file; nil for a run that is not at a sign-off its policy looked at.
func readSignoffEnvironment(ctx context.Context, p *pgxpool.Pool, run string) (*signoff.EnvironmentChange, error) {
	c := &signoff.EnvironmentChange{}
	err := p.QueryRow(ctx, `SELECT s.environment_state, s.environment_reason, s.environment_fix, s.environment_change, s.environment_full, s.environment_scripts
		FROM signoff_reviews s JOIN workflow_runs r ON r.id = s.run_id AND r.step = s.step
		WHERE s.run_id = $1::uuid ORDER BY s.id DESC LIMIT 1`, run).Scan(&c.State, &c.Reason, &c.Fix, &c.Diff, &c.Full, &c.Scripts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}
