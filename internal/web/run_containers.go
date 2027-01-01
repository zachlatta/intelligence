package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// V2 run containers (README, Run containers). A host agent with the runner on calls these with its
// host key: it reports each run container's phase, records the run's checkpoints and uploads them
// straight to object storage with presigned URLs (the server never holds a bundle), fetches the
// latest one to restore into a new container, and forwards its containers' git-credential requests
// to the secret broker. Routes that act for a container also take its run credential
// (runTokenHeader) and its container id, as the run-credential routes do.

// GitCredentials mints a container's GitHub read token: the secret broker's client
// (secretbroker.Client.GitHubCredential).
type GitCredentials interface {
	GitHubCredential(ctx context.Context, req secretbroker.GitHubCredentialRequest) (secretbroker.GitHubToken, error)
}

const (
	checkpointKeep     = 14 * 24 * time.Hour
	checkpointURLTTL   = time.Hour
	maxCheckpointBytes = 4 << 30 // one presigned PUT; S3 takes up to 5 GiB
)

var (
	gitSHARE     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	sha256HexRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitRefNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	runPhases    = map[string]bool{"creating": true, "cloning": true, "restoring": true, "services": true, "setup": true, "check": true,
		"starting": true, "ready": true, "collecting": true, "stopped": true, "failed": true, "removed": true}
	checkpointReasons = map[string]bool{"next": true, "back": true, "skip": true, "done": true, "collect": true, "manual": true}
)

func (a *app) runContainerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/runs/{id}/container", a.hostWrite(a.reportRunContainer))
	mux.HandleFunc("POST /api/v2/runs/{id}/container/usage", a.hostWrite(a.reportRunContainerUsage))
	mux.HandleFunc("POST /api/v2/runs/{id}/container/agent-sessions", a.hostWrite(a.reportRunAgentSessions))
	mux.HandleFunc("POST /api/v2/runs/{id}/container/transcript", a.hostWrite(a.storeRunTranscript))
	mux.HandleFunc("POST /api/v2/runs/{id}/checkpoints", a.hostWrite(a.createCheckpoint))
	mux.HandleFunc("POST /api/v2/runs/{id}/checkpoints/latest", a.hostWrite(a.latestCheckpoint))
	mux.HandleFunc("POST /api/v2/runs/{id}/checkpoints/{checkpoint}/complete", a.hostWrite(a.completeCheckpoint))
	mux.HandleFunc("POST /api/v2/runs/{id}/merge-inputs", a.hostWrite(a.listMergeInputs))
	mux.HandleFunc("POST /api/v2/runs/{id}/merge-inputs/{branch}", a.hostWrite(a.downloadMergeInput))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment", a.hostWrite(a.pinRunEnvironment))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/pinned", a.hostWrite(a.pinnedRunEnvironment))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/tries", a.hostWrite(a.startEnvironmentTry))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/tries/passed", a.hostWrite(a.passedEnvironmentTry))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/tries/{try}/finish", a.hostWrite(a.finishEnvironmentTry))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/checks", a.hostWrite(a.startEnvironmentChecks))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/checks/finish", a.hostWrite(a.finishEnvironmentChecks))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/setup-status", a.hostWrite(a.setupStatus))
	mux.HandleFunc("POST /api/v2/runs/{id}/environment/setup-builds", a.hostWrite(a.startSetupBuild))
	mux.HandleFunc("POST /api/v2/setup-builds/{build}/alive", a.hostWrite(a.setupBuildAlive))
	mux.HandleFunc("POST /api/v2/setup-builds/{build}/finish", a.hostWrite(a.finishSetupBuild))
	mux.HandleFunc("POST /api/v2/run-credentials/git-credential", a.hostWrite(a.runGitCredential))
}

// errContainerRemoved refuses a report for a container generation already reported removed.
var errContainerRemoved = errors.New("this container generation was removed")

// reportRunContainer is POST /api/v2/runs/{id}/container {"container_id", "generation", "image",
// "phase", "detail", "head", "restored"}: the run's container on the calling host is in phase. The
// run must be a container run placed on that host; a report from an older generation than the one
// recorded is refused (409), so a late report from a replaced container cannot overwrite its
// successor's, and a container reported removed takes no other phase of its generation (409).
func (a *app) reportRunContainer(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			Image       string `json:"image"`
			Phase       string `json:"phase"`
			Detail      string `json:"detail"`
			Head        string `json:"head"`
			Restored    string `json:"restored"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		switch {
		case !validContainerID(in.ContainerID), in.Generation < 0, !runPhases[in.Phase], len(in.Image) > 512,
			in.Head != "" && !gitSHARE.MatchString(in.Head), in.Restored != "" && !gitSHARE.MatchString(in.Restored):
			workflowMessage(w, http.StatusBadRequest, "want a container_id, a generation, a known phase and full commit ids")
			return
		}
		if len(in.Detail) > 4000 {
			in.Detail = in.Detail[:4000]
		}
		if err := agenttext.Validate(in.Detail); err != nil {
			in.Detail = "(detail withheld: " + err.Error() + ")"
		}
		runID := r.PathValue("id")
		collect := ""
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, runID, host); err != nil {
				return err
			}
			// The run first, then its container: whoever locks both does (scheduler, cleanup). A run with no container
			// yet has no row to lock, so two first reports wait for each other here.
			if _, err := tx.Exec(r.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1 FOR KEY SHARE`, runID); err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('run container ' || $1, 0))`, runID); err != nil {
				return err
			}
			var had *string
			var gen int
			var phase string
			err := tx.QueryRow(r.Context(), `SELECT id::text, generation, status FROM containers WHERE run_id = $1 AND current FOR UPDATE`, runID).Scan(&had, &gen, &phase)
			if err == nil && in.Generation < gen {
				return runcreds.ErrStaleGeneration
			}
			if err == nil && in.Generation == gen && phase == "removed" && in.Phase != "removed" {
				// A removed container stays removed: a late report of its generation (a start that
				// ended after the run's removal) does not bring it back.
				return errContainerRemoved
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if _, err := tx.Exec(r.Context(), `UPDATE containers SET current = false
				WHERE id = $1::uuid AND (host, container_id, generation) <> ($2, $3, $4)`, had, host, in.ContainerID, in.Generation); err != nil {
				return err
			}
			// p is what the run had until now, this one's own row or the one it replaces. What is the run's goes
			// on from it, and what is its generation's only for the same one.
			if _, err := tx.Exec(r.Context(), `INSERT INTO containers
				(kind, current, run_id, account_id, host, container_id, generation, image, status, detail, commit_sha, restored, created_at, updated_at,
				 ready_at, removed_at, running, cpu_rate, cpu_sampled_at, cpu_busy_at, gateway_open_at, gateway_called_at, state)
				SELECT 'run', true, $1::uuid, $2::bigint, $3::text, $4::text, $5::int, coalesce(nullif($6, ''), p.image, ''), $7::text, $8::text,
					coalesce(nullif($9, ''), p.commit_sha, ''), coalesce(nullif($10, ''), g.restored, ''), $11::timestamptz, $11::timestamptz,
					CASE WHEN $7::text = 'ready' THEN $11::timestamptz ELSE g.ready_at END, CASE WHEN $7::text = 'removed' THEN $11::timestamptz END,
					g.running, g.cpu_rate, g.cpu_sampled_at, p.cpu_busy_at, p.gateway_open_at, p.gateway_called_at, coalesce(g.state, '{}')
				FROM (SELECT) one LEFT JOIN containers p ON p.id = $12::uuid LEFT JOIN containers g ON g.id = p.id AND g.generation = $5::int
				ON CONFLICT (run_id, host, container_id, generation) WHERE kind = 'run' DO UPDATE SET current = true, image = EXCLUDED.image,
					status = EXCLUDED.status, detail = EXCLUDED.detail, commit_sha = EXCLUDED.commit_sha, restored = EXCLUDED.restored,
					updated_at = EXCLUDED.updated_at, ready_at = EXCLUDED.ready_at, removed_at = EXCLUDED.removed_at, running = EXCLUDED.running,
					cpu_rate = EXCLUDED.cpu_rate, cpu_sampled_at = EXCLUDED.cpu_sampled_at, cpu_busy_at = EXCLUDED.cpu_busy_at,
					gateway_open_at = EXCLUDED.gateway_open_at, gateway_called_at = EXCLUDED.gateway_called_at, state = EXCLUDED.state`,
				runID, acct.ID, host, in.ContainerID, in.Generation, in.Image, in.Phase, in.Detail, in.Head, in.Restored, a.now(), had); err != nil {
				return err
			}
			if _, err = tx.Exec(r.Context(), `INSERT INTO run_container_events (run_id, account_id, at, host, container_id, generation, phase, detail)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, runID, acct.ID, a.now(), host, in.ContainerID, in.Generation, in.Phase, in.Detail); err != nil {
				return err
			}
			if in.Phase == "collecting" {
				collect, err = activeRemoval(r.Context(), tx, acct.ID, runID, host, in.ContainerID, a.now())
			}
			return err
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		out := map[string]any{"run_id": runID, "phase": in.Phase}
		if collect != "" {
			out["collect_command"] = collect
		}
		writeJSON(w, out)
	}
}

func (a *app) now() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

func validContainerID(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsAny(s, " \t\r\n")
}

// placedContainerRun checks that runID is acct's container run, placed on host and not ended.
func placedContainerRun(ctx context.Context, tx pgx.Tx, acct int64, runID, host string) error {
	if !uuidPattern.MatchString(runID) {
		return runcreds.ErrNotFound
	}
	var runHost, runtime string
	err := tx.QueryRow(ctx, `SELECT host, runtime FROM workflow_runs WHERE id = $1::uuid AND account_id = $2`, runID, acct).Scan(&runHost, &runtime)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return runcreds.ErrNotFound
	case err != nil:
		return err
	case runtime != "container":
		return runcreds.ErrNotContainer
	case runHost != host:
		return runcreds.ErrNotPlaced
	}
	return nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// runRoot authenticates the run credential presented with r for container on host, and checks it
// is runID's. It answers the refusal itself.
func (a *app) runRoot(w http.ResponseWriter, r *http.Request, host, runID, container string) (runcreds.Credential, bool) {
	tok, b := runBinding(r, host, container)
	c, err := a.runCreds.Authenticate(r.Context(), tok, b)
	if err == nil && c.Owner.RunID != runID {
		err = runcreds.ErrWrongRun
	}
	if err != nil {
		runCredentialError(w, err)
		return c, false
	}
	return c, true
}

// collectCommandHeader carries the run's removal command in place of a run credential
// (runner.CollectCommandHeader).
const collectCommandHeader = "X-Intelligence-Collect-Command"

// errNoCollect refuses a collect checkpoint that is not the active removal's.
var errNoCollect = errors.New("no removal of this run's container is collecting on this host")

// activeRemoval is the id of the run_container_remove command host is running now for runID's
// container, when the run has ended and that command is its archive command, and "" otherwise.
// It is the one thing that stands in for an ended run's revoked credential: for the removal's
// last checkpoint, from that host, for that container, while the command is live.
func activeRemoval(ctx context.Context, tx pgx.Tx, acct int64, runID, host, container string, now time.Time) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT c.id::text FROM workflow_runs r
		JOIN commands c ON c.id = r.archive_command
		JOIN containers rc ON rc.run_id = r.id AND rc.current
		WHERE r.id = $1::uuid AND r.account_id = $2 AND r.runtime = 'container' AND r.host = $3
			AND r.status IN ('succeeded', 'failed', 'canceled')
			AND c.kind = 'run_container_remove' AND c.host = $3 AND c.run_id = r.id
			AND c.status IN ('sent', 'running') AND c.expires_at > $5
			AND rc.host = $3 AND rc.container_id = $4 AND rc.status = 'collecting'`, runID, acct, host, container, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// collectAuth checks a collect command presented instead of a run credential: the request's
// command must be activeRemoval's. It answers the refusal itself.
func (a *app) collectAuth(w http.ResponseWriter, r *http.Request, tx pgx.Tx, acct int64, host, runID, container string) bool {
	command := strings.TrimSpace(r.Header.Get(collectCommandHeader))
	if !uuidPattern.MatchString(runID) || !uuidPattern.MatchString(command) || !validContainerID(container) {
		workflowMessage(w, http.StatusUnauthorized, errNoCollect.Error())
		return false
	}
	active, err := activeRemoval(r.Context(), tx, acct, runID, host, container, a.now())
	if err != nil {
		runCredentialError(w, err)
		return false
	}
	if active == "" || active != command {
		workflowMessage(w, http.StatusUnauthorized, errNoCollect.Error())
		return false
	}
	return true
}

// collecting reports whether r carries a collect command (and no run credential).
func collecting(r *http.Request) bool {
	return r.Header.Get(collectCommandHeader) != "" && r.Header.Get(runTokenHeader) == ""
}

func (a *app) checkpointsConfigured(w http.ResponseWriter) bool {
	if a.cfg.RunCheckpoints == nil {
		workflowMessage(w, http.StatusServiceUnavailable, "run checkpoints are not configured on this server (RUN_CHECKPOINTS_S3_*)")
		return false
	}
	return true
}

type checkpointFileJSON struct {
	Kind   string `json:"kind"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url,omitempty"`
}

// createCheckpoint is POST /api/v2/runs/{id}/checkpoints {"container_id", "reason", "step", "head",
// "branch", "base", "base_commit", "start_base", "files": [{"kind": "bundle"|"diff", "bytes", "sha256"}]} with
// the container's run credential: it records the checkpoint's files and answers 201
// {"checkpoint_id", "files": [{"kind", "bytes", "sha256", "url"}]}, each url a presigned PUT good
// for an hour. Complete it once every file is uploaded.
func (a *app) createCheckpoint(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string               `json:"container_id"`
			Reason      string               `json:"reason"`
			Step        *int                 `json:"step"`
			Head        string               `json:"head"`
			Branch      string               `json:"branch"`
			Base        string               `json:"base"`
			BaseCommit  string               `json:"base_commit"`
			StartBase   string               `json:"start_base"`
			Files       []checkpointFileJSON `json:"files"`
		}
		if !decodeJSON(w, r, &in) || !a.checkpointsConfigured(w) {
			return
		}
		bad := !checkpointReasons[in.Reason] || !gitSHARE.MatchString(in.Head) || len(in.Files) == 0 || len(in.Files) > 2 ||
			(in.Branch != "" && !gitRefNameRE.MatchString(in.Branch)) || (in.Base != "" && !gitRefNameRE.MatchString(in.Base)) ||
			(in.BaseCommit != "" && !gitSHARE.MatchString(in.BaseCommit)) || (in.StartBase != "" && !gitSHARE.MatchString(in.StartBase)) ||
			(in.Step != nil && *in.Step < 0)
		seen := map[string]bool{}
		for _, f := range in.Files {
			if (f.Kind != "bundle" && f.Kind != "diff") || seen[f.Kind] || f.Bytes <= 0 || f.Bytes > maxCheckpointBytes ||
				!sha256HexRE.MatchString(f.SHA256) || f.URL != "" {
				bad = true
			}
			seen[f.Kind] = true
		}
		if bad {
			workflowMessage(w, http.StatusBadRequest, "want a reason, a full head commit and one bundle and/or one diff, each with its bytes and sha256")
			return
		}
		runID := r.PathValue("id")
		if collecting(r) {
			a.createCollectCheckpoint(w, r, acct, host, runID, in.ContainerID, in.Reason, in.Head, in.Branch, in.Base, in.BaseCommit, in.StartBase, in.Files)
			return
		}
		cred, ok := a.runRoot(w, r, host, runID, in.ContainerID)
		if !ok {
			return
		}
		store := a.cfg.RunCheckpoints
		var cp string
		out := make([]checkpointFileJSON, 0, len(in.Files))
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := tx.QueryRow(r.Context(), `SELECT gen_random_uuid()::text`).Scan(&cp); err != nil {
				return err
			}
			now := a.now()
			for _, f := range in.Files {
				key := fmt.Sprintf("run-checkpoints/%d/%s/%s/%s", acct.ID, runID, cp, f.Kind)
				if _, err := tx.Exec(r.Context(), `INSERT INTO run_artifacts
					(checkpoint_id, account_id, run_id, kind, reason, step, host, container_id, generation, head, branch, base,
					 base_commit, object_key, bytes, sha256, created_at, expires_at, start_base)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)`,
					cp, acct.ID, runID, f.Kind, in.Reason, in.Step, host, in.ContainerID, cred.Generation, in.Head, in.Branch, in.Base,
					in.BaseCommit, key, f.Bytes, f.SHA256, now, now.Add(checkpointKeep), in.StartBase); err != nil {
					return err
				}
				u, err := store.PresignPut(key, checkpointURLTTL)
				if err != nil {
					return err
				}
				f.URL = u
				out = append(out, f)
			}
			return nil
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, map[string]any{"checkpoint_id": cp, "files": out})
	}
}

// createCollectCheckpoint is createCheckpoint for an ended run's removal (collectAuth): the
// reason must be collect, and the container may have one only.
func (a *app) createCollectCheckpoint(w http.ResponseWriter, r *http.Request, acct accounts.Account, host, runID, container, reason, head,
	branch, base, baseCommit, startBase string, files []checkpointFileJSON) {
	if reason != "collect" {
		workflowMessage(w, http.StatusBadRequest, "a removal records only its collect checkpoint")
		return
	}
	store := a.cfg.RunCheckpoints
	var cp string
	out := make([]checkpointFileJSON, 0, len(files))
	refused := false
	err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `SELECT 1 FROM workflow_runs WHERE id = $1::uuid FOR UPDATE`, runID); err != nil {
			return err
		}
		if !a.collectAuth(w, r, tx, acct.ID, host, runID, container) {
			refused = true
			return nil
		}
		var gen int
		var taken bool
		if err := tx.QueryRow(r.Context(), `SELECT rc.generation, EXISTS (SELECT 1 FROM run_artifacts a
			WHERE a.run_id = rc.run_id AND a.container_id = rc.container_id AND a.reason = 'collect')
			FROM containers rc WHERE rc.run_id = $1 AND rc.current`, runID).Scan(&gen, &taken); err != nil {
			return err
		}
		if taken {
			workflowMessage(w, http.StatusConflict, "this container's collect checkpoint is already recorded")
			refused = true
			return nil
		}
		if err := tx.QueryRow(r.Context(), `SELECT gen_random_uuid()::text`).Scan(&cp); err != nil {
			return err
		}
		now := a.now()
		for _, f := range files {
			key := fmt.Sprintf("run-checkpoints/%d/%s/%s/%s", acct.ID, runID, cp, f.Kind)
			if _, err := tx.Exec(r.Context(), `INSERT INTO run_artifacts
				(checkpoint_id, account_id, run_id, kind, reason, step, host, container_id, generation, head, branch, base,
				 base_commit, object_key, bytes, sha256, created_at, expires_at, start_base)
				VALUES ($1, $2, $3, $4, 'collect', NULL, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
				cp, acct.ID, runID, f.Kind, host, container, gen, head, branch, base,
				baseCommit, key, f.Bytes, f.SHA256, now, now.Add(checkpointKeep), startBase); err != nil {
				return err
			}
			u, err := store.PresignPut(key, checkpointURLTTL)
			if err != nil {
				return err
			}
			f.URL = u
			out = append(out, f)
		}
		return nil
	})
	if refused {
		return
	}
	if err != nil {
		runCredentialError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, http.StatusCreated, map[string]any{"checkpoint_id": cp, "files": out})
}

// completeCheckpoint is POST /api/v2/runs/{id}/checkpoints/{checkpoint}/complete {"container_id"}
// with the container's run credential: every file of the checkpoint is in object storage at its
// recorded size, so it can be restored. 409 when one is missing or the wrong size.
func (a *app) completeCheckpoint(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
		}
		if !decodeJSON(w, r, &in) || !a.checkpointsConfigured(w) {
			return
		}
		runID, cp := r.PathValue("id"), r.PathValue("checkpoint")
		reason := "" // any
		if collecting(r) {
			ok := false
			if err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
				ok = a.collectAuth(w, r, tx, acct.ID, host, runID, in.ContainerID)
				return nil
			}); err != nil {
				runCredentialError(w, err)
				return
			}
			if !ok {
				return
			}
			reason = "collect"
		} else if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		if !uuidPattern.MatchString(cp) {
			workflowMessage(w, http.StatusNotFound, "no such checkpoint for this run")
			return
		}
		rows, err := a.cfg.DB.Query(r.Context(), `SELECT object_key, bytes, head FROM run_artifacts
			WHERE run_id = $1 AND checkpoint_id = $2 AND container_id = $3 AND ($4 = '' OR reason = $4)`, runID, cp, in.ContainerID, reason)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		type file struct {
			key, head string
			bytes     int64
		}
		files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (file, error) {
			var f file
			return f, row.Scan(&f.key, &f.bytes, &f.head)
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if len(files) == 0 {
			workflowMessage(w, http.StatusNotFound, "no such checkpoint for this run")
			return
		}
		store := a.cfg.RunCheckpoints
		for _, f := range files {
			n, ok, err := store.Head(r.Context(), f.key)
			if err != nil {
				workflowMessage(w, http.StatusBadGateway, "object storage: "+err.Error())
				return
			}
			if !ok || n != f.bytes {
				workflowMessage(w, http.StatusConflict, "a checkpoint file is not uploaded at its recorded size")
				return
			}
		}
		if _, err := a.cfg.DB.Exec(r.Context(), `UPDATE run_artifacts SET uploaded_at = $3 WHERE run_id = $1 AND checkpoint_id = $2`,
			runID, cp, a.now()); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"checkpoint_id": cp, "head": files[0].head})
	}
}

// latestCheckpoint is POST /api/v2/runs/{id}/checkpoints/latest {"container_id"} with the
// container's run credential: the run's newest complete, unexpired checkpoint, 200
// {"checkpoint_id", "head", "branch", "base", "base_commit", "start_base", "files": [{"kind", "bytes",
// "sha256", "url"}]} with presigned GETs good for an hour, or 404 when it has none.
func (a *app) latestCheckpoint(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
		}
		if !decodeJSON(w, r, &in) || !a.checkpointsConfigured(w) {
			return
		}
		runID := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, runID, in.ContainerID); !ok {
			return
		}
		var cp, head, branch, base, baseCommit, startBase string
		err := a.cfg.DB.QueryRow(r.Context(), `SELECT checkpoint_id::text, head, branch, base, base_commit, start_base FROM run_artifacts a
			WHERE run_id = $1 AND expires_at > $2
			GROUP BY checkpoint_id, head, branch, base, base_commit, start_base
			HAVING bool_and(uploaded_at IS NOT NULL)
			ORDER BY max(created_at) DESC LIMIT 1`, runID, a.now()).Scan(&cp, &head, &branch, &base, &baseCommit, &startBase)
		if errors.Is(err, pgx.ErrNoRows) {
			workflowMessage(w, http.StatusNotFound, "this run has no checkpoint")
			return
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		rows, err := a.cfg.DB.Query(r.Context(), `SELECT kind, bytes, sha256, object_key FROM run_artifacts
			WHERE run_id = $1 AND checkpoint_id = $2 ORDER BY kind`, runID, cp)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		store := a.cfg.RunCheckpoints
		files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (checkpointFileJSON, error) {
			var f checkpointFileJSON
			var key string
			if err := row.Scan(&f.Kind, &f.Bytes, &f.SHA256, &key); err != nil {
				return f, err
			}
			u, err := store.PresignGet(key, checkpointURLTTL)
			f.URL = u
			return f, err
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"checkpoint_id": cp, "head": head, "branch": branch, "base": base, "base_commit": baseCommit, "start_base": startBase, "files": files})
	}
}

// runGitCredential is POST /api/v2/run-credentials/git-credential {"container_id", "host":
// "github.com", "path": "<owner>/<repo>"} with the container's run credential: the host agent
// forwards a container's `intelligence git-credential get` from its agent socket, and the secret
// broker mints a read token for the repository if it is the run's own or granted to it. 200
// {"repo", "token", "expires_at"} (no-store); refusals are {"error": "<reason>"}: 401, 403 (with
// the broker's reason), 404, 503 when no broker is configured.
func (a *app) runGitCredential(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Host        string `json:"host"`
			Path        string `json:"path"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		fail := func(code int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, "{\"error\":%q}\n", msg)
		}
		path := strings.TrimSuffix(strings.Trim(in.Path, "/"), ".git")
		if in.Host != "github.com" || strings.Count(path, "/") != 1 || !validContainerID(in.ContainerID) {
			fail(http.StatusBadRequest, "want host github.com and path <owner>/<repo>")
			return
		}
		if a.cfg.GitCredentials == nil {
			fail(http.StatusServiceUnavailable, "no secret broker is configured on this server (BROKER_SOCKET)")
			return
		}
		t, err := a.cfg.GitCredentials.GitHubCredential(r.Context(), secretbroker.GitHubCredentialRequest{
			RunToken: r.Header.Get(runTokenHeader), Host: host, ContainerID: in.ContainerID, Repo: "github.com/" + path})
		if err != nil {
			var denied *secretbroker.DeniedError
			switch {
			case errors.As(err, &denied):
				fail(http.StatusForbidden, denied.Error())
			case errors.Is(err, secretbroker.ErrUnauthorized):
				fail(http.StatusUnauthorized, "run credential not accepted")
			case errors.Is(err, secretbroker.ErrBadRequest):
				fail(http.StatusBadRequest, "not a GitHub repository")
			case errors.Is(err, secretbroker.ErrNotFound):
				fail(http.StatusNotFound, "no such run")
			case errors.Is(err, secretbroker.ErrEngine):
				fail(http.StatusServiceUnavailable, "the secret broker has no GitHub App configured")
			default:
				fail(http.StatusBadGateway, "the secret broker is unavailable")
			}
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"repo": t.Repo, "token": t.Token.Reveal(), "expires_at": t.ExpiresAt})
	}
}

// listMergeInputs is POST /api/v2/runs/{id}/merge-inputs {"container_id"} with the container's run
// credential: returns the waiting branches assigned to a merge-agent run (empty for ordinary runs).
func (a *app) listMergeInputs(acct accounts.Account, host string) http.HandlerFunc {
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
		inputs, err := a.wf.MergeAgentInputs(r.Context(), acct.ID, runID)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		if inputs == nil {
			inputs = []workflow.MergeInput{}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"inputs": inputs})
	}
}

// downloadMergeInput is POST /api/v2/runs/{id}/merge-inputs/{branch} {"container_id"} with the
// container's run credential: streams the raw Git bundle of a waiting branch assigned to run id.
func (a *app) downloadMergeInput(acct accounts.Account, host string) http.HandlerFunc {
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
		branchID, err := strconv.ParseInt(r.PathValue("branch"), 10, 64)
		if err != nil || branchID <= 0 {
			workflowMessage(w, http.StatusNotFound, "no such merge input")
			return
		}
		data, err := a.wf.MergeAgentBundle(r.Context(), acct.ID, runID, branchID)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}
}
