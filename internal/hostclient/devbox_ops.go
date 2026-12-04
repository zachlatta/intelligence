package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// DevboxSyncSSHArgs are devbox_sync_ssh's arguments: OpenSSH public keys to authorize for the
// devbox user (~/.ssh/authorized_keys).
type DevboxSyncSSHArgs struct {
	AuthorizedKeys []string `json:"authorizedKeys"`
}

// DevboxEnsureRepoArgs are devbox_ensure_repo's arguments: clone or fetch Repo into Directory and
// register it with the host's Paseo daemon so host_repositories reports it.
type DevboxEnsureRepoArgs struct {
	Repo      string `json:"repo"`
	Directory string `json:"directory,omitempty"`
	Branch    string `json:"branch,omitempty"`
}

// DevboxReadinessRepo names one repository that must be cloned and registered with Paseo.
type DevboxReadinessRepo struct {
	Repo      string `json:"repo"`
	Directory string `json:"directory,omitempty"`
}

// DevboxCheckReadinessArgs specifies the repositories, agent providers, and model IDs that must
// pass before the server marks a burst devbox ready; omitted providers/models default to Claude
// and Antigravity (including gemini-4-neon).
type DevboxCheckReadinessArgs struct {
	Repos             []DevboxReadinessRepo `json:"repos,omitempty"`
	RequiredProviders []string              `json:"requiredProviders,omitempty"`
	RequiredModels    map[string][]string   `json:"requiredModels,omitempty"`
}

// ReadinessCheck is the outcome of one named readiness gate check.
type ReadinessCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
}

// ReadinessReport is the structured result of devbox_check_readiness (stored in
// devbox_instances.readiness_json and displayed on /hosts#devboxes).
type ReadinessReport struct {
	OK        bool             `json:"ok"`
	CheckedAt time.Time        `json:"checkedAt" tstype:"string"`
	Checks    []ReadinessCheck `json:"checks"`
	Summary   string           `json:"summary,omitempty"`
}

// DefaultDevboxProviders and DefaultDevboxModels are the end-to-end Factory Task provider checks
// enforced by the readiness gate when DevboxCheckReadinessArgs leaves them unspecified.
var (
	DefaultDevboxProviders = []string{"claude", "antigravity"}
	DefaultDevboxModels    = map[string][]string{"antigravity": {"gemini-4-neon"}}
)

// DevboxOps enables devbox-only commands (devbox_sync_ssh, devbox_ensure_repo,
// devbox_check_readiness) on an ephemeral devbox host. Nil on non-devbox hosts.
type DevboxOps struct {
	Home        string // default os.UserHomeDir()
	HostKeyPath string // default /etc/ssh/ssh_host_ed25519_key.pub
	// AllowLocalRemotes lets tests clone/check file:// or local path remotes; false in production.
	AllowLocalRemotes bool
	// GitHubAPIBase overrides https://api.github.com in tests.
	GitHubAPIBase string
	// HTTP client for GitHub push-permission checks; default 15s timeout.
	HTTP *http.Client
	// RefreshWait is how long devbox_check_readiness waits after requesting a Paseo provider
	// catalog refresh; default 2s (tests set 0 or small value).
	RefreshWait time.Duration
	Now         func() time.Time
}

func (o *DevboxOps) homeDir() (string, error) {
	if o != nil && o.Home != "" {
		return o.Home, nil
	}
	return os.UserHomeDir()
}

func (o *DevboxOps) now() time.Time {
	if o != nil && o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

var (
	githubSlugRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	gitBranchRefRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
)

// SanitizeRemoteURL strips embedded HTTP(S)/SSH user credentials from a git remote URL before
// reporting it to the server. SCP-style SSH remotes have no password component and are kept
// verbatim.
func SanitizeRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		if u.User != nil {
			switch strings.ToLower(u.Scheme) {
			case "http", "https":
				u.User = nil
			case "ssh":
				if _, hasPass := u.User.Password(); hasPass {
					u.User = url.User(u.User.Username())
				}
			default:
				u.User = nil
			}
		}
		return u.String()
	}
	return s
}

// ParseGitHubOriginSlug extracts a canonical "owner/repo" slug from a GitHub remote URL
// (HTTPS, HTTP, SCP-style SSH, or ssh:// URLs pointing at github.com).
func ParseGitHubOriginSlug(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\x00") {
		return "", false
	}
	var repoPath string
	switch {
	case strings.HasPrefix(s, "git@"):
		rest := strings.TrimPrefix(s, "git@")
		host, p, ok := strings.Cut(rest, ":")
		if !ok || !strings.EqualFold(host, "github.com") {
			return "", false
		}
		repoPath = p
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" && scheme != "ssh" {
			return "", false
		}
		if !strings.EqualFold(u.Hostname(), "github.com") {
			return "", false
		}
		repoPath = u.Path
	default:
		return "", false
	}
	p := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(repoPath)), "/")
	p = strings.TrimSuffix(p, ".git")
	if !githubSlugRe.MatchString(p) || strings.Contains(p, "..") {
		return "", false
	}
	return p, true
}

// ValidateDevboxRepo parses repo ("owner/name", "https://github.com/owner/name(.git)", or
// GitHub SSH remote URLs) into its canonical slug and HTTPS clone URL. Credentials, flags and
// non-GitHub URLs are rejected unless allowLocal permits a local path or file:// remote (tests only).
func ValidateDevboxRepo(repo string, allowLocal bool) (slug, cloneURL string, err error) {
	repo = strings.TrimSpace(repo)
	if repo == "" || strings.HasPrefix(repo, "-") || strings.ContainsAny(repo, " \t\r\n") {
		return "", "", fmt.Errorf("invalid repository %q", repo)
	}
	if allowLocal && (strings.HasPrefix(repo, "file://") || filepath.IsAbs(repo)) {
		base := strings.TrimSuffix(path.Base(strings.TrimSuffix(repo, "/")), ".git")
		parent := path.Base(path.Dir(strings.TrimSuffix(repo, "/")))
		if parent == "" || parent == "." || parent == "/" {
			parent = "local"
		}
		if base == "" || base == "." || base == "/" {
			return "", "", fmt.Errorf("invalid local repository %q", repo)
		}
		return parent + "/" + base, repo, nil
	}
	if githubSlugRe.MatchString(repo) {
		slug = strings.TrimSuffix(repo, ".git")
		if strings.Contains(slug, "..") {
			return "", "", fmt.Errorf("invalid repository slug %q", repo)
		}
		return slug, "https://github.com/" + slug + ".git", nil
	}
	if strings.HasPrefix(repo, "git@") || strings.HasPrefix(repo, "ssh://") {
		if strings.HasPrefix(repo, "ssh://") {
			u, err := url.Parse(repo)
			if err != nil || (u.User != nil && func() bool { _, hasPass := u.User.Password(); return hasPass }()) {
				return "", "", fmt.Errorf("repository %q must not embed credentials", repo)
			}
		}
		if slug, ok := ParseGitHubOriginSlug(repo); ok {
			return slug, "https://github.com/" + slug + ".git", nil
		}
		return "", "", fmt.Errorf("repository %q must name github.com/owner/name", repo)
	}
	u, err := url.Parse(repo)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("repository %q must be owner/name or https://github.com/owner/name", repo)
	}
	p := strings.TrimPrefix(path.Clean(u.Path), "/")
	p = strings.TrimSuffix(p, ".git")
	if !githubSlugRe.MatchString(p) || strings.Contains(p, "..") {
		return "", "", fmt.Errorf("repository %q must name https://github.com/owner/name", repo)
	}
	return p, "https://github.com/" + p + ".git", nil
}

// ResolveDevboxRepoDir expands and validates the target checkout directory for slug inside home.
func ResolveDevboxRepoDir(home, slug, dir string) (string, error) {
	if home == "" {
		return "", errors.New("home directory is empty")
	}
	cleanHome := filepath.Clean(home)
	dir = strings.TrimSpace(dir)
	if dir == "" {
		if slug == "" {
			return "", errors.New("repository directory is empty")
		}
		dir = filepath.Join(cleanHome, "dev", filepath.FromSlash(slug))
	} else {
		dir = expandHome(dir, cleanHome)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("repository directory %q must be absolute", dir)
	}
	cleanDir := filepath.Clean(dir)
	rel, err := filepath.Rel(cleanHome, cleanDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("repository directory %q must be inside %s", cleanDir, cleanHome)
	}
	first := strings.Split(filepath.ToSlash(rel), "/")[0]
	if first == ".ssh" || first == ".config" || first == ".claude" || first == ".codex" || first == ".gemini" {
		return "", fmt.Errorf("repository directory %q cannot target %s", cleanDir, first)
	}
	return cleanDir, nil
}

// ConfigureDevboxGit configures ~/.gitconfig so git uses credFile (RAM-only tmpfs) for GitHub
// HTTPS authentication and sets user.name / user.email when supplied.
func ConfigureDevboxGit(ctx context.Context, home, credFile, userName, userEmail string) error {
	if home == "" || credFile == "" {
		return nil
	}
	gitCfg := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := gitCfg("config", "--global", "--replace-all", "credential.https://github.com.helper", ""); err != nil {
		return err
	}
	if err := gitCfg("config", "--global", "--add", "credential.https://github.com.helper", "store --file="+credFile); err != nil {
		return err
	}
	if err := gitCfg("config", "--global", "init.defaultBranch", "main"); err != nil {
		return err
	}
	if u := strings.TrimSpace(userName); u != "" {
		if err := gitCfg("config", "--global", "user.name", u); err != nil {
			return err
		}
	}
	if e := strings.TrimSpace(userEmail); e != "" {
		if err := gitCfg("config", "--global", "user.email", e); err != nil {
			return err
		}
	}
	return nil
}

func cleanHomeEnv(env []string, home string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+home)
}

func (w *Watcher) devboxSyncSSH(a DevboxSyncSSHArgs) (CommandResult, error) {
	if w.DevboxOps == nil {
		return CommandResult{}, errors.New("this host is not a devbox (HOST_DEVBOX_WIPE is not on)")
	}
	home, err := w.DevboxOps.homeDir()
	if err != nil {
		return CommandResult{}, err
	}
	hostKey, fp, err := SyncAuthorizedKeys(home, a.AuthorizedKeys, w.DevboxOps.HostKeyPath)
	if err != nil {
		return CommandResult{}, err
	}
	return CommandResult{SSHHostKey: hostKey, SSHFingerprint: fp}, nil
}

func (w *Watcher) devboxEnsureRepo(ctx context.Context, c *paseo.Client, a DevboxEnsureRepoArgs) (CommandResult, error) {
	if w.DevboxOps == nil {
		return CommandResult{}, errors.New("this host is not a devbox (HOST_DEVBOX_WIPE is not on)")
	}
	home, err := w.DevboxOps.homeDir()
	if err != nil {
		return CommandResult{}, err
	}
	slug, cloneURL, err := ValidateDevboxRepo(a.Repo, w.DevboxOps.AllowLocalRemotes)
	if err != nil {
		return CommandResult{}, err
	}
	dir, err := ResolveDevboxRepoDir(home, slug, a.Directory)
	if err != nil {
		return CommandResult{}, err
	}
	if a.Branch != "" && (!gitBranchRefRe.MatchString(a.Branch) || strings.HasPrefix(a.Branch, "-") || strings.Contains(a.Branch, "..")) {
		return CommandResult{}, fmt.Errorf("invalid branch %q", a.Branch)
	}

	gitEnv := append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0")
	runGit := func(cwd string, args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		if cwd != "" {
			cmd.Dir = cwd
		}
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(bytes.ToValidUTF8(out, nil)))
			if len(msg) > 400 {
				msg = msg[len(msg)-400:]
			}
			return fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return nil
	}

	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return CommandResult{}, err
		}
		cloneArgs := []string{"clone", "--quiet"}
		if a.Branch != "" {
			cloneArgs = append(cloneArgs, "--branch", a.Branch)
		}
		cloneArgs = append(cloneArgs, "--", cloneURL, dir)
		if err := runGit("", cloneArgs...); err != nil {
			return CommandResult{}, fmt.Errorf("clone %s into %s: %w", slug, dir, err)
		}
	} else if err != nil {
		return CommandResult{}, err
	} else {
		if err := runGit(dir, "fetch", "--quiet", "origin"); err != nil {
			return CommandResult{}, fmt.Errorf("fetch %s in %s: %w", slug, dir, err)
		}
	}

	proj, err := c.AddProject(ctx, dir)
	if err != nil {
		return CommandResult{Directory: dir}, fmt.Errorf("register project %s with Paseo: %w", dir, err)
	}
	w.RefreshStatus(ctx)
	return CommandResult{Directory: dir, ProjectID: proj.ID}, nil
}

func (w *Watcher) devboxCheckReadiness(ctx context.Context, c *paseo.Client, a DevboxCheckReadinessArgs) (CommandResult, error) {
	if w.DevboxOps == nil {
		return CommandResult{}, errors.New("this host is not a devbox (HOST_DEVBOX_WIPE is not on)")
	}
	home, err := w.DevboxOps.homeDir()
	if err != nil {
		return CommandResult{}, err
	}
	now := w.DevboxOps.now()
	report := ReadinessReport{OK: true, CheckedAt: now}

	// 1. Paseo daemon connectivity.
	paseoCheck := ReadinessCheck{Name: "paseo"}
	if st, err := c.DaemonStatus(ctx); err != nil {
		paseoCheck.Error = "Paseo daemon unreachable: " + err.Error()
	} else {
		paseoCheck.OK = true
		paseoCheck.Detail = fmt.Sprintf("connected (paseo %s, pid %d)", st.Version, st.PID)
	}
	report.Checks = append(report.Checks, paseoCheck)

	// 2. Agent providers (claude, antigravity including gemini-4-neon).
	reqProviders := a.RequiredProviders
	if len(reqProviders) == 0 {
		reqProviders = DefaultDevboxProviders
	}
	reqModels := a.RequiredModels
	if len(reqModels) == 0 {
		reqModels = DefaultDevboxModels
	}
	provCheck := w.checkProvidersReadiness(ctx, c, reqProviders, reqModels, now)
	report.Checks = append(report.Checks, provCheck)

	// 3. Repositories: register baked-in ~/dev/*/* checkouts if no projects are registered yet,
	// then verify every requested repo exists and is registered with Paseo.
	repoCheck, probeDir, probeRemote := w.checkReposReadiness(ctx, c, home, a.Repos)
	report.Checks = append(report.Checks, repoCheck)

	// 4. Git credentials (identity + fetch + land/push capability).
	gitCheck := w.checkGitReadiness(ctx, home, probeDir, probeRemote)
	report.Checks = append(report.Checks, gitCheck)

	var failures []string
	for _, ch := range report.Checks {
		if !ch.OK {
			report.OK = false
			reason := ch.Error
			if reason == "" {
				reason = "failed"
			}
			failures = append(failures, ch.Name+": "+reason)
		}
	}
	if len(failures) > 0 {
		report.Summary = strings.Join(failures, "; ")
	}
	// Refresh watcher state so the latest providers and projects reach the server immediately.
	w.RefreshStatus(ctx)
	return CommandResult{Readiness: &report}, nil
}

func (w *Watcher) checkProvidersReadiness(ctx context.Context, c *paseo.Client, reqProviders []string, reqModels map[string][]string, now time.Time) ReadinessCheck {
	check := ReadinessCheck{Name: "providers"}
	eval := func(entries []paseo.ProviderEntry) (problems []string, details []string) {
		byName := map[string]paseo.ProviderEntry{}
		for _, e := range entries {
			byName[e.Provider] = e
		}
		// Inspect broker lease freshness when a lease directory is configured.
		expiredLeases := map[string]time.Time{}
		validLeases := map[string]bool{}
		if w.Credentials != nil {
			if st, ok, err := w.Credentials.State(); err == nil && ok {
				for _, l := range st.Leases {
					if !l.AccessExpiresAt.IsZero() && now.After(l.AccessExpiresAt) {
						expiredLeases[l.Provider] = l.AccessExpiresAt
					} else {
						validLeases[l.Provider] = true
					}
				}
			}
		}
		for _, p := range reqProviders {
			e, ok := byName[p]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s missing from Paseo catalog", p))
				continue
			}
			if e.Enabled != nil && !*e.Enabled {
				problems = append(problems, fmt.Sprintf("%s is disabled in Paseo", p))
				continue
			}
			if e.Status != "ready" {
				reason := e.Status
				if e.Error != "" {
					reason += " (" + e.Error + ")"
				}
				if exp, bad := expiredLeases[p]; bad && !validLeases[p] {
					reason += fmt.Sprintf("; broker token expired %s", exp.UTC().Format(time.RFC3339))
				}
				problems = append(problems, fmt.Sprintf("%s not ready: %s", p, reason))
				continue
			}
			if exp, bad := expiredLeases[p]; bad && !validLeases[p] {
				problems = append(problems, fmt.Sprintf("%s broker token expired %s", p, exp.UTC().Format(time.RFC3339)))
				continue
			}
			if len(e.Models) == 0 {
				problems = append(problems, fmt.Sprintf("%s lists no selectable models", p))
				continue
			}
			for _, want := range reqModels[p] {
				if why := requiredModelProblem(p, e.Models, want); why != "" {
					problems = append(problems, why)
				}
			}
			details = append(details, fmt.Sprintf("%s (%d models)", p, len(e.Models)))
		}
		return problems, details
	}

	entries, err := c.ProviderCatalog(ctx)
	if err != nil {
		check.Error = "read provider catalog: " + err.Error()
		return check
	}
	problems, details := eval(entries)
	if len(problems) > 0 {
		// Trigger a Paseo provider refresh once so newly-arrived broker tokens are picked up.
		_ = c.RefreshProviderCatalog(ctx, reqProviders)
		wait := w.DevboxOps.RefreshWait
		if wait == 0 {
			wait = 2 * time.Second
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		if refreshed, rerr := c.ProviderCatalog(ctx); rerr == nil {
			problems, details = eval(refreshed)
		}
	}
	if len(problems) > 0 {
		check.Error = strings.Join(problems, "; ")
		return check
	}
	check.OK = true
	check.Detail = strings.Join(details, ", ")
	return check
}

// requiredModelProblem is why provider's catalog cannot run the required model want, or "" when
// it can. The model must be listed under exactly that ID. For a flat-thinking provider it must also
// carry its thinking levels: hires name the model with a level ("gemini-4-neon", "high"), which a
// daemon that lists only flat per-level models ("gemini-4-neon-high", as Paseo before 0.17 does)
// refuses, so a box on such a daemon would pass a prefix match and then fail every hire.
func requiredModelProblem(provider string, models []paseo.Model, want string) string {
	var flat []string
	for _, m := range models {
		if m.ID == want {
			if flatThinkingProviders[provider] && len(m.ThinkingOptions) == 0 {
				return fmt.Sprintf("%s lists %s without thinking levels (Paseo too old?)", provider, want)
			}
			return ""
		}
		if strings.HasPrefix(m.ID, want+"-") {
			flat = append(flat, m.ID)
		}
	}
	if len(flat) > 0 && flatThinkingProviders[provider] {
		return fmt.Sprintf("%s lists %s only as flat models without thinking levels (%s): Paseo older than %s?",
			provider, want, strings.Join(flat, ", "), MinDevboxPaseoVersion)
	}
	return fmt.Sprintf("%s missing required model %s", provider, want)
}

func (w *Watcher) checkReposReadiness(ctx context.Context, c *paseo.Client, home string, reqRepos []DevboxReadinessRepo) (ReadinessCheck, string, string) {
	check := ReadinessCheck{Name: "repositories"}
	projects, err := c.Projects(ctx)
	if err != nil {
		check.Error = "list Paseo projects: " + err.Error()
		return check, "", ""
	}
	registered := map[string]bool{}
	for _, p := range projects {
		if p.Kind == "git" && p.Directory != "" {
			registered[filepath.Clean(p.Directory)] = true
		}
	}

	// If no repos were explicitly requested and Paseo has none registered yet, auto-register any
	// baked-in git checkouts under ~/dev/<org>/<repo>.
	if len(reqRepos) == 0 && len(registered) == 0 {
		for _, dir := range discoverDevGitDirs(home) {
			if _, err := c.AddProject(ctx, dir); err == nil {
				registered[dir] = true
			}
		}
	}

	var probeDir, probeRemote string
	if len(reqRepos) == 0 {
		if len(registered) == 0 {
			check.Error = "no repositories registered in Paseo (clone and add a repository)"
			return check, "", ""
		}
		dirs := make([]string, 0, len(registered))
		for d := range registered {
			dirs = append(dirs, d)
		}
		slices.Sort(dirs)
		if len(dirs) > 0 {
			probeDir = dirs[0]
		}
		probeRemote = gitRemoteOrigin(ctx, home, probeDir)
		check.OK = true
		check.Detail = fmt.Sprintf("%d registered (%s)", len(dirs), strings.Join(dirs, ", "))
		return check, probeDir, probeRemote
	}

	var missing []string
	var okDirs []string
	for _, r := range reqRepos {
		slug, cloneURL, err := ValidateDevboxRepo(r.Repo, w.DevboxOps.AllowLocalRemotes)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: %v", r.Repo, err))
			continue
		}
		dir, err := ResolveDevboxRepoDir(home, slug, r.Directory)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: %v", r.Repo, err))
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			missing = append(missing, fmt.Sprintf("%s not cloned at %s", slug, dir))
			continue
		}
		if !registered[dir] {
			if _, err := c.AddProject(ctx, dir); err == nil {
				registered[dir] = true
			}
		}
		if !registered[dir] {
			missing = append(missing, fmt.Sprintf("%s not registered in Paseo", dir))
			continue
		}
		okDirs = append(okDirs, dir)
		if probeDir == "" {
			probeDir = dir
			probeRemote = gitRemoteOrigin(ctx, home, dir)
			if probeRemote == "" {
				probeRemote = cloneURL
			}
		}
	}
	if len(missing) > 0 {
		check.Error = strings.Join(missing, "; ")
		return check, probeDir, probeRemote
	}
	check.OK = true
	check.Detail = fmt.Sprintf("%d ready (%s)", len(okDirs), strings.Join(okDirs, ", "))
	return check, probeDir, probeRemote
}

func discoverDevGitDirs(home string) []string {
	devRoot := filepath.Join(home, "dev")
	orgs, err := os.ReadDir(devRoot)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, org := range orgs {
		if !org.IsDir() || strings.HasPrefix(org.Name(), ".") {
			continue
		}
		repos, err := os.ReadDir(filepath.Join(devRoot, org.Name()))
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() || strings.HasPrefix(repo.Name(), ".") {
				continue
			}
			d := filepath.Join(devRoot, org.Name(), repo.Name())
			if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
				dirs = append(dirs, d)
			}
		}
	}
	slices.Sort(dirs)
	return dirs
}

func gitRemoteOrigin(ctx context.Context, home, dir string) string {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	cmd.Env = append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (w *Watcher) checkGitReadiness(ctx context.Context, home, probeDir, probeRemote string) ReadinessCheck {
	check := ReadinessCheck{Name: "git"}
	env := append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0")
	gitOut := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(bytes.ToValidUTF8(out, nil))), err
	}

	userName, errName := gitOut(probeDir, "config", "--get", "user.name")
	userEmail, errEmail := gitOut(probeDir, "config", "--get", "user.email")
	if errName != nil || userName == "" || errEmail != nil || userEmail == "" {
		check.Error = "git user.name and user.email are not configured"
		return check
	}

	remote := strings.TrimSpace(probeRemote)
	if remote == "" {
		check.Error = "no repository remote available to verify git fetch and push"
		return check
	}
	if out, err := gitOut("", "ls-remote", "--heads", remote); err != nil {
		check.Error = fmt.Sprintf("git fetch check failed (%s): %s", remote, truncateReadinessErr(out, err))
		return check
	}

	// Verify land/push permission without mutating any remote ref.
	if slug, ok := githubSlugFromURL(remote); ok {
		if err := w.checkGitHubPushPermission(ctx, home, slug); err != nil {
			check.Error = "git land/push check failed: " + err.Error()
			return check
		}
		check.OK = true
		check.Detail = fmt.Sprintf("fetch and push verified on %s as %s <%s>", slug, userName, userEmail)
		return check
	}
	if probeDir != "" {
		if out, err := gitOut(probeDir, "push", "--dry-run", "origin", "HEAD:refs/heads/__intelligence_readiness_probe"); err != nil {
			check.Error = fmt.Sprintf("git push --dry-run failed: %s", truncateReadinessErr(out, err))
			return check
		}
	}
	check.OK = true
	check.Detail = fmt.Sprintf("fetch and push verified as %s <%s>", userName, userEmail)
	return check
}

func githubSlugFromURL(remote string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(remote))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return "", false
	}
	p := strings.TrimSuffix(strings.TrimPrefix(path.Clean(u.Path), "/"), ".git")
	if !githubSlugRe.MatchString(p) {
		return "", false
	}
	return p, true
}

func (w *Watcher) checkGitHubPushPermission(ctx context.Context, home, slug string) error {
	token, err := fillGitHubToken(ctx, home)
	if err != nil || token == "" {
		return errors.New("no GitHub HTTPS credentials configured (set DEVBOXES_GITHUB_TOKEN or configure git credential helper)")
	}
	base := "https://api.github.com"
	if w.DevboxOps != nil && w.DevboxOps.GitHubAPIBase != "" {
		base = strings.TrimRight(w.DevboxOps.GitHubAPIBase, "/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+slug, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "intelligence-host")
	var client *http.Client
	if w.DevboxOps != nil && w.DevboxOps.HTTP != nil {
		client = w.DevboxOps.HTTP
	} else {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub API unreachable: %w", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub API for %s returned %s", slug, res.Status)
	}
	var meta struct {
		Permissions struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return fmt.Errorf("decode GitHub repo metadata: %w", err)
	}
	if !meta.Permissions.Push {
		return fmt.Errorf("GitHub credentials lack push permission on %s", slug)
	}
	return nil
}

func fillGitHubToken(ctx context.Context, home string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "credential", "fill")
	cmd.Env = append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if pw, ok := strings.CutPrefix(strings.TrimSpace(line), "password="); ok && pw != "" {
			return pw, nil
		}
	}
	return "", nil
}

func truncateReadinessErr(out string, err error) string {
	if out != "" {
		if len(out) > 300 {
			out = out[len(out)-300:]
		}
		return out
	}
	return err.Error()
}
