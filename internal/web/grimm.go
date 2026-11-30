package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/plans"
)

// Grimm is the home page: a multi-agent coding session (internal/grimm). The page reads its
// state as rows of the grimm_* views, the same ones /api/sql reads; its stream pushes those rows
// as they change (server-sent events woken by the change hub, never polled), and it changes
// anything only through the JSON routes under /api/grimm/.

//go:embed grimm.html
var grimmHTML string

//go:embed dist/grimm.js
var grimmJS []byte

//go:embed grimm.css
var grimmCSS []byte

//go:embed grimm_host.js
var grimmHostJS []byte

//go:embed grimm_host.css
var grimmHostCSS []byte

var (
	grimmTmpl       = template.Must(template.New("grimm").Funcs(localFuncs).Funcs(template.FuncMap{"short": short}).Parse(grimmHTML + layoutHTML))
	grimmScript     = asset("grimm.js", "text/javascript; charset=utf-8", grimmJS)
	grimmStyle      = asset("grimm.css", "text/css; charset=utf-8", grimmCSS)
	grimmHostScript = asset("grimm_host.js", "text/javascript; charset=utf-8", grimmHostJS)
	grimmHostStyle  = asset("grimm_host.css", "text/css; charset=utf-8", grimmHostCSS)
)

func (a *app) grimmRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /grimm.js", grimmScript)
	mux.HandleFunc("GET /grimm.css", grimmStyle)
	mux.HandleFunc("GET /grimm_host.js", grimmHostScript)
	mux.HandleFunc("GET /grimm_host.css", grimmHostStyle)
	// The bare path has no page of its own; old notification links and hand-typed links land home.
	mux.Handle("GET /grimm", http.RedirectHandler("/", http.StatusSeeOther))
	mux.Handle("GET /grimm/{$}", http.RedirectHandler("/", http.StatusSeeOther))
	mux.HandleFunc("GET /grimm/{id}", a.page(func(v viewer) http.HandlerFunc { return a.grimmPage(v) }))
	mux.HandleFunc("POST /api/grimm/sessions", a.write(a.grimmCreate))
	mux.HandleFunc("PUT /api/grimm/sessions/{id}", a.write(a.grimmUpdate))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/read-file", a.write(a.grimmReadFile))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/worktree-diff", a.write(a.grimmWorktreeDiff))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/archive", a.write(a.grimmArchive))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/messages", a.write(a.grimmMessage))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/presence", a.write(a.grimmPresence))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/manager/interrupt", a.write(a.grimmSimple(a.grimm.Interrupt)))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/manager/new", a.write(a.grimmSimple(a.grimm.NewManager)))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workers", a.write(a.grimmHire))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workers/{name}/message", a.write(a.grimmWorkerMessage))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workers/{name}/stop", a.write(a.grimmWorkerStop))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/workers/{name}/archive", a.write(a.grimmWorkerArchive(false)))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/archive-workers", a.write(a.grimmWorkerArchive(true)))
	mux.HandleFunc("POST /api/grimm/sessions/{id}/directives", a.write(a.grimmDirectiveAdd))
	mux.HandleFunc("DELETE /api/grimm/sessions/{id}/directives/{seq}", a.write(a.grimmDirectiveRemove))
	mux.HandleFunc("GET /api/grimm/sessions/{id}/stream", a.read(a.grimmStream))
	mux.HandleFunc("GET /api/grimm/sessions/{id}/workers/{name}/stream", a.read(a.grimmWorkerStream))
	mux.HandleFunc("POST "+grimm.AgentPath, a.hostWrite(a.grimmAgent))
	a.grimmWorkflowRoutes(mux)
	a.grimmHostRoutes(mux)
}

// grimmError answers err: a refusal with its status and message, anything else as 500.
func grimmError(w http.ResponseWriter, err error) {
	var e *grimm.Error
	if errors.As(err, &e) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(e.Status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": e.Msg, "message": e.Msg})
		return
	}
	log.Printf("grimm: %v", err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "Grimm could not do that; try again.", "message": "internal error"})
}

func decodeGrimm(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "bad request: " + err.Error()})
		return false
	}
	return true
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// grimmCreate is POST /api/grimm/sessions {"host", "repo", "title", "base", "maxWorkers"}.
func (a *app) grimmCreate(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var n grimm.NewSession
		if !decodeGrimm(w, r, &n) {
			return
		}
		id, err := a.grimm.CreateSession(r.Context(), v.acct.ID, n)
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"id": id, "url": "/grimm/" + id})
	}
}

// grimmUpdate is PUT /api/grimm/sessions/{id} {"maxWorkers", "maxDepth", "title"}.
func (a *app) grimmUpdate(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var u grimm.SessionUpdate
		if !decodeGrimm(w, r, &u) {
			return
		}
		if err := a.grimm.UpdateSession(r.Context(), v.acct.ID, r.PathValue("id"), u); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// grimmWorktreeDiff is POST /api/grimm/sessions/{id}/worktree-diff {}: enqueues a worktree_diff
// command on the session's host so the browser can poll commands via /api/sql.
func (a *app) grimmWorktreeDiff(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var empty struct{}
		if !decodeGrimm(w, r, &empty) {
			return
		}
		cmdID, err := a.grimm.RequestWorktreeDiff(r.Context(), v.acct.ID, r.PathValue("id"))
		if err != nil {
			grimmError(w, err)
			return
		}
		if cmdID == "" {
			writeJSONStatus(w, http.StatusOK, map[string]any{"commandId": "", "noWorkspace": true})
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"commandId": cmdID})
	}
}

// grimmArchive is POST /api/grimm/sessions/{id}/archive {"deleteWorktree": bool}: ends the session
// and returns the next URL for the page to open (another active session, or / for the start form).
func (a *app) grimmArchive(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			DeleteWorktree bool `json:"deleteWorktree"`
		}
		if !decodeGrimm(w, r, &req) {
			return
		}
		if err := a.grimm.ArchiveSession(r.Context(), v.acct.ID, r.PathValue("id"), req.DeleteWorktree); err != nil {
			grimmError(w, err)
			return
		}
		nextURL := "/"
		var nextID string
		if err := v.pool.QueryRow(r.Context(), `SELECT id::text FROM grimm_sessions WHERE status = 'active' ORDER BY created_at DESC LIMIT 1`).Scan(&nextID); err == nil && nextID != "" {
			nextURL = "/grimm/" + nextID
		}
		writeJSONStatus(w, http.StatusOK, map[string]string{"status": "archived", "nextUrl": nextURL})
	}
}

// grimmSimple is a bodiless action ({} body) on a session.
func (a *app) grimmSimple(fn func(context.Context, int64, string) error) func(v viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var empty struct{}
			if !decodeGrimm(w, r, &empty) {
				return
			}
			if err := fn(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
				grimmError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// grimmMessage is POST /api/grimm/sessions/{id}/messages {"text", "deviceId", "subscriptionId", "isPhone"}:
// to Grimm, @name or a /command. Attachments are [attachment:<id>] references from POST /api/attachments in the text.
func (a *app) grimmMessage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text           string `json:"text"`
			DeviceID       string `json:"deviceId"`
			SubscriptionID string `json:"subscriptionId"`
			IsPhone        *bool  `json:"isPhone"`
		}
		if !decodeGrimm(w, r, &req) {
			return
		}
		isPhone := isPhoneUserAgent(r.UserAgent())
		if req.IsPhone != nil {
			isPhone = *req.IsPhone
		}
		row, err := a.grimm.PostWithOrigin(r.Context(), v.acct.ID, r.PathValue("id"), req.Text, grimm.MessageOrigin{
			DeviceID:       req.DeviceID,
			SubscriptionID: req.SubscriptionID,
			IsPhone:        isPhone,
		})
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]any{"messageId": row})
	}
}

// grimmPresence is POST /api/grimm/sessions/{id}/presence {"subscriptionId", "visible", "focused"}.
func (a *app) grimmPresence(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SubscriptionID string `json:"subscriptionId"`
			Visible        bool   `json:"visible"`
			Focused        bool   `json:"focused"`
		}
		if !decodeGrimm(w, r, &req) {
			return
		}
		if err := a.grimm.UpdatePresence(r.Context(), v.acct.ID, r.PathValue("id"), req.SubscriptionID, req.Visible, req.Focused); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *app) grimmHire(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var h struct {
			Role, Name, Provider, Model, Task string
			Budget                            int
		}
		if !decodeGrimm(w, r, &h) {
			return
		}
		wk, err := a.grimm.HireWorker(r.Context(), v.acct.ID, r.PathValue("id"), grimm.Hire{Role: h.Role, Name: h.Name, Provider: h.Provider, Model: h.Model, Task: h.Task, Budget: h.Budget})
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]string{"name": wk.Name, "provider": wk.Provider, "model": wk.Model, "message": grimm.HiredLine(wk)})
	}
}

func (a *app) grimmWorkerMessage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if !decodeGrimm(w, r, &req) {
			return
		}
		out, err := a.grimm.SayToWorker(r.Context(), v.acct.ID, r.PathValue("id"), r.PathValue("name"), req.Text)
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]string{"message": out})
	}
}

func (a *app) grimmWorkerStop(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var empty struct{}
		if !decodeGrimm(w, r, &empty) {
			return
		}
		out, err := a.grimm.StopWorker(r.Context(), v.acct.ID, r.PathValue("id"), r.PathValue("name"))
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusAccepted, map[string]string{"message": out})
	}
}

func (a *app) grimmWorkerArchive(all bool) func(v viewer) http.HandlerFunc {
	return func(v viewer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var empty struct{}
			if !decodeGrimm(w, r, &empty) {
				return
			}
			name := r.PathValue("name")
			if all {
				name = ""
			}
			names, err := a.grimm.ArchiveWorkers(r.Context(), v.acct.ID, r.PathValue("id"), name)
			if err != nil {
				grimmError(w, err)
				return
			}
			writeJSONStatus(w, http.StatusAccepted, map[string]any{"archived": names})
		}
	}
}

func (a *app) grimmDirectiveAdd(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if !decodeGrimm(w, r, &req) {
			return
		}
		seq, pushed, err := a.grimm.AddDirective(r.Context(), v.acct.ID, r.PathValue("id"), req.Text)
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]any{"seq": seq, "pushedTo": pushed})
	}
}

func (a *app) grimmDirectiveRemove(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seq, err := strconv.Atoi(r.PathValue("seq"))
		if err != nil {
			grimmError(w, grimm.ErrNotFound)
			return
		}
		if err := a.grimm.RemoveDirective(r.Context(), v.acct.ID, r.PathValue("id"), seq); err != nil {
			grimmError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// grimmAgent is POST /api/grimm/agent: an `intelligence grimm` command from an agent on a host,
// with the host's key, as the agent PASEO_AGENT_ID names (grimm.AgentHeader).
// Allows up to 1 MiB + 64 KiB JSON framing so workflow requests/inputs up to 1 MiB are never truncated.
func (a *app) grimmAgent(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var c grimm.Call
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, (1<<20)+(64<<10)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			grimmError(w, &grimm.Error{Status: http.StatusBadRequest, Msg: "bad request: " + err.Error()})
			return
		}
		out, err := a.grimm.AgentCall(r.Context(), a.changes, acct.ID, host, r.Header.Get(grimm.AgentHeader), c)
		if err != nil {
			grimmError(w, err)
			return
		}
		writeJSON(w, map[string]string{"message": out})
	}
}

// grimmModelOption is one available manager model on a host, offered in the new-session form.
type grimmModelOption struct {
	Provider        string   `json:"provider"`
	Model           string   `json:"model"`
	Label           string   `json:"label"`
	Thinking        []string `json:"thinking,omitempty"`
	DefaultThinking string   `json:"defaultThinking,omitempty"`
}

// grimmHost is a host the new-session form offers.
type grimmHost struct {
	Name string
	// Online: it can take a session now (host_status.available: an intermittent host only while
	// it is up and reporting); Status is why not (offline, away or returning).
	Online              bool
	Status              string
	Repos               []string
	Desk                string // its desk checkout, the form's repository by default; "" when it has none
	ModelsJSON          string // JSON-encoded []grimmModelOption available on this host
	SandboxAvailable    bool
	SandboxRuntime      string
	SandboxDefaultImage string
	SandboxError        string
}

// grimmPage is the Grimm page: session id's, or with none (the home page) the newest active one,
// or the new-session form when the account has none.
func (a *app) grimmPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		if id != "" && !grimm.ValidID(id) {
			http.NotFound(w, r)
			return
		}
		type sessionItem struct {
			ID, Title, Host, Repo, Status, Branch         string
			Sandbox                                       bool
			SandboxStatus, SandboxImage, SandboxContainer string
		}
		rows, err := v.pool.Query(ctx, `SELECT id::text, title, host, repo, status, branch,
			container, container_status, container_image, container_id
			FROM grimm_sessions
			ORDER BY status = 'active' DESC, created_at DESC LIMIT 50`)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sessions, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sessionItem, error) {
			var s sessionItem
			return s, r.Scan(&s.ID, &s.Title, &s.Host, &s.Repo, &s.Status, &s.Branch,
				&s.Sandbox, &s.SandboxStatus, &s.SandboxImage, &s.SandboxContainer)
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var activeSessions, endedSessions []sessionItem
		for _, s := range sessions {
			if s.Status == "active" {
				activeSessions = append(activeSessions, s)
			} else {
				endedSessions = append(endedSessions, s)
			}
		}
		var cur sessionItem
		if id != "" {
			for _, s := range sessions {
				if s.ID == id {
					cur = s
					break
				}
			}
			if cur.ID == "" {
				if err := v.pool.QueryRow(ctx, `SELECT id::text, title, host, repo, status, branch,
					container, container_status, container_image, container_id
					FROM grimm_sessions WHERE id = $1`, id).
					Scan(&cur.ID, &cur.Title, &cur.Host, &cur.Repo, &cur.Status, &cur.Branch,
						&cur.Sandbox, &cur.SandboxStatus, &cur.SandboxImage, &cur.SandboxContainer); err != nil {
					http.NotFound(w, r)
					return
				}
			}
		} else if len(activeSessions) > 0 && r.URL.Query().Get("new") == "" {
			cur = activeSessions[0]
		}
		hosts, err := grimmHosts(ctx, v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		vapidPub := ""
		if a.cfg.VAPID != nil {
			vapidPub = a.cfg.VAPID.PublicKey
		}
		var grimmPhoneNotify bool
		if err := v.pool.QueryRow(ctx, `SELECT grimm_phone_notifications FROM accounts`).Scan(&grimmPhoneNotify); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := grimmTmpl.ExecuteTemplate(w, "grimm", map[string]any{
			"Version": a.cfg.Version, "Session": cur.ID, "CurrentStatus": cur.Status, "CurrentTitle": cur.Title,
			"CurrentHost": cur.Host, "CurrentBranch": cur.Branch,
			"CurrentSandbox": cur.Sandbox, "CurrentSandboxStatus": cur.SandboxStatus, "CurrentSandboxImage": cur.SandboxImage,
			"ActiveSessions": activeSessions, "EndedSessions": endedSessions, "Hosts": hosts,
			"DefaultHost": defaultGrimmHost(hosts, a.cfg.GrimmDefaultHost), "OlderSQL": grimmOlderSQL, "DefaultCap": grimm.DefaultMaxWorkers, "CapLimit": grimm.MaxWorkersLimit,
			"Dictation": dictationPath(a.cfg), "SecretsConfigured": a.wf != nil && a.wf.SecretBox != nil,
			"VAPIDPublicKey": vapidPub, "GrimmPhoneNotifications": grimmPhoneNotify,
		}); err != nil {
			log.Printf("grimm page: %v", err)
		}
	}
}

// grimmHosts are the account's hosts, available first, with the repositories each has registered.
func grimmHosts(ctx context.Context, p *pgxpool.Pool) ([]grimmHost, error) {
	rows, err := p.Query(ctx, `SELECT h.name, coalesce(h.available, false), coalesce(h.availability, 'offline'),
		coalesce((SELECT array_agg(DISTINCT r.directory ORDER BY r.directory) FROM host_repositories r WHERE r.host = h.name), '{}'),
		coalesce(hs.container_available, false), coalesce(hs.container_runtime, ''),
		coalesce(hs.container_default_image, ''), coalesce(hs.container_error, '')
		FROM host_status h
		LEFT JOIN hosts hs ON hs.name = h.name
		ORDER BY coalesce(h.available, false) DESC, h.name`)
	if err != nil {
		return nil, err
	}
	hosts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grimmHost, error) {
		var h grimmHost
		return h, r.Scan(&h.Name, &h.Online, &h.Status, &h.Repos, &h.SandboxAvailable, &h.SandboxRuntime, &h.SandboxDefaultImage, &h.SandboxError)
	})
	if err != nil {
		return nil, err
	}
	for i := range hosts {
		if hosts[i].Desk, err = grimm.DeskRepo(ctx, p, hosts[i].Name); err != nil {
			return nil, err
		}
	}
	disabled, err := plans.GrimmDisabledProviders(ctx, p)
	if err != nil {
		return nil, err
	}
	mrows, err := p.Query(ctx, `SELECT host, provider, id, coalesce(nullif(label, ''), id), coalesce(thinking, '{}'), coalesce(default_thinking, '')
		FROM provider_models
		WHERE provider <> ALL($1::text[])
		ORDER BY host,
		  CASE WHEN provider = 'claude' AND id = 'claude-opus-5-5' THEN 0
		       WHEN provider = 'claude' THEN 1
		       WHEN provider = 'antigravity' THEN 2
		       WHEN provider = 'codex' THEN 3
		       ELSE 4 END,
		  position, id`, disabled)
	if err != nil {
		return nil, err
	}
	byHost := map[string][]grimmModelOption{}
	for mrows.Next() {
		var host string
		var opt grimmModelOption
		if err := mrows.Scan(&host, &opt.Provider, &opt.Model, &opt.Label, &opt.Thinking, &opt.DefaultThinking); err != nil {
			mrows.Close()
			return nil, err
		}
		if opt.Provider == "antigravity" {
			opt.Thinking, opt.DefaultThinking = nil, ""
		}
		byHost[host] = append(byHost[host], opt)
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	for i := range hosts {
		opts := byHost[hosts[i].Name]
		if opts == nil {
			opts = []grimmModelOption{}
		}
		b, _ := json.Marshal(opts)
		hosts[i].ModelsJSON = string(b)
	}
	return hosts, nil
}

// defaultGrimmHost is the configured host when it is online, else the first online host with a
// desk checkout, else the first online host.
func defaultGrimmHost(hosts []grimmHost, preferred string) string {
	for _, h := range hosts {
		if h.Online && h.Name == preferred {
			return h.Name
		}
	}
	for _, h := range hosts {
		if h.Online && h.Desk != "" {
			return h.Name
		}
	}
	for _, h := range hosts {
		if h.Online {
			return h.Name
		}
	}
	return ""
}

// grimmJSON reads query's rows as JSON objects (to_jsonb of a view row), through the viewer's pool.
func grimmJSON(ctx context.Context, p *pgxpool.Pool, query string, args ...any) ([]json.RawMessage, error) {
	rows, err := p.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, err
}

const grimmMaxField = 8000

// trimEntry cuts a transcript item's long text fields (a tool's output, a file's content) so a
// thread or log stays small; the whole is in transcript_entries.
func trimEntry(raw json.RawMessage) json.RawMessage {
	if len(raw) < 2*grimmMaxField {
		return raw
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	var trim func(v any) any
	trim = func(v any) any {
		switch x := v.(type) {
		case string:
			if len(x) > grimmMaxField {
				return strings.ToValidUTF8(x[:grimmMaxField], "") + fmt.Sprintf("\n… (%d more bytes)", len(x)-grimmMaxField)
			}
		case map[string]any:
			for k, vv := range x {
				x[k] = trim(vv)
			}
		case []any:
			for i, vv := range x {
				x[i] = trim(vv)
			}
		}
		return v
	}
	b, err := json.Marshal(trim(m))
	if err != nil {
		return raw
	}
	return b
}

// grimmThreadPage is how many thread items the stream starts with; the page reads older ones a
// page at a time through /api/sql with grimmOlderSQL.
const grimmThreadPage = 200

// grimmOlderSQL is the page's read of the thread items before one it has, newest first: the page
// puts the session's id, and the item's at and item_id, as quoted literals in place of :session,
// :at and :item.
const grimmOlderSQL = `SELECT to_jsonb(t) FROM grimm_thread t WHERE t.session_id = :session
AND (t.at, t.item_id) < (:at::timestamptz, :item) ORDER BY t.at DESC, t.item_id DESC LIMIT 200`

// grimmQuotaCacheTTL bounds how often grimmStream re-queries the costly grimm_quota view per session.
const grimmQuotaCacheTTL = 8 * time.Second

// grimmThreadRepairLookback is how many recent transcript sequence numbers behind lastSeq
// sendThread re-scans so earlier assistant/reasoning/tool rows updated after later tool calls
// (or repaired on resume/turn-end) are never missed.
const grimmThreadRepairLookback = 50

// utf16Len returns the number of UTF-16 code units in s (matching JS String.prototype.length).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func formatGrimmCursor(msg int64, epoch, seq int, bus, event int64) string {
	return fmt.Sprintf("m%d:t%d.%d:b%d:e%d", msg, epoch, seq, bus, event)
}

func parseGrimmCursor(s string) (msg int64, epoch, seq int, bus, event int64, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, 0, 0, 0, false
	}
	n, err := fmt.Sscanf(s, "m%d:t%d.%d:b%d:e%d", &msg, &epoch, &seq, &bus, &event)
	if err != nil || n != 5 || msg < 0 || epoch < 0 || seq < 0 || bus < 0 || event < 0 {
		return 0, 0, 0, 0, 0, false
	}
	return msg, epoch, seq, bus, event, true
}

// grimmStream is GET /api/grimm/sessions/{id}/stream: the session's rows as server-sent events,
// pushed as they change. It starts with a snapshot (or resumes incrementally from Last-Event-ID
// so mobile sleep/wake does not wipe and re-render 200 items), then sends what changes.
//
//	state     {"session": grimm_session_status, "workers": [grimm_worker_status], "directives": [grimm_directives], "quota": [grimm_quota]}
//	thread    {"items": [grimm_thread]}       manager words, reasoning and tool calls grow in place: upsert by item_id
//	bus       {"items": [grimm_messages]}     channel bus
//	activity  {"items": [grimm_events]}
func (a *app) grimmStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		flusher, ok := w.(http.Flusher)
		if !ok || !grimm.ValidID(id) {
			http.NotFound(w, r)
			return
		}
		wake, stop := a.changes.Subscribe(fleet.GrimmTopic(id))
		defer stop()
		var host string
		if err := v.pool.QueryRow(ctx, `SELECT host FROM grimm_sessions WHERE id = $1`, id).Scan(&host); err != nil {
			http.NotFound(w, r)
			return
		}
		agentsWake, stopAgents := a.changes.Subscribe(fleet.AgentsTopic(host))
		defer stopAgents()
		hostResWake, stopHostRes := a.changes.Subscribe(fleet.HostResourcesTopic(host))
		defer stopHostRes()
		transcripts := make(chan struct{}, 1)
		wfRuns := make(chan struct{}, 1)
		hostResAny := make(chan struct{}, 1)
		subs := map[string]func(){}
		runSubs := map[string]func(){}
		hostResSubs := map[string]func(){}
		// The session's active hosts, re-derived by every follow() and reused by every hosts push.
		var managerHost string
		var hostCounts map[string]*sessionHostCounts
		defer func() {
			for _, s := range subs {
				s()
			}
			for _, s := range runSubs {
				s()
			}
			for _, s := range hostResSubs {
				s()
			}
		}()
		follow := func() error { // every manager's transcript: its words stream into the thread
			rows, err := v.pool.Query(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1 AND agent_id <> ''`, id)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, agent := range ids {
				if subs[agent] != nil {
					continue
				}
				ch, stop := a.changes.Subscribe(fleet.TranscriptTopic(host, agent))
				done := make(chan struct{})
				go relay(ctx, done, ch, transcripts)
				subs[agent] = func() { close(done); stop() }
			}
			if err := a.grimmFollowWorkflowRuns(ctx, v.pool, id, runSubs, wfRuns); err != nil {
				return err
			}
			mh, hc, err := deriveSessionHosts(ctx, v.pool, id)
			if err != nil {
				return err
			}
			managerHost, hostCounts = mh, hc
			a.grimmFollowHostResources(ctx, hostCounts, hostResSubs, hostResAny)
			return nil
		}
		if err := follow(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		lastMsg, lastBus, lastEvent := int64(0), int64(0), int64(0)
		lastEpoch, lastSeq := 0, 0
		resumeHeader := r.Header.Get("Last-Event-ID")
		if resumeHeader == "" {
			resumeHeader = r.URL.Query().Get("lastEventId")
		}
		resuming := false
		if rm, re, rs, rb, rev, ok := parseGrimmCursor(resumeHeader); ok {
			lastMsg, lastEpoch, lastSeq, lastBus, lastEvent, resuming = rm, re, rs, rb, rev, true
		}
		cursorID := func() string {
			return formatGrimmCursor(lastMsg, lastEpoch, lastSeq, lastBus, lastEvent)
		}

		var lastState, lastWFRuns, lastHosts, lastManagerState string
		var quota []json.RawMessage
		var quotaAt time.Time
		var quotaHasHostErr bool
		var sendThread func(first, reconcile bool) error
		sendState := func() error {
			session, err := grimmJSON(ctx, v.pool, `SELECT to_jsonb(s) FROM grimm_session_status s WHERE id = $1`, id)
			if err != nil {
				return err
			}
			workers, err := grimmJSON(ctx, v.pool, `SELECT to_jsonb(w) - 'activity' || jsonb_build_object('activity', w.activity) FROM grimm_worker_status w
				WHERE session_id = $1 ORDER BY created_at`, id)
			if err != nil {
				return err
			}
			for i := range workers {
				workers[i] = trimEntry(workers[i])
			}
			directives, err := grimmJSON(ctx, v.pool, `SELECT to_jsonb(d) FROM grimm_directives d WHERE session_id = $1 AND removed_at IS NULL ORDER BY seq`, id)
			if err != nil {
				return err
			}
			if quota == nil || quotaHasHostErr || time.Since(quotaAt) >= grimmQuotaCacheTTL {
				if quota, err = plans.SessionQuotaJSON(ctx, v.pool, id); err != nil {
					return err
				}
				quotaAt = time.Now()
				quotaHasHostErr = false
				for _, q := range quota {
					s := string(q)
					if strings.Contains(s, "Host not connected to Paseo") || strings.Contains(s, "Provider unavailable") {
						quotaHasHostErr = true
						break
					}
				}
			}
			if len(session) == 0 {
				return errors.New("session gone")
			}
			var sessMeta struct {
				ManagerState string `json:"manager_state"`
			}
			_ = json.Unmarshal(session[0], &sessMeta)
			turnEnded := (lastManagerState == "working" || lastManagerState == "starting") &&
				sessMeta.ManagerState != "working" && sessMeta.ManagerState != "starting"
			lastManagerState = sessMeta.ManagerState
			if turnEnded && sendThread != nil {
				if err := sendThread(false, true); err != nil {
					return err
				}
			}
			payload := map[string]any{"session": session[0], "workers": workers, "directives": directives, "quota": quota}
			b, _ := json.Marshal(payload)
			if string(b) == lastState {
				return nil
			}
			lastState = string(b)
			return writeSSE(w, flusher, "state", cursorID(), payload)
		}
		sent := map[string]string{}     // item_id -> what was sent, for items that can still grow
		sentBody := map[string]string{} // item_id -> last body sent, for incremental append deltas
		sendThread = func(first, reconcile bool) error {
			q := `SELECT to_jsonb(t), t.item_id, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body FROM grimm_thread t
				WHERE t.session_id = $1 AND (t.message_id > $2 OR (t.epoch IS NOT NULL AND (t.epoch > $3 OR (t.epoch = $3 AND t.seq >= $4))))
				ORDER BY t.at, t.item_id`
			if first {
				q = `SELECT * FROM (SELECT to_jsonb(t), t.item_id, coalesce(t.message_id, 0) AS m, coalesce(t.epoch, 0) AS e, coalesce(t.seq, 0) AS s, t.kind, t.body, t.at
					FROM grimm_thread t WHERE t.session_id = $1 AND $2::bigint >= 0 AND $3::int >= 0 AND $4::int >= 0
					ORDER BY t.at DESC, t.item_id DESC LIMIT ` + strconv.Itoa(grimmThreadPage+1) + `) x ORDER BY x.at, x.item_id`
			} else if reconcile {
				// On turn end, reconcile every assistant_message from the entire current turn
				// (since the latest human message), regardless of how many tool/reasoning rows intervened.
				q = `SELECT to_jsonb(t), t.item_id, coalesce(t.message_id, 0), coalesce(t.epoch, 0), coalesce(t.seq, 0), t.kind, t.body FROM grimm_thread t
					WHERE t.session_id = $1 AND (
						t.message_id > $2
						OR (t.epoch IS NOT NULL AND (t.epoch > $3 OR (t.epoch = $3 AND t.seq >= $4)))
						OR (t.kind = 'assistant_message' AND t.at >= coalesce(
							(SELECT max(h.at) FROM grimm_thread h WHERE h.session_id = $1 AND h.kind = 'human'),
							'-infinity'::timestamptz
						))
					)
					ORDER BY t.at, t.item_id`
			}
			querySeq := lastSeq
			if !first && lastEpoch > 0 && lastSeq > 0 {
				querySeq = max(0, lastSeq-grimmThreadRepairLookback)
			}
			rows, err := v.pool.Query(ctx, q, id, lastMsg, lastEpoch, querySeq)
			if err != nil {
				return err
			}
			type threadRow struct {
				raw        json.RawMessage
				itemID     string
				msg        int64
				epoch, seq int
				kind, body string
			}
			var got []threadRow
			for rows.Next() {
				var r threadRow
				var at any
				dest := []any{&r.raw, &r.itemID, &r.msg, &r.epoch, &r.seq, &r.kind, &r.body}
				if first {
					dest = append(dest, &at)
				}
				if err := rows.Scan(dest...); err != nil {
					rows.Close()
					return err
				}
				got = append(got, r)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			// a first page reads one row more than it sends: that row says there are older ones
			more := first && len(got) > grimmThreadPage
			if more {
				got = got[1:]
			}
			type threadDelta struct {
				ItemID string `json:"item_id"`
				Kind   string `json:"kind"`
				Offset int    `json:"offset"`
				Append string `json:"append"`
			}
			var items []json.RawMessage
			var deltas []threadDelta
			for _, r := range got {
				lastMsg = max(lastMsg, r.msg)
				if r.epoch > lastEpoch || (r.epoch == lastEpoch && r.seq > lastSeq) {
					lastEpoch, lastSeq = r.epoch, r.seq
				}
				raw := trimEntry(r.raw)
				forceFull := reconcile && r.epoch > 0 && r.kind == "assistant_message"
				if !forceFull && sent[r.itemID] == string(raw) {
					continue
				}
				// Incremental append delta for growing assistant_message / reasoning items already sent,
				// skipped during turn-end reconciliation so clients always receive the full stored body.
				if !first && !forceFull && r.epoch > 0 && (r.kind == "assistant_message" || r.kind == "reasoning") {
					if prev, ok := sentBody[r.itemID]; ok && prev != "" && strings.HasPrefix(r.body, prev) && len(r.body) > len(prev) {
						deltas = append(deltas, threadDelta{ItemID: r.itemID, Kind: r.kind, Offset: utf16Len(prev), Append: r.body[len(prev):]})
						sent[r.itemID] = string(raw)
						sentBody[r.itemID] = r.body
						continue
					}
				}
				if r.epoch > 0 {
					sent[r.itemID] = string(raw)
					if r.kind == "assistant_message" || r.kind == "reasoning" {
						sentBody[r.itemID] = r.body
					}
				}
				items = append(items, raw)
			}
			if len(sent) > 400 { // only the newest entries still grow
				for k := range sent {
					delete(sent, k)
					delete(sentBody, k)
					if len(sent) <= 200 {
						break
					}
				}
			}
			if len(items) == 0 && len(deltas) == 0 && !first {
				return nil
			}
			payload := map[string]any{"items": items, "reset": first, "more": more}
			if len(deltas) > 0 {
				payload["deltas"] = deltas
			}
			return writeSSE(w, flusher, "thread", cursorID(), payload)
		}
		sendRows := func(event, q string, last *int64, limit int) error {
			rows, err := v.pool.Query(ctx, `SELECT * FROM (SELECT to_jsonb(x), x.id FROM (`+q+`) x WHERE x.session_id = $1 AND x.id > $2
				ORDER BY x.id DESC LIMIT `+strconv.Itoa(limit)+`) y ORDER BY y.id`, id, *last)
			if err != nil {
				return err
			}
			var items []json.RawMessage
			for rows.Next() {
				var raw json.RawMessage
				var rid int64
				if err := rows.Scan(&raw, &rid); err != nil {
					rows.Close()
					return err
				}
				*last = max(*last, rid)
				items = append(items, raw)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(items) == 0 {
				return nil
			}
			return writeSSE(w, flusher, event, cursorID(), map[string]any{"items": items})
		}
		busQ := `SELECT id, session_id, sender, recipient, kind, body, created_at FROM grimm_messages WHERE channel = 'bus'`
		actQ := `SELECT id, session_id, at, actor, event, level, text FROM grimm_events`
		// What a wake reads:
		// - transcripts: ONLY thread (highest priority, lowest latency)
		// - agentsWake:  ONLY state (status/workers; quota once its cache expires or a host was down)
		// - wake / tick: thread FIRST, then state (same quota cache), then bus/workflow/activity
		const (
			readThread = 1 << iota
			readState
			readAll
		)
		push := func(what int, first, withHosts bool) error {
			if what == readThread {
				return sendThread(first, false)
			}
			if what == readState {
				return sendState()
			}
			if err := follow(); err != nil {
				return err
			}
			// Prioritize thread ahead of state/quota so streamed words and new messages flush first.
			if err := sendThread(first, false); err != nil {
				return err
			}
			if err := sendState(); err != nil {
				return err
			}
			if err := sendRows("bus", busQ, &lastBus, 150); err != nil {
				return err
			}
			if err := grimmSendWorkflowRuns(ctx, v.pool, w, flusher, id, cursorID(), &lastWFRuns); err != nil {
				return err
			}
			if withHosts {
				if err := grimmSendHosts(ctx, v.pool, w, flusher, managerHost, hostCounts, a.workflowLimits(), &lastHosts); err != nil {
					return err
				}
			}
			return sendRows("activity", actQ, &lastEvent, 100)
		}
		if err := push(readAll, !resuming, true); err != nil {
			return
		}
		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		keepaliveTicks := 0
		for {
			what := 0
			withHosts := false
			select {
			case <-ctx.Done():
				return
			case <-wake:
				what = readAll
				withHosts = true
			case <-agentsWake:
				what = readState
			case <-hostResWake:
				if err := writeSSE(w, flusher, "host_resources", cursorID(), map[string]any{"host": host}); err != nil {
					return
				}
				continue
			case <-hostResAny:
				if err := grimmSendHosts(ctx, v.pool, w, flusher, managerHost, hostCounts, a.workflowLimits(), &lastHosts); err != nil {
					return
				}
				continue
			case <-transcripts:
				what = readThread
			case <-wfRuns:
				if err := grimmSendWorkflowRuns(ctx, v.pool, w, flusher, id, cursorID(), &lastWFRuns); err != nil {
					return
				}
				if err := follow(); err != nil {
					return
				}
				if err := grimmSendHosts(ctx, v.pool, w, flusher, managerHost, hostCounts, a.workflowLimits(), &lastHosts); err != nil {
					return
				}
				continue
			case <-keepalive.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				keepaliveTicks++
				what = readAll
				withHosts = keepaliveTicks%2 == 0
			}
			if err := push(what, false, withHosts); err != nil {
				return
			}
		}
	}
}

func relay(ctx context.Context, done <-chan struct{}, from <-chan struct{}, to chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-from:
			select {
			case to <- struct{}{}:
			default:
			}
		}
	}
}

// grimmWorkerStream is GET /api/grimm/sessions/{id}/workers/{name}/stream: one worker's
// transcript (its live log), pushed as it grows.
//
//	worker   grimm_worker_status
//	entries  {"items": [transcript_entries], "reset"}  upsert by seq_start
func (a *app) grimmWorkerStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id, name := r.PathValue("id"), r.PathValue("name")
		flusher, ok := w.(http.Flusher)
		if !ok || !grimm.ValidID(id) {
			http.NotFound(w, r)
			return
		}
		wake, stop := a.changes.Subscribe(fleet.GrimmTopic(id))
		defer stop()
		var host, agent string
		read := func() error {
			return v.pool.QueryRow(ctx, `SELECT host, agent_id FROM grimm_workers WHERE session_id = $1 AND name = $2`, id, name).Scan(&host, &agent)
		}
		if err := read(); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		var tWake <-chan struct{}
		var tStop func()
		defer func() {
			if tStop != nil {
				tStop()
			}
		}()
		agentsWake, stopAgents := a.changes.Subscribe(fleet.AgentsTopic(host))
		defer stopAgents()
		watched := false
		defer func() {
			if watched {
				a.grimmWatch(v.acct.ID, id, name, false)
			}
		}()
		lastSeq, lastWorker, lastText := -1, "", ""
		push := func() error {
			if agent == "" {
				if err := read(); err != nil {
					return err
				}
			}
			if agent != "" && !watched {
				watched = true
				a.grimmWatch(v.acct.ID, id, name, true)
			}
			if agent != "" && tWake == nil {
				tWake, tStop = a.changes.Subscribe(fleet.TranscriptTopic(host, agent))
			}
			wk, err := grimmJSON(ctx, v.pool, `SELECT to_jsonb(w) FROM grimm_worker_status w WHERE session_id = $1 AND name = $2`, id, name)
			if err != nil || len(wk) == 0 {
				return errors.New("worker gone")
			}
			if b := string(trimEntry(wk[0])); b != lastWorker {
				lastWorker = b
				if err := writeSSE(w, flusher, "worker", "", json.RawMessage(b)); err != nil {
					return err
				}
			}
			if agent == "" {
				return nil
			}
			first := lastSeq < 0
			q := `SELECT to_jsonb(e), e.seq_start FROM transcript_entries e WHERE e.host = $1 AND e.agent_id = $2 AND e.seq_start >= $3 ORDER BY e.seq_start`
			if first {
				q = `SELECT * FROM (SELECT to_jsonb(e), e.seq_start FROM transcript_entries e WHERE e.host = $1 AND e.agent_id = $2 AND $3::int >= -1
					ORDER BY e.seq_start DESC LIMIT 300) x ORDER BY 2`
			}
			rows, err := v.pool.Query(ctx, q, host, agent, lastSeq)
			if err != nil {
				return err
			}
			var items []json.RawMessage
			newLast, newText := lastSeq, lastText
			for rows.Next() {
				var raw json.RawMessage
				var seq int
				if err := rows.Scan(&raw, &seq); err != nil {
					rows.Close()
					return err
				}
				raw = trimEntry(raw)
				if seq == lastSeq && string(raw) == lastText {
					continue
				}
				items = append(items, raw)
				if seq >= newLast {
					newLast, newText = seq, string(raw)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			lastSeq, lastText = max(newLast, 0), newText
			if len(items) == 0 && !first {
				return nil
			}
			if items == nil {
				items = []json.RawMessage{}
			}
			return writeSSE(w, flusher, "entries", "", map[string]any{"items": items, "reset": first})
		}
		if err := push(); err != nil {
			return
		}
		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-agentsWake:
			case <-tWake:
			case <-keepalive.C:
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
			}
			if err := push(); err != nil {
				return
			}
		}
	}
}

// grimmWatch counts the open live logs of a worker: the first asks its host to copy its transcript
// at once, and closing the last sets it back to the steady pace.
func (a *app) grimmWatch(account int64, session, name string, open bool) {
	key := session + "/" + name
	a.grimmWatchMu.Lock()
	if a.grimmWatching == nil {
		a.grimmWatching = map[string]int{}
	}
	before := a.grimmWatching[key]
	if open {
		a.grimmWatching[key]++
	} else if before > 0 {
		a.grimmWatching[key]--
	}
	after := a.grimmWatching[key]
	if after == 0 {
		delete(a.grimmWatching, key)
	}
	a.grimmWatchMu.Unlock()
	if (before == 0) == (after == 0) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.grimm.WatchWorker(ctx, account, session, name, after > 0); err != nil {
		log.Printf("grimm: watch %s: %v", key, err)
	}
}
