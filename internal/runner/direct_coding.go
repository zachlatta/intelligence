package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
)

// Roles for direct (orchestrator-free) V2 coding workflow turns.
const (
	DirectRoleBuilder  = "builder"
	DirectRoleReviewer = "reviewer"
)

// Bounds for direct coding workflow runner operations.
const (
	maxDirectCheckFeedback = 8 << 10  // truncated failing check output sent back to Builder
	maxDirectTurnReply     = 32 << 10 // bounded final assistant reply returned to server
	defaultDirectTurnPoll  = 500 * time.Millisecond
	defaultDirectTurnWait  = 45 * time.Minute
)

// EnvDirectChecksJSON carries optional JSON-encoded []GateCheck to `intelligence runner direct-check`.
const EnvDirectChecksJSON = "INTELLIGENCE_DIRECT_CHECKS"

// DirectCheckResultName is the filename `intelligence runner direct-check` writes in its output directory.
const DirectCheckResultName = "direct-check.json"

// DirectTurnSpec describes one builder or reviewer turn driven directly in Go inside a V2 container.
type DirectTurnSpec struct {
	RunID          string        `json:"runId"`
	CommandID      string        `json:"commandId,omitempty"`
	Role           string        `json:"role"` // builder or reviewer
	Prompt         string        `json:"prompt"`
	ReuseAgentID   string        `json:"reuseAgentId,omitempty"`   // builder retries reuse the same Builder agent
	ExcludeAgentID string        `json:"excludeAgentId,omitempty"` // reviewer must never reuse the Builder agent
	Title          string        `json:"title,omitempty"`
	Provider       string        `json:"provider,omitempty"`
	Model          string        `json:"model,omitempty"`
	Thinking       string        `json:"thinking,omitempty"`
	ServiceTier    string        `json:"serviceTier,omitempty"`
	Timeout        time.Duration `json:"timeout,omitempty"`
}

// DirectTurnResult captures the finished turn's agent identity, final assistant message, and
// checkout git state read directly from the container (never trusted from agent text).
type DirectTurnResult struct {
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Reply   string `json:"reply,omitempty"`
	Head    string `json:"head,omitempty"`
	Base    string `json:"base,omitempty"`
	Dirty   bool   `json:"dirty,omitempty"`
	Ahead   int    `json:"ahead,omitempty"`
}

// DirectReviewVerdict is the structured outcome parsed from a fresh combined reviewer's reply.
type DirectReviewVerdict struct {
	Pass      bool     `json:"pass"`
	Summary   string   `json:"summary,omitempty"`
	Blockers  []string `json:"blockers,omitempty"`
	Followups []string `json:"followups,omitempty"`
}

// DirectCheckSpec runs deterministic verification checks at a single commit in a clean scratch worktree.
type DirectCheckSpec struct {
	RunID     string      `json:"runId"`
	CommandID string      `json:"commandId,omitempty"`
	Sha       string      `json:"sha"`
	Checks    []GateCheck `json:"checks,omitempty"`
}

// DirectCheckResult is the outcome of deterministic checks on a commit.
type DirectCheckResult struct {
	Head        string        `json:"head"`
	Passed      bool          `json:"passed"`
	FailedCheck string        `json:"failedCheck,omitempty"`
	Feedback    string        `json:"feedback,omitempty"`
	Checks      []GateOutcome `json:"checks"`
}

// MergePushSpec pushes an approved, verified commit to the container's local Git proxy merge queue.
type MergePushSpec struct {
	RunID  string `json:"runId"`
	Sha    string `json:"sha"`
	Target string `json:"target"`
}

// MergePushResult reports the outcome of pushing HEAD to refs/heads/merge/<target>/<runID>.
type MergePushResult struct {
	Sha              string `json:"sha"`
	Ref              string `json:"ref"`
	Pushed           bool   `json:"pushed"`
	Output           string `json:"output,omitempty"`
	NeedsLandService bool   `json:"needsLandService,omitempty"`
}

// DirectMergeRef builds the Git-proxy merge-queue ref (refs/heads/merge/<target>/<runID>) after
// validating target and runID.
func DirectMergeRef(target, runID string) (string, error) {
	if !ValidBranch(target) {
		return "", fmt.Errorf("invalid merge target %q", target)
	}
	if !runIDRE.MatchString(runID) {
		return "", fmt.Errorf("invalid run id %q", runID)
	}
	return "refs/heads/merge/" + target + "/" + runID, nil
}

// ParseDirectReview parses a fresh combined reviewer's structured verdict (line format or JSON).
// It fails closed: missing/unknown verdicts or a PASS accompanied by blockers evaluate to FAIL.
func ParseDirectReview(reply string) DirectReviewVerdict {
	if v, ok := parseDirectReviewJSON(reply); ok {
		return finalizeDirectReview(v)
	}
	var out DirectReviewVerdict
	verdict := ""
	section := ""
	for raw := range strings.SplitSeq(reply, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "VERDICT:"):
			verdict = strings.ToUpper(strings.TrimSpace(line[len("VERDICT:"):]))
			section = ""
		case strings.HasPrefix(upper, "SUMMARY:"):
			out.Summary = strings.TrimSpace(line[len("SUMMARY:"):])
			section = ""
		case strings.HasPrefix(upper, "BLOCKERS:"):
			rest := strings.TrimSpace(line[len("BLOCKERS:"):])
			section = "blockers"
			if rest != "" && !isEmptyBullet(rest) {
				out.Blockers = append(out.Blockers, trimBullet(rest))
			}
		case strings.HasPrefix(upper, "FOLLOWUPS:"), strings.HasPrefix(upper, "FOLLOW-UPS:"):
			idx := strings.Index(line, ":")
			rest := strings.TrimSpace(line[idx+1:])
			section = "followups"
			if rest != "" && !isEmptyBullet(rest) {
				out.Followups = append(out.Followups, trimBullet(rest))
			}
		case section == "blockers":
			if item := trimBullet(line); item != "" && !isEmptyBullet(item) {
				out.Blockers = append(out.Blockers, item)
			}
		case section == "followups":
			if item := trimBullet(line); item != "" && !isEmptyBullet(item) {
				out.Followups = append(out.Followups, item)
			}
		}
	}
	switch {
	case strings.HasPrefix(verdict, "PASS"):
		out.Pass = true
	case strings.HasPrefix(verdict, "FAIL"):
		out.Pass = false
	default:
		out.Pass = false
		if len(out.Blockers) == 0 {
			out.Blockers = []string{"reviewer did not emit an explicit VERDICT: PASS or VERDICT: FAIL"}
		}
	}
	return finalizeDirectReview(out)
}

func parseDirectReviewJSON(reply string) (DirectReviewVerdict, bool) {
	trimmed := strings.TrimSpace(reply)
	var candidate string
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		candidate = trimmed
	} else if start := strings.Index(trimmed, "```json"); start >= 0 {
		rest := trimmed[start+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			candidate = strings.TrimSpace(rest[:end])
		}
	}
	if candidate == "" {
		return DirectReviewVerdict{}, false
	}
	var raw struct {
		Verdict   string   `json:"verdict"`
		Summary   string   `json:"summary"`
		Blockers  []string `json:"blockers"`
		Followups []string `json:"followups"`
	}
	if err := json.Unmarshal([]byte(candidate), &raw); err != nil || strings.TrimSpace(raw.Verdict) == "" {
		return DirectReviewVerdict{}, false
	}
	v := DirectReviewVerdict{
		Pass:    strings.EqualFold(strings.TrimSpace(raw.Verdict), "pass"),
		Summary: strings.TrimSpace(raw.Summary),
	}
	for _, b := range raw.Blockers {
		if b = strings.TrimSpace(b); b != "" && !isEmptyBullet(b) {
			v.Blockers = append(v.Blockers, b)
		}
	}
	for _, f := range raw.Followups {
		if f = strings.TrimSpace(f); f != "" && !isEmptyBullet(f) {
			v.Followups = append(v.Followups, f)
		}
	}
	if !strings.EqualFold(strings.TrimSpace(raw.Verdict), "pass") && !strings.EqualFold(strings.TrimSpace(raw.Verdict), "fail") {
		v.Pass = false
		if len(v.Blockers) == 0 {
			v.Blockers = []string{"reviewer returned unrecognized verdict " + strconv.Quote(raw.Verdict)}
		}
	}
	return v, true
}

func finalizeDirectReview(v DirectReviewVerdict) DirectReviewVerdict {
	// Fail closed: any blocker overrides PASS.
	if len(v.Blockers) > 0 {
		v.Pass = false
	}
	if !v.Pass && len(v.Blockers) == 0 {
		if v.Summary != "" {
			v.Blockers = []string{v.Summary}
		} else {
			v.Blockers = []string{"reviewer returned FAIL without listing specific blockers"}
		}
	}
	return v
}

func trimBullet(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"- ", "* ", "• "} {
		if cut, ok := strings.CutPrefix(s, p); ok {
			return strings.TrimSpace(cut)
		}
	}
	return s
}

func isEmptyBullet(s string) bool {
	s = strings.ToLower(strings.Trim(trimBullet(s), " .()[]"))
	return s == "" || s == "none" || s == "n/a" || s == "nil"
}

var makeTargetRE = regexp.MustCompile(`(?m)^([A-Za-z0-9_.-]+):`)

// DefaultDirectChecks detects the standard deterministic checks available in repoDir in canonical
// order: preflight, lint-go, test-unit, and test-affected.
func DefaultDirectChecks(repoDir string) []GateCheck {
	var checks []GateCheck
	if st, err := os.Stat(filepath.Join(repoDir, "scripts", "preflight")); err == nil && !st.IsDir() {
		checks = append(checks, GateCheck{
			Name:     "preflight",
			Run:      "scripts/preflight -fetch=false",
			Required: true,
			Timeout:  15 * time.Minute,
		})
	}
	targets := map[string]bool{}
	if b, err := os.ReadFile(filepath.Join(repoDir, "Makefile")); err == nil {
		for _, m := range makeTargetRE.FindAllStringSubmatch(string(b), -1) {
			targets[m[1]] = true
		}
	}
	for _, spec := range []struct {
		name    string
		run     string
		heavy   bool
		timeout time.Duration
	}{
		{"lint-go", "make lint-go", false, 15 * time.Minute},
		{"test-unit", "make test-unit", false, 15 * time.Minute},
		{"test-affected", "make test-affected", true, 30 * time.Minute},
	} {
		if targets[spec.name] {
			checks = append(checks, GateCheck{
				Name:     spec.name,
				Run:      spec.run,
				Required: true,
				Heavy:    spec.heavy,
				Timeout:  spec.timeout,
			})
		}
	}
	return checks
}

// RunDirectChecks checks out sha into an isolated scratch worktree and runs checks (or
// DefaultDirectChecks when checks is empty), stopping on the first required failure and returning
// bounded, token-redacted feedback suitable for feeding back to the Builder agent.
func RunDirectChecks(ctx context.Context, env []string, repo, sha, scratch string, checks []GateCheck) (DirectCheckResult, error) {
	res := DirectCheckResult{Head: sha}
	if !shaRE.MatchString(sha) {
		return res, fmt.Errorf("%q is not a commit's id", sha)
	}
	wt, cleanup, err := addScratchWorktree(ctx, env, repo, scratch, sha)
	if err != nil {
		return res, err
	}
	defer cleanup()

	if len(checks) == 0 {
		checks = DefaultDirectChecks(wt)
	}
	res.Checks = make([]GateOutcome, 0, len(checks))
	failed := false
	for _, c := range checks {
		if c.Timeout <= 0 {
			c.Timeout = DefaultGateTimeout
		}
		o := GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy, Result: GateSkipped}
		if !failed {
			o = runCheck(ctx, withEnv(env, "INTELLIGENCE_GATE_CHECK="+c.Name, "INTELLIGENCE_GATE_SHA="+sha), wt, c)
			if c.Required && o.Result != GatePass {
				failed = true
				res.FailedCheck = c.Name
				res.Feedback = formatDirectCheckFeedback(o)
			}
		}
		res.Checks = append(res.Checks, o)
	}
	res.Passed = !failed
	return res, nil
}

func formatDirectCheckFeedback(o GateOutcome) string {
	cmdStr := cleanOutput(o.Run)
	if len(cmdStr) > 200 {
		cmdStr = cmdStr[:200] + "…"
	}
	out := cleanOutput(o.Output)
	if len(out) > maxDirectCheckFeedback {
		out = "…" + out[len(out)-maxDirectCheckFeedback:]
	}
	return fmt.Sprintf("Check %q (%s) %s (exit %d):\n%s", o.Name, cmdStr, o.Result, o.ExitCode, strings.TrimSpace(out))
}

func mainDirectCheck(ctx context.Context, c *Config, sha, outDir string, checks []GateCheck) (DirectCheckResult, error) {
	_, name, err := CloneURL(c.Repo)
	if err != nil {
		return DirectCheckResult{}, err
	}
	repo := filepath.Join(c.Work, name)
	scratch := filepath.Join(c.Work, ".direct-check-scratch")
	res, err := RunDirectChecks(ctx, c.gitEnv(), repo, sha, scratch, checks)
	if err != nil {
		return DirectCheckResult{}, err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return DirectCheckResult{}, err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return DirectCheckResult{}, err
	}
	if err := writeFileAtomic(filepath.Join(outDir, DirectCheckResultName), b, 0o600); err != nil {
		return DirectCheckResult{}, err
	}
	return res, nil
}

// ReadDirectCheckResult reads a DirectCheckResult written by `intelligence runner direct-check`.
func ReadDirectCheckResult(dir string) (DirectCheckResult, error) {
	var r DirectCheckResult
	b, err := readGuestResult(dir, DirectCheckResultName, maxAttemptResultBytes)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil || !shaRE.MatchString(r.Head) {
		return r, errors.New("not a direct-check result")
	}
	return r, nil
}

func directChecksFromEnv(getenv func(string) string) ([]GateCheck, error) {
	raw := strings.TrimSpace(getenv(EnvDirectChecksJSON))
	if raw == "" {
		return nil, nil
	}
	var checks []GateCheck
	if err := json.Unmarshal([]byte(raw), &checks); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", EnvDirectChecksJSON, err)
	}
	return checks, nil
}

// DirectCheck runs deterministic checks inside runID's container on commit spec.Sha using tracked
// attempt execution so host restarts rejoin cleanly.
func (m *Manager) DirectCheck(ctx context.Context, spec DirectCheckSpec) (DirectCheckResult, error) {
	if !ValidCommandID(spec.CommandID) {
		return DirectCheckResult{}, fmt.Errorf("%q is not a valid command id", spec.CommandID)
	}
	r := m.get(spec.RunID)
	if r == nil {
		return DirectCheckResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		return DirectCheckResult{}, ErrNoCheckout
	}
	if !shaRE.MatchString(spec.Sha) {
		return DirectCheckResult{}, fmt.Errorf("%q is not a commit's id", spec.Sha)
	}
	var vars []string
	if len(spec.Checks) > 0 {
		b, err := json.Marshal(spec.Checks)
		if err != nil {
			return DirectCheckResult{}, err
		}
		vars = append(vars, EnvDirectChecksJSON+"="+string(b))
	}
	argv := []string{"intelligence", "runner", "direct-check", "--sha", spec.Sha, "--out", attemptContainerDir(attemptKindDirectCheck, spec.CommandID)}
	res, out, cleanup, err := m.runTrackedAttempt(ctx, r, attemptKindDirectCheck, spec.CommandID, spec.Sha, vars, argv)
	if err != nil {
		return DirectCheckResult{}, err
	}
	defer cleanup()
	if res.ExitCode != 0 {
		return DirectCheckResult{}, fmt.Errorf("direct checks failed to run (exit %d): %s", res.ExitCode, lastLines(Redact(res.Output), 20))
	}
	got, err := ReadDirectCheckResult(out)
	if err != nil {
		return DirectCheckResult{}, err
	}
	if got.Head != spec.Sha {
		return DirectCheckResult{}, fmt.Errorf("direct checks ran at %s, want %s", short(got.Head), short(spec.Sha))
	}
	return got, nil
}

// DirectTurn spawns or resumes a Builder or fresh Reviewer agent inside runID's container, waits
// in Go until the turn finishes, and returns the agent's final reply along with authoritative git
// state read from the container checkout.
func (m *Manager) DirectTurn(ctx context.Context, spec DirectTurnSpec) (DirectTurnResult, error) {
	if spec.Role != DirectRoleBuilder && spec.Role != DirectRoleReviewer {
		return DirectTurnResult{}, fmt.Errorf("unknown direct turn role %q", spec.Role)
	}
	if spec.Role == DirectRoleReviewer && spec.ReuseAgentID != "" {
		return DirectTurnResult{}, errors.New("a reviewer turn must spawn a fresh agent, never reuse an existing one")
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return DirectTurnResult{}, errors.New("direct turn requires a non-empty prompt")
	}
	r := m.get(spec.RunID)
	if r == nil {
		return DirectTurnResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		return DirectTurnResult{}, ErrNoCheckout
	}
	_, repoName, err := CloneURL(r.st.Repo)
	if err != nil {
		return DirectTurnResult{}, err
	}
	checkoutDir := path.Join(WorkDir, repoName)
	pc, err := m.Paseo(ctx, spec.RunID)
	if err != nil {
		return DirectTurnResult{}, err
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = defaultDirectTurnWait
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var agentID string
	sawRunning := false
	beforeReplies := 0
	if spec.ReuseAgentID != "" {
		agentID = spec.ReuseAgentID
		beforeReplies = countAssistantMessages(tctx, pc, agentID)
		if err := pc.SendMessage(tctx, agentID, spec.Prompt, spec.CommandID, paseo.Steer); err != nil {
			return DirectTurnResult{}, fmt.Errorf("send message to %s %s: %w", spec.Role, agentID, err)
		}
	} else {
		if strings.TrimSpace(spec.Provider) == "" {
			return DirectTurnResult{}, errors.New("creating a direct turn agent requires a provider")
		}
		title := spec.Title
		if title == "" {
			title = spec.Role
		}
		var agentEnv map[string]string
		if strings.EqualFold(strings.TrimSpace(spec.Provider), "claude") {
			ttl := promptcache.Long
			if spec.Role == DirectRoleReviewer {
				ttl = promptcache.Short
			}
			agentEnv = map[string]string{
				promptcache.MainEnv:     ttl,
				promptcache.SubagentEnv: promptcache.Short,
			}
		}
		ag, err := pc.CreateAgent(tctx, paseo.CreateAgent{
			Cwd:            checkoutDir,
			Provider:       spec.Provider,
			Model:          spec.Model,
			Thinking:       spec.Thinking,
			ServiceTier:    spec.ServiceTier,
			Mode:           paseo.UnattendedMode(spec.Provider),
			Title:          title,
			Prompt:         spec.Prompt,
			Env:            agentEnv,
			IdempotencyKey: spec.CommandID,
			Labels: map[string]string{
				"intelligence.run":  spec.RunID,
				"intelligence.role": spec.Role,
			},
		})
		if err != nil {
			return DirectTurnResult{}, fmt.Errorf("create %s agent: %w", spec.Role, err)
		}
		agentID = ag.ID
		sawRunning = ag.Status == "running" || ag.Status == "initializing"
	}
	if spec.Role == DirectRoleReviewer && spec.ExcludeAgentID != "" && agentID == spec.ExcludeAgentID {
		return DirectTurnResult{}, fmt.Errorf("reviewer agent %s is not independent of builder %s", agentID, spec.ExcludeAgentID)
	}

	status, err := waitDirectAgentIdle(tctx, pc, agentID, sawRunning, beforeReplies, defaultDirectTurnPoll)
	if err != nil {
		return DirectTurnResult{AgentID: agentID, Status: status}, err
	}
	reply := readLastAssistantReply(tctx, pc, agentID)
	head, base, dirty, ahead := m.readDirectGitState(tctx, r, checkoutDir)
	return DirectTurnResult{
		AgentID: agentID,
		Status:  status,
		Reply:   reply,
		Head:    head,
		Base:    base,
		Dirty:   dirty,
		Ahead:   ahead,
	}, nil
}

func waitDirectAgentIdle(ctx context.Context, pc *paseo.Client, agentID string, sawRunning bool, beforeReplies int, poll time.Duration) (string, error) {
	if poll <= 0 {
		poll = defaultDirectTurnPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		status := ""
		ag, err := pc.InspectAgent(ctx, agentID)
		if err == nil && ag != nil {
			status = ag.Status
		} else if list, lerr := pc.AgentsWithArchived(ctx); lerr == nil {
			// Fallback to Agents listing if InspectAgent isn't supported on a test daemon.
			for _, a := range list {
				if a.ID == agentID {
					status = a.Status
					break
				}
			}
		}
		switch status {
		case "closed", "error":
			return status, nil
		case "running", "initializing":
			sawRunning = true
		case "idle":
			if sawRunning || countAssistantMessages(ctx, pc, agentID) > beforeReplies {
				return status, nil
			}
		}
		select {
		case <-ctx.Done():
			return "timeout", ctx.Err()
		case <-ticker.C:
		}
	}
}

func countAssistantMessages(ctx context.Context, pc *paseo.Client, agentID string) int {
	tl, err := pc.Timeline(ctx, agentID, nil)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range tl.Entries {
		var item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(entry.Item, &item) == nil && item.Type == "assistant_message" && strings.TrimSpace(item.Text) != "" {
			count++
		}
	}
	return count
}

func readLastAssistantReply(ctx context.Context, pc *paseo.Client, agentID string) string {
	tl, err := pc.Timeline(ctx, agentID, nil)
	if err != nil {
		return ""
	}
	for i := len(tl.Entries) - 1; i >= 0; i-- {
		var item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(tl.Entries[i].Item, &item) == nil && item.Type == "assistant_message" && strings.TrimSpace(item.Text) != "" {
			text := cleanOutput(item.Text)
			if len(text) > maxDirectTurnReply {
				text = text[len(text)-maxDirectTurnReply:]
			}
			return text
		}
	}
	return ""
}

func (m *Manager) readDirectGitState(ctx context.Context, r *run, checkoutDir string) (head, base string, dirty bool, ahead int) {
	execGit := func(args ...string) (string, int) {
		res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, checkoutDir, append([]string{"git"}, args...))
		if err != nil {
			return "", -1
		}
		return strings.TrimSpace(res.Output), res.ExitCode
	}
	if out, code := execGit("rev-parse", "HEAD"); code == 0 && shaRE.MatchString(out) {
		head = out
	}
	baseBranch := r.st.Base
	if baseBranch == "" {
		baseBranch = "main"
	}
	baseRef := "origin/" + baseBranch
	if out, code := execGit("merge-base", "HEAD", baseRef); code == 0 && shaRE.MatchString(out) {
		base = out
	}
	if out, code := execGit("status", "--porcelain"); code == 0 && out != "" {
		dirty = true
	}
	if out, code := execGit("rev-list", "--count", baseRef+"..HEAD"); code == 0 {
		if n, err := strconv.Atoi(out); err == nil && n >= 0 {
			ahead = n
		}
	}
	return head, base, dirty, ahead
}

// MergePush pushes exact commit spec.Sha from runID's container checkout to
// refs/heads/merge/<target>/<runID> on origin (the container's Git proxy in V2).
func (m *Manager) MergePush(ctx context.Context, spec MergePushSpec) (MergePushResult, error) {
	if !shaRE.MatchString(spec.Sha) {
		return MergePushResult{}, fmt.Errorf("invalid commit sha %q", spec.Sha)
	}
	ref, err := DirectMergeRef(spec.Target, spec.RunID)
	if err != nil {
		return MergePushResult{}, err
	}
	r := m.get(spec.RunID)
	if r == nil {
		return MergePushResult{}, ErrNoRun
	}
	if r.st.Repo == "" {
		return MergePushResult{}, ErrNoCheckout
	}
	_, repoName, err := CloneURL(r.st.Repo)
	if err != nil {
		return MergePushResult{}, err
	}
	checkoutDir := path.Join(WorkDir, repoName)
	execRes, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, checkoutDir,
		[]string{"git", "-c", "credential.interactive=never", "push", "origin", spec.Sha + ":" + ref})
	if err != nil {
		return MergePushResult{Sha: spec.Sha, Ref: ref}, err
	}
	out := cleanOutput(execRes.Output)
	if len(out) > maxDirectCheckFeedback {
		out = "…" + out[len(out)-maxDirectCheckFeedback:]
	}
	res := MergePushResult{
		Sha:    spec.Sha,
		Ref:    ref,
		Pushed: execRes.ExitCode == 0,
		Output: out,
	}
	if !res.Pushed {
		lower := strings.ToLower(out)
		if strings.Contains(lower, "intelligence workflow land") || strings.Contains(lower, "environment.yaml") || strings.Contains(lower, ".github/workflows") {
			res.NeedsLandService = true
		}
	}
	return res, nil
}
