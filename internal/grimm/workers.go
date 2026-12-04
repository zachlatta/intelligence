package grimm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// workerNames are given in order to hires that ask for no name.
var workerNames = []string{"athena", "hermes", "hephaestus", "apollo", "artemis", "prometheus", "minerva", "daedalus",
	"orion", "iris", "calliope", "atlas", "selene", "helios", "nike", "theseus", "ariadne", "perseus", "andromeda", "cassandra"}

// reserved names address something other than a worker.
var reserved = map[string]bool{ManagerName: true, "manager": true, "all": true, "human": true, "intelligence": true, "user": true}

// Worker is what the code needs of a grimm_workers row; DirectiveSeq marks the directives its first
// prompt already had.
type Worker struct {
	Name, Role, Provider, Model, Thinking, Login, LongWindow, Host, AgentID, Status, Task, LastResponse string
	ServiceTier                                                                                         string // codex speed ("" is the default)
	DirectiveSeq                                                                                        int
}

// Hire asks for a worker. Provider may be provider or provider/model, and Model may be
// provider/model or a bare model id; the role's policy can still refuse it.
type Hire struct {
	Role     string `json:"role"`
	Name     string `json:"name"`
	Provider string `json:"provider"`        // provider or provider/model; "" lets the balancer choose
	Model    string `json:"model,omitempty"` // provider/model or bare model id (opt-in direct model hiring)
	Task     string `json:"task"`
	Budget   int    `json:"budget"` // hires its own subtree may make (0: it cannot hire)
	// ServiceTier is a codex speed (priority or ultrafast; "" is Paseo's default). With no
	// provider named, a hire with a speed is a codex hire.
	ServiceTier string `json:"serviceTier,omitempty"`
	Peers       []string
	Parent      string `json:"-"` // the worker hiring it; "" is the manager or the human
}

var nonName = regexp.MustCompile(`[^a-z0-9_-]+`)

// nextName is the hire's name: the one asked for (made unique), else the next free one.
func nextName(taken map[string]bool, want string) string {
	if want != "" {
		base := strings.Trim(nonName.ReplaceAllString(strings.ToLower(strings.TrimSpace(want)), "-"), "-_")
		if len(base) > 24 {
			base = base[:24]
		}
		if base != "" && !reserved[base] {
			if !taken[base] {
				return base
			}
			for i := 2; ; i++ {
				if n := fmt.Sprintf("%s-%d", base, i); !taken[n] {
					return n
				}
			}
		}
	}
	for _, n := range workerNames {
		if !taken[n] {
			return n
		}
	}
	for i := 1; ; i++ {
		if n := fmt.Sprintf("worker-%d", i); !taken[n] {
			return n
		}
	}
}

// hire hires one worker in sess (locked by the caller): under the cap, on the plan the balancer
// picks for its role, with a starting row and its create_agent command in the same transaction.
func (s *Service) hire(ctx context.Context, tx pgx.Tx, sess Session, h Hire, actor string) (Worker, Candidate, error) {
	task, err := cleanText("the task", h.Task)
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	role := strings.ToLower(strings.TrimSpace(h.Role))
	if role == "" {
		role = "worker"
	}
	if !nameRe.MatchString(role) || role == "manager" {
		return Worker{}, Candidate{}, badRequest("a role is a short lowercase word, not manager")
	}
	if sess.WorkspaceID == "" {
		return Worker{}, Candidate{}, conflict("the session's worktree is not ready yet")
	}
	if !sess.sandboxReady() {
		return Worker{}, Candidate{}, conflict("the session's sandbox container is not running yet")
	}
	if h.Budget < 0 || h.Budget > MaxWorkersLimit {
		return Worker{}, Candidate{}, badRequest("--budget is 0 to %d", MaxWorkersLimit)
	}
	maxDepth := sess.MaxDepth
	if maxDepth < 1 {
		maxDepth = DefaultMaxDepth
	}
	var par *treeNode
	depth := 0
	if h.Parent != "" {
		p, err := treeWorker(ctx, tx, sess.ID, h.Parent)
		if err != nil {
			return Worker{}, Candidate{}, err
		}
		if !liveStatus(p.Status) {
			return Worker{}, Candidate{}, conflict("%s is %s and cannot hire", p.Name, p.Status)
		}
		par, depth = &p, p.Depth+1
		if depth >= maxDepth {
			return Worker{}, Candidate{}, refuse(403, "a sub-worker of %s would be %d levels deep, past the session's max depth of %d; do this part yourself", p.Name, depth+1, maxDepth)
		}
	}
	if h.Budget > 0 && depth+1 >= maxDepth {
		return Worker{}, Candidate{}, badRequest("a worker %d levels deep cannot hire (the session's max depth is %d), so it cannot use a --budget; omit it", depth+1, maxDepth)
	}
	if par != nil {
		if cost := 1 + h.Budget; cost > par.Budget {
			if par.Budget == 0 {
				return Worker{}, Candidate{}, refuse(403, "your hire budget is spent; post to your parent or grimm on the bus if you need more help")
			}
			return Worker{}, Candidate{}, refuse(403, "this hire costs %d of your hire budget (1, plus --budget %d) and you have %d left", cost, h.Budget, par.Budget)
		}
	}
	var live, children, recent int
	taken := map[string]bool{}
	var siblings []string
	since := s.now().Add(-time.Minute)
	rows, err := tx.Query(ctx, `SELECT name, status, coalesce(parent, ''), created_at FROM grimm_workers WHERE session_id = $1`, sess.ID)
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	for rows.Next() {
		var n, st, parent string
		var at time.Time
		if err := rows.Scan(&n, &st, &parent, &at); err != nil {
			rows.Close()
			return Worker{}, Candidate{}, err
		}
		taken[n] = true
		alive := st == "starting" || st == "running" || st == "idle"
		if alive {
			live++
		}
		if par != nil && parent == par.Name {
			siblings = append(siblings, n)
			if alive {
				children++
			}
			if at.After(since) {
				recent++
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Worker{}, Candidate{}, err
	}
	if live >= sess.MaxWorkers {
		return Worker{}, Candidate{}, conflict("live-worker cap reached (%d/%d): archive a finished worker before hiring another, or raise the cap", live, sess.MaxWorkers)
	}
	if par != nil {
		if children >= MaxChildren {
			return Worker{}, Candidate{}, conflict("you already have %d live sub-workers, the most one worker may have: archive a finished one first", children)
		}
		if recent >= MaxHiresPerMinute {
			return Worker{}, Candidate{}, conflict("at most %d hires per minute per worker: wait a minute, or end your turn and let your sub-workers work", MaxHiresPerMinute)
		}
		if live >= sess.MaxWorkers-ManagerReserve {
			return Worker{}, Candidate{}, conflict("the last %d slots of the session's cap (%d/%d live) are reserved for the manager: do this part yourself", ManagerReserve, live, sess.MaxWorkers)
		}
	}
	prefer, bareModel, err := combinePrefer(h.Provider, h.Model)
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	tier := strings.ToLower(strings.TrimSpace(h.ServiceTier))
	if tier != "" {
		if err := checkServiceTier("the hire's", "codex", tier); err != nil {
			return Worker{}, Candidate{}, err
		}
		if prefer == "" {
			prefer = "codex" // only codex takes a speed
		}
	}
	if bareModel {
		prov, err := resolveModelProvider(ctx, tx, sess.Host, prefer)
		if err != nil {
			return Worker{}, Candidate{}, err
		}
		prefer = prov + "/" + prefer
	}
	c, err := pick(ctx, tx, sess, role, prefer)
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	if err := checkServiceTier("the hire's", c.Provider, tier); err != nil {
		return Worker{}, Candidate{}, err
	}
	name := nextName(taken, h.Name)
	directives, err := activeDirectives(ctx, tx, sess.ID)
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	texts := make([]string, len(directives))
	maxSeq := 0
	for i, d := range directives {
		texts[i] = d.Text
		maxSeq = max(maxSeq, d.Seq)
	}
	if all, err := maxDirective(ctx, tx, sess.ID); err != nil {
		return Worker{}, Candidate{}, err
	} else {
		maxSeq = max(maxSeq, all)
	}
	peers := h.Peers
	if peers == nil && par != nil {
		peers = append(siblings, par.Name) // a sub-worker's peers are its siblings and its parent
	} else if peers == nil {
		for n := range taken {
			peers = append(peers, n)
		}
	}
	parentName := ""
	if par != nil {
		parentName = par.Name
	}
	spot := Spot{Name: name, Role: role, Task: task, Parent: parentName, Budget: h.Budget, Depth: depth}
	cmd, err := enqueue(ctx, tx, sess.Host, hostclient.CreateAgentKind, hostclient.CreateAgentArgs{
		WorkspaceID: sess.WorkspaceID, Provider: c.Provider, Model: c.Model, Thinking: c.Thinking, ServiceTier: tier, Mode: c.Mode(),
		Title: fmt.Sprintf("Grimm/%s (%s)", name, role), Prompt: workerTreePrompt(sess, spot, peers, texts),
		Labels: map[string]string{SessionLabel: sess.ID, RoleLabel: role, NameLabel: name, LiveLabel: hostclient.LiveSteady},
		Login:  c.Login, // the balancer's pick: on a broker host, its own RAM credentials
	}, commandTTL, s.now())
	if err != nil {
		return Worker{}, Candidate{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, thinking, mode, login,
		long_window, score, remaining_pct, host, command_id, task, directive_seq, turn_at, created_at, parent, depth, hire_budget, hire_budget_granted, service_tier)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17, nullif($18, ''), $19, $20, $20, $21)`,
		sess.ID, sess.Account, name, role, c.Provider, c.Model, c.Thinking, c.Mode(), c.Login, c.LongWindow, c.Score, c.RemainingPct,
		sess.Host, cmd.ID, task, maxSeq, s.now(), parentName, depth, h.Budget, tier); err != nil {
		return Worker{}, Candidate{}, err
	}
	spec := c.Spec()
	if tier != "" {
		spec += " at " + tier
	}
	line := fmt.Sprintf("Hired %s (%s) on %s [%s %s, rem=%s, score=%s]", name, role, spec, c.Login, c.LongWindow, pct(c.RemainingPct), signed(c.Score))
	if h.Budget > 0 {
		line += fmt.Sprintf(" with a hire budget of %d", h.Budget)
	}
	from := "manager"
	if par != nil {
		from = par.Name
		if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET hire_budget = hire_budget - $3 WHERE session_id = $1 AND name = $2`,
			sess.ID, par.Name, 1+h.Budget); err != nil {
			return Worker{}, Candidate{}, err
		}
		// the manager hears of sub-hires in its next update, without a wakeup of their own
		if err := s.foldUpdate(ctx, tx, sess, "hire:"+name, par.Name+" hired "+name,
			fmt.Sprintf("%s hired sub-worker %s (%s) on %s: %s", par.Name, name, role, c.Spec(), cut(oneLine(task), 160))); err != nil {
			return Worker{}, Candidate{}, err
		}
	}
	if _, err := busRow(ctx, tx, sess, from, name, "system", line); err != nil {
		return Worker{}, Candidate{}, err
	}
	if err := event(ctx, tx, sess, actor, "hire", "info", line, map[string]any{"worker": name, "role": role, "candidate": c, "task": task,
		"parent": parentName, "depth": depth, "budget": h.Budget}); err != nil {
		return Worker{}, Candidate{}, err
	}
	w := Worker{Name: name, Role: role, Provider: c.Provider, Model: c.Model, Thinking: c.Thinking, Login: c.Login, LongWindow: c.LongWindow,
		Host: sess.Host, Status: "starting", Task: task, DirectiveSeq: maxSeq, ServiceTier: tier}
	return w, c, notify(ctx, tx, sess.ID)
}

// HiredLine starts with "hired <name> (<role>) on <provider>/<model>": the page's labeller parses it.
// A codex speed follows the model ("on codex/gpt-6.2-sol at ultrafast [...]").
func HiredLine(w Worker) string {
	speed := ""
	if w.ServiceTier != "" {
		speed = " at " + w.ServiceTier
	}
	return fmt.Sprintf("hired %s (%s) on %s/%s%s [%s %s]", w.Name, w.Role, w.Provider, w.Model, speed, w.Login, w.LongWindow)
}

func worker(ctx context.Context, tx pgx.Tx, session, name string) (Worker, error) {
	var w Worker
	err := tx.QueryRow(ctx, `SELECT name, role, provider, model, thinking, login, long_window, host, agent_id, status, task, last_response, directive_seq, service_tier
		FROM grimm_workers WHERE session_id = $1 AND name = $2`, session, strings.ToLower(strings.TrimSpace(name))).
		Scan(&w.Name, &w.Role, &w.Provider, &w.Model, &w.Thinking, &w.Login, &w.LongWindow, &w.Host, &w.AgentID, &w.Status, &w.Task, &w.LastResponse, &w.DirectiveSeq, &w.ServiceTier)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, refuse(404, "no worker named %s in this session", name)
	}
	return w, err
}

// tell sends text into a worker's session (a message from the manager, the human or a peer),
// with any directive it has not had yet, and marks it working on a new turn. It returns the
// enqueued send_message command ID so failed/expired deliveries can be retried.
func (s *Service) tell(ctx context.Context, tx pgx.Tx, sess Session, w Worker, text string) (string, error) {
	switch w.Status {
	case "archived":
		return "", conflict("%s is archived", w.Name)
	case "failed":
		return "", conflict("%s failed to start", w.Name)
	}
	if w.AgentID == "" {
		return "", conflict("%s is still starting", w.Name)
	}
	pending, err := pendingDirectives(ctx, tx, sess.ID, w)
	if err != nil {
		return "", err
	}
	if len(pending) > 0 {
		var b strings.Builder
		for _, d := range pending {
			fmt.Fprintf(&b, "[Grimm directive #%d, now standing for every agent] %s\n", d.Seq, d.Text)
		}
		text = b.String() + "\n" + text
	}
	c, err := enqueue(ctx, tx, sess.Host, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: w.AgentID, Text: text, Behavior: hostclient.Steer}, commandTTL, s.now())
	if err != nil {
		return "", err
	}
	for _, d := range pending {
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_directive_deliveries (session_id, account_id, worker, seq) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING`, sess.ID, sess.Account, w.Name, d.Seq); err != nil {
			return "", err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE grimm_workers SET status = 'running', seen_running = false, result_posted = false, turn_at = $3, finished_at = NULL
		WHERE session_id = $1 AND name = $2`, sess.ID, w.Name, s.now())
	return c.ID, err
}

// say is a message to a worker from the manager or the human, also posted on the bus.
func (s *Service) say(ctx context.Context, tx pgx.Tx, sess Session, from, name, text string) (string, error) {
	text, err := cleanText("the message", text)
	if err != nil {
		return "", err
	}
	w, err := worker(ctx, tx, sess.ID, name)
	if err != nil {
		return "", err
	}
	header := "[Message from the Grimm manager]"
	switch from {
	case "human":
		header = "[Message from the human, through the Grimm page]"
	case "manager", ManagerName:
	default:
		header = "[Message from your parent " + from + "]"
	}
	cmdID, err := s.tell(ctx, tx, sess, w, header+"\n\n"+text)
	if err != nil {
		return "", err
	}
	msgID, err := busRow(ctx, tx, sess, from, w.Name, "chat", text)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET delivered_at = $2, command_id = $3 WHERE id = $1`, msgID, s.now(), cmdID); err != nil {
		return "", err
	}
	if err := event(ctx, tx, sess, from, "say", "info", "Messaged "+w.Name, map[string]string{"worker": w.Name}); err != nil {
		return "", err
	}
	return "sent to " + w.Name, notify(ctx, tx, sess.ID)
}

func (s *Service) stop(ctx context.Context, tx pgx.Tx, sess Session, actor, name string) (string, error) {
	return s.stopTree(ctx, tx, sess, actor, name, false)
}

// stopTree interrupts a worker's turn and, with tree, the turns of its working descendants. A
// parent is often stopped to redirect it, so by default its sub-workers carry on.
func (s *Service) stopTree(ctx context.Context, tx pgx.Tx, sess Session, actor, name string, tree bool) (string, error) {
	w, err := worker(ctx, tx, sess.ID, name)
	if err != nil {
		return "", err
	}
	if w.AgentID == "" || w.Status == "archived" {
		return "", conflict("%s is not running", w.Name)
	}
	if _, err := enqueue(ctx, tx, sess.Host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: w.AgentID}, commandTTL, s.now()); err != nil {
		return "", err
	}
	stopped := []string{w.Name}
	if tree {
		nodes, err := subtree(ctx, tx, sess.ID, w.Name)
		if err != nil {
			return "", err
		}
		for _, n := range nodes {
			if n.AgentID == "" || (n.Status != "running" && n.Status != "starting") {
				continue
			}
			if _, err := enqueue(ctx, tx, sess.Host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: n.AgentID}, commandTTL, s.now()); err != nil {
				return "", err
			}
			stopped = append(stopped, n.Name)
		}
	}
	text := "Stopped " + w.Name + "'s turn"
	if len(stopped) > 1 {
		text = "Stopped the turns of " + strings.Join(stopped, ", ")
	}
	if err := event(ctx, tx, sess, actor, "stop", "info", text, map[string]any{"worker": w.Name, "workers": stopped}); err != nil {
		return "", err
	}
	return "stopped " + strings.Join(stopped, ", "), notify(ctx, tx, sess.ID)
}

// archiveWorkers archives one worker, or with name "" every one not yet archived. Their files stay.
func (s *Service) archiveWorkers(ctx context.Context, tx pgx.Tx, sess Session, name, actor string) ([]string, error) {
	return s.archiveWorkersOpts(ctx, tx, sess, name, actor, false)
}

func (s *Service) archiveWorkersOpts(ctx context.Context, tx pgx.Tx, sess Session, name, actor string, stopFirst bool) ([]string, error) {
	return s.archiveTree(ctx, tx, sess, name, name != "", actor, stopFirst)
}

// archiveTree archives root's subtree, deepest first, and root itself with includeRoot (root "":
// every worker). A descendant still on a turn is cancelled first. News addressed to an archived
// node that must not be lost (a result, question or blocker) goes to its nearest live ancestor.
func (s *Service) archiveTree(ctx context.Context, tx pgx.Tx, sess Session, root string, includeRoot bool, actor string, stopFirst bool) ([]string, error) {
	type wa struct {
		name, agent string
		cancel      bool
	}
	if includeRoot {
		w, err := worker(ctx, tx, sess.ID, root)
		if err != nil {
			return nil, err
		}
		root = w.Name
	}
	nodes, err := subtree(ctx, tx, sess.ID, root)
	if err != nil {
		return nil, err
	}
	var list []wa
	for _, n := range nodes {
		if n.Status != "archived" {
			list = append(list, wa{name: n.Name, agent: n.AgentID, cancel: stopFirst || (root != "" && (n.Status == "running" || n.Status == "starting"))})
		}
	}
	if includeRoot {
		w, err := worker(ctx, tx, sess.ID, root)
		if err != nil {
			return nil, err
		}
		if w.Status != "archived" {
			list = append(list, wa{name: w.Name, agent: w.AgentID, cancel: stopFirst})
		}
	}
	if len(list) == 0 {
		return nil, nil
	}
	var names []string
	for _, x := range list {
		if x.agent != "" {
			if x.cancel {
				if _, err := enqueue(ctx, tx, sess.Host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: x.agent}, commandTTL, s.now()); err != nil {
					return nil, err
				}
			}
			if _, err := enqueue(ctx, tx, sess.Host, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: x.agent}, commandTTL, s.now()); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET status = 'archived', archived_at = $3 WHERE session_id = $1 AND name = $2`, sess.ID, x.name, s.now()); err != nil {
			return nil, err
		}
		// its result, question or blocker still reaches the manager
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $3 WHERE session_id = $1 AND worker = $2 AND delivered_at IS NULL
			AND kind <> ALL($4)`, sess.ID, x.name, s.now(), keptKinds); err != nil {
			return nil, err
		}
		// news for it now (a child's result it will not read) goes up the tree, or is dropped as above
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $3 WHERE session_id = $1 AND recipient = $2 AND delivered_at IS NULL
			AND kind <> ALL($4)`, sess.ID, x.name, s.now(), keptKinds); err != nil {
			return nil, err
		}
		names = append(names, x.name)
	}
	for _, n := range names {
		if _, err := s.readdressWakeups(ctx, tx, sess, n); err != nil {
			return nil, err
		}
	}
	if len(names) > 0 {
		if err := event(ctx, tx, sess, actor, "archive", "info", "Archived "+strings.Join(names, ", "), map[string]any{"workers": names}); err != nil {
			return nil, err
		}
	}
	return names, notify(ctx, tx, sess.ID)
}

// Directive is a standing rule every agent of the session inherits.
type Directive struct {
	Seq  int    `json:"seq"`
	Text string `json:"text"`
	By   string `json:"addedBy"`
}

func activeDirectives(ctx context.Context, tx pgx.Tx, session string) ([]Directive, error) {
	rows, err := tx.Query(ctx, `SELECT seq, text, added_by FROM grimm_directives WHERE session_id = $1 AND removed_at IS NULL ORDER BY seq`, session)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Directive, error) {
		var d Directive
		return d, r.Scan(&d.Seq, &d.Text, &d.By)
	})
}

func maxDirective(ctx context.Context, tx pgx.Tx, session string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT coalesce(max(seq), 0) FROM grimm_directives WHERE session_id = $1`, session).Scan(&n)
	return n, err
}

// pendingDirectives are the standing directives added after w was hired that it has not had.
func pendingDirectives(ctx context.Context, tx pgx.Tx, session string, w Worker) ([]Directive, error) {
	rows, err := tx.Query(ctx, `SELECT d.seq, d.text, d.added_by FROM grimm_directives d WHERE d.session_id = $1 AND d.removed_at IS NULL
		AND d.seq > $3 AND NOT EXISTS (SELECT 1 FROM grimm_directive_deliveries x WHERE x.session_id = d.session_id AND x.worker = $2 AND x.seq = d.seq)
		ORDER BY d.seq`, session, w.Name, w.DirectiveSeq)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Directive, error) {
		var d Directive
		return d, r.Scan(&d.Seq, &d.Text, &d.By)
	})
}

// addDirective records a standing rule and pushes it at once to every worker on a turn; an idle
// one gets it with its next message. It returns who it was pushed to.
func (s *Service) addDirective(ctx context.Context, tx pgx.Tx, sess Session, by, text string) (int, []string, error) {
	text, err := cleanText("the directive", text)
	if err != nil {
		return 0, nil, err
	}
	if len(text) > 2000 {
		return 0, nil, badRequest("a directive is at most 2000 bytes")
	}
	seq, err := maxDirective(ctx, tx, sess.ID)
	if err != nil {
		return 0, nil, err
	}
	seq++
	if _, err := tx.Exec(ctx, `INSERT INTO grimm_directives (session_id, account_id, seq, text, added_by) VALUES ($1, $2, $3, $4, $5)`,
		sess.ID, sess.Account, seq, text, by); err != nil {
		return 0, nil, err
	}
	if _, err := busRow(ctx, tx, sess, by, "all", "directive", text); err != nil {
		return 0, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT name FROM grimm_workers WHERE session_id = $1 AND status = 'running' AND agent_id <> '' ORDER BY name`, sess.ID)
	if err != nil {
		return 0, nil, err
	}
	busy, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, nil, err
	}
	var pushed []string
	for _, n := range busy {
		w, err := worker(ctx, tx, sess.ID, n)
		if err != nil {
			return 0, nil, err
		}
		pending, err := pendingDirectives(ctx, tx, sess.ID, w)
		if err != nil {
			return 0, nil, err
		}
		var b strings.Builder
		for _, d := range pending {
			fmt.Fprintf(&b, "[Grimm directive #%d, now standing for every agent] %s\n", d.Seq, d.Text)
		}
		if b.Len() == 0 {
			continue
		}
		if _, err := enqueue(ctx, tx, sess.Host, hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: w.AgentID, Text: b.String(), Behavior: hostclient.Steer}, commandTTL, s.now()); err != nil {
			return 0, nil, err
		}
		for _, d := range pending {
			if _, err := tx.Exec(ctx, `INSERT INTO grimm_directive_deliveries (session_id, account_id, worker, seq) VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING`, sess.ID, sess.Account, w.Name, d.Seq); err != nil {
				return 0, nil, err
			}
		}
		pushed = append(pushed, w.Name)
	}
	if err := event(ctx, tx, sess, by, "directive_add", "info", fmt.Sprintf("Added directive #%d: %s", seq, cut(text, 200)), map[string]any{"seq": seq, "pushedTo": pushed}); err != nil {
		return 0, nil, err
	}
	return seq, pushed, notify(ctx, tx, sess.ID)
}

func (s *Service) removeDirective(ctx context.Context, tx pgx.Tx, sess Session, by string, seq int) (string, error) {
	var addedBy string
	err := tx.QueryRow(ctx, `SELECT added_by FROM grimm_directives WHERE session_id = $1 AND seq = $2 AND removed_at IS NULL`, sess.ID, seq).Scan(&addedBy)
	if err == nil && addedBy == seedAuthor && by != "human" {
		return "", refuse(403, "directive #%d is the session's seed rule: only the human can remove it, from the page", seq)
	}
	var text string
	err = tx.QueryRow(ctx, `UPDATE grimm_directives SET removed_at = $3 WHERE session_id = $1 AND seq = $2 AND removed_at IS NULL RETURNING text`,
		sess.ID, seq, s.now()).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse(404, "no standing directive #%d", seq)
	}
	if err != nil {
		return "", err
	}
	if err := event(ctx, tx, sess, by, "directive_remove", "info", fmt.Sprintf("Removed directive #%d: %s", seq, cut(text, 200)), map[string]int{"seq": seq}); err != nil {
		return "", err
	}
	return text, notify(ctx, tx, sess.ID)
}

// post puts a message on the bus from sender. One to a worker goes straight into its session; one
// to grimm wakes the manager.
// A post to grimm wakes the manager with its summary and artifacts in place of a long body; one
// too long to go whole without a summary is refused (busPostData), never cut.
func (s *Service) post(ctx context.Context, tx pgx.Tx, sess Session, sender, to, kind, body, summary string, artifacts []string, replyTo int64) (string, error) {
	body, err := cleanText("the message", body)
	if err != nil {
		return "", err
	}
	to = strings.ToLower(strings.TrimSpace(to))
	if replyTo < 0 {
		return "", badRequest("--reply needs a bus message id, such as 12")
	}
	if replyTo > 0 {
		var parentSender, parentRecipient string
		err := tx.QueryRow(ctx, `SELECT sender, recipient FROM grimm_messages
			WHERE session_id = $1 AND channel = 'bus' AND id = $2`, sess.ID, replyTo).Scan(&parentSender, &parentRecipient)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", refuse(404, "no bus message #%d in this session", replyTo)
		}
		if err != nil {
			return "", err
		}
		if to == "" {
			if parentSender != "" && parentSender != sender {
				to = strings.ToLower(parentSender)
			} else if parentRecipient != "" {
				to = strings.ToLower(parentRecipient)
			}
		}
	}
	if to == "" || to == "manager" {
		to = ManagerName
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "chat"
	}
	switch kind {
	case "chat", "handoff", "result", "question", "blocker":
	default:
		return "", badRequest("--kind is chat, handoff, question, blocker or result")
	}
	if kind == "handoff" && (to == ManagerName || to == "all") {
		return "", badRequest("--kind handoff needs --to <worker>, not %s", to)
	}
	d, err := busPostData(to, kind, summary, artifacts, body)
	if err != nil {
		return "", err
	}
	seq, err := s.postRow(ctx, tx, sess, sender, to, kind, body, d, replyTo)
	if err != nil {
		return "", err
	}
	if sender != ManagerName {
		if err := s.senderAlive(ctx, tx, sess, sender, kind, seq); err != nil {
			return "", err
		}
	}
	out := fmt.Sprintf("posted #%d to %s", seq, to)
	switch to {
	case "all":
		if sender != ManagerName && urgentKind(kind) {
			if err := s.wakeKind(ctx, tx, sess, sender, kind, sender+" → all ("+kind+")",
				wakeDetailTo(seq, sender, "all", kind, body, d, replyTo)); err != nil {
				return "", err
			}
		}
	case ManagerName:
		if kind == "result" {
			if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET result_posted = true WHERE session_id = $1 AND name = $2`, sess.ID, sender); err != nil {
				return "", err
			}
			if err := s.dropWaitingLine(ctx, tx, sess, sender); err != nil {
				return "", err
			}
		}
		if err := s.wakeKind(ctx, tx, sess, sender, kind, sender+" → grimm ("+kind+")",
			wakeDetail(seq, sender, kind, body, d, replyTo)); err != nil {
			return "", err
		}
	default:
		w, err := worker(ctx, tx, sess.ID, to)
		if err != nil {
			return "", err
		}
		if w.Name == sender {
			return "", badRequest("that is you")
		}
		// a sub-worker's result, question or blocker to an ancestor is news for it, batched like the manager's
		if sender != ManagerName && slices.Contains(keptKinds, kind) {
			up, err := isDescendant(ctx, tx, sess.ID, w.Name, sender)
			if err != nil {
				return "", err
			}
			if up {
				return s.postUp(ctx, tx, sess, sender, w, kind, body, d, seq, replyTo)
			}
		}
		body = withData(body, d)
		replyKind := "handoff"
		if sender == ManagerName {
			replyKind = "chat"
		}
		replyHdr := ""
		if replyTo > 0 {
			replyHdr = fmt.Sprintf(" (reply to #%d)", replyTo)
		}
		text := fmt.Sprintf("[Grimm bus #%d%s: %s from %s]\n\n%s\n\n(Reply with `%s post --to %s --reply %d --kind %s - <<'EOF'`.)", seq, replyHdr, kind, sender, body, busCmd, sender, seq, replyKind)
		cmdID, err := s.tell(ctx, tx, sess, w, text)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE grimm_messages SET delivered_at = $2, command_id = $3 WHERE id = $1`, seq, s.now(), cmdID); err != nil {
			return "", err
		}
		out += " (delivered into its session)"
	}
	return out, notify(ctx, tx, sess.ID)
}

// wake queues news about worker for whoever it reports to: its nearest live ancestor, or the
// manager. flushUpdates batches it into one message once that agent is idle.
func (s *Service) wake(ctx context.Context, tx pgx.Tx, sess Session, worker, summary, detail string) error {
	to, err := nearestLiveAncestor(ctx, tx, sess.ID, worker)
	if err != nil {
		return err
	}
	return s.wakeTo(ctx, tx, sess, to, worker, "", summary, detail)
}

// wakeKind is news for the manager from a bus post of kind; a result, question or blocker is never dropped.
func (s *Service) wakeKind(ctx context.Context, tx pgx.Tx, sess Session, worker, kind, summary, detail string) error {
	return s.wakeTo(ctx, tx, sess, "", worker, kind, summary, detail)
}

// wakeTo queues news for recipient ("" is the manager, else a parent worker).
func (s *Service) wakeTo(ctx context.Context, tx pgx.Tx, sess Session, recipient, worker, kind, summary, detail string) error {
	_, err := tx.Exec(ctx, `INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, kind, recipient)
		VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8)`,
		sess.ID, sess.Account, worker, summary, detail, s.now(), kind, recipient)
	return err
}

// postUp queues a sub-worker's result, question or blocker for its ancestor w: it wakes w with its
// other sub-workers' news once w is idle (immediately for question/blocker). A result means the
// sender's turn end is not news again; a question or blocker also folds a line into the manager's
// next update.
func (s *Service) postUp(ctx context.Context, tx pgx.Tx, sess Session, sender string, w Worker, kind, body string, d busData, seq, replyTo int64) (string, error) {
	if kind == "result" {
		if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET result_posted = true WHERE session_id = $1 AND name = $2`, sess.ID, sender); err != nil {
			return "", err
		}
		if err := s.dropWaitingLine(ctx, tx, sess, sender); err != nil {
			return "", err
		}
	}
	detail := wakeDetail(seq, sender, kind, body, d, replyTo)
	if err := s.wakeTo(ctx, tx, sess, w.Name, sender, kind, sender+" → "+w.Name+" ("+kind+")", detail); err != nil {
		return "", err
	}
	if urgentKind(kind) {
		line := d.Summary
		if line == "" {
			line = cut(oneLine(body), 200)
		}
		summary := sender + " asked " + w.Name
		folded := fmt.Sprintf("Sub-worker %s asked its parent %s (bus #%d): %s", sender, w.Name, seq, line)
		if kind == "blocker" {
			summary = sender + " blocked (" + w.Name + ")"
			folded = fmt.Sprintf("Sub-worker %s flagged a blocker to its parent %s (bus #%d): %s", sender, w.Name, seq, line)
		}
		if err := s.foldUpdate(ctx, tx, sess, fmt.Sprintf("ask:%d", seq), summary, folded); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("posted #%d to %s (it wakes %s with its next update)", seq, w.Name, w.Name), notify(ctx, tx, sess.ID)
}

// senderAlive records that a worker that posted on the bus is alive. One the supervisor marked
// gone (its agent was missing from the host) is un-archived; one the manager archived stays
// archived and is flagged.
func (s *Service) senderAlive(ctx context.Context, tx pgx.Tx, sess Session, sender, kind string, seq int64) error {
	var status string
	var gone bool
	err := tx.QueryRow(ctx, `UPDATE grimm_workers SET seen_at = $3 WHERE session_id = $1 AND name = $2
		RETURNING status, gone_at IS NOT NULL OR archive_reason = 'gone'`, sess.ID, sender, s.now()).Scan(&status, &gone)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || status != "archived" {
		return err
	}
	data := map[string]any{"worker": sender, "bus": seq, "kind": kind}
	if gone {
		if _, err := tx.Exec(ctx, `UPDATE grimm_workers SET status = 'running', archived_at = NULL, gone_at = NULL, archive_reason = '', resume_attempts = 0, finished_at = NULL, seen_running = false
			WHERE session_id = $1 AND name = $2`, sess.ID, sender); err != nil {
			return err
		}
		return event(ctx, tx, sess, "intelligence", "worker_unarchived", "warn",
			fmt.Sprintf("%s posted bus #%d (%s) after it was marked gone; un-archived", sender, seq, kind), data)
	}
	return event(ctx, tx, sess, "intelligence", "archived_worker_posted", "warn",
		fmt.Sprintf("%s posted bus #%d (%s) after it was archived", sender, seq, kind), data)
}

// wakeForRun queues an actionable manager wakeup for a linked workflow run and drops any stale
// pending folded summary for the same run so the manager does not see contradictory status lines.
func (s *Service) wakeForRun(ctx context.Context, tx pgx.Tx, sess Session, runID, summary, detail string) error {
	foldKey := ""
	if runID != "" {
		foldKey = "run:" + runID
		if _, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET dropped = true, delivered_at = $3
			WHERE session_id = $1 AND fold_key = $2 AND delivered_at IS NULL AND NOT wakes_manager`,
			sess.ID, foldKey, s.now()); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, fold_key)
		VALUES ($1, $2, '', $3, $4, $5, true, $6)`,
		sess.ID, sess.Account, summary, detail, s.now(), foldKey)
	return err
}

// foldUpdate records a non-actionable one-line status update that does not wake the manager on its
// own, replacing any earlier undelivered folded line for the same foldKey so it is included in the
// next real "[Grimm update]" message.
func (s *Service) foldUpdate(ctx context.Context, tx pgx.Tx, sess Session, foldKey, summary, detail string) error {
	now := s.now()
	if foldKey != "" {
		tag, err := tx.Exec(ctx, `UPDATE grimm_wakeups SET summary = $3, detail = $4, created_at = $5
			WHERE session_id = $1 AND fold_key = $2 AND delivered_at IS NULL AND NOT wakes_manager`,
			sess.ID, foldKey, summary, detail, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, created_at, wakes_manager, fold_key)
		VALUES ($1, $2, '', $3, $4, $5, false, $6)`,
		sess.ID, sess.Account, summary, detail, now, foldKey)
	return err
}
