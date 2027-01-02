package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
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

// maxShellSecrets is the most secrets a shell names as it opens, as a workflow's.
const maxShellSecrets = 20

// errShellID refuses a session whose id has been used: also one that its host ended before it opened.
var errShellID = errors.New("that shell session has ended, or its id is taken")

// openShell is POST /api/v2/shells {"id", "repo", "secrets"} (empty for none; the host chooses the id, so
// that it can end a session whose answer it never got) → 201 with the session, the image
// its container runs, the providers its gateway token may call, and what PDW and each secret come to
// (shellAccess). The repository is settled and GitHub
// asked for it here, before the host makes anything. A burst devbox opens none: its key must not reach
// more than the work placed on it.
func (a *app) openShell(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID      string   `json:"id"`
			Repo    string   `json:"repo"`
			Secrets []string `json:"secrets"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.ID != "" && !uuidPattern.MatchString(in.ID) {
			workflowMessage(w, http.StatusBadRequest, "id: a UUID")
			return
		}
		if len(in.Secrets) > maxShellSecrets {
			workflowMessage(w, http.StatusBadRequest, "secrets: at most 20")
			return
		}
		for _, n := range in.Secrets {
			if !secretbroker.ValidName(n) {
				workflowMessage(w, http.StatusBadRequest, "secrets: each the name of a proxy secret, such as acme/API_KEY")
				return
			}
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
			if err := tx.QueryRow(ctx, `SELECT ref FROM images WHERE kind = 'runtime' ORDER BY published_at DESC, id LIMIT 1`).Scan(&out.Image); err != nil {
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
			err = tx.QueryRow(ctx, `INSERT INTO shell_sessions (id, account_id, host, repo_url, image)
				VALUES (coalesce(nullif($5, '')::uuid, gen_random_uuid()), $1, $2, $3, $4) ON CONFLICT (id) DO NOTHING RETURNING id::text`,
				acct.ID, host, repo, out.Image, in.ID).Scan(&out.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return errShellID
			}
			if err != nil {
				return err
			}
			return audit.RecordTx(ctx, tx, audit.Entry{AccountID: audit.AccountID(acct.ID), Action: "shell.open", ObjectType: "shell", ObjectID: out.ID,
				Summary: map[string]any{"host": host, "repo": repo}})
		})
		if errors.Is(err, errShellID) {
			workflowMessage(w, http.StatusConflict, err.Error())
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			workflowMessage(w, http.StatusConflict, "no runtime image is published yet (intelligence runtime-image publish)")
			return
		}
		if err != nil {
			fail(err)
			return
		}
		out.Access = a.shellAccess(ctx, acct.ID, out.ID, in.Secrets)
		if a.cfg.PublicURL != "" {
			out.ApproveAt = strings.TrimSuffix(a.cfg.PublicURL, "/") + "/shells"
		}
		writeJSONStatus(w, http.StatusCreated, out)
	}
}

// shellAccess asks the secret broker for read-only PDW and each of secrets for the session, which asks the
// owner for what waits on them, and says what each comes to. A shell opens whatever comes of it: with a
// broker that is unset, down or too old it has none of them, and each says unavailable.
func (a *app) shellAccess(ctx context.Context, account int64, shell string, secrets []string) []runner.ShellAccess {
	var out []runner.ShellAccess
	var reqs []secretbroker.Requested
	var pdw string
	if err := a.cfg.DB.QueryRow(ctx, `SELECT name FROM secret_catalog WHERE account_id = $1 AND engine = 'pdw'`, account).Scan(&pdw); err == nil {
		out = append(out, runner.ShellAccess{Name: pdw, PDW: true})
	} else if !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("shell %s: reading the account's PDW entry: %v (it has no PDW)", shell, err)
	}
	for _, n := range secrets {
		if !slices.ContainsFunc(out, func(x runner.ShellAccess) bool { return x.Name == n }) {
			out = append(out, runner.ShellAccess{Name: n})
		}
	}
	for i := range out {
		out[i].Status = runner.ShellUnavailable
		reqs = append(reqs, secretbroker.Requested{Name: out[i].Name, Source: "run"})
	}
	if len(reqs) == 0 || a.cfg.SecretRequests == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	ds, err := a.cfg.SecretRequests.Evaluate(ctx, account, secretbroker.Owner{ShellID: shell}, reqs)
	if err != nil || len(ds) != len(out) {
		log.Printf("shell %s: requesting %d secret(s) from the secret broker: %v (it has none of them)", shell, len(reqs), err)
		return out
	}
	for i, d := range ds {
		out[i].Status = d.Status
	}
	return out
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
			Owner: runcreds.Owner{ShellID: r.PathValue("id")}, ContainerID: in.ContainerID, Generation: in.Generation, ImageDigest: in.ImageDigest})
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
// stands); 404 for one that is not this host's. One that nobody has opened is recorded as ended, so that
// an opening that this end overtook is refused.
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
			tag, err := tx.Exec(r.Context(), `INSERT INTO shell_sessions (id, account_id, host, image, ended_at, end_reason)
				VALUES ($1, $2, $3, '', now(), $4) ON CONFLICT (id) DO NOTHING`, id, acct.ID, host, in.Reason)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 {
				return endedShell(r.Context(), tx, acct.ID, host, id, in.Reason)
			}
			var ended bool
			if err := tx.QueryRow(r.Context(), `SELECT ended_at IS NOT NULL FROM shell_sessions WHERE id = $1 AND account_id = $2 AND host = $3 AND pod_id IS NULL FOR UPDATE`,
				id, acct.ID, host).Scan(&ended); err != nil || ended {
				return err
			}
			if _, err := tx.Exec(r.Context(), `UPDATE shell_sessions SET ended_at = now(), end_reason = $2, exit_code = $3 WHERE id = $1`,
				id, in.Reason, in.ExitCode); err != nil {
				return err
			}
			return endedShell(r.Context(), tx, acct.ID, host, id, in.Reason)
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

// endedShell records a session's end in the audit log.
func endedShell(ctx context.Context, tx pgx.Tx, account int64, host, id, reason string) error {
	return audit.RecordTx(ctx, tx, audit.Entry{AccountID: audit.AccountID(account), Action: "shell.end", ObjectType: "shell", ObjectID: id,
		Summary: map[string]any{"host": host, "reason": reason}})
}
