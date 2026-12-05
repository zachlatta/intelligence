package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// reportSessionContainer is POST /api/v2/grimm/sessions/{id}/container {"container_id",
// "generation", "image", "phase", "detail", "head"}: a V2 Grimm session's container on the calling
// host is in phase, as reportRunContainer records a run's. The session must be a container session
// placed on that host; a report from an older generation than the one recorded is refused (409).
func (a *app) reportSessionContainer(acct accounts.Account, host string) http.HandlerFunc {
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
			in.Head != "" && !gitSHARE.MatchString(in.Head):
			workflowMessage(w, http.StatusBadRequest, "want a container_id, a generation, a known phase and full commit ids")
			return
		}
		if len(in.Detail) > 4000 {
			in.Detail = in.Detail[:4000]
		}
		if err := agenttext.Validate(in.Detail); err != nil {
			in.Detail = "(detail withheld: " + err.Error() + ")"
		}
		id := r.PathValue("id")
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := placedContainerSession(r.Context(), tx, acct.ID, id, host); err != nil {
				return err
			}
			var gen int
			err := tx.QueryRow(r.Context(), `SELECT generation FROM grimm_session_containers WHERE session_id = $1 FOR UPDATE`, id).Scan(&gen)
			if err == nil && in.Generation < gen {
				return runcreds.ErrStaleGeneration
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if _, err := tx.Exec(r.Context(), `INSERT INTO grimm_session_containers
				(session_id, account_id, host, container_id, generation, image, phase, detail, head, created_at, updated_at, ready_at, removed_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7::text, $8, $9, $10::timestamptz, $10::timestamptz,
					CASE WHEN $7::text = 'ready' THEN $10::timestamptz END, CASE WHEN $7::text = 'removed' THEN $10::timestamptz END)
				ON CONFLICT (session_id) DO UPDATE SET host = EXCLUDED.host, container_id = EXCLUDED.container_id,
					generation = EXCLUDED.generation,
					image = CASE WHEN EXCLUDED.image <> '' THEN EXCLUDED.image ELSE grimm_session_containers.image END,
					phase = EXCLUDED.phase, detail = EXCLUDED.detail,
					head = CASE WHEN EXCLUDED.head <> '' THEN EXCLUDED.head ELSE grimm_session_containers.head END,
					updated_at = EXCLUDED.updated_at,
					ready_at = CASE WHEN EXCLUDED.phase = 'ready' THEN EXCLUDED.updated_at
						WHEN grimm_session_containers.generation = EXCLUDED.generation THEN grimm_session_containers.ready_at END,
					removed_at = CASE WHEN EXCLUDED.phase = 'removed' THEN EXCLUDED.updated_at END`,
				id, acct.ID, host, in.ContainerID, in.Generation, in.Image, in.Phase, in.Detail, in.Head, a.now()); err != nil {
				return err
			}
			_, err = tx.Exec(r.Context(), `INSERT INTO grimm_session_container_events (session_id, account_id, at, host, container_id, generation, phase, detail)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, acct.ID, a.now(), host, in.ContainerID, in.Generation, in.Phase, in.Detail)
			return err
		})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"session_id": id, "phase": in.Phase})
	}
}

// placedContainerSession checks that id is acct's container Grimm session, placed on host.
func placedContainerSession(ctx context.Context, tx pgx.Tx, acct int64, id, host string) error {
	if !uuidPattern.MatchString(id) {
		return runcreds.ErrNotFound
	}
	var placed, runtime string
	err := tx.QueryRow(ctx, `SELECT host, runtime FROM grimm_sessions WHERE id = $1::uuid AND account_id = $2`, id, acct).Scan(&placed, &runtime)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return runcreds.ErrNotFound
	case err != nil:
		return err
	case runtime != "container":
		return runcreds.ErrNotContainer
	case placed != host:
		return runcreds.ErrNotPlaced
	}
	return nil
}
