package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (a *app) boxes() box.Store { return box.Store{DB: a.cfg.DB, Now: a.cfg.Now} }

func (a *app) sweepBoxes(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := a.boxes().Sweep(ctx); err != nil && ctx.Err() == nil {
				log.Printf("box controller: %v", err)
			}
		}
	}
}

func (a *app) boxRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+boxwire.DisplayPath, a.display)
	handler := func(action string) http.HandlerFunc {
		return a.hostWrite(func(acct accounts.Account, host string) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				actor := box.Actor{Account: acct.ID, Host: host}
				if !a.permitBox(w, r, actor) {
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				a.boxAction(w, r, actor, action)
			}
		})
	}
	mux.HandleFunc("POST /api/boxes", handler("create"))
	mux.HandleFunc("POST /api/boxes/sync", handler("sync"))
	mux.HandleFunc("POST /api/boxes/report", handler("report"))
	for _, action := range []string{"attach", "exec", "stop", "resume", "remove"} {
		mux.HandleFunc("POST /api/boxes/{id}/"+action, handler(action))
	}
}

func (a *app) boxStream(ctx context.Context, actor box.Actor) string {
	var stream string
	err := a.cfg.DB.QueryRow(ctx, `SELECT h.stream_id::text FROM hosts h JOIN host_keys k ON k.host=h.name
 WHERE k.account_id=$1 AND h.name=$2 AND NOT h.ephemeral AND h.archived_at IS NULL AND h.lifecycle NOT IN ('lost','retired')
 AND h.stream_id IS NOT NULL AND h.last_seen > $3::timestamptz-interval '1 minute'
 AND NOT EXISTS (SELECT FROM devbox_instances d WHERE d.host_name=h.name)`, actor.Account, actor.Host, a.cfg.Now()).Scan(&stream)
	if err != nil {
		return ""
	}
	return stream
}
func (a *app) permitBox(w http.ResponseWriter, r *http.Request, actor box.Actor) bool {
	if r.Header.Get(runTokenHeader) != "" || r.Header.Get(runner.ContainerHeader) != "" || r.Header.Get(workflow.AgentTokenHeader) != "" || r.Header.Get(workflow.BotTurnHeader) != "" || a.boxStream(r.Context(), actor) == "" {
		workflowMessage(w, 403, "use a connected permanent host outside a container")
		return false
	}
	return true
}

func (a *app) boxAction(w http.ResponseWriter, r *http.Request, actor box.Actor, action string) {
	ctx := r.Context()
	s := a.boxes()
	var err error
	switch action {
	case "sync":
		jobs, e := a.syncBoxes(ctx, actor)
		if e == nil {
			writeJSON(w, jobs)
			return
		}
		err = e
	case "report":
		var in boxwire.Report
		if !decodeJSON(w, r, &in) {
			return
		}
		err = s.Observe(ctx, actor, in)
	default:
		var in boxwire.Action
		if !decodeJSON(w, r, &in) {
			return
		}
		k := box.Key{ID: r.PathValue("id"), Generation: in.Generation}
		if action != "create" && (!uuidPattern.MatchString(k.ID) || k.Generation < 1) {
			workflowMessage(w, 400, "want box id and generation")
			return
		}
		switch action {
		case "create":
			a.createBox(w, r, actor, in)
			return
		case "stop":
			err = s.Stop(ctx, actor, k)
		case "resume":
			err = s.Resume(ctx, actor, k)
		case "remove":
			err = s.Delete(ctx, actor, k, in.Manifest)
		default:
			err = a.reserveDisplay(w, r, actor, k, in, action == "exec")
			if err == nil {
				return
			}
		}
	}
	if err != nil {
		if errors.Is(err, box.ErrConflict) || errors.Is(err, pgx.ErrNoRows) {
			workflowMessage(w, 409, "box unavailable or changed, check shell status")
			return
		}
		workflowMessage(w, 500, "box operation failed")
		return
	}
	writeJSON(w, map[string]bool{"accepted": true})
}

func (a *app) createBox(w http.ResponseWriter, r *http.Request, actor box.Actor, in boxwire.Action) {
	ctx := r.Context()
	if !uuidPattern.MatchString(in.Request) || in.Branch != "" && (in.Repo == "" || !runner.ValidBranch(in.Branch)) {
		workflowMessage(w, 400, "invalid request id or branch")
		return
	}
	spec := box.Spec{Request: in.Request, Branch: in.Branch}
	if in.Repo != "" {
		err := pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) error {
			repo, err := workflow.NamedRepository(ctx, tx, actor.Account, in.Repo)
			spec.Repo = workflow.CanonicalRepository(repo)
			return err
		})
		if err != nil || spec.Repo == "" {
			workflowMessage(w, 400, "specify a GitHub repository as owner/name")
			return
		}
		access, err := a.repositoryAccess(ctx, actor.Account, spec.Repo)
		if err != nil || access.Status != secretbroker.GitHubAllowed {
			workflowMessage(w, 409, "GitHub App access unavailable for this repository")
			return
		}
	}
	if err := a.cfg.DB.QueryRow(ctx, "SELECT image_ref FROM runtime_images WHERE platform='linux/amd64' ORDER BY published_at DESC,digest LIMIT 1").Scan(&spec.Image); err != nil {
		workflowMessage(w, 409, "no runtime image available")
		return
	}
	b, err := a.boxes().Create(ctx, actor, spec)
	if err != nil {
		workflowMessage(w, 409, "cannot open box with this request")
		return
	}
	writeJSONStatus(w, 201, b)
}

func (a *app) syncBoxes(ctx context.Context, actor box.Actor) ([]boxwire.Assignment, error) {
	if tag, err := a.cfg.DB.Exec(ctx, `UPDATE hosts SET box_ready_at=$2 WHERE name=$1 AND runtime IN ('container','both') AND NOT intermittent`, actor.Host, a.cfg.Now()); err != nil || tag.RowsAffected() != 1 {
		return nil, box.ErrConflict
	}
	disabled, err := fleet.DisabledProviders(ctx, a.cfg.DB)
	if err != nil {
		return nil, err
	}
	var providers []string
	for _, p := range workflow.Providers() {
		if fleet.CheckProvider(disabled, p) == nil {
			providers = append(providers, p)
		}
	}
	rows, err := a.cfg.DB.Query(ctx, `SELECT b.id::text,b.generation,b.repo,b.branch,b.image,b.phase,p.host,p.placed_at,
 coalesce(e.id::text,''),coalesce(b.snapshot_meta->>'manifest',''), b.storage_path='' FROM boxes b JOIN box_placements p ON p.box_id=b.id
 LEFT JOIN shell_sessions e ON e.box_id=b.id AND e.generation=b.generation AND e.ended_at IS NULL
 WHERE b.account_id=$1 AND b.owner_kind='personal' AND p.host=$2 AND b.phase IN ('starting','running','stopping','removing')`, actor.Account, actor.Host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (boxwire.Assignment, error) {
		j := boxwire.Assignment{Providers: providers}
		err := row.Scan(&j.ID, &j.Generation, &j.Repo, &j.Branch, &j.Image, &j.Phase, &j.Host, &j.Placed, &j.Session, &j.Manifest, &j.Fresh)
		return j, err
	})
}
