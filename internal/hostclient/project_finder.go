package hostclient

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

// ProjectCandidateSnapshot holds metadata read from a candidate repository's fresh origin default
// branch (falling back to HEAD only if origin cannot be reached), without modifying the checkout.
type ProjectCandidateSnapshot struct {
	Directory     string
	RepoSlug      string
	Ref           string
	Refreshed     bool
	Paths         []string
	ReadmeSummary string
	RecentCommits []string
}

// knownRepoComponents maps a normalized repository slug (owner/name) to component names Zach uses
// when referring to parts of that repository.
var knownRepoComponents = map[string][]string{
	"zachlatta/intelligence": {"grimm", "plans", "hosts", "workflows"},
}

// dictationAliases normalizes common speech-to-text spellings to the canonical component token.
var dictationAliases = map[string]string{
	"grim": "grimm",
}

// InspectProjectCandidate refreshes origin's default branch tracking ref in dir (without modifying
// the working tree, index, HEAD, or local branches) and reads tree, README, and recent commit
// metadata from that remote default branch.
func InspectProjectCandidate(ctx context.Context, dir string) ProjectCandidateSnapshot {
	snap := ProjectCandidateSnapshot{Directory: dir}
	if dir == "" {
		return snap
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return snap
	}

	repoCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(repoCtx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return string(out), err
	}

	if remoteURL, err := git("remote", "get-url", "origin"); err == nil {
		snap.RepoSlug = parseRepoSlug(strings.TrimSpace(remoteURL))
	}
	if snap.RepoSlug == "" {
		snap.RepoSlug = slugFromDir(dir)
	}

	ref := "HEAD"
	displayRef := "HEAD"
	if base := refreshWorkflowBase(repoCtx, dir); base != "" {
		ref = "refs/remotes/" + base
		displayRef = base
		snap.Refreshed = true
	} else if sym, err := git("symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && strings.TrimSpace(sym) != "" {
		displayRef = strings.TrimSpace(sym)
		ref = "refs/remotes/" + displayRef
	}
	snap.Ref = displayRef

	var paths []string
	hasInternal := false
	if out, err := git("ls-tree", "--name-only", ref); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			name := strings.TrimSpace(line)
			if name == "" {
				continue
			}
			paths = append(paths, name)
			if name == "internal" {
				hasInternal = true
			}
			if len(paths) >= 60 {
				break
			}
		}
	}
	if hasInternal {
		if out, err := git("ls-tree", "--name-only", ref, "internal/"); err == nil {
			added := 0
			for line := range strings.SplitSeq(out, "\n") {
				name := strings.TrimSpace(line)
				if name == "" {
					continue
				}
				paths = append(paths, name)
				added++
				if added >= 60 {
					break
				}
			}
		}
	}
	snap.Paths = paths

	if readme, err := git("show", ref+":README.md"); err == nil {
		snap.ReadmeSummary = summarizeReadme(readme)
	}
	if logOut, err := git("log", "-n", "8", "--format=%s", ref); err == nil {
		for line := range strings.SplitSeq(logOut, "\n") {
			s := strings.TrimSpace(line)
			if s != "" {
				snap.RecentCommits = append(snap.RecentCommits, s)
			}
		}
	}
	return snap
}

// FindProject refreshes and inspects each candidate repository at its fresh origin default branch
// and returns the matched repository directory and reason when a clear, unambiguous match is found.
// It returns an empty directory when the task looks like a one-off deliverable or when no single
// candidate clearly wins.
func FindProject(ctx context.Context, task string, repoDirs []string) (string, string, []ProjectCandidateSnapshot) {
	if len(repoDirs) == 0 {
		return "", "", nil
	}
	snaps := make([]ProjectCandidateSnapshot, len(repoDirs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, dir := range repoDirs {
		wg.Add(1)
		go func(idx int, d string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			snaps[idx] = InspectProjectCandidate(ctx, d)
		}(i, dir)
	}
	wg.Wait()

	dir, reason := MatchProjectSnapshot(task, snaps)
	return dir, reason, snaps
}

// MatchProjectSnapshot scores candidate snapshots against task using fresh origin paths, README,
// and known component/dictation aliases, while respecting the deliverable work-product rule.
func MatchProjectSnapshot(task string, snaps []ProjectCandidateSnapshot) (string, string) {
	if len(snaps) == 0 || strings.TrimSpace(task) == "" {
		return "", ""
	}
	if looksLikeDeliverable(task) {
		return "", ""
	}
	rawTokens := tokenizeWords(task)
	if len(rawTokens) == 0 {
		return "", ""
	}
	tokenSet := make(map[string]bool, len(rawTokens)*2)
	for _, tok := range rawTokens {
		tokenSet[tok] = true
		if canon, ok := dictationAliases[tok]; ok {
			tokenSet[canon] = true
		}
	}
	lowerTask := strings.ToLower(task)

	bestIdx := -1
	bestScore := 0
	bestReason := ""
	tie := false

	for i, s := range snaps {
		score := 0
		var reasons []string
		slug := strings.ToLower(s.RepoSlug)

		if slug != "" && strings.Contains(lowerTask, slug) {
			score += 10
			reasons = append(reasons, "explicit repo "+s.RepoSlug)
		}

		// Known component names for this repo (e.g. Grimm/Grim, Plans, Hosts, Workflows -> zachlatta/intelligence).
		if comps, ok := knownRepoComponents[slug]; ok {
			for _, comp := range comps {
				if tokenSet[comp] {
					score += 6
					reasons = append(reasons, "known component "+comp+" of "+s.RepoSlug)
				}
			}
		}

		// Fresh origin/<default> internal/ package paths (e.g. internal/grimm, internal/plans).
		for _, p := range s.Paths {
			if pkg, ok := strings.CutPrefix(p, "internal/"); ok {
				pkgLower := strings.ToLower(pkg)
				if len(pkgLower) >= 4 && tokenSet[pkgLower] {
					score += 5
					reasons = append(reasons, s.Ref+" has "+p)
				}
			}
		}

		if score == 0 {
			continue
		}
		if score > bestScore {
			bestIdx = i
			bestScore = score
			bestReason = strings.Join(reasons, "; ")
			tie = false
		} else if score == bestScore {
			tie = true
		}
	}

	if bestIdx < 0 || tie {
		return "", ""
	}
	return snaps[bestIdx].Directory, bestReason
}

func prepareProjectFinderPrompt(ctx context.Context, prompt string) string {
	task, repos := parseProjectPrompt(prompt)
	if len(repos) == 0 {
		return prompt
	}
	prepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	matchDir, reason, snaps := FindProject(prepCtx, task, repos)

	var b strings.Builder
	b.WriteString("\n\nFresh origin snapshots (read from each repository's remote default branch, not the local checkout):\n")
	for _, s := range snaps {
		label := s.Directory
		if s.RepoSlug != "" {
			label += " (" + s.RepoSlug + ")"
		}
		fmt.Fprintf(&b, "\n- %s @ %s", label, s.Ref)
		if len(s.Paths) > 0 {
			limit := min(len(s.Paths), 25)
			fmt.Fprintf(&b, "\n  paths: %s", strings.Join(s.Paths[:limit], ", "))
		}
		if s.ReadmeSummary != "" {
			fmt.Fprintf(&b, "\n  README: %s", s.ReadmeSummary)
		}
	}
	if matchDir != "" {
		fmt.Fprintf(&b, "\n\nSuggested match from fresh origin default branch: %s (%s). Still verify work-product and visibility rules above before running intelligence workflow project.", matchDir, reason)
	}

	addition := b.String()
	if err := agenttext.Validate(addition); err != nil {
		return prompt
	}
	return prompt + addition
}

func parseProjectPrompt(prompt string) (task string, repos []string) {
	const taskHeader = "The task:\n\n"
	const repoHeader = "The repositories on this host (their main checkouts):\n\n"

	repoIdx := strings.Index(prompt, repoHeader)
	if repoIdx < 0 {
		return "", nil
	}
	if taskIdx := strings.Index(prompt, taskHeader); taskIdx >= 0 && taskIdx < repoIdx {
		task = strings.TrimSpace(prompt[taskIdx+len(taskHeader) : repoIdx])
	}
	rest := prompt[repoIdx+len(repoHeader):]
	for line := range strings.SplitSeq(rest, "\n") {
		if strings.TrimSpace(line) == "" {
			break
		}
		if dir, ok := strings.CutPrefix(line, "- "); ok {
			dir = strings.TrimSpace(dir)
			if dir != "" {
				repos = append(repos, dir)
			}
		}
	}
	return task, repos
}

func parseRepoSlug(remoteURL string) string {
	u := strings.TrimSpace(remoteURL)
	u = strings.TrimSuffix(u, ".git")
	u = strings.TrimRight(u, "/")
	if u == "" {
		return ""
	}
	// SCP-style SSH remote (host:owner/repo) -> owner/repo
	if !strings.Contains(u, "://") {
		if _, after, ok := strings.Cut(u, ":"); ok {
			parts := strings.Split(strings.Trim(after, "/"), "/")
			if len(parts) >= 2 {
				return parts[len(parts)-2] + "/" + parts[len(parts)-1]
			}
		}
	}
	parts := strings.Split(strings.Trim(u, "/"), "/")
	if len(parts) >= 2 {
		owner, name := parts[len(parts)-2], parts[len(parts)-1]
		if owner != "" && name != "" && !strings.Contains(owner, ":") {
			return owner + "/" + name
		}
	}
	return ""
}

func slugFromDir(dir string) string {
	clean := filepath.ToSlash(filepath.Clean(dir))
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}
	return ""
}

func summarizeReadme(raw string) string {
	var lines []string
	for line := range strings.SplitSeq(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		lines = append(lines, s)
		if len(lines) >= 3 {
			break
		}
	}
	out := strings.Join(lines, " ")
	if len(out) > 240 {
		n := 0
		for i := range out {
			if i > 240 {
				break
			}
			n = i
		}
		out = strings.TrimSpace(out[:n])
	}
	return out
}

func tokenizeWords(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

var deliverableWords = []string{
	"report", "reports", "deck", "slides", "presentation", "analysis", "analyzing",
	"metrics", "spreadsheet", "csv", "export", "memo", "digest", "audit", "brief",
}

var codeChangeWords = []string{
	"fix", "bug", "scroll", "scrolling", "button", "page", "layout", "css", "html",
	"ui", "mobile", "drawer", "endpoint", "api", "migration", "test", "tests",
	"refactor", "crash", "broken", "filter", "retry", "show", "add", "update",
}

func looksLikeDeliverable(task string) bool {
	tokens := tokenizeWords(task)
	hasDeliverable := false
	hasCode := false
	for _, tok := range tokens {
		if slices.Contains(deliverableWords, tok) {
			hasDeliverable = true
		}
		if slices.Contains(codeChangeWords, tok) {
			hasCode = true
		}
	}
	return hasDeliverable && !hasCode
}
