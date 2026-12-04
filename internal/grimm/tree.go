package grimm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Worker trees. A worker the manager (or the human) hires with a hire budget may hire sub-workers
// of its own; parent names who hired a worker (NULL: the manager). A worker controls only its own
// subtree: it messages, peeks at, waits on, stops and archives its descendants, and their news
// wakes it rather than the manager. As the trust note on Call says, this keeps agents that follow
// their prompt in their lane; it is not a wall between one host's agents.

// treeNode is a worker's place in the tree.
type treeNode struct {
	Name, Status, AgentID, Parent string
	Depth, Budget, Level          int // Level: how far below the subtree's root (1: a child)
}

func liveStatus(st string) bool { return st == "starting" || st == "running" || st == "idle" }

// treeWorker reads one worker's place in the tree.
func treeWorker(ctx context.Context, tx pgx.Tx, session, name string) (treeNode, error) {
	var n treeNode
	err := tx.QueryRow(ctx, `SELECT name, status, agent_id, coalesce(parent, ''), depth, hire_budget FROM grimm_workers
		WHERE session_id = $1 AND name = $2`, session, strings.ToLower(strings.TrimSpace(name))).
		Scan(&n.Name, &n.Status, &n.AgentID, &n.Parent, &n.Depth, &n.Budget)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, refuse(404, "no worker named %s in this session", name)
	}
	return n, err
}

// subtreeSQL lists root's descendants (root "": every worker) with how far below root each is.
// Depth is bounded by MaxDepthLimit, so the walk is short; the level guard stops a cycle.
const subtreeSQL = `WITH RECURSIVE sub(name, lvl) AS (
		SELECT name, 1 FROM grimm_workers WHERE session_id = $1 AND parent IS NOT DISTINCT FROM nullif($2, '')
		UNION ALL
		SELECT w.name, sub.lvl + 1 FROM grimm_workers w JOIN sub ON w.parent = sub.name WHERE w.session_id = $1 AND sub.lvl < 16
	)
	SELECT w.name, w.status, w.agent_id, coalesce(w.parent, ''), w.depth, w.hire_budget, sub.lvl
	FROM sub JOIN grimm_workers w ON w.session_id = $1 AND w.name = sub.name
	ORDER BY sub.lvl DESC, w.created_at, w.name`

// subtree is root's descendants, deepest first (root "": every worker).
func subtree(ctx context.Context, tx pgx.Tx, session, root string) ([]treeNode, error) {
	rows, err := tx.Query(ctx, subtreeSQL, session, root)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (treeNode, error) {
		var n treeNode
		return n, r.Scan(&n.Name, &n.Status, &n.AgentID, &n.Parent, &n.Depth, &n.Budget, &n.Level)
	})
}

// isDescendant reports whether name is below ancestor in the tree.
func isDescendant(ctx context.Context, tx pgx.Tx, session, ancestor, name string) (bool, error) {
	if ancestor == "" {
		return true, nil
	}
	var ok bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE sub(name, lvl) AS (
			SELECT name, 1 FROM grimm_workers WHERE session_id = $1 AND parent = $2
			UNION ALL
			SELECT w.name, sub.lvl + 1 FROM grimm_workers w JOIN sub ON w.parent = sub.name WHERE w.session_id = $1 AND sub.lvl < 16
		) SELECT EXISTS (SELECT 1 FROM sub WHERE name = $3)`, session, ancestor, strings.ToLower(strings.TrimSpace(name))).Scan(&ok)
	return ok, err
}

// hasLiveDescendant reports whether any worker below name is starting, running or idle.
func hasLiveDescendant(ctx context.Context, tx pgx.Tx, session, name string, workingOnly bool) (bool, error) {
	nodes, err := subtree(ctx, tx, session, name)
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if (workingOnly && (n.Status == "starting" || n.Status == "running")) || (!workingOnly && liveStatus(n.Status)) {
			return true, nil
		}
	}
	return false, nil
}

// liveChildren are the names of parent's live children, oldest first.
func liveChildren(ctx context.Context, tx pgx.Tx, session, parent string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT name FROM grimm_workers WHERE session_id = $1 AND parent = $2
		AND status IN ('starting', 'running', 'idle') ORDER BY created_at, name`, session, parent)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// nearestLiveAncestor is the closest live worker above name, or "" (the manager) if none is.
func nearestLiveAncestor(ctx context.Context, tx pgx.Tx, session, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	var up string
	err := tx.QueryRow(ctx, `WITH RECURSIVE up(name, parent, status, lvl) AS (
			SELECT p.name, p.parent, p.status, 1 FROM grimm_workers c JOIN grimm_workers p ON p.session_id = c.session_id AND p.name = c.parent
			WHERE c.session_id = $1 AND c.name = $2
			UNION ALL
			SELECT w.name, w.parent, w.status, up.lvl + 1 FROM grimm_workers w JOIN up ON w.name = up.parent WHERE w.session_id = $1 AND up.lvl < 16
		) SELECT name FROM up WHERE status IN ('starting', 'running', 'idle') ORDER BY lvl LIMIT 1`, session, name).Scan(&up)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return up, err
}

// subtreeVerbs are what a worker may do to its own descendants (and the manager to anyone).
var subtreeVerbs = map[string]bool{"hire": true, "say": true, "stop": true, "archive": true, "wait": true, "peek": true, "result": true}

// readVerbs only read a worker's log or result; observerRoles may use them on any worker of their
// own session (a reviewer reads the work it reviews), and any worker on itself.
var readVerbs = map[string]bool{"peek": true, "result": true}

// observerRoles are the review roles, which read their session peers' logs and results.
var observerRoles = map[string]bool{"reviewer": true, "checker": true, "auditor": true, "verifier": true}

// authorize checks that who may do verb to target. The manager may act on every worker. A worker
// may hire while it has a hire budget, and say, peek, result, wait, stop and archive only its own
// descendants; it may also peek at and read the result of itself, and a reviewer (observerRoles)
// those of any worker in its session. Every lookup is within session, so no one reaches another
// session's workers. Directives and workflow changes stay the manager's (checked where they run).
func authorize(ctx context.Context, tx pgx.Tx, session string, who Caller, verb, target string) error {
	if who.Role == "manager" || !subtreeVerbs[verb] {
		return nil
	}
	if verb == "peek" && strings.TrimSpace(target) == "" {
		return nil // its own team (peekTeam reads only the caller's subtree)
	}
	if readVerbs[verb] {
		if strings.EqualFold(strings.TrimSpace(target), who.Name) {
			return nil
		}
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM grimm_workers WHERE session_id = $1 AND name = $2`, session, who.Name).Scan(&role); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if observerRoles[role] {
			return nil // worker() then finds target in this session only
		}
	}
	if verb == "hire" {
		me, err := treeWorker(ctx, tx, session, who.Name)
		if err != nil {
			return err
		}
		if me.Budget <= 0 {
			return refuse(403, "only the Grimm manager, or a worker it gave a hire budget, can hire; post to grimm on the bus instead")
		}
		return nil
	}
	if strings.TrimSpace(target) == "" {
		return badRequest("%s needs a worker's name", verb)
	}
	ok, err := isDescendant(ctx, tx, session, who.Name, target)
	if err != nil {
		return err
	}
	if !ok {
		if readVerbs[verb] {
			return refuse(403, "you can %s only yourself and your own sub-workers (reviewers: any worker in this session), and %s is not one of them; post to grimm on the bus instead", verb, target)
		}
		return refuse(403, "you can %s only your own sub-workers, and %s is not one of them; post to grimm on the bus instead", verb, target)
	}
	return nil
}

// readdressWakeups moves the undelivered news addressed to name, which is no longer live, to its
// nearest live ancestor (the manager if none is).
func (s *Service) readdressWakeups(ctx context.Context, tx pgx.Tx, sess Session, name string) (bool, error) {
	to, err := nearestLiveAncestor(ctx, tx, sess.ID, name)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET recipient = $3 WHERE session_id = $1 AND recipient = $2 AND delivered_at IS NULL`,
		sess.ID, name, to)
	return tag.RowsAffected() > 0, err
}

// reparentChildren moves a gone or failed worker's live children to its nearest live ancestor (the
// manager if none is), as Unix re-parents orphans, and tells the new parent once. Depth stays.
func (s *Service) reparentChildren(ctx context.Context, tx pgx.Tx, sess Session, name string) error {
	to, err := nearestLiveAncestor(ctx, tx, sess.ID, name)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `UPDATE grimm_workers SET parent = nullif($3, '') WHERE session_id = $1 AND parent = $2
		AND status IN ('starting', 'running', 'idle') RETURNING name`, sess.ID, name, to)
	if err != nil {
		return err
	}
	moved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if _, err := s.readdressWakeups(ctx, tx, sess, name); err != nil {
		return err
	}
	if len(moved) == 0 {
		return nil
	}
	who := "you"
	if to != "" {
		who = to
	}
	detail := fmt.Sprintf("Worker **%s** is gone, so its live sub-workers %s now report to %s. Their results and turn ends now wake %s; `%s result <name>` reads them.",
		name, strings.Join(moved, ", "), who, who, ctlCmd)
	if err := s.wakeTo(ctx, tx, sess, to, name, "", name+"'s sub-workers moved to "+orManager(to), detail); err != nil {
		return err
	}
	return event(ctx, tx, sess, "intelligence", "workers_reparented", "warn",
		fmt.Sprintf("Moved %s's sub-workers %s to %s", name, strings.Join(moved, ", "), orManager(to)), map[string]any{"from": name, "to": to, "workers": moved})
}

func orManager(name string) string {
	if name == "" {
		return ManagerName
	}
	return name
}
