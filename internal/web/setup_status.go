package web

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

const setupBusy = "another is being made"

// setupStatus records a local decision without asking the server to start a build.
// Keep only fixed descriptions. Git output and setup logs never belong here.
func (a *app) setupStatus(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Status      string `json:"status"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		run := r.PathValue("id")
		if _, ok := a.runRoot(w, r, host, run, in.ContainerID); !ok {
			return
		}
		reason, ok := map[string]string{
			"busy":    setupBusy,
			"disk":    "the host is short of disk space",
			"invalid": "the default branch has an invalid setup file",
			"missing": "the default branch has no setup to save",
			"unmade":  "the setup or check failed or its files could not be saved",
			"error":   "the host could not prepare the saved setup",
			"publish": "the host could not store the finished setup",
			"fresh":   "",
		}[in.Status]
		if !ok {
			workflowMessage(w, http.StatusBadRequest, "unknown saved setup status")
			return
		}
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerRun(r.Context(), tx, acct.ID, run, host); err != nil {
				return err
			}
			if err := setupRunActive(r.Context(), tx, run); err != nil {
				return err
			}
			return recordSetupAsk(r.Context(), tx, run, "", reason)
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}
}

func setupRunActive(ctx context.Context, tx pgx.Tx, run string) error {
	var ended bool
	if err := tx.QueryRow(ctx, `SELECT status IN ('failed', 'canceled', 'succeeded') FROM workflow_runs WHERE id = $1`, run).Scan(&ended); err != nil {
		return err
	}
	if ended {
		return runcreds.ErrEnded
	}
	return nil
}

// Keep a single current reason. A duplicate ask while this run's build is busy
// still lets that build report its outcome. Finding a fresh copy retires the id.
func recordSetupAsk(ctx context.Context, tx pgx.Tx, run, id, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE run_environments SET setup_build_reason = nullif($2, ''),
		setup_build_id = CASE WHEN $2 = $4 THEN setup_build_id ELSE nullif($3, '')::uuid END
		WHERE run_id = $1`, run, reason, id, setupBusy)
	return err
}
