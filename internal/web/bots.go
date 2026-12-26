package web

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Bots (README, Bots): their writes. Reads are SQL (bots, bot_files, bot_threads, bot_messages,
// bot_turns, bot_routines, bot_routine_firings and the views bot_status and bot_routine_status).
//
// The owner's browser session makes every change. An agent with an agent approval token makes
// and seeds bots, writes their files and adds routines with the token's create action, and talks
// to them, runs their routines and cancels their turns with launch or input, and has them reflect
// with input or bot_edit; every use is in
// agent_approval_token_uses. A turn's host acts for the turn it runs, and only for its own bot:
// the server finds the bot from the turn and never takes one from the caller. Its file reads
// (/api/bot-turns/{id}/files) are the one bot read that is not SQL, by design: the turn's runtime
// boundary. A host key still reads the whole account, every bot included, through /api/sql.

// maxBotRequest bounds a bot route's JSON body: a 256 KiB file, escaped, with room to spare.
const maxBotRequest = 2 << 20

func (a *app) botRoutes(mux *http.ServeMux) {
	a.ownerProfileRoutes(mux)
	mux.HandleFunc("POST /api/bots/{id}/requests/dismiss", a.write(a.botOwner(a.dismissBotRequest)))
	mux.HandleFunc("POST /api/bot-turns/{id}/request", a.hostWrite(a.botTurnBound(a.botTurnRequest)))
	mux.HandleFunc("POST /api/bots/needs-shown", a.write(a.botOwner(a.needsShown)))
	mux.HandleFunc("POST /api/bots", a.botCaller(bot.ActionBotCreate, a.createBot))
	mux.HandleFunc("PUT /api/bots/{id}", a.botCaller(bot.ActionBotUpdate, a.updateBot))
	mux.HandleFunc("DELETE /api/bots/{id}", a.botCaller(bot.ActionBotDelete, a.deleteBot))
	mux.HandleFunc("POST /api/bots/{id}/unarchive", a.botCaller(bot.ActionBotUnarchive, a.unarchiveBot))
	mux.HandleFunc("POST /api/bots/{id}/threads", a.botCaller(bot.ActionBotThread, a.createBotThread))
	mux.HandleFunc("POST /api/bots/{id}/messages", a.botCaller(bot.ActionBotMessage, a.postBotMessage))
	a.botWaitingRoutes(mux)
	mux.HandleFunc("PUT /api/bots/{id}/files", a.botCaller(bot.ActionBotFilePut, a.putBotFile))
	mux.HandleFunc("DELETE /api/bots/{id}/files", a.botCaller(bot.ActionBotFileDelete, a.deleteBotFile))
	mux.HandleFunc("POST /api/bots/{id}/routines", a.botCaller(bot.ActionBotRoutineCreate, a.createBotRoutine))
	mux.HandleFunc("PUT /api/bots/{id}/routines/{rid}", a.botCaller(bot.ActionBotRoutineUpdate, a.updateBotRoutine))
	mux.HandleFunc("DELETE /api/bots/{id}/routines/{rid}", a.botCaller(bot.ActionBotRoutineDelete, a.deleteBotRoutine))
	mux.HandleFunc("POST /api/bots/{id}/routines/{rid}/run", a.botCaller(bot.ActionBotRoutineRun, a.runBotRoutine))
	mux.HandleFunc("POST /api/bots/{id}/reflect", a.botCaller(bot.ActionBotReflect, a.reflectBot))
	mux.HandleFunc("POST /api/bots/{id}/turns/{tid}/cancel", a.botCaller(bot.ActionBotTurnCancel, a.cancelBotTurn))
	mux.HandleFunc("POST /api/bots/{id}/turns/{tid}/retry", a.botCaller(bot.ActionBotTurnRetry, a.retryBotTurn))
	mux.HandleFunc("POST /api/bots/{id}/turns/{tid}/limit", a.write(a.botOwner(a.limitBotTurn)))
	mux.HandleFunc("POST /api/bots/{id}/turns/{tid}/dismiss", a.write(a.botOwner(a.dismissBotTurn)))
	// a gate test runs a gate once and answers what it said: no firing, turn or failure count
	mux.HandleFunc("POST /api/bots/{id}/routines/{rid}/test-gate", a.botCaller(bot.ActionBotGateTest, a.testBotGate))
	mux.HandleFunc("POST /api/bots/{id}/test-gate", a.botCaller(bot.ActionBotGateTestCommand, a.testBotGate))
	mux.HandleFunc("POST /api/bots/{id}/read", a.write(a.botOwner(a.markBotRead)))
	mux.HandleFunc("POST /api/bots/{id}/posts/{post}/dismiss", a.write(a.botOwner(a.dismissBotPost)))
	mux.HandleFunc("POST /api/bots/{id}/goals", a.botCaller(bot.ActionBotMessage, a.createBotGoal))
	mux.HandleFunc("PATCH /api/bots/{id}/goals/{goalId}", a.botCaller(bot.ActionBotMessage, a.updateBotGoal))
	mux.HandleFunc("POST /api/bots/{id}/goals/{goalId}/pause", a.botCaller(bot.ActionBotMessage, a.pauseBotGoal))
	mux.HandleFunc("POST /api/bots/{id}/goals/{goalId}/resume", a.botCaller(bot.ActionBotMessage, a.resumeBotGoal))
	mux.HandleFunc("POST /api/bots/{id}/goals/{goalId}/cancel", a.botCaller(bot.ActionBotMessage, a.cancelBotGoal))
	// a turn's host, with its key: only for the turn it runs, only its own bot; a container
	// turn's also with its container's run token (botTurnBound)
	mux.HandleFunc("POST /api/bot-turns/{id}/reply", a.hostWrite(a.botTurnBound(a.botTurnReply)))
	mux.HandleFunc("POST /api/bot-turns/{id}/advise", a.hostWrite(a.botTurnBound(a.botTurnAdvise)))
	mux.HandleFunc("POST /api/bot-turns/{id}/delegate", a.hostWrite(a.botTurnBound(a.botTurnDelegate)))
	mux.HandleFunc("POST /api/bot-turns/{id}/quiet", a.hostWrite(a.botTurnBound(a.botTurnQuiet)))
	mux.HandleFunc("POST /api/bot-turns/{id}/checks", a.hostWrite(a.botTurnBound(a.botTurnCheck)))
	mux.HandleFunc("POST /api/bot-turns/{id}/notify", a.hostWrite(a.botTurnBound(a.botTurnNotify)))
	mux.HandleFunc("GET /api/bot-turns/{id}/files", a.hostRead(a.botTurnBound(a.botTurnFilesGet)))
	mux.HandleFunc("POST /api/bot-turns/{id}/files", a.hostWrite(a.botTurnBound(a.botTurnFilesPost)))
	mux.HandleFunc("GET /api/bot-turns/{id}/routines", a.hostRead(a.botTurnBound(a.botTurnRoutinesGet)))
	mux.HandleFunc("POST /api/bot-turns/{id}/routines", a.hostWrite(a.botTurnBound(a.botTurnRoutinesPost)))
	mux.HandleFunc("POST /api/bot-turns/{id}/goals", a.hostWrite(a.botTurnBound(a.botTurnGoalsPost)))
	mux.HandleFunc("POST /api/bot-turns/{id}/done", a.hostWrite(a.botTurnBound(a.botTurnDone)))
	mux.HandleFunc("POST /api/bot-turns/{id}/fail", a.hostWrite(a.botTurnBound(a.botTurnFail)))
	a.botAgentSessionRoutes(mux)
	a.fixedActionRoutes(mux)
	a.fixedProductionRoutes(mux)
	a.botAlertRoutes(mux)
	a.commsRoutes(mux)
}

// botUnarchiveRequest is POST /api/bots/{id}/unarchive: slug is a new short name for the bot, for when
// a live bot has its own; empty keeps it.
type botUnarchiveRequest struct {
	Slug string `json:"slug,omitempty"`
}

// botThreadRequest is POST /api/bots/{id}/threads.
type botThreadRequest struct {
	Title string `json:"title"`
}

// botMessageRequest is POST /api/bots/{id}/messages; with an empty threadId the sender decides: the
// owner's go to the default thread, and with bots.owner_main all others' to the background one.
// clientMessageId is the sender's own id for the message: sending it again answers with the
// message already posted. timeZone is the IANA zone the owner's page is in.
type botMessageRequest struct {
	Text            string `json:"text"`
	ThreadID        string `json:"threadId"`
	ClientMessageID string `json:"clientMessageId,omitempty"`
	GoalID          string `json:"goalId,omitempty"`    // the goal of that thread whose question it answers
	NotAnswer       bool   `json:"notAnswer,omitempty"` // it answers none, though a goal waits in that thread
	PostID          string `json:"postId,omitempty"`    // the owner's: the post in the main chat it answers (bot_owner_posts)
	NoAnswer        bool   `json:"noAnswer,omitempty"`  // an agent's: it wants no answer sent back
	Urgent          bool   `json:"urgent,omitempty"`    // an agent's: it cannot wait behind the bot's other background work
	TimeZone        string `json:"timeZone,omitempty"`
}

// botFileRequest is PUT /api/bots/{id}/files: expectSha256 is the content's SHA-256 the writer
// read ("new": the file must not exist yet; empty: overwrite whatever is there).
type botFileRequest struct {
	Path         string `json:"path"`
	Content      string `json:"content"`
	ExpectSHA256 string `json:"expectSha256"`
}

// botRunResponse is POST /api/bots/{id}/routines/{rid}/run's answer.
type botRunResponse struct {
	TurnID string `json:"turnId"`
}

// botReflectResponse is POST /api/bots/{id}/reflect's answer: queued is false when the turn was under way.
type botReflectResponse struct {
	TurnID string `json:"turnId"`
	Queued bool   `json:"queued"`
}

// botGateTestRequest is POST /api/bots/{id}/test-gate: the gate command to test (a gate being
// written, before it is saved). POST .../routines/{rid}/test-gate takes {} and tests the saved one.
type botGateTestRequest struct {
	GateCommand string `json:"gateCommand"`
}

// botReadRequest is POST /api/bots/{id}/read: lastReadMessageId bounds how far the cursor advances
// so an in-flight request never marks a newer message read; 0 marks up to the bot's newest message.
type botReadRequest struct {
	LastReadMessageID int64 `json:"lastReadMessageId,omitempty"`
}

// botReadResponse is POST /api/bots/{id}/read's answer: the read cursor, the newest message read.
type botReadResponse struct {
	LastReadMessageID int64 `json:"lastReadMessageId"`
}

// botHandler serves one bot route for account as actor.
type botHandler func(account int64, actor bot.Actor) http.HandlerFunc

// botOwner adapts h to the owner's browser session (a.write).
func (a *app) botOwner(h botHandler) func(viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc { return h(v.acct.ID, bot.Owner(v.acct.Username)) }
}

// botCaller serves h to the owner's browser session, or to an agent with a live agent approval
// token (Authorization: Bearer iapt_...) whose actions allow action; a refused token's attempt is
// recorded. Anyone else gets 401.
func (a *app) botCaller(action string, h botHandler) http.HandlerFunc {
	owner := a.write(a.botOwner(h))
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := bearerOf(r)
		if !ok {
			owner(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if !strings.HasPrefix(raw, workflow.AgentTokenPrefix) {
			workflowMessage(w, http.StatusUnauthorized, "send an agent approval token (Authorization: Bearer "+workflow.AgentTokenPrefix+"...) or sign in: a host key does not change bots")
			return
		}
		if (r.Method != http.MethodDelete || r.ContentLength > 0) && !requireJSON(w, r) {
			return
		}
		t, err := a.wf.AgentTokenByToken(r.Context(), raw)
		if errors.Is(err, workflow.ErrAgentTokenInvalid) {
			a.recordRefusal(r, nil, "agent_token.use", "route", r.Method+" "+r.URL.Path, "invalid_token")
			workflowMessage(w, http.StatusUnauthorized, err.Error())
			return
		}
		if err != nil {
			botAnswer(w, err)
			return
		}
		signedInAs(r, t.Account)
		actor, ok := a.tokenActor(w, r, t, action)
		if !ok {
			return
		}
		if err := bot.TokenScopeReaches(t.Scope, t.ScopeValue, ""); err != nil {
			botAnswer(w, a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, action, r.PathValue("id"), err))
			return
		}
		if !bot.TokenAllows(t.Actions, action) {
			err := &bot.Error{Status: http.StatusForbidden, Msg: "this agent approval token does not allow " + action + ": it needs " + strings.Join(bot.TokenGrants[action], " or ")}
			botAnswer(w, a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, action, r.PathValue("id"), err))
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		actAs(r, t.Account, audit.Actor{Kind: audit.ActorAgentToken, ID: t.ID, AgentID: actor.AgentID, ClientAddr: audit.ClientAddr(r)})
		h(t.Account, actor)(rec, r)
		if rec.status == http.StatusForbidden && rec.err != nil {
			_ = a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, action, r.PathValue("id"), rec.err)
		}
	}
}

// tokenActor is who uses t for a bot route, by the name they give. A use that caller.ForUse refuses is
// recorded as action and answered here, before the route reads or does anything.
func (a *app) tokenActor(w http.ResponseWriter, r *http.Request, t workflow.AgentToken, action string) (bot.Actor, bool) {
	name, err := caller.ForUse(caller.WithUserAgent(r.Context(), r.UserAgent()), r.Header.Get(workflow.AgentHeader), a.cfg.Now())
	actor := bot.Token(t.ID, name)
	if err != nil {
		err = &bot.Error{Status: http.StatusBadRequest, Msg: err.Error()}
		botAnswer(w, a.bots.RecordTokenRefusal(r.Context(), t.Account, actor, action, r.PathValue("id"), err))
		return actor, false
	}
	return actor, true
}

// statusRecorder keeps the status a bot route answered and the refusal it answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
	err    error
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// hostRead serves h to a request with a host's key (no body needed), as hostWrite does a write.
func (a *app) hostRead(h func(accounts.Account, string) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		acct, host, ok := a.hostCaller(w, r)
		if ok {
			h(acct, host)(w, r)
		}
	}
}

func decodeBot(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBotRequest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			workflowMessage(w, http.StatusRequestEntityTooLarge, "request body is larger than 2 MiB (a bot file may be at most 256 KiB)")
			return false
		}
		workflowMessage(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	return true
}

// botAnswer writes err's answer: its own status for a bot refusal, else 500.
func botAnswer(w http.ResponseWriter, err error) {
	code := bot.Status(err)
	msg := err.Error()
	if code == http.StatusInternalServerError {
		log.Printf("bots: %v", err)
	}
	if rec, ok := w.(*statusRecorder); ok {
		rec.err = err
	}
	workflowMessage(w, code, msg)
}

func botJSON(w http.ResponseWriter, code int, v any) {
	writeJSONStatus(w, code, v)
}

// createBot: POST /api/bots (bot.Spec): 201 the bot.
func (a *app) createBot(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var spec bot.Spec
		if !decodeBot(w, r, &spec) {
			return
		}
		b, err := a.bots.Create(r.Context(), account, actor, spec)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, b)
	}
}

// updateBot: PUT /api/bots/{id} (bot.Patch): 200 the bot. {id} is its id or slug.
func (a *app) updateBot(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p bot.Patch
		if !decodeBot(w, r, &p) {
			return
		}
		b, err := a.bots.Update(r.Context(), account, actor, r.PathValue("id"), p)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if a.wf != nil {
			_ = a.wf.RefreshBotWaitingRuns(r.Context(), account, b.ID)
		}
		botJSON(w, http.StatusOK, b)
	}
}

// deleteBot: DELETE /api/bots/{id}: archives it.
func (a *app) deleteBot(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.bots.Delete(r.Context(), account, actor, r.PathValue("id")); err != nil {
			botAnswer(w, err)
			return
		}
		if a.wf != nil {
			_ = a.wf.RefreshBotWaitingRuns(r.Context(), account, r.PathValue("id"))
		}
		botJSON(w, http.StatusOK, map[string]any{"deleted": true})
	}
}

// unarchiveBot: POST /api/bots/{id}/unarchive {"slug"?}: 200 bot.Unarchived. {id} is the archived bot's
// id, or its slug when only one had it. A bot that is live already is answered as it is.
func (a *app) unarchiveBot(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botUnarchiveRequest
		if !decodeBot(w, r, &req) {
			return
		}
		out, err := a.bots.Unarchive(r.Context(), account, actor, r.PathValue("id"), req.Slug)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if a.wf != nil && !out.Already {
			_ = a.wf.RefreshBotWaitingRuns(r.Context(), account, out.Bot.ID)
		}
		botJSON(w, http.StatusOK, out)
	}
}

// createBotThread: POST /api/bots/{id}/threads {"title"}: 201 the thread.
func (a *app) createBotThread(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botThreadRequest
		if !decodeBot(w, r, &req) {
			return
		}
		th, err := a.bots.CreateThread(r.Context(), account, actor, r.PathValue("id"), req.Title)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, th)
	}
}

// postBotMessage: POST /api/bots/{id}/messages {"text", "threadId"?, "goalId"? or "notAnswer"?, "timeZone"?}: 201 the message, with
// the turn queued to answer it. An agent's token comes with its host's key and turn, when it has one
// (workflow.HostKeyHeader), for the answer to come back to; "answerNote" says why none will.
func (a *app) postBotMessage(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botMessageRequest
		if !decodeBot(w, r, &req) {
			return
		}
		if actor.TokenID != "" {
			host, err := a.sendingHost(r, account)
			if err != nil {
				botAnswer(w, err)
				return
			}
			actor.Host, actor.SendingTurn = host, strings.TrimSpace(r.Header.Get(workflow.BotTurnHeader))
		}
		m, created, err := a.bots.Post(r.Context(), account, actor, r.PathValue("id"), bot.NewMessage{
			ThreadID: req.ThreadID, Text: req.Text, ClientID: req.ClientMessageID, GoalID: req.GoalID, NotAnswer: req.NotAnswer, TimeZone: req.TimeZone,
			PostID: req.PostID, NoAnswer: req.NoAnswer, Urgent: req.Urgent,
		})
		if err != nil {
			botAnswer(w, err)
			return
		}
		if !created { // a retry of a message it already has
			botJSON(w, http.StatusOK, m)
			return
		}
		a.botEngine.Kick() // start its turn now, not at the next tick
		botJSON(w, http.StatusCreated, m)
	}
}

// sendingHost is the account's host whose key came with an agent's token, "" for none.
func (a *app) sendingHost(r *http.Request, account int64) (string, error) {
	host, acct, err := a.store.HostIdentity(r.Context(), r.Header.Get(workflow.HostKeyHeader))
	if err != nil || acct.ID != account {
		return "", err
	}
	return host, nil
}

// putBotFile: PUT /api/bots/{id}/files {"path", "content", "expectSha256"?}: 200 the file
// (without content). expectSha256 "new" means the file must not exist yet.
func (a *app) putBotFile(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botFileRequest
		if !decodeBot(w, r, &req) {
			return
		}
		f, err := a.bots.PutFile(r.Context(), account, actor, r.PathValue("id"), req.Path, req.Content, req.ExpectSHA256)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, f)
	}
}

// deleteBotFile: DELETE /api/bots/{id}/files {"path"} (or ?path=).
func (a *app) deleteBotFile(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path string `json:"path"`
		}
		if r.ContentLength > 0 {
			if !decodeBot(w, r, &req) {
				return
			}
		} else {
			req.Path = r.URL.Query().Get("path")
		}
		if err := a.bots.DeleteFile(r.Context(), account, actor, r.PathValue("id"), req.Path); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"deleted": true, "path": req.Path})
	}
}

// createBotRoutine: POST /api/bots/{id}/routines (bot.RoutineSpec): 201 the routine, active at once.
func (a *app) createBotRoutine(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var spec bot.RoutineSpec
		if !decodeBot(w, r, &spec) {
			return
		}
		rt, err := a.bots.CreateRoutine(r.Context(), account, actor, r.PathValue("id"), spec)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, rt)
	}
}

// updateBotRoutine: PUT /api/bots/{id}/routines/{rid} (bot.RoutineSpec, each field optional).
func (a *app) updateBotRoutine(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var spec bot.RoutineSpec
		if !decodeBot(w, r, &spec) {
			return
		}
		rt, err := a.bots.UpdateRoutine(r.Context(), account, actor, r.PathValue("id"), r.PathValue("rid"), spec)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, rt)
	}
}

// deleteBotRoutine: DELETE /api/bots/{id}/routines/{rid}.
func (a *app) deleteBotRoutine(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.bots.DeleteRoutine(r.Context(), account, actor, r.PathValue("id"), r.PathValue("rid")); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"deleted": true})
	}
}

// runBotRoutine: POST /api/bots/{id}/routines/{rid}/run {}: 201 {"turnId"}.
func (a *app) runBotRoutine(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		turn, err := a.bots.RunRoutine(r.Context(), account, actor, r.PathValue("id"), r.PathValue("rid"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusCreated, botRunResponse{TurnID: turn})
	}
}

// reflectBot: POST /api/bots/{id}/reflect {}: 201 {"turnId", "queued": true}, or 200 with the reflection that
// waits or runs already. 409 while the bot is paused.
func (a *app) reflectBot(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		turn, queued, err := a.bots.Reflect(r.Context(), account, actor, r.PathValue("id"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		code := http.StatusOK
		if queued {
			code = http.StatusCreated
		}
		botJSON(w, code, botReflectResponse{TurnID: turn, Queued: queued})
	}
}

// testBotGate: POST /api/bots/{id}/routines/{rid}/test-gate {} or POST /api/bots/{id}/test-gate
// {"gateCommand"}: runs the gate on the bot's host, waits up to 35s, and answers 200 bot.GateTest
// (ok, validJson, wakeAgent, exitCode, summary, data, stdout, stderr, error, durationMs). It never
// fires the routine, queues a turn or changes its failure count.
func (a *app) testBotGate(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botGateTestRequest
		if !decodeBot(w, r, &req) {
			return
		}
		rid := r.PathValue("rid")
		if rid != "" && req.GateCommand != "" {
			workflowMessage(w, http.StatusBadRequest, "a saved routine's gate test takes {}: test a gate command of your own with POST /api/bots/{id}/test-gate")
			return
		}
		res, err := a.botEngine.TestGate(r.Context(), account, actor, r.PathValue("id"), rid, req.GateCommand)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, res)
	}
}

// markBotRead: POST /api/bots/{id}/read {"lastReadMessageId"?}: the owner has read the bot up to
// lastReadMessageId (or its newest message when omitted/0); 200 {"lastReadMessageId"}.
func (a *app) markBotRead(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botReadRequest
		if !decodeBot(w, r, &req) {
			return
		}
		last, err := a.bots.MarkReadUpTo(r.Context(), account, r.PathValue("id"), req.LastReadMessageID)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, botReadResponse{LastReadMessageID: last})
	}
}

// cancelBotTurn: POST /api/bots/{id}/turns/{tid}/cancel {}: 200 the turn.
func (a *app) cancelBotTurn(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.CancelTurn(r.Context(), account, actor, r.PathValue("id"), r.PathValue("tid"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, t)
	}
}

// retryBotTurn: POST /api/bots/{id}/turns/{tid}/retry {"resume"?}: 200 the queued turn: the same
// one when it could not start, else a new one with its messages; 409 for a turn that is not to be
// retried. When resume is true, a paused bot is resumed in the same transaction.
func (a *app) retryBotTurn(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Resume bool `json:"resume,omitempty"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.RetryTurnWithResume(r.Context(), account, actor, r.PathValue("id"), r.PathValue("tid"), req.Resume)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if req.Resume && a.wf != nil {
			_ = a.wf.RefreshBotWaitingRuns(r.Context(), account, t.BotID)
		}
		a.botEngine.Kick()
		botJSON(w, http.StatusOK, t)
	}
}

// limitBotTurn: POST /api/bots/{id}/turns/{tid}/limit {"minutes"}: 200 the turn, which may now run so
// many minutes from when it began (0: as long as its bot's turns may); 409 once it has ended.
func (a *app) limitBotTurn(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Minutes int `json:"minutes"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.LimitTurn(r.Context(), account, actor, r.PathValue("id"), r.PathValue("tid"), req.Minutes)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, t)
	}
}

// dismissBotTurn: POST /api/bots/{id}/turns/{tid}/dismiss {}: 200 the turn, whose unanswered message
// no longer needs the owner on any device; 409 unless it failed to answer one.
func (a *app) dismissBotTurn(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.DismissTurn(r.Context(), account, actor, r.PathValue("id"), r.PathValue("tid"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, t)
	}
}

// dismissBotPost: POST /api/bots/{id}/posts/{post}/dismiss {}: 204; the owner will not answer the post,
// so the bot's next decision need not wait for it. 409 when it was answered or withdrawn.
func (a *app) dismissBotPost(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		if err := a.bots.DismissPost(r.Context(), account, actor, r.PathValue("id"), r.PathValue("post")); err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // the next decision that waits, now
		w.WriteHeader(http.StatusNoContent)
	}
}

// botTurnReply: POST /api/bot-turns/{id}/reply {"text", "ack"? or "later"?}: 201 the bot's message.
func (a *app) botTurnReply(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text  string  `json:"text"`
			Ack   bool    `json:"ack"`
			Later *string `json:"later"` // when the bot promises to come back (bot.ReplyLater)
		}
		if !decodeBot(w, r, &req) {
			return
		}
		var (
			m   bot.Message
			err error
		)
		switch {
		case req.Ack && req.Later != nil:
			workflowMessage(w, http.StatusBadRequest, "an ack promises nothing: give later with the reply itself")
			return
		case req.Later != nil:
			m, err = a.bots.ReplyLater(r.Context(), acct.ID, host, r.PathValue("id"), req.Text, *req.Later)
		case req.Ack:
			m, err = a.bots.AckReply(r.Context(), acct.ID, host, r.PathValue("id"), req.Text)
		default:
			m, err = a.bots.Reply(r.Context(), acct.ID, host, r.PathValue("id"), req.Text)
		}
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // its turn settles once its agent idles, not at the next tick
		botJSON(w, http.StatusCreated, m)
	}
}

// botTurnAdvise: POST /api/bot-turns/{id}/advise {"id", "revision", "verdict", "reason"} or
// {"id", "revision", "withdraw": true}: 200 the recorded Advice (or {"withdrawn": true}).
// Primary bot only; refused on its own requests, closed requests, or stale revisions.
func (a *app) botTurnAdvise(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Revision int    `json:"revision"`
			Verdict  string `json:"verdict"`
			Reason   string `json:"reason"`
			Withdraw bool   `json:"withdraw"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		if req.Withdraw {
			if err := a.bots.WithdrawAdvice(r.Context(), acct.ID, host, r.PathValue("id"), req.ID, req.Revision); err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, map[string]any{"withdrawn": true, "id": strings.ToLower(strings.TrimSpace(req.ID))})
			return
		}
		adv, err := a.bots.Advise(r.Context(), acct.ID, host, r.PathValue("id"), req.ID, req.Revision, req.Verdict, req.Reason)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if adv.Verdict == bot.AdviceNotNow && a.wf != nil {
			a.wf.TellAskersBestEffort(r.Context())
		}
		botJSON(w, http.StatusOK, adv)
	}
}

// botTurnDelegate: POST /api/bot-turns/{id}/delegate {"to", "text", "asGoal"?, "title"?, "criteria"?, "maxRounds"?, "noAnswer"?, "urgent"?}:
// 201 the delegated message (or {"message", "goal"} when asGoal is true).
// Primary bot only and rate-limited; what another bot asked is not handed on (bot.mayHandOnTx).
func (a *app) botTurnDelegate(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			To        string `json:"to"`
			Text      string `json:"text"`
			AsGoal    bool   `json:"asGoal"`
			Title     string `json:"title"`
			Criteria  string `json:"criteria"`
			MaxRounds int    `json:"maxRounds"`
			NoAnswer  bool   `json:"noAnswer"` // send no answer back to the bot that asks
			Urgent    bool   `json:"urgent"`   // before the target's other background work
		}
		if !decodeBot(w, r, &req) {
			return
		}
		res, err := a.bots.DelegateWithOptions(r.Context(), acct.ID, host, r.PathValue("id"), req.To, req.Text, bot.DelegateOptions{
			AsGoal:    req.AsGoal,
			Title:     req.Title,
			Criteria:  req.Criteria,
			MaxRounds: req.MaxRounds,
			NoAnswer:  req.NoAnswer,
			Urgent:    req.Urgent,
		})
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // start the target bot's turn now, not at the next tick
		if req.AsGoal {
			botJSON(w, http.StatusCreated, res)
			return
		}
		botJSON(w, http.StatusCreated, res.Message)
	}
}

// botTurnQuiet: POST /api/bot-turns/{id}/quiet {"summary"?}: 200 the turn (outcome no_change).
func (a *app) botTurnQuiet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Summary string `json:"summary"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.Quiet(r.Context(), acct.ID, host, r.PathValue("id"), req.Summary)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // its turn settles once its agent idles, not at the next tick
		botJSON(w, http.StatusOK, t)
	}
}

// botTurnNotify: POST /api/bot-turns/{id}/notify {"title", "body", "urgency", "reason"?, "about"?, "asked"?, "request"?}:
// 200 {"notified", "eventId"?, "reason"?, "postId"?, "postStatus"?}. With bots.owner_main it is a post in the
// main chat too, from a turn that works elsewhere, and needs its reason. request is the id of the proposal,
// permission request or run at its sign-off that a decision is about: the two are one question. {"withdraw": <post id>} alone takes
// a post back that needs no answer any more. {"passOn": <post id>} alone, from a turn of the main chat, gives
// what asked that decision the owner's messages of this turn, word for word.
func (a *app) botTurnNotify(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req bot.Notice
		if !decodeBot(w, r, &req) {
			return
		}
		if req.Withdraw != "" {
			if err := a.bots.WithdrawPostWithReason(r.Context(), acct.ID, host, r.PathValue("id"), req.Withdraw, req.WithdrawReason); err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick() // the next decision that waits, now
			botJSON(w, http.StatusOK, bot.Notified{PostID: req.Withdraw, Post: bot.PostWithdrawn})
			return
		}
		if req.PassOn != "" {
			n, err := a.bots.PassAnswerOn(r.Context(), acct.ID, host, r.PathValue("id"), req.PassOn)
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick() // what asked goes on, now
			botJSON(w, http.StatusOK, n)
			return
		}
		if req.Settle != "" {
			n, err := a.bots.SettlePost(r.Context(), acct.ID, host, r.PathValue("id"), req.Settle, req.Ref)
			if err != nil {
				botAnswer(w, err)
				return
			}
			a.botEngine.Kick() // what asked and what joined it hear, now
			botJSON(w, http.StatusOK, n)
			return
		}
		if req.Join != "" {
			n, err := a.bots.JoinQuestion(r.Context(), acct.ID, host, r.PathValue("id"), req.Join)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, n)
			return
		}
		n, err := a.bots.Notify(r.Context(), acct.ID, host, r.PathValue("id"), req)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, n)
	}
}

// botTurnFilesGet: GET /api/bot-turns/{id}/files: ?path= reads one file, ?q= searches, else lists
// (?prefix= keeps the paths under it). Always the turn's own bot's files.
func (a *app) botTurnFilesGet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		a.botTurnFiles(w, r, acct.ID, host, botFileOp{Path: q.Get("path"), Query: q.Get("q"), Prefix: q.Get("prefix"), Limit: q.Get("limit")}, true)
	}
}

// botFileOp is a turn's file operation: op list, read, search, write or delete.
type botFileOp struct {
	Op           string `json:"op"`
	Path         string `json:"path"`
	Content      string `json:"content"`
	ExpectSHA256 string `json:"expectSha256"`
	Query        string `json:"query"`
	Prefix       string `json:"prefix"`
	Limit        string `json:"limit"`
}

// botTurnFilesPost: POST /api/bot-turns/{id}/files {"op", "path"?, "content"?, "expectSha256"?,
// "query"?, "prefix"?}.
func (a *app) botTurnFilesPost(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var op botFileOp
		if !decodeBot(w, r, &op) {
			return
		}
		a.botTurnFiles(w, r, acct.ID, host, op, false)
	}
}

func (a *app) botTurnFiles(w http.ResponseWriter, r *http.Request, account int64, host string, op botFileOp, get bool) {
	ctx, turn := r.Context(), r.PathValue("id")
	if get {
		switch {
		case op.Path != "":
			op.Op = "read"
		case op.Query != "":
			op.Op = "search"
		default:
			op.Op = "list"
		}
	}
	switch op.Op {
	case "list":
		files, err := a.bots.HostFiles(ctx, account, host, turn, op.Prefix)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"files": files})
	case "read":
		f, err := a.bots.HostReadFile(ctx, account, host, turn, op.Path)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, f)
	case "search":
		limit, _ := strconv.Atoi(op.Limit)
		hits, err := a.bots.HostSearchFiles(ctx, account, host, turn, op.Query, limit)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"hits": hits})
	case "write":
		f, err := a.bots.HostWriteFile(ctx, account, host, turn, op.Path, op.Content, op.ExpectSHA256)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, struct {
			bot.File
			Warning string `json:"warning,omitempty"`
		}{f, f.Warning})
	case "delete":
		if err := a.bots.HostDeleteFile(ctx, account, host, turn, op.Path); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"deleted": true, "path": op.Path})
	default:
		workflowMessage(w, http.StatusBadRequest, "op is list, read, search, write or delete")
	}
}

// botRoutineOp is a turn's routine operation: op list, create, update or delete, with the
// routine's id (update, delete) and its fields (create, update).
type botRoutineOp struct {
	Op string `json:"op"`
	ID string `json:"id"`
	bot.RoutineSpec
}

// botTurnRoutinesGet: GET /api/bot-turns/{id}/routines: lists the turn's own bot's routines.
func (a *app) botTurnRoutinesGet(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		routines, err := a.bots.HostRoutines(r.Context(), acct.ID, host, r.PathValue("id"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"routines": routines})
	}
}

// botTurnRoutinesPost: POST /api/bot-turns/{id}/routines {"op": "list"|"create"|"update"|"delete", ...}.
func (a *app) botTurnRoutinesPost(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var op botRoutineOp
		if !decodeBot(w, r, &op) {
			return
		}
		ctx, turn := r.Context(), r.PathValue("id")
		if op.Op != "list" && !workflow.FromTurnContainer(ctx) && !a.provenTurn(r, turn) {
			a.recordRefusal(r, audit.AccountID(acct.ID), "bot_routine."+op.Op, "bot_turn", turn, "unproven_turn")
			workflowMessage(w, http.StatusForbidden, "only the turn's own agent changes its bot's routines, and this request does not show the turn's key: "+
				"run intelligence bot routine in the bot's own turn. A turn from before keys, or on a host that has not updated, has none: use the bot's next turn, or propose the change for the owner (intelligence bot propose routine)")
			return
		}
		switch op.Op {
		case "list":
			routines, err := a.bots.HostRoutines(ctx, acct.ID, host, turn)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, map[string]any{"routines": routines})
		case "create":
			rt, err := a.bots.HostCreateRoutine(ctx, acct.ID, host, turn, op.RoutineSpec)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusCreated, rt)
		case "update":
			rt, err := a.bots.HostUpdateRoutine(ctx, acct.ID, host, turn, op.ID, op.RoutineSpec)
			if err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, rt)
		case "delete":
			if err := a.bots.HostDeleteRoutine(ctx, acct.ID, host, turn, op.ID); err != nil {
				botAnswer(w, err)
				return
			}
			botJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": op.ID})
		default:
			workflowMessage(w, http.StatusBadRequest, "op is list, create, update or delete")
		}
	}
}

// botTurnDone: POST /api/bot-turns/{id}/done {"summary"?}: 200 the turn, succeeded.
func (a *app) botTurnDone(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Summary string `json:"summary"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.Done(r.Context(), acct.ID, host, r.PathValue("id"), req.Summary)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // its turn settles once its agent idles, not at the next tick
		botJSON(w, http.StatusOK, t)
	}
}

// botTurnFail: POST /api/bot-turns/{id}/fail {"error"}: 200 the turn, failed.
func (a *app) botTurnFail(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Error string `json:"error"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.Fail(r.Context(), acct.ID, host, r.PathValue("id"), req.Error)
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick() // its turn settles once its agent idles, not at the next tick
		botJSON(w, http.StatusOK, t)
	}
}
