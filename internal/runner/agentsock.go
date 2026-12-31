package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// gitCredentialRoute is the agent socket's route for `intelligence git-credential get`
// (gitcredential.Route), forwarded to the server's.
const gitCredentialRoute = "/v2/git-credential"

// runAgentRoute is a server route an agent in the run's container may call through its socket, for
// its own run only: moves, suggestions, answers, live checks, secret fetches and the end of the
// schedule that started it (scheduleEndAction), and test observations.
var runAgentRoute = regexp.MustCompile(`^/api/workflow-runs/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/(moves|suggestions|answers|answer-resolution|live-checks|test-attempts|secrets/fetch|schedule/end)$`)

// scheduleEndAction is a run's request to end the schedule that started it.
// Like test reports, it carries the run credential and container binding.
const scheduleEndAction = "schedule/end"

// scheduleRoutes is where the CLI's general schedule commands go. The socket serves none of them;
// a CLI from before `schedule end`, or a saved instruction, still tries them, so the refusal says
// what to do.
const scheduleRoutes = "/api/workflow-schedules"

const scheduleRefusal = "Nothing changed: a V2 run cannot delete, pause or change a schedule. " +
	"To end the schedule that started this run, if its owner allows that, run: intelligence schedule end <schedule id>. " +
	"If this container's CLI does not know that command, it is from before it: say in your result that the schedule still runs, and that its owner can end it at /schedules."

// botTurnSockRoute is a container bot's agent socket's one family of routes: its own turn's
// commands and read-only SQL, forwarded to /api/bot-turns/{id}/<action>
// with the turn's run credential and container, so the server binds each to that credential.
// They include its agent session's (README, Bots: Agent sessions): asking for it, its status and
// giving it up, filing a proposal, deciding on a run or proposal (by id or prefix), acting on the merge queue and
// launching a workflow's run.
var botTurnSockRoute = regexp.MustCompile(`^/v2/bot-turns/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/` +
	`(reply|request|advise|delegate|cards|quiet|checks|notify|files|sql|routines|goals|owner-profile|done|fail|agent-session|peer-page|comms/(?:channels|topics|read|post|react|resolve|withdraw|settle|turns)|proposals|runs/[0-9a-f-]{1,36}/(?:approve|deny|reply|input|escalate|cancel)|` +
	`proposals/[0-9a-f-]{1,36}/(?:approve|reject|pass|edit|withdraw)|` +
	`queue/(?:stop|start|items/[0-9a-f-]{1,36}/(?:remove|prioritize))|` +
	`workflows/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/runs)$`)

// botGateSockRoute is all a container bot's routine gate's agent socket serves: its read-only SQL, forwarded
// to /api/bot-gates/{id}/sql with the gate's run credential and container.
var botGateSockRoute = regexp.MustCompile(`^/v2/bot-gates/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/sql$`)

// maxMoveBody bounds a request to a run route through the socket.
const maxMoveBody = 8 << 20

// Headers the agent socket sets on a move that changes step or records a review, for the server's
// gate checks (README, V2 workflow runs, Gate attestations). An agent cannot set them: the socket
// forwards only Accept, X-Paseo-Agent-Id and Idempotency-Key of what it sends.
const (
	HeadHeader   = "X-Intelligence-Runner-Head"   // the run's checkout's HEAD
	AgentsHeader = "X-Intelligence-Runner-Agents" // legacy: visible (unarchived) agents only, base64url JSON []RunAgent
	// AgentsAllHeader carries the versioned complete live+archived inventory (base64url JSON
	// RunAgentsInventory) so an older server reading only AgentsHeader never sees an archived
	// agent as active during rollout.
	AgentsAllHeader = "X-Intelligence-Runner-Agents-All"
	// AheadHeader is how many commits the run's HEAD has that origin's base branch lacks, and
	// UncommittedHeader how many uncommitted changes its checkout has (tracked edits and new files
	// Git does not ignore); each is absent when the host could not read it. The server's delivery
	// check rests on them.
	AheadHeader       = "X-Intelligence-Runner-Ahead"
	UncommittedHeader = "X-Intelligence-Runner-Uncommitted"
	// CommittedHeader is when HEAD was committed (a Unix time), and LandedHeader the newest commit
	// made in the checkout that the base branch has as it is, absent when there is none.
	CommittedHeader = "X-Intelligence-Runner-Committed"
	LandedHeader    = "X-Intelligence-Runner-Landed"
)

const RunAgentsInventoryVersion = 1

// RunAgentsInventory is the versioned complete live+archived roster carried in AgentsAllHeader.
type RunAgentsInventory struct {
	V      int        `json:"v"`
	Agents []RunAgent `json:"agents"`
}

// RunAgent is one agent in a run's container, as its Paseo daemon has it.
type RunAgent struct {
	ID        string    `json:"id"`
	Parent    string    `json:"parent,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	Archived  bool      `json:"archived,omitempty"`
}

// maxRunAgents bounds the agents a move carries, and maxRunAgentIDLen bounds each id and parent.
const (
	maxRunAgents              = 500
	maxRunAgentIDLen          = 200
	maxRunAgentsHeaderBytes   = 256 << 10
	defaultSessionSyncTimeout = 3 * time.Second
)

// stampedMoves are the moves the socket adds HEAD and the run's agents to (and syncs changed
// session metadata before forwarding). base-check is included so a stale base-check sending a
// gate back preserves gate-step agent history and session attribution on the gate step.
var stampedMoves = map[string]bool{"next": true, "skip": true, "done": true, "back": true, "review": true, "land": true, "base-check": true, "landed": true, "steer": true}

func movesStamped(body []byte) bool {
	var m struct {
		Move string `json:"move"`
	}
	return json.Unmarshal(body, &m) == nil && stampedMoves[m.Move]
}

// validateRunAgents reports whether agents is a valid, complete inventory: within maxRunAgents,
// with non-empty bounded ids, bounded parents, and no duplicate/conflicting agent ids.
func validateRunAgents(agents []RunAgent) bool {
	if len(agents) > maxRunAgents {
		return false
	}
	seen := make(map[string]bool, len(agents))
	for _, a := range agents {
		if a.ID == "" || strings.TrimSpace(a.ID) == "" || len(a.ID) > maxRunAgentIDLen || len(a.Parent) > maxRunAgentIDLen {
			return false
		}
		if seen[a.ID] {
			return false
		}
		seen[a.ID] = true
	}
	return true
}

// validatePaseoRoster converts a Paseo daemon's live and archived agent listing into a validated
// []RunAgent without silently truncating over-limit or malformed inventories.
func validatePaseoRoster(list []paseo.Agent) ([]RunAgent, bool) {
	if len(list) > maxRunAgents {
		return nil, false
	}
	out := make([]RunAgent, 0, len(list))
	for _, a := range list {
		out = append(out, RunAgent{
			ID:        a.ID,
			Parent:    a.ParentAgentID(),
			CreatedAt: a.CreatedAt,
			Archived:  !a.ArchivedAt.IsZero(),
		})
	}
	if !validateRunAgents(out) {
		return nil, false
	}
	return out, true
}

// EncodeRunAgents encodes visible (unarchived) agents as base64url JSON for the legacy
// AgentsHeader, returning "" if invalid, over maxRunAgents, or containing any archived agent
// (so an older server reading only AgentsHeader never mistakes an archived agent for active).
func EncodeRunAgents(agents []RunAgent) string {
	if !validateRunAgents(agents) {
		return ""
	}
	for _, a := range agents {
		if a.Archived {
			return ""
		}
	}
	b, _ := json.Marshal(agents)
	return base64.RawURLEncoding.EncodeToString(b)
}

// EncodeRunAgentsAll encodes the complete live and archived inventory as base64url JSON
// RunAgentsInventory for AgentsAllHeader, returning "" when invalid or over maxRunAgents
// (never silently truncating).
func EncodeRunAgentsAll(agents []RunAgent) string {
	if !validateRunAgents(agents) {
		return ""
	}
	if agents == nil {
		agents = []RunAgent{}
	}
	b, _ := json.Marshal(RunAgentsInventory{V: RunAgentsInventoryVersion, Agents: agents})
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeRunAgents reads the legacy visible-only AgentsHeader; ok is false when it is missing,
// malformed, conflicting (duplicate agent ids), over maxRunAgents, or marks any agent archived.
func DecodeRunAgents(v string) ([]RunAgent, bool) {
	if v == "" || len(v) > maxRunAgentsHeaderBytes {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return nil, false
	}
	var out []RunAgent
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	if !validateRunAgents(out) {
		return nil, false
	}
	for _, a := range out {
		if a.Archived {
			return nil, false
		}
	}
	return out, true
}

// DecodeRunAgentsAll reads the versioned complete live+archived inventory in AgentsAllHeader; ok
// is false when missing, malformed, wrong version, conflicting (duplicate ids), or over limit.
func DecodeRunAgentsAll(v string) ([]RunAgent, bool) {
	if v == "" || len(v) > maxRunAgentsHeaderBytes {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return nil, false
	}
	var inv RunAgentsInventory
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&inv); err != nil || inv.V != RunAgentsInventoryVersion || inv.Agents == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	if !validateRunAgents(inv.Agents) {
		return nil, false
	}
	return inv.Agents, true
}

// DecodeRunnerAgentHeaders resolves the host-stamped agent headers from a move request:
//   - If AgentsAllHeader is present, it must be a single valid versioned inventory; if the legacy
//     AgentsHeader is also present, its entries must match the exact active (non-archived) subset
//     of AgentsAllHeader (same ids and parents) with no contradictions.
//   - If only AgentsHeader is present (an older runner during rollout), its visible-only inventory
//     is decoded.
//   - Missing, malformed, duplicated, contradictory, or over-limit headers return (nil, false).
func DecodeRunnerAgentHeaders(legacyVals, allVals []string) ([]RunAgent, bool) {
	if len(legacyVals) > 1 || len(allVals) > 1 {
		return nil, false
	}
	if len(allVals) == 1 {
		all, ok := DecodeRunAgentsAll(allVals[0])
		if !ok {
			return nil, false
		}
		if len(legacyVals) == 1 {
			vis, ok := DecodeRunAgents(legacyVals[0])
			if !ok {
				return nil, false
			}
			active := make(map[string]string, len(all))
			for _, a := range all {
				if !a.Archived {
					active[a.ID] = a.Parent
				}
			}
			if len(vis) != len(active) {
				return nil, false
			}
			for _, a := range vis {
				parent, ok := active[a.ID]
				if !ok || parent != a.Parent {
					return nil, false
				}
			}
		}
		return all, true
	}
	if len(legacyVals) == 1 {
		return DecodeRunAgents(legacyVals[0])
	}
	return nil, false
}

// runnerReport is the run's HEAD (none without a checkout), its legacy visible-only agents header,
// and its versioned complete live+archived inventory header (both empty when its Paseo daemon
// cannot say or the full inventory is invalid or over-limit), read within a few seconds. It
// returns the raw validated roster so the caller can reuse it for pre-transition session metadata
// sync without a second daemon read.
func (m *Manager) runnerReport(ctx context.Context, r *run) (head, agentsVisible, agentsAll string, held map[string]string, roster []paseo.Agent) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if r.st.Repo != "" && m.cfg.Engine != nil {
		if res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, []string{"intelligence", "runner", "head"}); err == nil && res.ExitCode == 0 {
			if h := strings.TrimSpace(res.Output); shaRE.MatchString(h) {
				head = h
			}
		}
		if head != "" {
			held = m.deliveryReport(ctx, r)
		}
	}
	if c, err := m.Paseo(ctx, r.st.RunID); err == nil {
		if list, err := c.AgentsWithArchived(ctx); err == nil {
			if out, ok := validatePaseoRoster(list); ok {
				visible := make([]RunAgent, 0, len(out))
				for _, a := range out {
					if !a.Archived {
						visible = append(visible, a)
					}
				}
				agentsVisible = EncodeRunAgents(visible)
				agentsAll = EncodeRunAgentsAll(out)
				roster = list
			}
		}
	}
	return head, agentsVisible, agentsAll, held, roster
}

// deliveryReport reads, with git in the run's container (so a container started before this was
// added answers too), how many commits HEAD has that origin's base branch lacks and how many
// uncommitted changes the checkout has, untracked files Git ignores left out, when HEAD was
// committed and what the run made that the base branch has, by header. Each is "" when it could not
// be read.
func (m *Manager) deliveryReport(ctx context.Context, r *run) map[string]string {
	_, name, err := CloneURL(r.st.Repo)
	if err != nil {
		return nil
	}
	var ahead, uncommitted string
	base := "refs/remotes/origin/HEAD"
	if r.st.Base != "" {
		base = "refs/remotes/origin/" + r.st.Base
	}
	gitIn := func(args ...string) (string, bool) {
		argv := append([]string{"git", "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", name}, args...)
		res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, argv)
		return res.Output, err == nil && res.ExitCode == 0
	}
	if out, ok := gitIn("rev-list", "--count", "HEAD", "--not", base); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(out)); err == nil && n >= 0 {
			ahead = strconv.Itoa(n)
		}
	}
	if out, ok := gitIn("status", "--porcelain=v1", "-z", "--untracked-files=all"); ok {
		n := 0
		for _, rec := range strings.Split(out, "\x00") {
			if len(rec) > 3 && rec[2] == ' ' {
				n++
			}
		}
		uncommitted = strconv.Itoa(n)
	}
	committed, _ := gitIn("log", "-1", "--format=%ct", "HEAD")
	return map[string]string{AheadHeader: ahead, UncommittedHeader: uncommitted, CommittedHeader: strings.TrimSpace(committed),
		LandedHeader: newestLanded(func(args ...string) (string, error) {
			out, ok := gitIn(args...)
			if !ok {
				return "", errors.New("git failed in the run's container")
			}
			return strings.TrimSpace(out), nil
		}, base)}
}

// agentProxy serves one run container's agent socket. The container never holds the host key or
// its run credential: the proxy adds them host-side, so whatever the container sends is bound to
// this run and this container.
type agentProxy struct {
	m *Manager
	r *run
}

func sockMessage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg, "error": msg})
}

func (p agentProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.r.closed.Load() {
		sockMessage(w, http.StatusForbidden, "the run's agent socket is closed while its environment is set up: setup and check hold no login")
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == SelfHealthRoute && r.URL.RawQuery == "" && r.URL.RawPath == "" {
		p.serverHealth(w, r)
		return
	}
	if p.r.st.BotID == "" && !p.r.st.Shell && (r.URL.Path == scheduleRoutes || strings.HasPrefix(r.URL.Path, scheduleRoutes+"/")) {
		sockMessage(w, http.StatusForbidden, scheduleRefusal)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
		sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and workflow-run routes")
		return
	}
	if p.r.st.BotID == "" && !p.r.st.Shell && r.URL.Path == TryRoute {
		p.serveTry(w, r)
		return
	}
	// RunID and Container never change for a run; the credential may be renewed at any time.
	runID, container, root := p.r.st.RunID, p.r.st.Container, p.r.currentRoot()
	var target string
	var body io.Reader
	var withRoot, stamp, withContainer bool
	var move []byte // the body of a stamped move
	switch {
	case p.r.st.Gate:
		if m := botGateSockRoute.FindStringSubmatch(r.URL.Path); m == nil || m[1] != runID {
			sockMessage(w, http.StatusForbidden, "a routine gate's agent socket serves only its read-only SQL: /v2/bot-gates/<this gate>/sql")
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxMoveBody+1))
		if err != nil || len(b) > maxMoveBody {
			sockMessage(w, http.StatusRequestEntityTooLarge, "the request is over 8 MiB")
			return
		}
		target, body, withRoot, withContainer = "/api/bot-gates/"+runID+"/sql", bytes.NewReader(b), true, true
	case p.r.st.BotID != "":
		// A bot turn's container: its own turn's commands and nothing else.
		m := botTurnSockRoute.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] != runID {
			sockMessage(w, http.StatusForbidden, "a bot's agent socket serves only its own turn's commands: /v2/bot-turns/<this turn>/(reply|request|advise|delegate|cards|quiet|checks|notify|files|sql|routines|goals|owner-profile|done|fail|agent-session|peer-page|comms/<command>|runs/<run>/<action>|proposals|proposals/<proposal>/<action>|queue/<action>|workflows/<id>/runs)")
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxMoveBody+1))
		if err != nil || len(b) > maxMoveBody {
			sockMessage(w, http.StatusRequestEntityTooLarge, "the request is over 8 MiB")
			return
		}
		target, body, withRoot, withContainer = "/api/bot-turns/"+m[1]+"/"+m[2], bytes.NewReader(b), true, true
	case p.r.st.Shell && r.URL.Path != gitCredentialRoute:
		sockMessage(w, http.StatusForbidden, "a shell's agent socket serves only git's credentials")
		return
	case r.URL.Path == gitCredentialRoute:
		var in struct {
			Host string `json:"host"`
			Path string `json:"path"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			sockMessage(w, http.StatusBadRequest, "want {\"host\", \"path\"}")
			return
		}
		b, _ := json.Marshal(map[string]string{"container_id": container, "host": in.Host, "path": in.Path})
		target, body, withRoot = "/api/v2/run-credentials/git-credential", bytes.NewReader(b), true
	default:
		m := runAgentRoute.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] != runID {
			sockMessage(w, http.StatusForbidden, "the run's agent socket serves only its git-credential and this run's workflow routes")
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxMoveBody+1))
		if err != nil || len(b) > maxMoveBody {
			sockMessage(w, http.StatusRequestEntityTooLarge, "the request is over 8 MiB")
			return
		}
		target, body = r.URL.Path, bytes.NewReader(b)
		if m[2] == "moves" {
			stamp, move = movesStamped(b), b
		}
		stamp = stamp || m[2] == "live-checks"
		if m[2] == scheduleEndAction || m[2] == "test-attempts" {
			withRoot, withContainer = true, true
		}
	}
	key, err := p.m.cfg.Key()
	if err != nil || strings.TrimSpace(key) == "" {
		sockMessage(w, http.StatusServiceUnavailable, "the host has no key to reach the server with")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(p.m.cfg.Server, "/")+target, body)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, err.Error())
		return
	}
	// Idempotency-Key keeps a bot's launch retried through the socket to one run.
	for _, h := range []string{"Accept", "X-Paseo-Agent-Id", "Idempotency-Key"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	if withRoot {
		req.Header.Set(runTokenHeader, root)
	}
	if withContainer {
		req.Header.Set(ContainerHeader, container)
	}
	if stamp {
		p.stampReview(r.Context(), req.Header, r.Header.Get("X-Paseo-Agent-Id"), move)
		// What the run's HEAD, agents and undelivered work are, from the host, never from the agent:
		// the server's gate attestations, reviewer checks and delivery check rest on them.
		head, agentsVisible, agentsAll, held, roster := p.m.runnerReport(r.Context(), p.r)
		if len(roster) > 0 {
			// Best-effort pre-transition session metadata sync from the same validated roster so a
			// short-lived worker first appears on the right step before the move or review lands.
			p.m.syncAgentSessionsPreTransition(r.Context(), p.r, roster)
		}
		if head != "" {
			req.Header.Set(HeadHeader, head)
		}
		for h, v := range held {
			if v != "" {
				req.Header.Set(h, v)
			}
		}
		if agentsVisible != "" {
			req.Header.Set(AgentsHeader, agentsVisible)
		}
		if agentsAll != "" {
			req.Header.Set(AgentsAllHeader, agentsAll)
		}
	}
	// No client timeout: a workflow wait can hold its request open.
	c := &http.Client{Transport: p.m.cfg.Client.Transport}
	resp, err := c.Do(req)
	if err != nil {
		sockMessage(w, http.StatusBadGateway, "the run's agent socket could not reach the server")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// selfHealthFailure is all the guest learns when the server's health check gives no answer the host
// can validate: never the upstream's status line, body or headers (an ingress's error page, say).
const selfHealthFailure = "the Intelligence server's health check gave no valid answer"

// maxSelfHealthBody bounds what the host reads of the server's /healthz: its answer is a few dozen
// bytes, so anything over this is not it.
const maxSelfHealthBody = 4 << 10

// The fields of a health summary: short lower-case words for status and database (the server says
// "ok" or "database unreachable"), and a commit id or a build name for version.
var (
	healthWordRE    = regexp.MustCompile(`^[a-z][a-z ]{0,47}$`)
	healthVersionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,79}$`)
)

// healthSummary is everything the guest is told of the server's health, re-encoded by the host.
type healthSummary struct {
	Status   string `json:"status"`
	Database string `json:"database"`
	Version  string `json:"version"`
}

// validHealth reads the server's /healthz answer: a 200 or a 503 whose body is one JSON object with
// a valid status and version (and database, when it has one). Other fields are dropped; anything
// else is not a health answer.
func validHealth(code int, body []byte) (healthSummary, bool) {
	if code != http.StatusOK && code != http.StatusServiceUnavailable {
		return healthSummary{}, false
	}
	var in struct {
		Status   *string `json:"status"`
		Database *string `json:"database"`
		Version  *string `json:"version"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&in); err != nil || dec.More() || in.Status == nil || in.Version == nil {
		return healthSummary{}, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return healthSummary{}, false
	}
	h := healthSummary{Status: *in.Status, Version: *in.Version}
	if in.Database != nil {
		h.Database = *in.Database
	}
	if !healthWordRE.MatchString(h.Status) || !healthVersionRE.MatchString(h.Version) ||
		(h.Database != "" && !healthWordRE.MatchString(h.Database)) {
		return healthSummary{}, false
	}
	return h, true
}

// serverHealth answers SelfHealthRoute from the /healthz of the server this host reports to (Deploy
// verification of the Intelligence server itself): a fixed GET, with no key, credential, header,
// query or body of the run's, and no redirect followed. The guest gets only a summary the host
// re-encodes from validated fields, 200 when the server answered 200 and 503 when it answered 503,
// or selfHealthFailure (502): never the upstream's body or headers.
func (p agentProxy) serverHealth(w http.ResponseWriter, r *http.Request) {
	fail := func() { sockMessage(w, http.StatusBadGateway, selfHealthFailure) }
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.m.cfg.Server, "/")+"/healthz", nil)
	if err != nil {
		fail()
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	c := &http.Client{Transport: p.m.cfg.Client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // the server's own answer, never one elsewhere
	}}
	resp, err := c.Do(req)
	if err != nil {
		fail()
		return
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSelfHealthBody+1))
	if err != nil || len(b) > maxSelfHealthBody {
		fail()
		return
	}
	h, ok := validHealth(resp.StatusCode, b)
	if !ok {
		fail()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_ = json.NewEncoder(w).Encode(h)
}

type agentSock struct {
	srv *http.Server
	l   net.Listener
}

// Close stops serving. It closes the listener itself too: a server closed before its Serve began
// does not know its listener yet, and would leave it open until Serve got to run.
func (s *agentSock) Close() error {
	err := s.srv.Close()
	if lerr := s.l.Close(); lerr != nil && !errors.Is(lerr, net.ErrClosed) {
		err = errors.Join(err, lerr)
	}
	return err
}

// serveAgentSock serves the run's agent socket in its io directory, in place of an earlier
// generation's. It binds beside the io directory, which the container does not see, and renames the
// socket into place once only its owner can use it. Closing it never removes the file: by then the
// path may be a newer generation's. A stopped run's file refuses connections until the next start or
// the run's teardown replaces or removes it.
func (m *Manager) serveAgentSock(r *run) error {
	l, err := m.bindAgentSock(filepath.Join(r.dir, AgentSockName), filepath.Join(r.dir, "io", AgentSockName))
	if err != nil {
		return fmt.Errorf("the run's agent socket: %w", err)
	}
	srv := &http.Server{Handler: agentProxy{m: m, r: r}, ReadHeaderTimeout: 10 * time.Second}
	r.sock = &agentSock{srv: srv, l: l}
	go func() { _ = srv.Serve(l) }()
	return nil
}

// bindAgentSock listens on a socket made at tmp and renamed to sock with mode 0600.
func (m *Manager) bindAgentSock(tmp, sock string) (net.Listener, error) {
	m.sockMu.Lock() // tmp is one start's at a time
	defer m.sockMu.Unlock()
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) { // a crash left it
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	err = os.Chmod(tmp, 0o600)
	if err == nil {
		err = os.Rename(tmp, sock)
	}
	if err != nil {
		_ = l.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	return l, nil
}
