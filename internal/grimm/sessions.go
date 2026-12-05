package grimm

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
	"github.com/zachlatta/intelligence/internal/sandbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// SeedDirective is every new session's first standing rule. Landing the session's own desk notes
// is the one push it allows (Zach, 2026-11-29); migration
// 20261129T1940_grimm_seed_directive_lands_desk_notes moves active sessions from the old text.
const SeedDirective = "Never push, deploy, publish, open pull requests or send external messages. One exception: in desk, land this session's own work/YYYY-MM-DD-* notes on desk main with desk's bin/land, after a secrets check and transient cleanup (desk AGENTS.md), and do so before archiving or ending the session. Never push other repositories or other files; production changes go through workflows."

// seedAuthor is who the seed directive is added by; only the human can remove such a rule.
const seedAuthor = "intelligence"

// NewSession is what a session is made with.
type NewSession struct {
	Host            string `json:"host"`
	Repo            string `json:"repo"`
	Title           string `json:"title"`
	Base            string `json:"base"`
	MaxWorkers      int    `json:"maxWorkers"`
	ManagerProvider string `json:"managerProvider"`
	ManagerModel    string `json:"managerModel"`
	ManagerThinking string `json:"managerThinking"`
	// ManagerServiceTier is a codex manager's speed: "" (Paseo's default), priority (Fast) or
	// ultrafast, passed to Paseo as the service_tier feature value, as for a workflow's orchestrator.
	ManagerServiceTier string `json:"managerServiceTier,omitempty"`
	Sandbox            bool   `json:"sandbox"`
	SandboxImage       string `json:"sandboxImage"`
	// Runtime is what the session's manager and workers run on: "" or paseo (V1, the host's Paseo
	// daemon), or container (V2: one container the pool scheduler places), which is refused unless
	// the server has it on (Service.ContainerRuntime, GRIMM_CONTAINER_RUNTIME).
	Runtime string `json:"runtime,omitempty"`
	// Pool is the pool a container session waits in for a host ("" is the default pool); a
	// container session's Host is optional ("" or auto: any host of the pool) and its Repo is the
	// repository's https URL.
	Pool string `json:"pool,omitempty"`
}

// managerSpeed checks a manager provider and speed together: the default manager is Claude,
// which takes no speed.
func managerSpeed(prov, tier string) error {
	if prov == "" {
		prov = ManagerProvider
	}
	return checkServiceTier("the manager's", prov, tier)
}

var branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// DeskName is the repository a session starts in when none is named: desk, the general
// workspace, where answer agents also run.
const DeskName = "desk"

// DeskRepo is host's desk checkout, or "" when it has none: a git directory in host_repositories
// (the registered-project and workspace catalog answer agents use) named desk by its project or
// its directory's base name, case-insensitively.
func DeskRepo(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, host string) (string, error) {
	var dir string
	err := q.QueryRow(ctx, `SELECT directory FROM host_repositories
		WHERE host = $1 AND directory LIKE '/%' AND (lower(regexp_replace(rtrim(directory, '/'), '^.*/', '')) = $2 OR lower(trim(project)) = $2)
		ORDER BY lower(regexp_replace(rtrim(directory, '/'), '^.*/', '')) = $2 DESC, directory LIMIT 1`, host, DeskName).Scan(&dir)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return path.Clean(dir), nil
}

// CreateSession starts a session for account on a connected host of its: a new git worktree of
// the repository (desk when none is named) on its own branch, where the manager starts on the
// first message. A session never works in a main checkout, desk's included.
func (s *Service) CreateSession(ctx context.Context, account int64, n NewSession) (string, error) {
	n.Host, n.Repo, n.Title, n.Base = strings.TrimSpace(n.Host), strings.TrimSpace(n.Repo), strings.TrimSpace(n.Title), strings.TrimSpace(n.Base)
	n.ManagerProvider = strings.ToLower(strings.TrimSpace(n.ManagerProvider))
	n.ManagerModel = strings.TrimSpace(n.ManagerModel)
	n.ManagerThinking = strings.TrimSpace(n.ManagerThinking)
	n.ManagerServiceTier = strings.ToLower(strings.TrimSpace(n.ManagerServiceTier))
	n.SandboxImage = strings.TrimSpace(n.SandboxImage)
	n.Runtime = strings.ToLower(strings.TrimSpace(n.Runtime))
	n.Pool = strings.TrimSpace(n.Pool)
	container := n.Runtime == workflow.RuntimeContainer && s.ContainerRuntime
	if !container {
		if err := workflow.CheckRuntime(n.Runtime); err != nil {
			return "", badRequest("%v", err)
		}
		n.Runtime = workflow.RuntimePaseo
	}
	if !n.Sandbox {
		n.SandboxImage = ""
	}
	if n.Sandbox && n.SandboxImage != "" {
		if err := sandbox.ValidateImage(n.SandboxImage); err != nil {
			return "", badRequest("%v", err)
		}
	}
	if (n.ManagerProvider == "") != (n.ManagerModel == "") {
		return "", badRequest("managerProvider and managerModel must be set together")
	}
	if len(n.ManagerProvider) > 64 || len(n.ManagerModel) > 128 || len(n.ManagerThinking) > 64 {
		return "", badRequest("manager model selection is too long")
	}
	if n.ManagerProvider == "antigravity" {
		n.ManagerThinking = ""
	}
	if err := managerSpeed(n.ManagerProvider, n.ManagerServiceTier); err != nil {
		return "", err
	}
	if n.MaxWorkers == 0 {
		n.MaxWorkers = DefaultMaxWorkers
	}
	if n.MaxWorkers < 1 || n.MaxWorkers > MaxWorkersLimit {
		return "", badRequest("the worker cap must be 1 to %d", MaxWorkersLimit)
	}
	if container {
		return s.createContainerSession(ctx, account, n)
	}
	if !hostclient.ValidName(n.Host) {
		return "", badRequest("pick a host")
	}
	if n.Repo != "" && (!path.IsAbs(n.Repo) || path.Clean(n.Repo) != n.Repo || len(n.Repo) > 1024 || n.Repo == "/") {
		return "", badRequest("the repository must be a clean absolute directory on the host")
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
		// available: online, and for a host that comes and goes (a laptop), up a minute and reporting
		var available, containerAvail bool
		var availability, defaultImage string
		var containerProviders []string
		err := tx.QueryRow(ctx, `SELECT coalesce(h.available, false), coalesce(h.availability, 'offline'), coalesce(hs.container_available, false),
			coalesce(hs.container_default_image, ''), coalesce(hs.container_providers, '{}')
			FROM host_keys k
			LEFT JOIN host_status h ON h.name = k.host
			LEFT JOIN hosts hs ON hs.name = k.host
			WHERE k.account_id = $1 AND k.host = $2`, account, n.Host).Scan(&available, &availability, &containerAvail, &defaultImage, &containerProviders)
		if errors.Is(err, pgx.ErrNoRows) {
			return badRequest("%s is not one of your hosts", n.Host)
		}
		if err != nil {
			return err
		}
		switch {
		case availability == "archived":
			return conflict("%s is archived: unarchive it to start a session there", n.Host)
		case availability == "away":
			return conflict("%s comes and goes and is away: start the session once it is back", n.Host)
		case availability == "returning":
			return conflict("%s comes and goes and has just come back: try again in a minute", n.Host)
		case !available:
			return conflict("%s is not connected", n.Host)
		}
		if n.Sandbox && (!containerAvail || len(containerProviders) == 0) {
			return conflict("%s does not have Docker sandbox support available", n.Host)
		}
		if err := checkManagerChoice(ctx, tx, n.Host, n.Sandbox, containerProviders, n.ManagerProvider, n.ManagerModel, n.ManagerThinking); err != nil {
			return err
		}
		if n.Sandbox && n.SandboxImage == "" {
			n.SandboxImage = defaultImage
		}
		if n.Repo == "" {
			if n.Repo, err = DeskRepo(ctx, tx, n.Host); err != nil {
				return err
			}
			if n.Repo == "" {
				return badRequest("%s has no desk repository registered: name a repository", n.Host)
			}
		}
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
			return err
		}
		sandboxStatus := ""
		if n.Sandbox {
			sandboxStatus = "pending"
		}
		sess := Session{ID: id, Account: account, Host: n.Host, Repo: n.Repo, Title: n.Title, Branch: "grimm/" + id[:8], MaxWorkers: n.MaxWorkers, MaxDepth: DefaultMaxDepth, Status: "active",
			ManagerProvider: n.ManagerProvider, ManagerModel: n.ManagerModel, ManagerThinking: n.ManagerThinking, ManagerServiceTier: n.ManagerServiceTier,
			Sandbox: n.Sandbox, SandboxImage: n.SandboxImage, SandboxStatus: sandboxStatus}
		if sess.Title == "" {
			sess.Title = path.Base(n.Repo)
		}
		title := "Grimm: " + sess.Title
		c, err := enqueue(ctx, tx, n.Host, hostclient.CreateWorkspaceKind, hostclient.CreateWorkspaceArgs{
			Cwd: n.Repo, Worktree: true, Branch: sess.Branch, Base: n.Base, Title: cut(title, 120)}, commandTTL, s.now())
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_sessions (id, account_id, host, repo, title, branch, base, max_workers, workspace_command_id, created_at,
			requested_manager_provider, requested_manager_model, requested_manager_thinking, container, container_image, container_status, requested_manager_service_tier, runtime)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)`, id, account, n.Host, n.Repo, sess.Title, sess.Branch, n.Base, n.MaxWorkers, c.ID, s.now(),
			n.ManagerProvider, n.ManagerModel, n.ManagerThinking, n.Sandbox, n.SandboxImage, sandboxStatus, n.ManagerServiceTier, n.Runtime); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, $2, 1, $3, $4)`,
			id, account, SeedDirective, seedAuthor); err != nil {
			return err
		}
		startMsg := "Started a session on " + n.Host + " in " + n.Repo + " (branch " + sess.Branch + ")"
		if n.Sandbox {
			startMsg = "Started a sandboxed session on " + n.Host + " in " + n.Repo + " (branch " + sess.Branch + ")"
		}
		if err := event(ctx, tx, sess, "human", "session", "info", startMsg, n); err != nil {
			return err
		}
		return notify(ctx, tx, id)
	})
	return id, err
}

// checkManagerChoice refuses a manager provider a sandbox session's host does not wrap
// (containerProviders) and a thinking level the chosen (or default) model lacks on host.
func checkManagerChoice(ctx context.Context, tx pgx.Tx, host string, sandbox bool, containerProviders []string, prov, model, thinking string) error {
	if sandbox && prov != "" && !slices.Contains(containerProviders, prov) {
		return badRequest("provider %s is not configured for Docker sandbox on %s (configured: %s)", prov, host, strings.Join(containerProviders, ", "))
	}
	if thinking == "" {
		return nil
	}
	if prov == "" {
		prov, model = ManagerProvider, ManagerModel
	}
	var allowed []string
	err := tx.QueryRow(ctx, `SELECT coalesce(thinking, '{}') FROM provider_models WHERE host = $1 AND provider = $2 AND id = $3`,
		host, prov, model).Scan(&allowed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if len(allowed) > 0 && !slices.Contains(allowed, thinking) {
		return badRequest("thinking level %q is not supported by %s/%s on %s (available: %s)",
			thinking, prov, model, host, strings.Join(allowed, ", "))
	}
	return nil
}

// SessionUpdate changes a session: its worker cap, title, or manager model/provider.
type SessionUpdate struct {
	MaxWorkers      *int    `json:"maxWorkers"`
	MaxDepth        *int    `json:"maxDepth"` // how many levels of workers the tree may have, 1 to MaxDepthLimit
	Title           *string `json:"title"`
	ManagerProvider *string `json:"managerProvider"`
	ManagerModel    *string `json:"managerModel"`
	ManagerThinking *string `json:"managerThinking"`
	// ManagerServiceTier is the codex manager's speed ("" for the default). Switching the manager
	// off codex without naming one drops it.
	ManagerServiceTier *string `json:"managerServiceTier"`
}

func (s *Service) UpdateSession(ctx context.Context, account int64, id string, u SessionUpdate) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if u.MaxWorkers != nil {
			if err := s.setMaxWorkers(ctx, tx, sess, *u.MaxWorkers); err != nil {
				return err
			}
		}
		if u.MaxDepth != nil {
			if *u.MaxDepth < 1 || *u.MaxDepth > MaxDepthLimit {
				return badRequest("the worker tree's depth must be 1 to %d", MaxDepthLimit)
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET max_depth = $2 WHERE id = $1`, id, *u.MaxDepth); err != nil {
				return err
			}
			if err := event(ctx, tx, sess, "human", "max_depth", "info", fmt.Sprintf("Set the worker tree's depth to %d", *u.MaxDepth), map[string]int{"maxDepth": *u.MaxDepth}); err != nil {
				return err
			}
		}
		if u.Title != nil {
			t := strings.TrimSpace(*u.Title)
			if t == "" || len(t) > 200 {
				return badRequest("a title is 1 to 200 bytes")
			}
			if t != sess.Title {
				if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET title = $2 WHERE id = $1`, id, t); err != nil {
					return err
				}
				if err := event(ctx, tx, sess, "human", "rename", "info", fmt.Sprintf("Renamed the session to %q", t), map[string]string{"from": sess.Title, "to": t}); err != nil {
					return err
				}
				// The Paseo workspace was created as "Grimm: <title>"; keep it in step. A session
				// whose worktree is not made yet has no workspace to rename; a container session's
				// workspace is in its container, where nobody sees its name.
				if sess.WorkspaceID != "" && !sess.inContainer() {
					if _, err := enqueue(ctx, tx, sess.Host, hostclient.RenameWorkspaceKind, hostclient.WorkspaceArgs{
						WorkspaceID: sess.WorkspaceID, Title: cut("Grimm: "+t, 120),
					}, commandTTL, s.now()); err != nil {
						return err
					}
				}
			}
		}
		if u.ManagerProvider != nil || u.ManagerModel != nil || u.ManagerThinking != nil || u.ManagerServiceTier != nil {
			prov, model, think, tier := sess.ManagerProvider, sess.ManagerModel, sess.ManagerThinking, sess.ManagerServiceTier
			if u.ManagerProvider != nil {
				prov = strings.ToLower(strings.TrimSpace(*u.ManagerProvider))
			}
			if u.ManagerModel != nil {
				model = strings.TrimSpace(*u.ManagerModel)
			}
			if u.ManagerThinking != nil {
				think = strings.TrimSpace(*u.ManagerThinking)
			}
			if (prov == "") != (model == "") {
				return badRequest("managerProvider and managerModel must be set together")
			}
			if len(prov) > 64 || len(model) > 128 || len(think) > 64 {
				return badRequest("manager model selection is too long")
			}
			if prov == "antigravity" {
				think = ""
			}
			if u.ManagerServiceTier != nil {
				tier = strings.ToLower(strings.TrimSpace(*u.ManagerServiceTier))
			} else if prov != "codex" {
				tier = "" // a codex speed does not carry over to another provider
			}
			if err := managerSpeed(prov, tier); err != nil {
				return err
			}
			if prov != "" {
				disabled, err := plans.GrimmDisabledProviders(ctx, tx)
				if err != nil {
					return err
				}
				if plans.IsDisabled(disabled, prov) {
					return badRequest("provider %s is disabled", prov)
				}
			}
			var containerProviders []string
			if sess.Sandbox {
				if containerProviders, err = sandboxProviders(ctx, tx, sess.Host); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if err := checkManagerChoice(ctx, tx, sess.Host, sess.Sandbox, containerProviders, prov, model, think); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_sessions
				SET requested_manager_provider = $2, requested_manager_model = $3, requested_manager_thinking = $4, requested_manager_service_tier = $5
				WHERE id = $1`, id, prov, model, think, tier); err != nil {
				return err
			}
		}
		return notify(ctx, tx, id)
	})
}

// setMaxWorkers updates the session's live-worker cap and notifies a running or starting manager
// when the cap actually changed, so it does not stay stuck on the cap baked into its first prompt.
func (s *Service) setMaxWorkers(ctx context.Context, tx pgx.Tx, sess Session, n int) error {
	if n < 1 || n > MaxWorkersLimit {
		return badRequest("the worker cap must be 1 to %d", MaxWorkersLimit)
	}
	if n == sess.MaxWorkers {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET max_workers = $2 WHERE id = $1`, sess.ID, n); err != nil {
		return err
	}
	if err := event(ctx, tx, sess, "human", "cap", "info", fmt.Sprintf("Set the worker cap to %d", n), map[string]int{"maxWorkers": n}); err != nil {
		return err
	}
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil || !ok {
		return err
	}
	summary := fmt.Sprintf("worker cap set to %d", n)
	detail := fmt.Sprintf("The session's live-worker cap changed from %d to %d. You may now have up to %d live workers.", sess.MaxWorkers, n, n)
	if m.Status == "live" && m.AgentID != "" {
		text := updateText([]string{detail})
		c, err := s.agentCmd(ctx, tx, sess, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: m.AgentID, Text: text, Behavior: hostclient.Steer})
		if err != nil {
			return err
		}
		_, err = threadRow(ctx, tx, sess, "update", "intelligence", text, map[string]any{"summaries": []string{summary}, "commandId": c.ID})
		return err
	}
	if m.Status == "starting" {
		return s.wake(ctx, tx, sess, "", summary, detail)
	}
	return nil
}

// RequestWorktreeDiff enqueues a worktree_diff host command for the session's workspace so the
// browser can inspect whether the worktree is clean or show a browsable diff of uncommitted
// changes before ending the session. Returns "" when the session has no workspace yet.
func (s *Service) RequestWorktreeDiff(ctx context.Context, account int64, id string) (string, error) {
	var cmdID string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if sess.WorkspaceID == "" || sess.inContainer() { // a container's checkout is not on its host
			return nil
		}
		c, err := enqueue(ctx, tx, sess.Host, hostclient.WorktreeDiffKind, hostclient.WorkspaceArgs{
			WorkspaceID: sess.WorkspaceID,
		}, commandTTL, s.now())
		if err != nil {
			return err
		}
		cmdID = c.ID
		return nil
	})
	return cmdID, err
}

// ArchiveSession stops and archives the manager and every live worker, optionally deletes the
// session's git worktree via Paseo (always keeping the grimm/<id> branch), drops pending wakeups,
// and marks the session archived. Thread history, transcripts and roster remain readable through
// /api/sql; pending workflow proposals stay open on the Proposals page and running workflows keep
// running.
func (s *Service) ArchiveSession(ctx context.Context, account int64, id string, deleteWorktree bool) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := activeSession(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if sess.Runtime == workflow.RuntimeContainer {
			return s.archiveContainerSession(ctx, tx, sess)
		}
		if _, err := s.archiveWorkersOpts(ctx, tx, sess, "", "human", true); err != nil {
			return err
		}
		if err := s.endManager(ctx, tx, sess, true); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $2 WHERE session_id = $1 AND delivered_at IS NULL`, id, s.now()); err != nil {
			return err
		}
		if sess.Sandbox && sess.SandboxStatus != "removed" && sess.SandboxStatus != "removing" {
			rmCmd, err := enqueue(ctx, tx, sess.Host, hostclient.SandboxRemoveKind, hostclient.SandboxRemoveArgs{
				SessionID:   sess.ID,
				ContainerID: sess.SandboxContainerID,
			}, commandTTL, s.now())
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET container_status = 'removing', container_remove_command_id = $2 WHERE id = $1`, id, rmCmd.ID); err != nil {
				return err
			}
		}
		if deleteWorktree && sess.WorkspaceID != "" {
			if _, err := enqueue(ctx, tx, sess.Host, hostclient.ArchiveWorkspaceKind, hostclient.WorkspaceArgs{
				WorkspaceID: sess.WorkspaceID,
			}, commandTTL, s.now()); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_sessions SET status = 'archived', archived_at = $2 WHERE id = $1`, id, s.now()); err != nil {
			return err
		}
		if _, err := threadRow(ctx, tx, sess, "divider", "intelligence", "Session ended", nil); err != nil {
			return err
		}
		if err := event(ctx, tx, sess, "human", "archive_session", "info", "Ended the session", map[string]bool{"deleteWorktree": deleteWorktree}); err != nil {
			return err
		}
		return notify(ctx, tx, id)
	})
}
