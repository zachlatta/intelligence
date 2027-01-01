// Package runner runs V2 workflow runs in containers (README, Run containers). It has two sides:
//
//   - Inside the container, `intelligence runner` (Supervise) is the entrypoint's command: it
//     clones the run's repository with git's credential helper pointed at the agent socket,
//     restores the run's last checkpoint, starts the run's own Paseo daemon and serves it on a Unix
//     socket the host dials, and on SIGTERM stops the daemon and writes a last checkpoint.
//     `intelligence runner checkpoint` writes one on demand.
//   - On the host, Manager creates, execs in, checkpoints and removes run containers (the
//     run_container_* host commands): their network (netfw), their run credential and gateway
//     token, their agent socket and their Paseo connection.
//
// The two meet in the run's io directory, a host directory mounted at IODir: the host writes the
// gateway token, the restore checkpoint and serves agent.sock there; the container writes its
// status, its checkpoints and serves paseo.sock there.
package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/sshaccess"
)

// PaseoSockURL is the URL the host dials the run's daemon at over io/paseo.sock. The socket
// carries the connection whatever host the URL names, but the daemon sees the URL's host as the
// Host header and its DNS-rebinding guard refuses one that is not loopback with 403.
const PaseoSockURL = "ws://localhost/ws"

// RunnerBinary is where a run container has the host's intelligence binary (HostConfig.Binary):
// its entrypoint.
const RunnerBinary = "/usr/local/bin/intelligence"

// ToolsDir is where a run container finds the host's tools directory (HOST_RUNNER_TOOLS_DIR),
// read-only: tools the runtime image does not bake, such as pdw, in its bin/, which the image's
// PATH names (Dockerfile.runner).
const ToolsDir = "/opt/intelligence/tools"

// Paths and names inside a run container.
const (
	IODir         = "/run/intelligence/sock" // the run's io directory, shared with the host
	WorkDir       = "/work"                  // the run's work directory: checkouts, HOME and the Paseo home
	AgentSockName = "agent.sock"             // the host's agent socket, in IODir
	PaseoSockName = "paseo.sock"             // the run's Paseo daemon, in IODir
	PaseoCredName = "paseo-credential"       // the daemon's local credential, in IODir ("" on Paseo 0.22 and later)
	GatewayName   = "gateway.json"           // the run's current gateway token, in IODir (gatewayFile)
	StatusName    = "status.json"            // the runner's phase, in IODir (Status)
	RestoreName   = "restore"                // the checkpoint to restore, in IODir (Checkpoint files)
	CheckpointDir = "checkpoint"             // where `runner checkpoint` writes by default, in IODir
	CollectDir    = "collect"                // the last checkpoint, written at SIGTERM, in IODir
	BundleName    = "bundle"                 // a checkpoint's commits: git bundle of HEAD since the base
	DiffName      = "diff"                   // a checkpoint's uncommitted changes, untracked files too
	MetaName      = "meta.json"              // a checkpoint's Meta
	// ClaudeModelsName holds the Claude models the run's Paseo offers beside its own, in IODir
	// ([]paseo.ModelConfig; no file for none): writeClaudeModels puts them in its config.
	ClaudeModelsName = "claude-models.json"
	// GoTmpDir is GOTMPDIR, in WorkDir: Docker mounts the container's /tmp noexec, and go build, go
	// tool and go test run the binaries they build from GOTMPDIR (Prepare makes it).
	GoTmpDir = ".go-tmp"
	// SecretDir is the run's private secret directory, where `intelligence secret get --to-file
	// <file name>` writes: in the container's /tmp tmpfs, so in memory only, never in the checkout
	// a checkpoint copies, the io directory the host shares or the work volume that outlives the
	// container, and gone with the container (README, Temporary secrets in a run container).
	SecretDir = "/tmp/intelligence-secrets"
)

// The runner's environment, set by the host when it creates the container.
const (
	EnvRunID      = "INTELLIGENCE_RUN_ID"
	EnvRepo       = "INTELLIGENCE_RUNNER_REPO"   // https://github.com/<owner>/<repo>(.git)
	EnvBranch     = "INTELLIGENCE_RUNNER_BRANCH" // the run's branch
	EnvBase       = "INTELLIGENCE_RUNNER_BASE"   // the branch it starts from (default: origin's default)
	EnvIO         = "INTELLIGENCE_RUNNER_IO"     // default IODir
	EnvWork       = "INTELLIGENCE_RUNNER_WORK"   // default WorkDir
	EnvPaseo      = "INTELLIGENCE_RUNNER_PASEO"  // "off": no Paseo daemon (tests, exec-only runs)
	EnvAgentSock  = "INTELLIGENCE_AGENT_SOCK"    // the CLIs (git-credential, workflow, secret) reach the server through it
	EnvGitName    = "INTELLIGENCE_RUNNER_GIT_NAME"
	EnvGitEmail   = "INTELLIGENCE_RUNNER_GIT_EMAIL"
	EnvRuntimeEnv = "INTELLIGENCE_RUNNER_RUNTIME_ENV" // the image's login renderer (default intelligence-runtime-env)
	EnvPDW        = "INTELLIGENCE_RUNNER_PDW"         // "on": the run's gateway token carries the pdw route
	EnvSecretDir  = "INTELLIGENCE_SECRET_DIR"         // the run's private secret directory (default SecretDir)
)

// The git identity a run container commits as when the host names none (HOST_RUNNER_GIT_NAME,
// HOST_RUNNER_GIT_EMAIL): a service, never a person, at the reserved example.com domain, where
// no one receives mail.
const (
	DefaultGitName  = "Intelligence Runner"
	DefaultGitEmail = "noreply@example.com"
)

// Phases a run container reports (run_containers.phase).
const (
	PhaseCreating   = "creating"
	PhaseCloning    = "cloning"
	PhaseRestoring  = "restoring"
	PhaseStarting   = "starting" // the Paseo daemon
	PhaseReady      = "ready"
	PhaseCollecting = "collecting"
	PhaseStopped    = "stopped"
	PhaseFailed     = "failed"
	PhaseRemoved    = "removed"
)

// Status is what the runner says about itself, in IODir/status.json and as a JSON line on stdout.
type Status struct {
	Phase    string    `json:"phase"`
	RunID    string    `json:"run_id,omitempty"`
	Repo     string    `json:"repo,omitempty"` // the checkout directory, inside the container
	Branch   string    `json:"branch,omitempty"`
	Base     string    `json:"base,omitempty"`
	Head     string    `json:"head,omitempty"`
	Restored string    `json:"restored,omitempty"` // the checkpoint head restored, if one was
	Error    string    `json:"error,omitempty"`
	At       time.Time `json:"at"`
	// Checkout is how this container made its checkout; nil when it found one.
	Checkout *Checkout `json:"checkout,omitempty"`
	// SetupAgain is why the environment is made ready a second time, from nothing: the saved setup did not
	// serve.
	SetupAgain string `json:"setup_again,omitempty"`
	// DaemonRestarts is how often keepPaseo started the Paseo daemon again, and DaemonGone that it will not once more.
	DaemonRestarts int  `json:"daemon_restarts,omitempty"`
	DaemonGone     bool `json:"daemon_gone,omitempty"`
}

// Meta describes a checkpoint: the commit it restores to and the files that hold it.
type Meta struct {
	Head       string `json:"head"`
	Branch     string `json:"branch"`      // the checked-out branch ("" when detached)
	Base       string `json:"base"`        // the base branch on origin
	BaseCommit string `json:"base_commit"` // origin/<base> when written: the bundle's prerequisite
	// StartBase is the commit of origin/<base> the run started from (startBaseKey), carried through
	// checkpoints and restores so a review can tell a base branch reset under the run.
	StartBase string `json:"start_base,omitempty"`
	Bundle    *File  `json:"bundle,omitempty"`
	Diff      *File  `json:"diff,omitempty"`
	// Change is what the run would land (its commits and uncommitted work) since its merge base with
	// BaseCommit, as a V2 sign-off classifies it; nil when there is no base commit to compare with.
	Change *signoff.Diff `json:"change,omitempty"`
	// Landed is the newest commit made in the checkout that BaseCommit has as it is.
	Landed string `json:"landed,omitempty"`
}

// File is one checkpoint file's size and SHA-256.
type File struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Config is what Supervise needs, from the environment (ConfigFromEnv).
type Config struct {
	RunID  string
	Repo   string // clone URL
	Branch string
	Base   string
	IO     string
	Work   string
	Paseo  bool
	// PDW is whether the run's gateway token carries the pdw route: its agents' pdw CLI then
	// reaches PDW through the gateway's /pdw/ route with the run's gateway token (paseoEnv).
	PDW      bool
	GitName  string
	GitEmail string
	// SecretDir is the run's private secret directory (EnvSecretDir, default SecretDir), which
	// Prepare makes 0700 and the agents get; "" for none.
	SecretDir string
	// RuntimeEnv renders the agent CLIs' logins from the gateway token and runs a command
	// (intelligence-runtime-env).
	RuntimeEnv string
	// Environ is the environment commands start from (default os.Environ()).
	Environ []string
	// StartPaseo starts the daemon in home with env and returns once it runs (default: `paseo
	// daemon start` through RuntimeEnv). Tests replace it.
	StartPaseo func(ctx context.Context, home string, env []string) error
	// StopPaseo stops it (default `paseo daemon stop`).
	StopPaseo func(ctx context.Context, home string, env []string) error
	// PaseoCheckEvery is how often keepPaseo looks for the daemon (default paseoCheckEvery). Tests shorten it.
	PaseoCheckEvery time.Duration
	Stdout          io.Writer
	Now             func() time.Time

	// SavedCopy is the commit of the repository's saved copy the host left in RepoCopyDir (EnvSavedCopy);
	// "" for none.
	SavedCopy string

	// Environment is whether to look for the repository's environment file (EnvEnvironment), and
	// environment the one the run uses, once Prepare settled it (pinEnvironment); nil for none.
	Environment bool
	environment *Environment
	setupInputs bool // collect inputs from a new clone even though the environment is pinned
	// setupCopied: the setup started from the host's saved setup (useSetupCopy).
	setupCopied bool
	// Try makes this a try of the commit the host left in TryCommitDir (EnvTry): the start of a run
	// up to its passed check, and no further.
	Try bool
	// TryChecks has the try's container wait, once it is ready, for the commit's checks (tryChecks).
	TryChecks bool
	// proof is the host's (EnvProofName), kept in memory only until finishEnvironment.
	proof []byte

	// relay is the loopback address of the gateway relay Supervise serves for the daemon's
	// agents ("" when the container has no gateway).
	relay string
	// quiet: a person has the terminal that logf would write on (runShell).
	quiet bool
}

var (
	branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)
	runIDRE  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	shaRE    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidBranch reports whether b is a branch name the runner accepts: no leading dash, no "..",
// nothing git or a shell would read as an option or a range.
func ValidBranch(b string) bool {
	return branchRE.MatchString(b) && !strings.Contains(b, "..") && !strings.HasSuffix(b, "/") &&
		!strings.HasSuffix(b, ".lock") && !strings.Contains(b, "//") && !strings.Contains(b, "@{")
}

// CloneURL checks a run's repository: an https URL with an owner and a repository and nothing
// else (no credentials, query or fragment), or a file URL (tests and local mirrors). It returns the
// URL and the checkout's directory name.
func CloneURL(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", "", errors.New("the repository must be an https URL with no credentials, query or fragment")
	}
	switch u.Scheme {
	case "https":
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if u.Host == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", "", errors.New("the repository must be https://<host>/<owner>/<repo>")
		}
	case "file":
		if u.Host != "" || !path.IsAbs(u.Path) {
			return "", "", errors.New("a file repository must be file:///<absolute path>")
		}
	default:
		return "", "", errors.New("the repository must be an https URL")
	}
	name := strings.TrimSuffix(path.Base(u.Path), ".git")
	if name == "" || name == "." || name == "/" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return "", "", errors.New("the repository has no usable name")
	}
	return u.String(), name, nil
}

// ConfigFromEnv refuses a run id, repository or branch the host could not have sent: they reach
// git as arguments.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{RunID: getenv(EnvRunID), Repo: getenv(EnvRepo), Branch: getenv(EnvBranch), Base: getenv(EnvBase),
		IO: getenv(EnvIO), Work: getenv(EnvWork), Paseo: getenv(EnvPaseo) != "off", PDW: getenv(EnvPDW) == "on", Environment: getenv(EnvEnvironment) == "on", Try: getenv(EnvTry) == "on" || getenv(EnvTry) == tryChecks, TryChecks: getenv(EnvTry) == tryChecks, GitName: getenv(EnvGitName),
		GitEmail: getenv(EnvGitEmail), RuntimeEnv: getenv(EnvRuntimeEnv), SecretDir: getenv(EnvSecretDir), SavedCopy: getenv(EnvSavedCopy)}
	c.setupInputs = getenv(envSetupInputs) == "on"
	if c.SecretDir == "" {
		c.SecretDir = SecretDir
	}
	if c.IO == "" {
		c.IO = IODir
	}
	if c.Work == "" {
		c.Work = WorkDir
	}
	if c.RuntimeEnv == "" {
		c.RuntimeEnv = "intelligence-runtime-env"
	}
	// Without an identity git refuses to commit or rebase, and the container has no other config
	// to find one in: Prepare writes this one to the run's global config.
	if strings.TrimSpace(c.GitName) == "" {
		c.GitName = DefaultGitName
	}
	if strings.TrimSpace(c.GitEmail) == "" {
		c.GitEmail = DefaultGitEmail
	}
	if !runIDRE.MatchString(c.RunID) {
		return c, fmt.Errorf("%s must be the run's id", EnvRunID)
	}
	if c.Repo != "" { // none: a V2 run's project finder, before it has chosen one
		if _, _, err := CloneURL(c.Repo); err != nil {
			return c, fmt.Errorf("%s: %w", EnvRepo, err)
		}
	}
	if !ValidBranch(c.Branch) {
		return c, fmt.Errorf("%s is not a branch name", EnvBranch)
	}
	if c.Base != "" && !ValidBranch(c.Base) {
		return c, fmt.Errorf("%s is not a branch name", EnvBase)
	}
	if c.SavedCopy != "" && !shaRE.MatchString(c.SavedCopy) {
		return c, fmt.Errorf("%s is not a commit", EnvSavedCopy)
	}
	return c, nil
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Config) environ() []string {
	if c.Environ != nil {
		return c.Environ
	}
	return os.Environ()
}

// home is the run user's HOME, on the work volume so it survives a restart of the container.
func (c *Config) home() string { return filepath.Join(c.Work, "home") }

// gitEnv is the environment git runs with: the run's HOME (its global config names the credential
// helper), the agent socket, and no prompts.
//
// The run's network reaches only the gateway, so with a gateway proxy (INTELLIGENCE_GATEWAY_PROXY)
// git's HTTPS goes through its CONNECT port, authenticated with the run's gateway token as the
// agents' traffic is.
func (c *Config) gitEnv() []string {
	set := []string{"HOME=" + c.home(), EnvAgentSock + "=" + filepath.Join(c.IO, AgentSockName), "GIT_TERMINAL_PROMPT=0"}
	if proxy := envOf(c.environ(), "INTELLIGENCE_GATEWAY_PROXY"); proxy != "" {
		if g, err := readGateway(c.IO); err == nil && g.Token != "" {
			p := "http://run:" + g.Token + "@" + proxy
			set = append(set, "HTTPS_PROXY="+p, "https_proxy="+p)
		}
	}
	return withEnv(c.environ(), set...)
}

// envOf is KEY's value in env ("" when unset).
func envOf(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// withEnv is env with each KEY=VALUE in set replacing any earlier value of KEY.
func withEnv(env []string, set ...string) []string {
	out := make([]string, 0, len(env)+len(set))
	keys := map[string]bool{}
	for _, kv := range set {
		k, _, _ := strings.Cut(kv, "=")
		keys[k] = true
	}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !keys[k] {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

// git runs git in dir with env and returns its trimmed stdout; an error carries stderr's last
// lines, never stdin.
func git(ctx context.Context, env []string, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 2000 {
			msg = "…" + msg[len(msg)-2000:]
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args[:min(1, len(args))], ""), err, Redact(msg))
	}
	return strings.TrimSpace(out.String()), nil
}

var tokenRE = regexp.MustCompile(`(irt|igt)_[A-Za-z0-9_-]{20,}`)

// Redact replaces every run or gateway token in s with its prefix: whatever the runner reports
// or prints passes through it.
func Redact(s string) string { return tokenRE.ReplaceAllString(s, "${1}_…") }

// report writes s to the status file and as a JSON line on stdout.
func (c *Config) report(s Status) Status {
	s.RunID, s.At, s.Error = c.RunID, c.now().UTC(), Redact(s.Error)
	b, err := json.Marshal(s)
	if err != nil {
		return s
	}
	if c.Stdout != nil {
		_, _ = c.Stdout.Write(append(b, '\n'))
	}
	_ = writeFileAtomic(filepath.Join(c.IO, StatusName), b, 0o600)
	return s
}

// writeFileAtomic writes b to name through a temporary file in its directory and a rename, so a
// reader never sees half of it.
func writeFileAtomic(name string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".tmp-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr == nil && cerr == nil {
		werr = os.Chmod(f.Name(), mode)
	}
	if werr == nil && cerr == nil {
		werr = os.Rename(f.Name(), name)
	}
	if werr != nil || cerr != nil {
		_ = os.Remove(f.Name())
		return errors.Join(werr, cerr)
	}
	return nil
}

// ReadStatus reads a run's status file in its io directory.
func ReadStatus(ioDir string) (Status, error) {
	var s Status
	b, err := readGuest(ioDir, StatusName, maxGuestFile)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// Prepare clones the run's repository on its branch, or keeps the checkout the work volume already
// has, and restores the checkpoint in IO/restore onto a fresh clone. It configures git to ask the
// agent socket for credentials and never stores one.
func Prepare(ctx context.Context, c *Config) (Status, error) {
	var cloneURL, repo string
	if c.Repo != "" {
		u, name, err := CloneURL(c.Repo)
		if err != nil {
			return Status{}, err
		}
		cloneURL, repo = u, filepath.Join(c.Work, name)
	}
	st := Status{Repo: repo, Branch: c.Branch}
	if err := os.MkdirAll(c.home(), 0o700); err != nil {
		return st, err
	}
	// go refuses a GOTMPDIR that does not exist
	if d := envOf(c.environ(), "GOTMPDIR"); d != "" {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return st, err
		}
	}
	if c.SecretDir != "" {
		if err := makeSecretDir(c.SecretDir); err != nil {
			return st, err
		}
	}
	// The clone before anything reads the run's HOME, which outlives a container: what an earlier agent
	// of the run left there takes no part in it, nor in which environment is read from it.
	kept := repo != "" && isCheckout(repo)
	if repo != "" && !kept {
		var err error
		if st, err = c.freshCheckout(ctx, st, cloneURL); err != nil {
			return st, err
		}
	}
	if err := c.configureGit(ctx); err != nil {
		return st, err
	}
	if kept {
		// The volume outlived its container (a restart): its checkout is at least as new as any
		// checkpoint, so it is kept as it is.
		st.Head, _ = git(ctx, c.gitEnv(), repo, "rev-parse", "HEAD")
		st.Base = c.Base
		return st, c.keptEnvironment()
	}
	// With no repository yet (a V2 run's project finder) git is configured, and that is all.
	return st, nil
}

// configureGit writes the run's global git configuration in its HOME.
func (c *Config) configureGit(ctx context.Context) error {
	env := c.gitEnv()
	for _, kv := range [][2]string{
		{"credential.https://github.com.helper", ""}, // clear any helper before ours
		{"credential.https://github.com.useHttpPath", "true"},
		{"init.defaultBranch", "main"},
	} {
		if _, err := git(ctx, env, c.Work, "config", "--global", "--replace-all", kv[0], kv[1]); err != nil {
			return err
		}
	}
	if _, err := git(ctx, env, c.Work, "config", "--global", "--add", "credential.https://github.com.helper", "!intelligence git-credential"); err != nil {
		return err
	}
	for k, v := range map[string]string{"user.name": c.GitName, "user.email": c.GitEmail} {
		if v == "" {
			continue
		}
		if _, err := git(ctx, env, c.Work, "config", "--global", k, v); err != nil {
			return err
		}
	}
	return nil
}

// originThroughGateway makes origin Intelligence's Git proxy: git reads the run's repository through the relay (c.relay),
// which the gateway answers with what GitHub has, and a push stays on Intelligence's private Git server there and never
// reaches GitHub. The relay puts the run's own token on each request, so git holds no login. The address of origin stays
// the repository's, so whatever asks what repository this is hears that; git alone puts the relay in its place. The .git
// at its end keeps it from matching a repository whose name only begins the same.
func (c *Config) originThroughGateway(ctx context.Context) error {
	u, err := url.Parse(c.Repo)
	if c.relay == "" || c.Repo == "" || err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return nil
	}
	cloneURL, name, err := CloneURL(c.Repo)
	if err != nil {
		return err
	}
	env, origin := c.gitEnv(), strings.TrimSuffix(cloneURL, ".git")+".git"
	set := [][]string{{"config", "--global", "url.http://" + c.relay + "/git" + strings.TrimPrefix(origin, "https://github.com") + ".insteadOf", origin}}
	if repo := filepath.Join(c.Work, name); isCheckout(repo) {
		set = append(set, []string{"-C", repo, "config", "remote.origin.url", origin})
	}
	// The relay of an earlier container of this run had another port.
	if old, err := git(ctx, env, c.Work, "config", "--global", "--name-only", "--get-regexp", `^url\.http://127\.0\.0\.1:.*/git/.*\.insteadof$`); err == nil {
		for _, key := range strings.Fields(old) {
			set = append([][]string{{"config", "--global", "--unset-all", key}}, set...)
		}
	}
	for _, args := range set {
		if _, err := git(ctx, env, c.Work, args...); err != nil {
			return err
		}
	}
	return nil
}

// cleanGitEnv is gitEnv with a HOME and a git configuration of its own, in dir: the credential helper
// and nothing else, so no hook, URL rewrite or filter from the run's HOME.
func (c *Config) cleanGitEnv(dir string) ([]string, error) {
	name, err := writeRunnerGitConfig(dir)
	if err != nil {
		return nil, err
	}
	return withEnv(c.gitEnv(), "HOME="+dir, "XDG_CONFIG_HOME="+dir, "GIT_CONFIG_GLOBAL="+name), nil
}

// writeRunnerGitConfig writes the runner's own git configuration in dir and names the file.
func writeRunnerGitConfig(dir string) (string, error) {
	const config = "[credential \"https://github.com\"]\n\thelper =\n\thelper = !intelligence git-credential\n\tuseHttpPath = true\n[init]\n\tdefaultBranch = main\n"
	name := filepath.Join(dir, "gitconfig")
	return name, os.WriteFile(name, []byte(config), 0o600)
}

// freshCheckout makes the repository's checkout on the run's branch in st.Repo, from the saved copy the
// host gave or by downloading it, settles the run's environment and restores the checkpoint in
// IO/restore.
func (c *Config) freshCheckout(ctx context.Context, st Status, cloneURL string) (Status, error) {
	clean, err := os.MkdirTemp("", "clone-*")
	if err != nil {
		return st, err
	}
	defer func() { _ = os.RemoveAll(clean) }()
	env, err := c.cleanGitEnv(clean)
	if err != nil {
		return st, err
	}
	repo := st.Repo
	c.report(Status{Phase: PhaseCloning, Repo: repo, Branch: c.Branch})
	m, restoring, err := readRestore(c.IO)
	if err != nil {
		return st, err
	}
	began := time.Now()
	made := &Checkout{Copied: c.SavedCopy != ""}
	tmp := repo + ".clone"
	tctx, cancel := ctx, func() {}
	if made.Copied {
		tctx, cancel = context.WithTimeout(ctx, useCopyTimeout)
	}
	base, start, err := c.cloneOnto(tctx, env, cloneURL, tmp, made.Copied, restoring)
	cancel()
	if err != nil && made.Copied && ctx.Err() == nil && !IsEnvironmentFailure(err.Error()) {
		// Whatever is wrong with the copy, or was with GitHub just then, a download decides.
		c.logf("the saved copy did not serve, downloading: %v", err)
		made.Copied, made.Fallback = false, Redact(err.Error())
		base, start, err = c.cloneOnto(ctx, env, cloneURL, tmp, false, restoring)
	}
	if c.SavedCopy != "" {
		_ = os.RemoveAll(filepath.Join(c.Work, RepoCopyDir))
	}
	st.Base = base
	if err != nil {
		return st, err
	}
	made.Seconds = time.Since(began).Seconds()
	st.Checkout = made
	if restoring {
		c.report(Status{Phase: PhaseRestoring, Repo: repo, Branch: c.Branch, Base: base, Head: m.Head})
		if err := restore(ctx, env, tmp, filepath.Join(c.IO, RestoreName), m); err != nil {
			return st, fmt.Errorf("restoring checkpoint %s: %w", short(m.Head), err)
		}
		st.Restored = m.Head
		// The run started where its checkpoint says; one from before start bases were kept says
		// nothing, which holds its reviews.
		start = ""
		if shaRE.MatchString(m.StartBase) {
			start = m.StartBase
		}
	}
	if err := setStartBase(ctx, env, tmp, start); err != nil {
		return st, err
	}
	if err := applyMergeInputs(ctx, env, tmp, filepath.Join(c.IO, MergeInputsName)); err != nil {
		return st, fmt.Errorf("applying merge inputs: %w", err)
	}
	if err := os.Rename(tmp, repo); err != nil {
		return st, err
	}
	head, err := git(ctx, env, repo, "rev-parse", "HEAD")
	st.Head = head
	return st, err
}

// cloneOnto makes tmp a clone of the repository, from the saved copy or not, settles the run's
// environment and checks out its branch. It returns the base branch and its commit, which the run starts
// from: its environment's, and its sign-off reviews' (startBaseKey).
func (c *Config) cloneOnto(ctx context.Context, env []string, cloneURL, tmp string, copied, restoring bool) (base, start string, err error) {
	if err := os.RemoveAll(tmp); err != nil {
		return "", "", err
	}
	if c.Try {
		err = c.cloneTryCommit(ctx, env, cloneURL, tmp)
	} else if copied {
		err = c.copiedCheckout(ctx, env, cloneURL, tmp)
	} else {
		_, err = git(ctx, env, c.Work, "clone", "--filter=blob:none", "--no-checkout", "--", cloneURL, tmp)
	}
	if err != nil {
		return "", "", err
	}
	if base = c.Base; base == "" {
		ref, err := git(ctx, env, tmp, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
		if err != nil {
			return "", "", fmt.Errorf("origin has no default branch: %w", err)
		}
		base = strings.TrimPrefix(ref, "origin/")
	}
	if start, err = git(ctx, env, tmp, "rev-parse", "--verify", "refs/remotes/origin/"+base+"^{commit}"); err != nil {
		return base, "", err
	}
	if err := c.pinEnvironment(ctx, env, tmp, start, restoring); err != nil {
		return base, "", err
	}
	branch := c.Branch
	if branch == "" { // a shell's: the base branch itself
		branch = base
	}
	checkout := []string{"checkout", "--no-track", "-B", branch, "refs/remotes/origin/" + base}
	if copied {
		// With the data here, writing the files is most of the start: half the time with four at it.
		checkout = append([]string{"-c", "checkout.workers=4"}, checkout...)
	}
	_, err = git(ctx, env, tmp, checkout...)
	return base, start, err
}

// makeSecretDir makes the run's private secret directory 0700, or tightens an existing one to 0700;
// anything but a directory there (a symlink included) fails the run. `intelligence secret` checks
// it again, with where it is, before every fetch into it.
func makeSecretDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("the run's secret directory: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("the run's secret directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("the run's secret directory %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("the run's secret directory: %w", err)
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// readRestore reads the checkpoint the host left in io/restore, if any.
func readRestore(ioDir string) (Meta, bool, error) {
	var m Meta
	b, err := os.ReadFile(filepath.Join(ioDir, RestoreName, MetaName))
	if errors.Is(err, os.ErrNotExist) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if err := json.Unmarshal(b, &m); err != nil || !shaRE.MatchString(m.Head) {
		return m, false, errors.New("the restore checkpoint's meta.json is not a checkpoint")
	}
	if m.Branch != "" && !ValidBranch(m.Branch) {
		return m, false, errors.New("the restore checkpoint names a bad branch")
	}
	return m, true, nil
}

// restoredBase is the base commit of the checkpoint the run was restored from (io/restore), if
// any: a sign-off's review holds the change when origin's base branch no longer contains it.
func restoredBase(ioDir string) []string {
	m, ok, err := readRestore(ioDir)
	if err != nil || !ok || m.BaseCommit == "" {
		return nil
	}
	return []string{m.BaseCommit}
}

// checkFile checks that name has f's size and SHA-256.
func checkFile(name string, f *File) error {
	fh, err := os.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return err
	}
	if n != f.Bytes || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("%s does not match its checksum", filepath.Base(name))
	}
	return nil
}

// restore moves repo's run branch to the checkpoint's head (from its bundle, or already on origin)
// and applies its uncommitted changes.
func restore(ctx context.Context, env []string, repo, dir string, m Meta) error {
	if m.Bundle != nil {
		b := filepath.Join(dir, BundleName)
		if err := checkFile(b, m.Bundle); err != nil {
			return err
		}
		if _, err := git(ctx, env, repo, "bundle", "verify", "--quiet", b); err != nil {
			return err
		}
		if _, err := git(ctx, env, repo, "-c", "gc.auto=0", "-c", "maintenance.auto=false", "fetch", "--no-tags", "--", b, "HEAD"); err != nil {
			return err
		}
	} else if _, err := git(ctx, env, repo, "cat-file", "-e", m.Head+"^{commit}"); err != nil {
		if _, ferr := git(ctx, env, repo, "-c", "gc.auto=0", "-c", "maintenance.auto=false", "fetch", "--no-tags", "origin", m.Head); ferr != nil {
			return fmt.Errorf("the checkpoint's head is not on origin and it has no bundle: %w", ferr)
		}
	}
	if _, err := git(ctx, env, repo, "reset", "--hard", m.Head); err != nil {
		return err
	}
	if m.Diff != nil {
		d := filepath.Join(dir, DiffName)
		if err := checkFile(d, m.Diff); err != nil {
			return err
		}
		if _, err := git(ctx, env, repo, "apply", "--binary", "--whitespace=nowarn", d); err != nil {
			return err
		}
	}
	return nil
}

// WriteCheckpoint writes repo's checkpoint to out: a bundle of HEAD's commits that origin/<base>
// lacks (none when there are none), the uncommitted changes including untracked files as a binary
// diff (none when clean), and meta.json with the change a sign-off reviews (reviewChange: from
// the merge base, with earlier base commits the run had, which origin/<base> must still contain).
// The checkout and its index are left as they were.
func WriteCheckpoint(ctx context.Context, env []string, repo, base, out string, earlier ...string) (Meta, error) {
	env = asPushed(env)
	var m Meta
	if err := os.RemoveAll(out); err != nil {
		return m, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return m, err
	}
	head, err := git(ctx, env, repo, "rev-parse", "HEAD")
	if err != nil {
		return m, err
	}
	m.Head, m.Base = head, base
	m.Branch, _ = git(ctx, env, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if base == "" {
		if ref, err := git(ctx, env, repo, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
			m.Base = strings.TrimPrefix(ref, "origin/")
		}
	}
	since := []string{}
	if m.Base != "" {
		if bc, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+m.Base); err == nil {
			m.BaseCommit = bc
			since = []string{"--not", bc}
			m.Landed = newestLanded(func(args ...string) (string, error) { return git(ctx, env, repo, args...) }, bc)
		}
	}
	count, err := git(ctx, env, repo, append([]string{"rev-list", "--count", "HEAD"}, since...)...)
	if err != nil {
		return m, err
	}
	if count != "0" {
		b := filepath.Join(out, BundleName)
		if _, err := git(ctx, env, repo, append([]string{"bundle", "create", b, "HEAD"}, since...)...); err != nil {
			return m, err
		}
		if m.Bundle, err = fileOf(b); err != nil {
			return m, err
		}
	}
	// Collect working files with the checkout's excludes and clean filters.
	// Keep the index self-contained for the separate review below.
	index := filepath.Join(out, ".index")
	defer func() { _ = os.Remove(index) }()
	collect := withEnv(env, "GIT_INDEX_FILE="+index)
	for _, args := range [][]string{{"read-tree", head}, {"add", "--all"}} {
		opts := []string{"-c", "core.splitIndex=false", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull}
		if _, err := git(ctx, collect, repo, append(opts, args...)...); err != nil {
			return m, err
		}
	}
	if err := fetchReviewed(ctx, collect, repo, "diff-index", "--cached", "-z", "--raw", "--no-renames", head); err != nil {
		return m, err
	}
	// The isolated reader shares the object store and the throwaway index.
	// Committed changes are always read directly from the published trees.
	view, cleanup, err := reviewGit(ctx, env, repo)
	if err != nil {
		return m, err
	}
	defer cleanup()
	view = withEnv(view, "GIT_INDEX_FILE="+index)
	diff, err := gitBytes(ctx, view, envOf(view, "GIT_DIR"), "--attr-source="+head, "diff", "--cached", "--binary", "--no-color", "--no-ext-diff", "--ignore-submodules=none", head)
	start, startErr := readStartBase(ctx, env, repo)
	if startErr == nil && shaRE.MatchString(start) {
		m.StartBase = start
	}
	if err == nil && m.BaseCommit != "" {
		m.Change, err = reviewChange(ctx, env, view, repo, "origin/"+m.Base, head, m.BaseCommit, start, startErr, earlier)
	}
	if err != nil {
		return m, err
	}
	if len(diff) > 0 {
		d := filepath.Join(out, DiffName)
		if err := os.WriteFile(d, diff, 0o600); err != nil {
			return m, err
		}
		if m.Diff, err = fileOf(d); err != nil {
			return m, err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	return m, writeFileAtomic(filepath.Join(out, MetaName), b, 0o600)
}

// appendChange reads one range into the checkpoint's shared file and line budgets.
// An empty tip means the throwaway index with the working tree on top of head.
func appendChange(ctx context.Context, env []string, repo, base, tip string, d *signoff.Diff) error {
	diff := func(attrs string, args ...string) ([]byte, error) {
		cmd := []string{"--attr-source=" + attrs, "diff", "-M", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=none"}
		cmd = append(cmd, args...)
		if tip == "" {
			cmd = append(cmd, "--cached", base)
		} else {
			cmd = append(cmd, base, tip)
		}
		return gitBytes(ctx, env, repo, append(cmd, "--")...)
	}
	status, err := diff(d.Head, "-z", "--name-status")
	if err != nil {
		return err
	}
	if len(status) == 0 {
		return nil
	}
	byPath := map[string]int{}
	for f := strings.Split(strings.TrimSuffix(string(status), "\x00"), "\x00"); len(f) >= 2; {
		file := signoff.File{Status: f[0][:1], Path: f[1], Uncommitted: tip == ""}
		f = f[2:]
		if (file.Status == "R" || file.Status == "C") && len(f) >= 1 {
			file.OldPath, file.Path, f = file.Path, f[0], f[1:]
		}
		if len(d.Files) == signoff.MaxFiles {
			d.Truncated = true
			break
		}
		byPath[file.Path] = len(d.Files)
		d.Files = append(d.Files, file)
	}
	// Review needs both Git's default content detection and the committed
	// attributes. A binary result from either is conclusive.
	empty, err := git(ctx, env, repo, "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return err
	}
	for _, source := range []string{empty, d.Head} {
		numstat, err := diff(source, "-z", "--numstat")
		if err != nil {
			return err
		}
		readNumstat(d, byPath, numstat)
	}
	patch, err := diff(d.Head, "-U0")
	if err != nil {
		return err
	}
	var added strings.Builder
	added.WriteString(d.Added)
	for line := range strings.SplitSeq(string(patch), "\n") {
		keep := strings.HasPrefix(line, "+")
		if strings.HasPrefix(line, "+++ ") && strings.HasSuffix(line, "/dev/null") {
			keep = false
		}
		if !keep {
			continue
		}
		if added.Len()+len(line)+1 > signoff.MaxAddedBytes {
			d.Truncated = true
			break
		}
		added.WriteString(line)
		added.WriteByte('\n')
	}
	d.Added = added.String()
	return nil
}

func readNumstat(d *signoff.Diff, byPath map[string]int, numstat []byte) {
	for rest := string(numstat); rest != ""; {
		var rec string
		rec, rest, _ = strings.Cut(rest, "\x00")
		counts := strings.SplitN(rec, "\t", 3)
		if len(counts) != 3 {
			continue
		}
		name := counts[2]
		if name == "" { // a rename: its old path, then its new one
			_, rest, _ = strings.Cut(rest, "\x00")
			name, rest, _ = strings.Cut(rest, "\x00")
		}
		i, ok := byPath[name]
		if !ok {
			continue
		}
		if counts[0] == "-" {
			d.Files[i].Binary = true
			d.Files[i].Added, d.Files[i].Deleted = 0, 0
		} else if !d.Files[i].Binary {
			_, _ = fmt.Sscan(counts[0], &d.Files[i].Added)
			_, _ = fmt.Sscan(counts[1], &d.Files[i].Deleted)
		}
	}
}

func gitBytes(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args[:min(1, len(args))], ""), err, Redact(strings.TrimSpace(errb.String())))
	}
	return out, nil
}

func fileOf(name string) (*File, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	return &File{Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// ReadMeta reads a checkpoint's meta.json from dir.
func ReadMeta(dir string) (Meta, error) {
	var m Meta
	b, err := readGuestResult(dir, MetaName, maxGuestFile)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil || !shaRE.MatchString(m.Head) {
		return m, errors.New("not a checkpoint's meta.json")
	}
	for _, f := range []*File{m.Bundle, m.Diff} {
		if f != nil && (f.Bytes <= 0 || !sha256RE.MatchString(f.SHA256)) {
			return m, errors.New("a checkpoint file has no size or checksum")
		}
	}
	return m, nil
}

// bridge serves sock and forwards each connection to the address upstream() names at that moment
// ("tcp" or "unix"): the host dials the run's Paseo daemon, which listens only inside the
// container, through it. It stops when ctx ends.
func bridge(ctx context.Context, sock string, upstream func() (network, addr string, err error)) error {
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return err
	}
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				network, a, err := upstream()
				if err != nil {
					return
				}
				var d net.Dialer
				up, err := d.DialContext(ctx, network, a)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				done := make(chan struct{})
				go func() {
					_, _ = io.Copy(up, c)
					if t, ok := up.(interface{ CloseWrite() error }); ok {
						_ = t.CloseWrite()
					}
					close(done)
				}()
				_, _ = io.Copy(c, up)
				_ = c.Close()
				<-done
			}()
		}
	}()
	return nil
}

// paseoUpstream is where the bridge reaches the daemon in home (paseo.LocalEndpoint): its owner
// socket (Paseo 0.22 and later) or its TCP listener on loopback.
func paseoUpstream(home string) (network, addr string, err error) {
	e, err := paseo.LocalEndpoint(home)
	if err != nil {
		return "", "", err
	}
	if e.Socket != "" {
		return "unix", e.Socket, nil
	}
	return "tcp", e.Addr, nil
}

// waitPaseo waits within the given time for the daemon in home to say how it takes its owner, and
// returns the credential the host sends over the bridge: the local credential, or "" for an owner
// socket, which needs none.
func waitPaseo(ctx context.Context, home string, within time.Duration) (string, error) {
	deadline := time.Now().Add(within)
	for {
		e, err := paseo.LocalEndpoint(home)
		if err == nil && (e.Socket != "" || e.Token != "") {
			return e.Token, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("an empty local credential")
			}
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// GatewayToken is the run's current gateway token, as the host writes it to io/gateway.json.
type GatewayToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// readGateway reads io/gateway.json ("" when the host gave none).
func readGateway(ioDir string) (GatewayToken, error) {
	var g GatewayToken
	b, err := os.ReadFile(filepath.Join(ioDir, GatewayName))
	if errors.Is(err, os.ErrNotExist) {
		return g, nil
	}
	if err != nil {
		return g, err
	}
	if err := json.Unmarshal(b, &g); err != nil || (g.Token != "" && (!strings.HasPrefix(g.Token, "igt_") ||
		strings.ContainsAny(g.Token, " \t\r\n\"'\\$`"))) {
		return GatewayToken{}, errors.New("io/gateway.json holds no gateway token")
	}
	return g, nil
}

// paseoEnv is the environment the Paseo daemon (and so every agent) starts with: the run's HOME,
// the agent socket and, with a gateway, the relay (serveRelay) and its placeholder for
// intelligence-runtime-env to render the logins from. It never holds the gateway token itself:
// an agent's environment is fixed when it starts, and the host renews the token in
// io/gateway.json. No PDW settings but the run's own: with the pdw route, the pdw CLI at the
// gateway's /pdw/ route through the relay, which swaps the placeholder for the gateway token, and
// the gateway that for the run's PDW child token (the secret broker's pdw engine).
func (c *Config) paseoEnv() []string {
	set := []string{"HOME=" + c.home(), EnvAgentSock + "=" + filepath.Join(c.IO, AgentSockName), EnvRunID + "=" + c.RunID,
		EnvWork + "=" + c.Work, EnvIO + "=" + c.IO}
	if envOf(c.environ(), EnvBotTurnID) != "" || envOf(c.environ(), envStandby) == "on" {
		set = append(set, "NODE_COMPILE_CACHE=/opt/paseo-cache")
	}
	if c.SecretDir != "" {
		set = append(set, EnvSecretDir+"="+c.SecretDir)
	}
	var env []string
	for _, kv := range c.environ() {
		if !strings.HasPrefix(kv, "PDW_") {
			env = append(env, kv)
		}
	}
	// The repository's own values first: none can take the place of what the run sets below.
	env = checkEnvironment{Env: c.environment.forChecks().Env}.apply(env)
	if c.relay == "" {
		return c.withServiceNames(withEnv(env, set...))
	}
	relay := "http://" + c.relay
	noProxy := loopbackNoProxy(envOf(c.environ(), "NO_PROXY"))
	set = append(set, "INTELLIGENCE_GATEWAY_URL="+relay, "INTELLIGENCE_GATEWAY_PROXY="+c.relay,
		"INTELLIGENCE_RUN_TOKEN="+RelayPlaceholder, fmt.Sprintf("INTELLIGENCE_RUN_TOKEN_EXPIRES_AT=%d", c.now().Add(relayLoginLife).Unix()),
		"NO_PROXY="+noProxy, "no_proxy="+noProxy,
		// intelligence ssh (the gateway's /ssh/ route) and the workflow's proxy secrets
		// ($INTELLIGENCE_SECRETS_URL/<name>/<path>), through the relay like every gateway call.
		EnvSSHURL+"="+relay+"/ssh", EnvSecretsURL+"="+relay+"/secrets",
		// Paseo overlays each launch's --env on these defaults, so a checker can request 5m.
		promptcache.MainEnv+"="+promptcache.Long, promptcache.SubagentEnv+"="+promptcache.Short)
	if c.PDW {
		set = append(set, c.pdwEnv()...)
	}
	return c.withServiceNames(withEnv(env, set...))
}

// pdwEnv points a pdw CLI at the gateway's /pdw/ route through the relay.
func (c *Config) pdwEnv() []string {
	return []string{"PDW_API_URL=http://" + c.relay + "/pdw", "PDW_SECRET_TOKEN=" + RelayPlaceholder, "PDW_CLIENT_NAME=" + PDWClientName, "PDW_NO_AUTO_UPDATE=1"}
}

// The relay's SSH and secrets routes, as a run container's agents find them.
const (
	EnvSSHURL     = sshaccess.EnvSSHURL
	EnvSecretsURL = "INTELLIGENCE_SECRETS_URL"
)

// RelayPlaceholder is the gateway token a run container's Paseo daemon, and so every agent, holds
// (INTELLIGENCE_RUN_TOKEN, PDW_SECRET_TOKEN): not a secret, and the same for the container's life.
// The agents reach the gateway only through the runner's loopback relay (serveRelay), which
// replaces it with the token io/gateway.json holds when each request arrives, so the host's
// renewals reach agents started before them as well as after.
const RelayPlaceholder = "igt_run-gateway-relay"

// relayLoginLife is how long the placeholder logins the runtime image writes from it say they
// last: the relay supplies the real token, so the CLIs must never try to refresh it themselves.
const relayLoginLife = 365 * 24 * time.Hour

// errNoGatewayToken is the relay's refusal when io/gateway.json holds no usable token.
var errNoGatewayToken = errors.New("the run has no usable gateway token right now (io/gateway.json)")

// gatewayToken is the current token in io/gateway.json, read anew for each request through the
// relay: a missing, empty, malformed or expired one is refused, so it reaches no upstream.
func (c *Config) gatewayToken(context.Context) (string, error) {
	g, err := readGateway(c.IO)
	if err != nil || g.Token == "" || (!g.ExpiresAt.IsZero() && !c.now().Before(g.ExpiresAt)) {
		return "", errNoGatewayToken
	}
	return g.Token, nil
}

// serveRelay serves the gateway relay (gatewayrelay.Relay) on the container's loopback, in front
// of the gateway's provider routes (INTELLIGENCE_GATEWAY_URL) and CONNECT port
// (INTELLIGENCE_GATEWAY_PROXY), until stop. It returns its address, or "" when the container has
// no gateway.
func (c *Config) serveRelay() (addr string, stop func(), err error) {
	raw := strings.TrimRight(envOf(c.environ(), "INTELLIGENCE_GATEWAY_URL"), "/")
	if raw == "" {
		return "", func() {}, nil
	}
	gw, err := url.Parse(raw)
	if err != nil || (gw.Scheme != "https" && gw.Scheme != "http") || gw.Host == "" {
		return "", nil, errors.New("INTELLIGENCE_GATEWAY_URL is not an http or https URL")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("the gateway relay: %w", err)
	}
	relay := &gatewayrelay.Relay{Gateway: gw, Proxy: envOf(c.environ(), "INTELLIGENCE_GATEWAY_PROXY"), Token: c.gatewayToken,
		Logf: func(format string, args ...any) { c.logf(format, args...) }}
	srv := &http.Server{Handler: relay, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// logf writes a line to stderr with any token redacted.
func (c *Config) logf(format string, args ...any) {
	if c.quiet {
		return
	}
	_, _ = fmt.Fprintln(os.Stderr, "intelligence runner: "+Redact(fmt.Sprintf(format, args...)))
}

// loopbackNoProxy is noProxy with loopback in it, so the agents reach the relay directly rather
// than through it as their proxy.
func loopbackNoProxy(noProxy string) string {
	have := map[string]bool{}
	var out []string
	for _, h := range strings.Split(noProxy, ",") {
		if h = strings.TrimSpace(h); h != "" && !have[h] {
			have[h] = true
			out = append(out, h)
		}
	}
	for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
		if !have[h] {
			out = append(out, h)
		}
	}
	return strings.Join(out, ",")
}

// PDWStartupCall is how an agent reads the start-here skill at startup, as a V1 host's agents are
// told to in their own user-level instructions.
const PDWStartupCall = `pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'`

// PDWHowToRead is how an agent reads start-here in a run: with the guest pdw CLI exactly as
// written, which reaches PDW through the run's own route, once, whole. A live run read it with a
// direct HTTP request, saw only excerpts and checked its closing line apart; this says not to.
const PDWHowToRead = "Run it with the pdw CLI exactly as written (not curl or another HTTP client, and not PDW_API_URL directly), " +
	"once, and read its output whole and unpiped: no head, cut, tail, wc, grep or excerpt, and no separate check of its last line " +
	"(the output ends with 'End of start-here.')."

// PDWRefusals is what a run's agents are told about their pdw: it is set up for the run's own
// route, needs no credential, and what PDW's refusals through it mean (the gateway's error types,
// which pdw prints with exit status 1). A pending approval refuses every call until the owner
// decides, so retrying in a loop only adds refusals.
const PDWRefusals = "This run's pdw is already set up: it reaches PDW only through the run's own gateway route, " +
	"with the access the workflow's owner granted. It needs no login: never ask for a PDW token, and never use a host's PDW login, " +
	"its MCP connection or a credential from anywhere else; grants and approvals are the owner's, in the workflow's PDW access, " +
	"never yours to ask for or change. If a pdw call fails with intelligence_approval_pending, the owner has not approved PDW for " +
	"this run yet, and every call is refused until they decide: do not retry it in a loop; carry on with work that needs no PDW, " +
	"try once more only before a later step or worker that needs it, and say so in your report. If it fails with " +
	"intelligence_forbidden (denied, not granted, or a write the run's access refuses) or intelligence_not_configured, do not retry: " +
	"carry on without PDW and say what you could not read."

// PDWStartup is the startup reminder a run with the pdw route writes into its agents' user-level
// instructions (StartupFiles): what a V1 host's own instructions tell its agents, for this run's pdw.
const PDWStartup = "# Startup in this Intelligence run\n\n" +
	"At your first substantive turn, read the start-here skill once: `" + PDWStartupCall + "`. " + PDWHowToRead +
	" Skip it on later turns of the same session (if 'End of start-here.' is already in your context) and when you are a " +
	"sub-agent with a narrow, self-contained brief such as a gate check or review. Skills are MCP-only; there is no sk CLI.\n\n" +
	PDWRefusals + "\n"

// StartupFiles are where, under HOME, Claude Code, Codex and Antigravity read their user-level
// instructions at every start.
var StartupFiles = []string{".claude/CLAUDE.md", ".codex/AGENTS.md", ".gemini/GEMINI.md"}

// writeStartup writes PDWStartup into each of StartupFiles under home, replacing an older copy (a
// restarted container keeps its home).
func writeStartup(home string) error {
	for _, f := range StartupFiles {
		name := filepath.Join(home, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}
		if err := writeFileAtomic(name, []byte(PDWStartup), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// PDWClientName is the client name a run container's pdw CLI sends (the gateway replaces it with
// the run's PDW child's own).
const PDWClientName = "intelligence-run"

func (c *Config) startPaseo(ctx context.Context, home string, env []string) error {
	if c.StartPaseo != nil {
		return c.StartPaseo(ctx, home, env)
	}
	cmd := exec.CommandContext(ctx, c.RuntimeEnv, "paseo", "daemon", "start", "--home", home)
	cmd.Env, cmd.Dir = env, c.Work
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run()
}

func (c *Config) stopPaseo(ctx context.Context, home string, env []string) error {
	if c.StopPaseo != nil {
		return c.StopPaseo(ctx, home, env)
	}
	cmd := exec.CommandContext(ctx, "paseo", "daemon", "stop", "--home", home)
	cmd.Env, cmd.Dir = env, c.Work
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run()
}

// writeStartup tells the run's agents, as a host's are told, to read start-here through their pdw.
func (c *Config) writeStartup() error {
	if !c.PDW {
		return nil
	}
	if err := writeStartup(c.home()); err != nil {
		return fmt.Errorf("the agents' startup instructions: %w", err)
	}
	return nil
}

// Supervise is the container's life: prepare the checkout, start the Paseo daemon and bridge it to
// IO/paseo.sock, report ready, and when ctx ends (SIGTERM) stop the daemon and write the last
// checkpoint to IO/collect. It returns the error that failed the run, after reporting it.
func Supervise(ctx context.Context, c *Config) error {
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		return err
	}
	fail := func(err error) error {
		c.report(Status{Phase: PhaseFailed, Branch: c.Branch, Error: err.Error()})
		return err
	}
	// First of all: nothing of the repository's or of the run's agents' has run here yet.
	if err := c.takeProof(); err != nil {
		return fail(err)
	}
	st, err := Prepare(ctx, c)
	if err != nil {
		return fail(err)
	}
	if err := c.writeStartup(); err != nil {
		return fail(err)
	}
	if err := c.readyEnvironment(ctx, &st); err != nil {
		return fail(err)
	}
	if c.Try {
		st.Phase = PhaseReady
		c.report(st)
		if c.TryChecks {
			<-ctx.Done()
		}
		return nil
	}
	home := filepath.Join(c.Work, ".paseo")
	var env []string
	if c.Paseo {
		st.Phase = PhaseStarting
		c.report(st)
		addr, stopRelay, err := c.serveRelay()
		if err != nil {
			return fail(err)
		}
		defer stopRelay()
		c.relay = addr
		if err := c.originThroughGateway(ctx); err != nil {
			return fail(fmt.Errorf("making origin the gateway: %w", err))
		}
		env = c.paseoEnv()
		var cleanup func()
		env, cleanup = reviewGoPath(c, env)
		defer cleanup()
		if envOf(c.environ(), envStandby) == "on" {
			// The container's temporary filesystem is noexec.
			path, err := standbyProviders(c.Work, envOf(env, "PATH"))
			if err != nil {
				return fail(err)
			}
			env = withEnv(env, "PATH="+path)
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			return fail(err)
		}
		if err := writeClaudeModels(c.IO, home); err != nil {
			return fail(fmt.Errorf("the Paseo daemon's Claude models: %w", err))
		}
		if err := c.servePaseo(ctx, home, env); err != nil {
			return fail(err)
		}
		if err := bridge(ctx, filepath.Join(c.IO, PaseoSockName), func() (string, string, error) { return paseoUpstream(home) }); err != nil {
			return fail(fmt.Errorf("serving the Paseo socket: %w", err))
		}
	}
	if envOf(c.environ(), envStandby) == "on" {
		st.Phase = phaseStandby
		c.report(st)
		if !c.awaitStandby(ctx) {
			return nil
		}
		st.Branch = c.Branch
	}
	st.Phase = PhaseReady
	c.report(st)
	if c.Paseo {
		c.keepPaseo(ctx, home, env, &st)
	}
	<-ctx.Done()

	// Collect: at most two minutes, on a context of its own since ctx is done.
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	st.Phase = PhaseCollecting
	c.report(st)
	if c.Paseo {
		sctx, scancel := context.WithTimeout(cctx, 30*time.Second)
		_ = c.stopPaseo(sctx, home, env)
		scancel()
	}
	if st.Repo != "" {
		m, err := WriteCheckpoint(cctx, c.gitEnv(), st.Repo, st.Base, filepath.Join(c.IO, CollectDir), restoredBase(c.IO)...)
		if err != nil {
			return fail(fmt.Errorf("the last checkpoint: %w", err))
		}
		st.Head = m.Head
	}
	st.Phase = PhaseStopped
	c.report(st)
	return nil
}

func gateReviewed(getenv func(string) string) []string {
	if v := strings.TrimSpace(getenv(GateReviewedEnv)); v != "" {
		return strings.Split(v, ",")
	}
	return nil
}

// gatePassed is the checks' commands in GatePassedEnv, none when it cannot be read: then all run.
func gatePassed(getenv func(string) string) []string {
	var runs []string
	_ = json.Unmarshal([]byte(getenv(GatePassedEnv)), &runs)
	return runs
}

// Main is `intelligence runner [checkpoint [--out DIR]]`, with ctx ending on SIGTERM. It returns
// the exit code.
func Main(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return mainWith(ctx, args, getenv, nil, stdout, stderr)
}

// mainWith is Main with environ in place of the process's own environment (tests), nil for that.
func mainWith(ctx context.Context, args []string, getenv func(string) string, environ []string, stdout, stderr io.Writer) int {
	if len(args) >= 1 && args[0] == "train" {
		return mainTrain(ctx, args[1:], getenv, environ, stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "bot-gate" {
		return mainBotGate(ctx, args[1:], getenv, environ, stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "shell" {
		return mainShell(ctx, args[1:], getenv, environ, os.Stdin, stdout, stderr)
	}
	c, err := ConfigFromEnv(getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "intelligence runner: "+err.Error())
		return 2
	}
	c.Stdout, c.Environ = stdout, environ
	for _, k := range []string{EnvCheckEnvironment, LandEnvironmentEnv, LandChecksEnv, LandSignoffEnv} {
		if v := getenv(k); v != "" {
			c.Environ = withEnv(c.environ(), k+"="+v)
		}
	}
	switch {
	case len(args) == 1 && args[0] == "box":
		if err := runPersonal(ctx, &c); err != nil {
			c.report(Status{Phase: PhaseFailed, Error: "personal box startup failed"})
			return 1
		}
		return 0
	case len(args) == 0:
		if err := keepMemoryPrivate(); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner: "+err.Error())
			return 1
		}
		if err := Supervise(ctx, &c); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner: "+err.Error())
			return 1
		}
		return 0
	case args[0] == "checkpoint":
		out := filepath.Join(c.IO, CheckpointDir)
		switch {
		case len(args) == 3 && args[1] == "--out" && filepath.IsAbs(args[2]):
			out = filepath.Clean(args[2])
		case len(args) != 1:
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner checkpoint [--out ABSOLUTE_DIR]")
			return 2
		}
		_, name, _ := CloneURL(c.Repo)
		m, err := WriteCheckpoint(ctx, c.gitEnv(), filepath.Join(c.Work, name), c.Base, out, restoredBase(c.IO)...)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner checkpoint: "+err.Error())
			return 1
		}
		b, _ := json.Marshal(m)
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case args[0] == "head" && len(args) == 1:
		head, err := mainHead(ctx, &c)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner head: "+err.Error())
			return 1
		}
		_, _ = fmt.Fprintln(stdout, head)
		return 0
	case args[0] == "try-commit":
		var from string
		if len(args) == 7 && args[3] == "--base" && shaRE.MatchString(args[4]) {
			from, args = args[4], slices.Delete(slices.Clone(args), 3, 5)
		}
		if len(args) != 5 || args[1] != "--sha" || !shaRE.MatchString(args[2]) || args[3] != "--out" || !filepath.IsAbs(args[4]) {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner try-commit --sha COMMIT_ID [--base COMMIT_ID] --out ABSOLUTE_DIR")
			return 2
		}
		if err := mainTryCommit(ctx, &c, args[2], from, filepath.Clean(args[4])); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner try-commit: "+Redact(err.Error()))
			return 1
		}
		return 0
	case args[0] == "setup-change", args[0] == "checks":
		a, ok := ownChecksArgs(args[1:])
		var out []byte
		switch {
		case ok && args[0] == "setup-change":
			var res setupChange
			if res, err = mainSetupChange(ctx, &c, a["--sha"], a["--fetch"] != "", gateReviewed(getenv)); err == nil {
				out, err = json.Marshal(res)
			}
		case ok && a["--base"] != "" && a["--packs"] != "" && a["--run"] != "":
			var res ownChecks
			if res, err = mainOwnChecks(ctx, &c, a["--sha"], a["--base"], a["--packs"], a["--run"]); err == nil {
				out, err = res.fitted()
			}
		default:
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner setup-change --sha COMMIT_ID [--fetch] | "+
				"checks --sha COMMIT_ID --base COMMIT_ID --packs ABSOLUTE_DIR --run gate|land")
			return 2
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner "+args[0]+": "+Redact(err.Error()))
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(out))
		return 0
	case args[0] == "direct-check":
		if len(args) != 5 || args[1] != "--sha" || !shaRE.MatchString(args[2]) || args[3] != "--out" || !filepath.IsAbs(args[4]) {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner direct-check --sha COMMIT_ID --out ABSOLUTE_DIR")
			return 2
		}
		checks, err := directChecksFromEnv(getenv)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner direct-check: "+Redact(err.Error()))
			return 2
		}
		res, err := mainDirectCheck(ctx, &c, args[2], filepath.Clean(args[4]), checks)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner direct-check: "+Redact(err.Error()))
			return 1
		}
		b, _ := json.Marshal(res)
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case args[0] == "gate":
		if len(args) != 5 || args[1] != "--sha" || !shaRE.MatchString(args[2]) || args[3] != "--out" || !filepath.IsAbs(args[4]) {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner gate --sha COMMIT_ID --out ABSOLUTE_DIR")
			return 2
		}
		res, err := mainGate(ctx, &c, args[2], filepath.Clean(args[4]), gateReviewed(getenv), gatePassed(getenv))
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner gate: "+Redact(err.Error()))
			return 1
		}
		b, _ := json.Marshal(res)
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case args[0] == "land":
		sha, attested, out, offer, ok := landArgs(args[1:])
		if !ok {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner land --sha COMMIT_ID [--attested COMMIT_ID] [--push host] --out ABSOLUTE_DIR")
			return 2
		}
		lctx := ctx
		if d, ok := landDeadline(getenv(LandDeadlineEnv)); ok {
			var cancel context.CancelFunc
			lctx, cancel = context.WithDeadline(ctx, d)
			defer cancel()
		}
		res, err := mainLand(lctx, &c, sha, attested, out, offer)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner land: "+Redact(err.Error()))
			return 1
		}
		b, _ := json.Marshal(res)
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case args[0] == "verify":
		sha, base, out, ok := verifyArgs(args[1:])
		if !ok {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner verify --sha COMMIT_ID [--base COMMIT_ID] --out ABSOLUTE_DIR")
			return 2
		}
		res, err := mainVerify(ctx, &c, sha, base, out)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner verify: "+Redact(err.Error()))
			return 1
		}
		b, _ := json.Marshal(res)
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	}
	_, _ = fmt.Fprintln(stderr, "usage: intelligence runner [checkpoint [--out ABSOLUTE_DIR] | head | try-commit --sha COMMIT_ID [--base COMMIT_ID] --out ABSOLUTE_DIR | setup-change --sha COMMIT_ID | checks --sha COMMIT_ID --base COMMIT_ID --packs ABSOLUTE_DIR --run KIND | gate --sha COMMIT_ID --out ABSOLUTE_DIR | "+
		"land --sha COMMIT_ID [--attested COMMIT_ID] [--push host] --out ABSOLUTE_DIR | verify --sha COMMIT_ID [--base COMMIT_ID] --out ABSOLUTE_DIR] "+
		"(a V2 run container's entrypoint command)")
	return 2
}
