package web

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// V2 run-credential routes (README, Run credentials). Nothing in V1 calls them: a host agent calls them for a
// container run or session. Every route takes the host key as its bearer. Routes that act on a
// root credential also take it in runTokenHeader and the container it belongs to in the body; the
// host agent adds both from the container's socket, so a container never names another.
//
// Tokens appear only in the 201 response that mints them (no-store), never in a log or an error.

const runTokenHeader = "X-Intelligence-Run-Token"

func (a *app) runCredentialRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/runs/{id}/credentials", a.hostWrite(a.mintRunCredential))
	mux.HandleFunc("POST /api/v2/run-credentials/heartbeat", a.hostWrite(a.heartbeatRunCredential))
	mux.HandleFunc("POST /api/v2/run-credentials/revoke", a.hostWrite(a.revokeRunCredential))
	mux.HandleFunc("POST /api/v2/run-credentials/gateway-tokens", a.hostWrite(a.mintRunGatewayToken))
	mux.HandleFunc("POST /api/v2/hosts/gateway-tokens", a.hostWrite(a.mintHostGatewayToken))
	mux.HandleFunc("POST /api/v2/hosts/gateway-tokens/{id}/revoke", a.hostWrite(a.revokeHostGatewayToken))
	// A client gateway token (long-lived, named, for an interactive client such as T3 Code), and
	// revoking one gateway token: a signed-in browser session only (a.write), never a host key.
	mux.HandleFunc("POST /api/gateway-tokens", a.write(a.mintClientGatewayToken))
	mux.HandleFunc("POST /api/gateway-tokens/{id}/revoke", a.write(a.revokeGatewayToken))
	// The run page's gateway kill switch: a signed-in browser session only (a.write), never a host
	// key or an agent.
	mux.HandleFunc("POST /api/workflow-runs/{id}/gateway/revoke", a.write(a.revokeRunGateway))
}

// revokeRunGateway is POST /api/workflow-runs/{id}/gateway/revoke {} (?hard=1): every live gateway
// token of the run is revoked, so the gateway refuses the run's new requests within seconds, and
// no new one is minted for it. Streams in flight finish, unless hard, which cuts them. 200
// {"revoked": <live tokens revoked>, "hard"}; 404 for a run outside the account.
func (a *app) revokeRunGateway(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if !decodeJSON(w, r, &in) {
			return
		}
		hard := false
		if q := r.URL.Query().Get("hard"); q != "" {
			b, err := strconv.ParseBool(q)
			if err != nil {
				workflowMessage(w, http.StatusBadRequest, "hard: want 1 or 0")
				return
			}
			hard = b
		}
		n, err := a.runCreds.RevokeRunGateway(r.Context(), v.acct.ID, r.PathValue("id"), hard)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"revoked": n, "hard": hard})
	}
}

// revokeHostGatewayToken is POST /api/v2/hosts/gateway-tokens/{id}/revoke {}: the calling host
// ends one of its own gateway tokens (its host-scoped bearer at teardown, or one derived from a
// root on it), and the gateway refuses it within a second or so. Streams in flight finish. 200
// {"credential_id", "revoked": true}; 404 for a token that is not the host's or not live.
func (a *app) revokeHostGatewayToken(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if !decodeJSON(w, r, &in) {
			return
		}
		id := r.PathValue("id")
		if err := a.runCreds.RevokeHostGateway(r.Context(), acct.ID, host, id); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"credential_id": id, "revoked": true})
	}
}

// revokeGatewayToken is POST /api/gateway-tokens/{id}/revoke {}: the signed-in account ends one
// of its gateway tokens, from any host. Same answers as revokeHostGatewayToken.
func (a *app) revokeGatewayToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct{}
		if !decodeJSON(w, r, &in) {
			return
		}
		id := r.PathValue("id")
		if err := a.runCreds.RevokeGateway(r.Context(), v.acct.ID, id); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"credential_id": id, "revoked": true})
	}
}

// mintClientGatewayToken is POST /api/gateway-tokens {"name", "host", "providers", "ttl_days",
// "cap_tokens", "budget_usd"}: a client gateway token, a long-lived host-scoped igt_ for an
// interactive client (T3 Code's Claude and Codex instances) on one of the account's hosts. It
// takes model providers only (no secret-injection routes), lasts ttl_days (default 365, at most
// 3650), and has no token cap unless cap_tokens is set. 201 with the token, shown this once; 404
// for a host not in the account.
func (a *app) mintClientGatewayToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name      string   `json:"name"`
			Host      string   `json:"host"`
			Providers []string `json:"providers"`
			TTLDays   int64    `json:"ttl_days"`
			CapTokens int64    `json:"cap_tokens"`
			BudgetUSD *float64 `json:"budget_usd"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if in.TTLDays < 0 || in.TTLDays > int64(runcreds.MaxClientTTL/(24*time.Hour)) {
			workflowMessage(w, http.StatusBadRequest, "ttl_days: from 1 to 3650 (0: 365)")
			return
		}
		sec, g, err := a.runCreds.MintClientGateway(r.Context(), v.acct.ID, runcreds.ClientGatewaySpec{Name: in.Name, Host: in.Host,
			Providers: in.Providers, BudgetUSD: in.BudgetUSD, CapTokens: in.CapTokens, TTL: time.Duration(in.TTLDays) * 24 * time.Hour})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeGatewayToken(w, sec, g)
	}
}

type credentialJSON struct {
	CredentialID       string    `json:"credential_id"`
	Token              string    `json:"token"`
	Generation         int       `json:"generation"`
	HardExpiresAt      time.Time `json:"hard_expires_at"`
	IdleTimeoutSeconds int64     `json:"idle_timeout_seconds"`
	// AccountID is whose run it is: a host's saved copies of repositories are one account's each.
	AccountID int64 `json:"account_id,omitempty"`
}

type gatewayTokenJSON struct {
	CredentialID string    `json:"credential_id"`
	Token        string    `json:"token"`
	Host         string    `json:"host"`
	Providers    []string  `json:"providers"`
	Routes       []string  `json:"routes"`
	BudgetUSD    *float64  `json:"budget_usd"`
	CapTokens    int64     `json:"cap_tokens"`
	CapSource    string    `json:"cap_source"`
	ExpiresAt    time.Time `json:"expires_at"`
	Name         string    `json:"name,omitempty"` // a client gateway token's
}

type gatewaySpecJSON struct {
	Providers  []string `json:"providers"`
	Routes     []string `json:"routes"`
	BudgetUSD  *float64 `json:"budget_usd"`
	CapTokens  int64    `json:"cap_tokens"`
	TTLSeconds int64    `json:"ttl_seconds"`
}

func (s gatewaySpecJSON) spec() runcreds.GatewaySpec {
	return runcreds.GatewaySpec{Providers: s.Providers, Routes: s.Routes, BudgetUSD: s.BudgetUSD, CapTokens: s.CapTokens,
		TTL: time.Duration(s.TTLSeconds) * time.Second}
}

// mintRunCredential is POST /api/v2/runs/{id}/credentials:
// {"container_id", "generation", "image_digest"} → a new irt_ for the container. image_digest is
// the allowlist: the container must come from a published runtime image (runtime_images), else
// 403 before anything is minted.
func (a *app) mintRunCredential(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Generation  int    `json:"generation"`
			ImageDigest string `json:"image_digest"`
		}
		if !decodeJSON(w, r, &in) {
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
		owner := runcreds.Owner{RunID: r.PathValue("id")}
		tok, c, err := a.runCreds.Mint(r.Context(), runcreds.MintRequest{AccountID: acct.ID, Host: host, Owner: owner,
			ContainerID: in.ContainerID, Generation: in.Generation, ImageDigest: in.ImageDigest})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		a.requestRunSecrets(r.Context(), acct.ID, owner.RunID)
		a.requestRepoSecrets(r.Context(), acct.ID, owner.RunID)
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, credentialJSON{CredentialID: c.ID, Token: tok.Reveal(), Generation: c.Generation,
			HardExpiresAt: c.HardExpiresAt, IdleTimeoutSeconds: int64(c.IdleTimeout / time.Second), AccountID: acct.ID})
	}
}

// SecretRequests records what a run requests from the secret broker and what each comes to
// (secretbroker.Client.Evaluate, the broker's /v1/evaluate).
type SecretRequests interface {
	Evaluate(ctx context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error)
}

// requestRunSecrets is a V2 run container's admission to the secret broker: the run's PDW access
// (Definition.EffectivePDW: read by default, write when its workflow asks, none when it opts out),
// under the account's pdw catalog entry, and each proxy secret its workflow declares
// (Definition.Secrets), by name, are requested for the run, so the broker's /pdw/ and
// /secrets/<name>/ routes find the request half of requested ∩ granted. A grant is the owner's
// alone (secret_grants); without one a request comes back ungranted and the run gets nothing, and
// nothing here grants SSH access. It never fails the mint: a broker that is down or unset leaves
// the run without them, and says so in the server's log (names and statuses only, never a value).
func (a *app) requestRunSecrets(ctx context.Context, account int64, run string) {
	if a.cfg.SecretRequests == nil {
		return
	}
	var raw []byte
	var name string
	err := a.cfg.DB.QueryRow(ctx, `SELECT v.definition, coalesce(c.name, '')
		FROM workflow_runs r JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		LEFT JOIN secret_catalog c ON c.account_id = r.account_id AND c.engine = 'pdw'
		WHERE r.id = $1::uuid AND r.account_id = $2 AND r.runtime = 'container'`, run, account).Scan(&raw, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("run %s: reading its declared secrets: %v", run, err)
		return
	}
	var d workflow.Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		log.Printf("run %s: reading its workflow's definition: %v (the run has no PDW access or declared secrets)", run, err)
		return
	}
	// The run is a container run, whatever its definition says now.
	d.Runtime = workflow.RuntimeV2
	var reqs []secretbroker.Requested
	if access := d.EffectivePDW(); access != "" && name != "" {
		why := "The workflow declares pdw: " + access + "."
		if d.PDW == "" {
			why = "A V2 workflow's runs ask for read-only PDW by default."
		}
		reqs = append(reqs, secretbroker.Requested{Name: name, Source: "workflow", Access: access, Why: why})
	}
	for _, n := range d.Secrets {
		reqs = append(reqs, secretbroker.Requested{Name: n, Source: "workflow", Delivery: "proxy", Why: "The workflow declares it in secrets."})
	}
	for _, dec := range a.evaluateRunSecrets(ctx, account, run, reqs) {
		// The workflow's own request alone decides the run's PDW access, never a repository's.
		if d.EffectivePDW() != "" && dec.Name == name {
			a.recordPDWAdmission(ctx, run, dec, d.PDW)
		}
	}
}

// maxRequestWhy is the longest reason the secret broker takes with a request, in bytes.
const maxRequestWhy = 500

// requestRepoSecrets asks the secret broker for what the environment.yaml the run pinned lists
// under secrets (source repo, by proxy only), when it pins one and whenever a later container of it
// is admitted; a run started without its environment asks for none. A repository's file only asks:
// it registers and grants nothing, and as in requestRunSecrets, whatever comes of it, the run starts.
func (a *app) requestRepoSecrets(ctx context.Context, account int64, run string) {
	if a.cfg.SecretRequests == nil {
		return
	}
	var raw []byte
	err := a.cfg.DB.QueryRow(ctx, `SELECT e.definition FROM run_environments e JOIN workflow_runs r ON r.id = e.run_id
		WHERE e.run_id = $1::uuid AND e.account_id = $2 AND e.found AND NOT r.without_environment`, run, account).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	var env runner.Environment
	if err == nil {
		err = json.Unmarshal(raw, &env)
	}
	if err != nil {
		log.Printf("run %s: reading the secrets its repository asks for: %v (the run has none of them)", run, err)
		return
	}
	var reqs []secretbroker.Requested
	for _, s := range env.Secrets {
		reqs = append(reqs, secretbroker.Requested{Name: s.Name, Source: "repo", Delivery: "proxy",
			Why: strings.ToValidUTF8(s.Why[:min(len(s.Why), maxRequestWhy)], "")})
	}
	a.evaluateRunSecrets(ctx, account, run, reqs)
}

// evaluateRunSecrets sends reqs to the secret broker, logs each one's name and status, and returns
// what the broker decided: nothing when it did not answer.
func (a *app) evaluateRunSecrets(ctx context.Context, account int64, run string, reqs []secretbroker.Requested) []secretbroker.Decision {
	if len(reqs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	ds, err := a.cfg.SecretRequests.Evaluate(ctx, account, secretbroker.Owner{RunID: run}, reqs)
	if err != nil {
		log.Printf("run %s: requesting %d declared secret(s) from the secret broker: %v (the run has none of them)", run, len(reqs), err)
		return nil
	}
	for _, dec := range ds {
		log.Printf("run %s: secret %s is %s", run, dec.Name, dec.Status)
	}
	return ds
}

// recordPDWAdmission records, on the run's PDW request, the access the broker, which enforces it,
// says the run has, or will have once the owner approves it (admitted_awaiting). The run's
// orchestrator is told it, and the broker gives standing full access only to a run recorded with
// write here: one whose workflow names read itself (named) is not. A broker that predates standing
// full access never says it. Unrecorded, the run keeps read.
func (a *app) recordPDWAdmission(ctx context.Context, run string, dec secretbroker.Decision, named string) {
	access, awaiting := dec.Access, dec.Status == "awaiting_approval"
	if dec.StandingFull && named != workflow.PDWRead {
		access = workflow.PDWWrite
	}
	if access == "" || (dec.Status != "granted" && !awaiting) {
		access = workflow.PDWNone
	}
	if _, err := a.cfg.DB.Exec(ctx, `UPDATE secret_requests SET admitted_access = $3, admitted_awaiting = $4 WHERE run_id = $1::uuid AND name = $2`,
		run, dec.Name, access, awaiting); err != nil {
		log.Printf("run %s: recording its PDW access: %v (it has read access at most)", run, err)
	}
}

// binding is the root presented with the request: its token header and the body's container.
func runBinding(r *http.Request, host, container string) (string, runcreds.Binding) {
	return r.Header.Get(runTokenHeader), runcreds.Binding{Host: host, ContainerID: container}
}

// heartbeatRunCredential is POST /api/v2/run-credentials/heartbeat {"container_id"}: the
// container is alive, so its root's idle clock restarts.
func (a *app) heartbeatRunCredential(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		tok, b := runBinding(r, host, in.ContainerID)
		c, err := a.runCreds.Heartbeat(r.Context(), tok, b)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]any{"credential_id": c.ID, "hard_expires_at": c.HardExpiresAt})
	}
}

// revokeRunCredential is POST /api/v2/run-credentials/revoke {"container_id", "reason"}
// (container_exit, manual or anomaly): the root and everything derived from it end.
func (a *app) revokeRunCredential(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			Reason      string `json:"reason"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		tok, b := runBinding(r, host, in.ContainerID)
		if err := a.runCreds.Revoke(r.Context(), tok, b, in.Reason); err != nil {
			runCredentialError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"revoked": true})
	}
}

// mintRunGatewayToken is POST /api/v2/run-credentials/gateway-tokens {"container_id",
// "providers", "routes", "budget_usd", "cap_tokens", "ttl_seconds"} → an igt_ derived from the
// root, with its token cap (cap_tokens, and cap_source: requested, workflow_median or default).
func (a *app) mintRunGatewayToken(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ContainerID string `json:"container_id"`
			gatewaySpecJSON
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		tok, b := runBinding(r, host, in.ContainerID)
		spec := in.spec()
		if slices.Contains(spec.Routes, gatewayauth.RouteLand) {
			if held, err := a.wf.LandingHeld(r.Context(), host, in.ContainerID); err != nil || held {
				if err == nil {
					workflowMessage(w, http.StatusConflict, "merging is switched off, so nothing is pushed")
					return
				}
				runCredentialError(w, err)
				return
			}
		}
		sec, g, err := a.runCreds.MintGateway(r.Context(), tok, b, spec)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeGatewayToken(w, sec, g)
	}
}

// mintHostGatewayToken is POST /api/v2/hosts/gateway-tokens {"providers", "routes",
// "budget_usd", "cap_tokens", "ttl_seconds"} → a host-scoped igt_ for the calling host (no run): the V1 canary's
// gateway bearer.
func (a *app) mintHostGatewayToken(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in gatewaySpecJSON
		if !decodeJSON(w, r, &in) {
			return
		}
		sec, g, err := a.runCreds.MintHostGateway(r.Context(), acct.ID, host, in.spec())
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeGatewayToken(w, sec, g)
	}
}

func writeGatewayToken(w http.ResponseWriter, sec runcreds.Secret, g runcreds.Gateway) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONStatus(w, http.StatusCreated, gatewayTokenJSON{CredentialID: g.ID, Token: sec.Reveal(), Host: g.Host,
		Providers: g.Providers, Routes: g.Routes, BudgetUSD: g.BudgetUSD, CapTokens: g.CapTokens, CapSource: g.CapSource,
		ExpiresAt: g.ExpiresAt, Name: g.Name})
}

// runCredentialError answers a refusal with its fixed message: none carries a token.
func runCredentialError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	msg := "internal error"
	for _, c := range []struct {
		err  error
		code int
	}{
		{runcreds.ErrBadRequest, http.StatusBadRequest},
		{runcreds.ErrInvalid, http.StatusUnauthorized},
		{runcreds.ErrRevoked, http.StatusUnauthorized},
		{runcreds.ErrSuspended, http.StatusUnauthorized},
		{runcreds.ErrExpired, http.StatusUnauthorized},
		{runcreds.ErrWrongHost, http.StatusForbidden},
		{runcreds.ErrWrongContainer, http.StatusForbidden},
		{runcreds.ErrWrongRun, http.StatusForbidden},
		{runcreds.ErrNotPlaced, http.StatusForbidden},
		{runcreds.ErrWrongAgent, http.StatusForbidden},
		{runcreds.ErrAgentUnknown, http.StatusTooEarly},
		{runcreds.ErrNotFound, http.StatusNotFound},
		{runcreds.ErrEnded, http.StatusConflict},
		{runcreds.ErrNotContainer, http.StatusConflict},
		{runcreds.ErrStaleGeneration, http.StatusConflict},
		{runcreds.ErrKilled, http.StatusConflict},
		{runcreds.ErrGatewayRevoked, http.StatusConflict},
		{errContainerRemoved, http.StatusConflict},
	} {
		if errors.Is(err, c.err) {
			code, msg = c.code, c.err.Error()
			break
		}
	}
	workflowMessage(w, code, msg)
}
