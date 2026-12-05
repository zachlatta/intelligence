package grimm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// V2 Grimm sessions on containers (README, Grimm on containers). A container session
// (grimm_sessions.runtime 'container') is made only when the server has the runtime on
// (ContainerRuntime). It has no host of its own: it waits in its pool (grimm_session_placements)
// until the pool scheduler places it, and LaunchContainer then has that host start one run
// container for it, keyed by the session's id, from the newest published runtime image, cloning
// the session's repository onto the session's branch. Ending the session removes the container.
//
// The V1 supervisor never drives a container session: it reconciles only runtime 'paseo'.

var poolRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// createContainerSession makes a container session of n (already checked for the fields every
// session shares) and asks the pool scheduler to place it.
func (s *Service) createContainerSession(ctx context.Context, account int64, n NewSession) (string, error) {
	if n.Sandbox {
		return "", badRequest("a container session runs in its own container already: leave sandbox off")
	}
	if n.Repo == "" {
		return "", badRequest("a container session needs its repository's https URL")
	}
	if u, err := url.Parse(n.Repo); err != nil || u.Scheme != "https" {
		return "", badRequest("a container session's repository must be an https URL (https://github.com/<owner>/<repo>)")
	}
	if _, _, err := runner.CloneURL(n.Repo); err != nil {
		return "", badRequest("%v", err)
	}
	if n.Host == "auto" {
		n.Host = ""
	}
	if n.Host != "" && !hostclient.ValidName(n.Host) {
		return "", badRequest("%s is not one of your hosts", n.Host)
	}
	if n.Pool != "" && !poolRe.MatchString(n.Pool) {
		return "", badRequest("the pool is not a pool name")
	}
	if len(n.Title) > 200 {
		return "", badRequest("the title is longer than 200 bytes")
	}
	if n.Base != "" && (!branchRe.MatchString(n.Base) || strings.Contains(n.Base, "..")) {
		return "", badRequest("the base branch is not a branch name")
	}
	var id string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if n.ManagerProvider != "" {
			disabled, err := plans.GrimmDisabledProviders(ctx, tx)
			if err != nil {
				return err
			}
			if plans.IsDisabled(disabled, n.ManagerProvider) {
				return badRequest("provider %s is disabled", n.ManagerProvider)
			}
		}
		if n.Host != "" {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE account_id = $1 AND host = $2)`, account, n.Host).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return badRequest("%s is not one of your hosts", n.Host)
			}
		}
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
			return err
		}
		sess := Session{ID: id, Account: account, Repo: n.Repo, Title: n.Title, Branch: "grimm/" + id[:8], MaxWorkers: n.MaxWorkers,
			MaxDepth: DefaultMaxDepth, Status: "active", ManagerProvider: n.ManagerProvider, ManagerModel: n.ManagerModel,
			ManagerThinking: n.ManagerThinking, ManagerServiceTier: n.ManagerServiceTier, Runtime: workflow.RuntimeContainer}
		if sess.Title == "" {
			sess.Title = strings.TrimSuffix(path.Base(n.Repo), ".git")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_sessions (id, account_id, host, repo, title, branch, base, max_workers, created_at,
			requested_manager_provider, requested_manager_model, requested_manager_thinking, requested_manager_service_tier, runtime)
			VALUES ($1, $2, '', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`, id, account, n.Repo, sess.Title, sess.Branch, n.Base,
			n.MaxWorkers, s.now(), n.ManagerProvider, n.ManagerModel, n.ManagerThinking, n.ManagerServiceTier, workflow.RuntimeContainer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, $2, 1, $3, $4)`,
			id, account, SeedDirective, seedAuthor); err != nil {
			return err
		}
		err := scheduler.EnqueueSession(ctx, tx, id, scheduler.Request{Pool: n.Pool, Host: n.Host}, s.now())
		switch {
		case errors.Is(err, scheduler.ErrNoEligibleHost):
			return conflict("%v", err)
		case errors.Is(err, scheduler.ErrBadRequest):
			return badRequest("%v", err)
		case err != nil:
			return err
		}
		pool := n.Pool
		if pool == "" {
			pool = scheduler.DefaultPool
		}
		where := "any host of pool " + pool
		if n.Host != "" {
			where = n.Host
		}
		msg := fmt.Sprintf("Started a container session in %s (branch %s); it waits for %s", n.Repo, sess.Branch, where)
		if err := event(ctx, tx, sess, "human", "session", "info", msg, n); err != nil {
			return err
		}
		return notify(ctx, tx, id)
	})
	return id, err
}

// LaunchContainer starts a placed container session's container on its host (the scheduler's
// LaunchSession, in its placing transaction): a run_container_create of the session, at the
// placement's generation, from the newest published runtime image. An error rolls the placement
// back, and the session waits for the next pass.
func (s *Service) LaunchContainer(ctx context.Context, tx pgx.Tx, p scheduler.SessionPlacement) error {
	// A plain read, not session()'s advisory lock: the scheduler already holds the session's row in
	// this transaction, and a request holding the advisory lock may be waiting on that row.
	sess := Session{ID: p.SessionID, Account: p.AccountID}
	var base, status, runtime string
	err := tx.QueryRow(ctx, `SELECT repo, branch, base, status, runtime, requested_manager_provider FROM grimm_sessions
		WHERE id = $1 AND account_id = $2`, p.SessionID, p.AccountID).Scan(&sess.Repo, &sess.Branch, &base, &status, &runtime, &sess.ManagerProvider)
	if err != nil {
		return err
	}
	if runtime != workflow.RuntimeContainer || status != "active" {
		return fmt.Errorf("session %s is not an active container session", p.SessionID)
	}
	var image string
	err = tx.QueryRow(ctx, `SELECT image_ref FROM runtime_images ORDER BY published_at DESC, digest LIMIT 1`).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("no runtime image is published yet (intelligence runtime-image publish)")
	}
	if err != nil {
		return err
	}
	provider := sess.ManagerProvider
	if provider == "" {
		provider = ManagerProvider
	}
	if _, err := enqueue(ctx, tx, p.Host, hostclient.RunContainerCreateKind, hostclient.RunContainerCreateArgs{
		RunID: p.SessionID, Generation: p.Generation, Image: image, Repo: sess.Repo, Branch: sess.Branch, Base: base,
		CPUs: p.CPUs, MemoryMB: int(p.Mem >> 20), Providers: []string{provider}, Session: true,
	}, commandTTL, s.now()); err != nil {
		return err
	}
	msg := fmt.Sprintf("Placed the session's container on %s (generation %d)", p.Host, p.Generation)
	if p.LostHost != "" {
		msg = fmt.Sprintf("%s lost the session's container: placed it again on %s (generation %d)", p.LostHost, p.Host, p.Generation)
	}
	if err := event(ctx, tx, sess, "intelligence", "container_placed", "info", msg,
		map[string]any{"host": p.Host, "generation": p.Generation, "image": image, "lostHost": p.LostHost}); err != nil {
		return err
	}
	return notify(ctx, tx, sess.ID)
}

// archiveContainerSession ends a container session: it has no Paseo manager or workers on a host
// to stop, so its container (if placed) is removed and it is archived, which frees its room and
// revokes its run credentials.
func (s *Service) archiveContainerSession(ctx context.Context, tx pgx.Tx, sess Session) error {
	if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $2 WHERE session_id = $1 AND delivered_at IS NULL`, sess.ID, s.now()); err != nil {
		return err
	}
	// The host again, under the row lock the scheduler's placing transaction holds: a placement
	// that committed after sess was read has a container to remove too.
	if err := tx.QueryRow(ctx, `SELECT host FROM grimm_sessions WHERE id = $1 FOR UPDATE`, sess.ID).Scan(&sess.Host); err != nil {
		return err
	}
	if sess.Host != "" {
		if _, err := enqueue(ctx, tx, sess.Host, hostclient.RunContainerRemoveKind, hostclient.RunContainerRemoveArgs{RunID: sess.ID},
			commandTTL, s.now()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET status = 'archived', archived_at = $2 WHERE id = $1`, sess.ID, s.now()); err != nil {
		return err
	}
	if _, err := threadRow(ctx, tx, sess, "divider", "intelligence", "Session ended", nil); err != nil {
		return err
	}
	if err := event(ctx, tx, sess, "human", "archive_session", "info", "Ended the session", nil); err != nil {
		return err
	}
	return notify(ctx, tx, sess.ID)
}
