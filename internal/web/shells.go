package web

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// `intelligence shell`'s routes (docs/runtime-and-security.md, Shell sessions), all with the host key of
// the host whose person opened it.
func (a *app) shellRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/shells", a.hostWrite(a.openShell))
	mux.HandleFunc("POST /api/v2/shells/{id}/credentials", a.hostWrite(a.mintShellCredential))
	mux.HandleFunc("POST /api/v2/shells/{id}/end", a.hostWrite(a.endShell))
}

// openShell is POST /api/v2/shells {"repo"} (empty for none) → 201 with the session, the image its
// container runs and the providers its gateway token may call. The repository is settled and GitHub
// asked for it here, before the host makes anything. A burst devbox opens none: its key must not reach
// more than the work placed on it.
func (a *app) openShell(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Repo string `json:"repo"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		ctx := r.Context()
		fail := func(err error) {
			log.Printf("opening a shell on %s: %v", host, err)
			workflowMessage(w, http.StatusInternalServerError, "internal error")
		}
		ephemeral, err := hostIsEphemeral(ctx, a.cfg.DB, host)
		if err != nil {
			fail(err)
			return
		}
		if ephemeral {
			workflowMessage(w, http.StatusForbidden, "a burst devbox opens no shell: open one on a permanent host")
			return
		}
		out := runner.ShellSession{}
		if in.Repo != "" {
			err := pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) (err error) {
				out.Repo, err = workflow.NamedRepository(ctx, tx, acct.ID, in.Repo)
				return err
			})
			var refused *workflow.Refusal
			switch {
			case errors.As(err, &refused):
				workflowMessage(w, http.StatusBadRequest, refused.Msg)
				return
			case err != nil:
				fail(err)
				return
			}
		}
		repo := workflow.CanonicalRepository(out.Repo)
		if repo != "" {
			access, err := a.repositoryAccess(ctx, acct.ID, repo)
			if err != nil {
				log.Printf("GitHub App access to %s: %v", repo, err)
				workflowMessage(w, http.StatusBadGateway, errRepositoryUnchecked)
				return
			}
			if access.Status != secretbroker.GitHubAllowed {
				workflowMessage(w, http.StatusConflict, "the GitHub App cannot reach "+repo+". "+access.Reason+" App installations: "+access.SettingsURL)
				return
			}
		}
		err = pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT image_ref FROM runtime_images ORDER BY published_at DESC, digest LIMIT 1`).Scan(&out.Image); err != nil {
				return err
			}
			disabled, err := fleet.DisabledProviders(ctx, tx)
			if err != nil {
				return err
			}
			for _, p := range workflow.Providers() {
				if fleet.CheckProvider(disabled, p) == nil {
					out.Providers = append(out.Providers, p)
				}
			}
			if err := tx.QueryRow(ctx, `INSERT INTO shell_sessions (account_id, host, repo_url, image) VALUES ($1, $2, $3, $4) RETURNING id::text`,
				acct.ID, host, repo, out.Image).Scan(&out.ID); err != nil {
				return err
			}
			return audit.RecordTx(ctx, tx, audit.Entry{AccountID: audit.AccountID(acct.ID), Action: "shell.open", ObjectType: "shell", ObjectID: out.ID,
				Summary: map[string]any{"host": host, "repo": repo}})
		})
		if errors.Is(err, pgx.ErrNoRows) {
			workflowMessage(w, http.StatusConflict, "no runtime image is published yet (intelligence runtime-image publish)")
			return
		}
		if err != nil {
			fail(err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, out)
	}
}

// mintShellCredential is POST /api/v2/shells/{id}/credentials {"container_id", "generation",
// "image_digest"} → a new irt_ for the open session's container, as mintRunCredential's is a run's.
func (a *app) mintShellCredential(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			ImageDigest string `json:"image_digest"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if !validContainerID(in.ContainerID) {
			workflowMessage(w, http.StatusBadRequest, "want a container_id")
			return
		}
		ok, err := (&runtimeimage.Store{DB: a.cfg.DB}).Published(r.Context(), in.ImageDigest)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		if !ok {
			workflowMessage(w, http.StatusForbidden, "image_digest is not a published runtime image")
			return
		}
		tok, c, err := a.runCreds.Mint(r.Context(), runcreds.MintRequest{AccountID: acct.ID, Host: host,
			Owner: runcreds.Owner{ShellID: r.PathValue("id")}, ContainerID: in.ContainerID, Generation: in.Generation})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, credentialJSON{CredentialID: c.ID, Token: tok.Reveal(), Generation: c.Generation,
			HardExpiresAt: c.HardExpiresAt, IdleTimeoutSeconds: int64(c.IdleTimeout / time.Second)})
	}
}

// endShell is POST /api/v2/shells/{id}/end {"reason": exit|failed|lost, "exit_code"}: the session is
// over, and its credential with it. 200 {"ended": true}, also for one that ended before (the first word
// stands); 404 for one that is not this host's.
func (a *app) endShell(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Reason   string `json:"reason"`
			ExitCode *int   `json:"exit_code"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		id := r.PathValue("id")
		if !slices.Contains([]string{runner.ShellExit, runner.ShellFailed, runner.ShellLost}, in.Reason) {
			workflowMessage(w, http.StatusBadRequest, "want a reason: exit, failed or lost")
			return
		}
		if !uuidPattern.MatchString(id) {
			workflowMessage(w, http.StatusNotFound, "no such shell on this host")
			return
		}
		err := pgx.BeginFunc(r.Context(), a.cfg.DB, func(tx pgx.Tx) error {
			var ended bool
			if err := tx.QueryRow(r.Context(), `SELECT ended_at IS NOT NULL FROM shell_sessions WHERE id = $1 AND account_id = $2 AND host = $3 FOR UPDATE`,
				id, acct.ID, host).Scan(&ended); err != nil || ended {
				return err
			}
			if _, err := tx.Exec(r.Context(), `UPDATE shell_sessions SET ended_at = now(), end_reason = $2, exit_code = $3 WHERE id = $1`,
				id, in.Reason, in.ExitCode); err != nil {
				return err
			}
			return audit.RecordTx(r.Context(), tx, audit.Entry{AccountID: audit.AccountID(acct.ID), Action: "shell.end", ObjectType: "shell", ObjectID: id,
				Summary: map[string]any{"host": host, "reason": in.Reason}})
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			workflowMessage(w, http.StatusNotFound, "no such shell on this host")
		case err != nil:
			log.Printf("ending shell %s: %v", id, err)
			workflowMessage(w, http.StatusInternalServerError, "internal error")
		default:
			writeJSON(w, map[string]bool{"ended": true})
		}
	}
}
