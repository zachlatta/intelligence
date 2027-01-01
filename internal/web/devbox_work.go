package web

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/settings"
)

// Which work the system may put on a burst devbox by itself: a row of settings.DevboxWork each, read by
// SQL and changed here, by the signed-in owner only (an agent's host key cannot widen the list).

var githubRepository = regexp.MustCompile(`^[a-z0-9._-]+/[a-z0-9._-]+$`)

// devboxAllowWork: POST /api/devbox/allowed-work {"workflowId","repository"}: that workflow's runs on
// that GitHub repository (owner/name) need no login, so they may go to a box.
func (a *app) devboxAllowWork(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req allowDevboxWorkRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		repo := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(req.Repository)), ".git")
		if !githubRepository.MatchString(repo) {
			http.Error(w, "repository must be a GitHub repository's owner/name", http.StatusBadRequest)
			return
		}
		var found bool
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM workflows WHERE id::text = $1 AND account_id = $2 AND deleted_at IS NULL)`,
				req.WorkflowID, v.acct.ID).Scan(&found); err != nil || !found {
				return err
			}
			// A second POST leaves the row as it is: who listed the work first, and when.
			if _, err := settings.Add(r.Context(), tx, v.acct.ID, settings.DevboxWork{WorkflowID: req.WorkflowID, Repository: repo}, v.acct.Username, a.cfg.Now()); err != nil {
				return err
			}
			return audit.RecordTx(r.Context(), tx, audit.Entry{
				CreatedAt:  a.cfg.Now(),
				AccountID:  audit.AccountID(v.acct.ID),
				Action:     "devbox_allowed_work.add",
				ObjectType: "devbox_allowed_work",
				ObjectID:   req.WorkflowID + ":" + repo,
				Summary:    map[string]any{"workflow_id": req.WorkflowID, "repository": repo},
			})
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.Error(w, "no such workflow", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// devboxDisallowWork: DELETE /api/devbox/allowed-work/{workflow}/{owner}/{name}. Runs that already
// started on a box finish there; a queued one goes back to its own host when its turn comes.
func (a *app) devboxDisallowWork(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wfID := r.PathValue("workflow")
		repo := strings.ToLower(r.PathValue("owner") + "/" + r.PathValue("name"))
		var found bool
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			var err error
			if found, err = settings.Delete(r.Context(), tx, v.acct.ID, settings.DevboxWork{WorkflowID: wfID, Repository: repo}); err != nil || !found {
				return err
			}
			return audit.RecordTx(r.Context(), tx, audit.Entry{
				CreatedAt:     a.cfg.Now(),
				AccountID:     audit.AccountID(v.acct.ID),
				Action:        "devbox_allowed_work.remove",
				ObjectType:    "devbox_allowed_work",
				ObjectID:      wfID + ":" + repo,
				Summary:       map[string]any{"workflow_id": wfID, "repository": repo},
				DeletedCounts: map[string]int64{"devbox_allowed_work": 1},
			})
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.Error(w, "that work is not listed", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

type allowedDevboxWork struct{ WorkflowID, Workflow, Repository string }

// devboxWorkView fills the "Work allowed on devboxes" panel of /hosts.
type devboxWorkView struct {
	Allowed   []allowedDevboxWork
	Workflows []namedOption
	Repos     []string // the GitHub repositories the account's hosts report
}

func readDevboxWork(ctx context.Context, p *pgxpool.Pool) (*devboxWorkView, error) {
	var out devboxWorkView
	rows, err := p.Query(ctx, `SELECT w.id::text, w.name, a.value->>'repository' FROM settings a JOIN workflows w ON w.id = (a.value->>'workflow_id')::uuid
		WHERE a.scope = 'devbox_work' AND w.deleted_at IS NULL ORDER BY lower(w.name), a.value->>'repository'`)
	if err != nil {
		return nil, err
	}
	if out.Allowed, err = pgx.CollectRows(rows, pgx.RowToStructByPos[allowedDevboxWork]); err != nil {
		return nil, err
	}
	rows, err = p.Query(ctx, "SELECT id::text, name FROM workflows WHERE deleted_at IS NULL ORDER BY lower(name), id")
	if err != nil {
		return nil, err
	}
	if out.Workflows, err = pgx.CollectRows(rows, pgx.RowToStructByPos[namedOption]); err != nil {
		return nil, err
	}
	rows, err = p.Query(ctx, `SELECT DISTINCT github_repository(origin_url) FROM host_repositories
		WHERE github_repository(origin_url) <> '' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	out.Repos, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return &out, err
}
