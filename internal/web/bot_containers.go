package web

import (
	"log"
	"net/http"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Container bot turns (README, Bots, V2 container turns). The host running a container turn mints
// the turn's run credential (irt_) for the container it started, bound to the turn and not to any
// workflow run, and reports the container's phases. The turn's agent reaches its turn's routes
// (/api/bot-turns/{id}/*) only through the host's agent socket, which forwards its own turn's
// calls with the container's run token: for a container turn the server takes them only with that
// token, live and bound to this host, this turn and the container the turn was bound to.

// A container bot's routine gate (README, Bots, V2 container turns) has a container and a credential of
// its own, bound to its bot_gate_run command: it opens read-only SQL, and PDW through its gateway token.

const botTurnSQLRoute = "POST /api/bot-turns/{id}/sql"

func (a *app) botContainerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/bot-turns/{id}/credentials", a.hostWrite(a.mintBotTurnCredential))
	mux.HandleFunc("POST /api/v2/bot-turns/{id}/gateway-tokens", a.hostWrite(a.mintBotTurnGatewayToken))
	mux.HandleFunc("POST /api/v2/bot-turns/{id}/container", a.hostWrite(a.reportBotTurnContainer))
	mux.HandleFunc("POST /api/bot-turns/{id}/finish", a.hostWrite(a.botTurnBound(a.botTurnFinish)))
	mux.HandleFunc("POST /api/bot-turns/{id}/transcript", a.hostWrite(a.botTurnTranscript))
	mux.HandleFunc(botTurnSQLRoute, a.hostRead(a.botTurnBound(a.botTurnSQL)))
	mux.HandleFunc("POST /api/v2/bot-gates/{id}/credentials", a.hostWrite(a.mintBotGateCredential))
	mux.HandleFunc("POST /api/bot-gates/{id}/sql", a.hostRead(a.botGateSQL))
}

// mintBotTurnGatewayToken is POST /api/v2/bot-turns/{id}/gateway-tokens {"providers", "routes",
// "budget_usd", "cap_tokens", "ttl_seconds", "agent_id"} -> an igt_ bound to a live Paseo bot turn placed on
// the calling host, so its gateway requests record bot_id, bot_turn_id and routine_id through the
// same verified token path as container turns. One with the route pdw is only that, and only for
// agent_id, the agent the host saw asking, when the turn is that agent's: 403 for another's, 425
// while the host has not yet reported the turn's agent.
func (a *app) mintBotTurnGatewayToken(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			gatewaySpecJSON
			AgentID string `json:"agent_id"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		spec := in.spec()
		spec.AgentID = in.AgentID
		sec, g, err := a.runCreds.MintBotTurnGateway(r.Context(), acct.ID, host, r.PathValue("id"), spec)
		if err != nil {
			runCredentialError(w, err)
			return
		}
		writeGatewayToken(w, sec, g)
	}
}

// mintBotTurnCredential is POST /api/v2/bot-turns/{id}/credentials {"container_id", "generation",
// "image_digest"} → a new irt_ for the container running the turn, as mintRunCredential is a run's:
// the image must be a published runtime image, the turn a container turn this host runs, and a
// turn keeps the first container it was bound to.
func (a *app) mintBotTurnCredential(acct accounts.Account, host string) http.HandlerFunc {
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
		id := r.PathValue("id")
		if err := a.bots.BindContainer(r.Context(), acct.ID, host, id, in.ContainerID); err != nil {
			botAnswer(w, err)
			return
		}
		tok, c, err := a.runCreds.Mint(r.Context(), runcreds.MintRequest{AccountID: acct.ID, Host: host,
			Owner: runcreds.Owner{BotTurnID: id}, ContainerID: in.ContainerID, Generation: in.Generation})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, credentialJSON{CredentialID: c.ID, Token: tok.Reveal(), Generation: c.Generation,
			HardExpiresAt: c.HardExpiresAt, IdleTimeoutSeconds: int64(c.IdleTimeout / time.Second)})
	}
}

// mintBotGateCredential is POST /api/v2/bot-gates/{id}/credentials {"container_id", "generation",
// "image_digest"} → a new irt_ for the container running a container bot's routine gate, whose id is its
// bot_gate_run command's, as mintBotTurnCredential's is a turn's. It lasts at most runcreds.MaxGateTTL and
// ends with the command.
func (a *app) mintBotGateCredential(acct accounts.Account, host string) http.HandlerFunc {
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
			Owner: runcreds.Owner{GateID: r.PathValue("id")}, ContainerID: in.ContainerID, Generation: in.Generation})
		if err != nil {
			runCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSONStatus(w, http.StatusCreated, credentialJSON{CredentialID: c.ID, Token: tok.Reveal(), Generation: c.Generation,
			HardExpiresAt: c.HardExpiresAt, IdleTimeoutSeconds: int64(c.IdleTimeout / time.Second)})
	}
}

// botGateSQL is POST /api/bot-gates/{id}/sql: a running gate's read-only SQL, as botTurnSQL is a turn's,
// only with the gate container's own live run token.
func (a *app) botGateSQL(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !uuidPattern.MatchString(id) {
			runCredentialError(w, runcreds.ErrNotFound)
			return
		}
		c, err := a.runCreds.Authenticate(r.Context(), r.Header.Get(runTokenHeader),
			runcreds.Binding{Host: host, ContainerID: r.Header.Get(runner.ContainerHeader), Owner: runcreds.Owner{GateID: id}})
		if err == nil && c.AccountID != acct.ID {
			err = runcreds.ErrWrongRun
		}
		if err != nil {
			runCredentialError(w, err)
			return
		}
		a.botTurnSQL(acct, host)(w, r)
	}
}

// reportBotTurnContainer is POST /api/v2/bot-turns/{id}/container: a container turn's phase,
// from the host running it, for its own container. The turn's end comes from finish (or the
// host's command failing), so a phase is only logged.
func (a *app) reportBotTurnContainer(acct accounts.Account, host string) http.HandlerFunc {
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
		if !validContainerID(in.ContainerID) || in.Generation < 0 || !runPhases[in.Phase] {
			workflowMessage(w, http.StatusBadRequest, "want a container_id, a generation and a known phase")
			return
		}
		id := r.PathValue("id")
		runtime, container, _, err := a.bots.TurnContainer(r.Context(), acct.ID, host, id)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if runtime != bot.RuntimeContainer || container != in.ContainerID {
			workflowMessage(w, http.StatusConflict, "the turn does not run in that container")
			return
		}
		if in.Phase == runner.PhaseFailed {
			log.Printf("bot turn %s: container %s failed", id, in.ContainerID)
		}
		writeJSON(w, map[string]any{})
	}
}

// botTurnBound serves h for a turn's host, as before, and, for a container turn, only with the
// container's run token (X-Intelligence-Run-Token, sent by the host's agent socket and its turn
// watcher) and its container (X-Intelligence-Container): live, from this host, bound to this turn
// and to the container the turn was bound to. Anything else is 403, so a container reaches no
// turn but its own, and no host key alone speaks for a container turn's agent.
func (a *app) botTurnBound(h func(accounts.Account, string) http.HandlerFunc) func(accounts.Account, string) http.HandlerFunc {
	return func(acct accounts.Account, host string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			runtime, container, active, err := a.bots.TurnContainer(r.Context(), acct.ID, host, id)
			if err != nil {
				botAnswer(w, err)
				return
			}
			// SQL has no later bot store operation to check the turn's status. Paseo
			// turns use /api/sql and cannot take the host-only branch here.
			if r.Pattern == botTurnSQLRoute && (runtime != bot.RuntimeContainer || !active || r.Header.Get(runTokenHeader) == "") {
				workflowMessage(w, http.StatusForbidden, "SQL requires an active container turn and its run token")
				return
			}
			if runtime != bot.RuntimeContainer {
				if r.URL.Path == "/api/bot-turns/"+id+"/finish" {
					workflowMessage(w, http.StatusConflict, "only a container turn finishes this way")
					return
				}
				h(acct, host)(w, r)
				return
			}
			given := r.Header.Get(runner.ContainerHeader)
			if container == "" || given != container {
				workflowMessage(w, http.StatusForbidden, "a container turn's routes take its container's run token")
				return
			}
			if _, err := a.runCreds.Authenticate(r.Context(), r.Header.Get(runTokenHeader),
				runcreds.Binding{Host: host, ContainerID: given, Owner: runcreds.Owner{BotTurnID: id}}); err != nil {
				runCredentialError(w, err)
				return
			}
			h(acct, host)(w, r.WithContext(workflow.WithTurnContainer(r.Context(), given)))
		}
	}
}

// botTurnSQL uses the same account SQL pool and limits as a host key on /api/sql.
func (a *app) botTurnSQL(acct accounts.Account, _ string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pool, err := a.store.SQLReader(r.Context(), acct)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sqlHandler(a.cfg, pool)(w, r)
	}
}

// botTurnFinish is POST /api/bot-turns/{id}/finish {"answer", "error", ...}: the host's watcher
// saw the container turn's agent stop. An error fails the turn; else its last message after the
// last `bot reply` is posted unless already posted or quiet, and the turn succeeds
// (bot.Store.FinishContainer).
func (a *app) botTurnFinish(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req runner.BotTurnFinish
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.FinishContainer(r.Context(), acct.ID, host, r.PathValue("id"), req)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusOK, t)
	}
}
