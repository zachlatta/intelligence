// Package sandbox manages per-session Docker sandbox containers on a host and provides
// the Paseo provider-command wrapper (`intelligence sandbox exec`) that routes provider CLIs
// into a session's container whenever their working directory belongs to an active sandbox.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

const (
	// DefaultImage is the default Docker image for sandboxed Intelligence sessions.
	DefaultImage = "intelligence-sandbox:latest"
	// DefaultMemoryMB is the default per-sandbox memory limit in MiB.
	DefaultMemoryMB = 4096
	// DefaultCPUs is the default per-sandbox CPU quota.
	DefaultCPUs = 2.0
	// DefaultPIDsLimit caps processes inside a sandbox container.
	DefaultPIDsLimit = 512
	// LabelManaged marks containers created by Intelligence.
	LabelManaged = "intelligence.managed"
	// LabelSandbox records the Intelligence session UUID on a sandbox container.
	LabelSandbox = "intelligence.sandbox"
)

// Capability describes whether this host can run sandboxed sessions.
type Capability struct {
	Available    bool     `json:"available"`
	Runtime      string   `json:"runtime,omitempty"`
	DefaultImage string   `json:"defaultImage,omitempty"`
	Providers    []string `json:"providers,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// Meta is the on-disk record for an active sandbox on the host.
type Meta struct {
	SessionID     string `json:"sessionId"`
	ContainerName string `json:"containerName"`
	ContainerID   string `json:"containerId"`
	Image         string `json:"image"`
	WorkDir       string `json:"workDir"`
	GitCommonDir  string `json:"gitCommonDir,omitempty"`
	// CredentialsDir is the host's broker lease directory, mounted at the same path ("" if none)
	// (with an agent socket, the path its login mirror is mounted at, read-only)
	CredentialsDir string `json:"credentialsDir,omitempty"`
	// LoginMirror is, with an agent socket, the host directory (in the lease directory's RAM) that
	// the container sees at CredentialsDir: each agent's spawn copies its own login into it
	LoginMirror string `json:"loginMirror,omitempty"`
	// AgentSock: made with HOST_SANDBOX_AGENT_SOCK on; the host serves its agent socket
	AgentSock bool      `json:"agentSock,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// CreateOpts configures a new per-session sandbox container.
type CreateOpts struct {
	SessionID string
	WorkDir   string
	Image     string
	MemoryMB  int
	CPUs      float64
}

// RemoveOpts identifies a sandbox container to remove.
type RemoveOpts struct {
	SessionID   string
	ContainerID string
}

// Runner executes external commands (Docker and provider binaries). Tests supply a fake.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	ExecInteractive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) (int, error)
}

type osRunner struct{}

func (osRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (osRunner) ExecInteractive(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) (int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 3 * time.Second
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	return 1, err
}

// Manager creates, inspects, executes in, and removes sandbox containers on the local host.
type Manager struct {
	StateDir        string // default ~/.intelligence/sandboxes
	HomeDir         string // default os.UserHomeDir()
	PaseoConfigPath string // default ~/.paseo/config.json
	DefaultImage    string // default DefaultImage
	AuthProxyURL    string // optional host credential proxy URL (ANTHROPIC_BASE_URL)
	IntelligenceBin string // optional path to host intelligence binary to bind-mount at /usr/local/bin/intelligence
	// CredentialsDir is the host's RAM directory of broker-leased logins: a new sandbox mounts it at
	// the same path, so an agent bound to a login reads its lease there.
	CredentialsDir string
	Runner         Runner // default osRunner{}
	Now            func() time.Time

	// AgentSock (HOST_SANDBOX_AGENT_SOCK=1; default off) makes each new sandbox reach the server
	// through its own agent socket instead of the host key: the host serves the socket, adds the
	// key from KeyFile to that session's routes and refuses the rest. The sandbox then mounts
	// neither ~/.config/intelligence nor the whole lease directory and runs on a bridge network:
	// at the lease directory's path it mounts, read-only, its own login mirror, into which each
	// agent's spawn copies only that agent's login (logins are picked per hire, after the sandbox).
	AgentSock bool
	Server    string       // the server's base URL
	KeyFile   string       // the host key
	Client    *http.Client // reaches the server; default http.DefaultClient

	mu    sync.Mutex
	socks map[string]*agentSock
}

func (m *Manager) runner() Runner {
	if m.Runner != nil {
		return m.Runner
	}
	return osRunner{}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) homeDir() string {
	if m.HomeDir != "" {
		return m.HomeDir
	}
	h, _ := os.UserHomeDir()
	return h
}

func (m *Manager) stateDir() string {
	if m.StateDir != "" {
		return m.StateDir
	}
	return filepath.Join(m.homeDir(), ".intelligence", "sandboxes")
}

func (m *Manager) paseoConfigPath() string {
	if strings.TrimSpace(m.PaseoConfigPath) != "" {
		return strings.TrimSpace(m.PaseoConfigPath)
	}
	return filepath.Join(m.homeDir(), ".paseo", "config.json")
}

func (m *Manager) defaultImage() string {
	if strings.TrimSpace(m.DefaultImage) != "" {
		return strings.TrimSpace(m.DefaultImage)
	}
	return DefaultImage
}

func (m *Manager) resolveIntelligenceBin() string {
	if p := strings.TrimSpace(m.IntelligenceBin); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
		return ""
	}
	if p, err := exec.LookPath("intelligence"); err == nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			return abs
		}
		return p
	}
	if exe, err := os.Executable(); err == nil && filepath.Base(exe) == "intelligence" {
		return exe
	}
	return ""
}

var (
	imageRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,255}$`)
	sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

// ValidateImage checks that image is a safe OCI image reference.
func ValidateImage(image string) error {
	if !imageRe.MatchString(image) {
		return fmt.Errorf("invalid sandbox image %q", image)
	}
	return nil
}

// ContainerName returns the deterministic Docker container name for a session ID.
func ContainerName(sessionID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(sessionID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() >= 12 {
				break
			}
		}
	}
	short := b.String()
	if short == "" {
		short = "session"
	}
	return "intelligence-sbx-" + short
}

// FindGitCommonDir returns the shared .git directory when workDir is a git worktree
// (whose .git is a regular file pointing to gitdir), or "" otherwise.
func FindGitCommonDir(workDir string) string {
	gitFile := filepath.Join(workDir, ".git")
	info, err := os.Stat(gitFile)
	if err != nil || info.IsDir() {
		return ""
	}
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	const prefix = "gitdir:"
	if !strings.HasPrefix(line, prefix) {
		return ""
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(workDir, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	if common, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		rel := strings.TrimSpace(string(common))
		if rel != "" {
			if filepath.IsAbs(rel) {
				return filepath.Clean(rel)
			}
			return filepath.Clean(filepath.Join(gitDir, rel))
		}
	}
	return gitDir
}

// ConfiguredPaseoProviders inspects Paseo's config.json and returns the sorted list of
// provider IDs whose command override routes through `intelligence sandbox exec`.
func ConfiguredPaseoProviders(configPath string) ([]string, error) {
	raw, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var doc struct {
		Agents struct {
			Providers map[string]struct {
				Enabled *bool    `json:"enabled"`
				Command []string `json:"command"`
			} `json:"providers"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", configPath, err)
	}
	var out []string
	for id, cfg := range doc.Agents.Providers {
		if cfg.Enabled != nil && !*cfg.Enabled {
			continue
		}
		if isSandboxExecCommand(cfg.Command) {
			out = append(out, strings.ToLower(strings.TrimSpace(id)))
		}
	}
	sort.Strings(out)
	return out, nil
}

func isSandboxExecCommand(cmd []string) bool {
	if len(cmd) < 3 {
		return false
	}
	base := filepath.Base(strings.TrimSpace(cmd[0]))
	return (base == "intelligence" || strings.HasPrefix(base, "intelligence-")) &&
		cmd[1] == "sandbox" && cmd[2] == "exec"
}

// Probe checks whether Docker is reachable on this host and at least one Paseo provider
// is configured to route through `intelligence sandbox exec`.
func (m *Manager) Probe(ctx context.Context) Capability {
	out, err := m.runner().Run(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return Capability{
			Available:    false,
			DefaultImage: m.defaultImage(),
			Error:        msg,
		}
	}
	providers, perr := ConfiguredPaseoProviders(m.paseoConfigPath())
	if perr != nil {
		return Capability{
			Available:    false,
			Runtime:      "docker",
			DefaultImage: m.defaultImage(),
			Error:        perr.Error(),
		}
	}
	if len(providers) == 0 {
		return Capability{
			Available:    false,
			Runtime:      "docker",
			DefaultImage: m.defaultImage(),
			Error:        "no Paseo providers configured for sandbox; run intelligence sandbox setup-paseo --provider claude",
		}
	}
	return Capability{
		Available:    true,
		Runtime:      "docker",
		DefaultImage: m.defaultImage(),
		Providers:    providers,
	}
}

// Create starts (or reuses) a hardened per-session Docker container bind-mounted at opts.WorkDir
// and records its metadata under StateDir so `intelligence sandbox exec` routes CLIs into it.
func (m *Manager) Create(ctx context.Context, opts CreateOpts) (Meta, error) {
	if !sessionIDRe.MatchString(opts.SessionID) {
		return Meta{}, fmt.Errorf("invalid session id %q", opts.SessionID)
	}
	workDir := filepath.Clean(strings.TrimSpace(opts.WorkDir))
	if !filepath.IsAbs(workDir) || workDir == "/" {
		return Meta{}, fmt.Errorf("sandbox workDir must be a clean absolute path, got %q", opts.WorkDir)
	}
	image := strings.TrimSpace(opts.Image)
	if image == "" {
		image = m.defaultImage()
	}
	if err := ValidateImage(image); err != nil {
		return Meta{}, err
	}
	memMB := opts.MemoryMB
	if memMB <= 0 {
		memMB = DefaultMemoryMB
	}
	cpus := opts.CPUs
	if cpus <= 0 {
		cpus = DefaultCPUs
	}

	name := ContainerName(opts.SessionID)
	gitCommon := FindGitCommonDir(workDir)

	var containerID string
	credsMounted := "" // the lease directory the container mounts
	mirror := ""       // its login mirror, with an agent socket
	agentSock := false // the container mounts an agent socket
	// Idempotency: reuse if container already exists (start it if stopped).
	if out, err := m.runner().Run(ctx, "docker", "inspect", "--format", "{{.Id}} {{.State.Running}}", name); err == nil {
		fields := strings.Fields(strings.TrimSpace(string(out)))
		if len(fields) >= 2 {
			containerID = fields[0]
			if old, err := m.readMeta(opts.SessionID); err == nil {
				credsMounted = old.CredentialsDir
				agentSock = old.AgentSock
				mirror = old.LoginMirror
			}
			if fields[1] != "true" {
				if sout, serr := m.runner().Run(ctx, "docker", "start", name); serr != nil {
					return Meta{}, fmt.Errorf("start existing sandbox %s: %s: %w", name, strings.TrimSpace(string(sout)), serr)
				}
			}
		}
	}

	if containerID == "" {
		home := m.homeDir()
		uid, gid := os.Getuid(), os.Getgid()
		agentSock = m.AgentSock
		network := "host"
		if agentSock {
			network = "bridge" // nothing on the host's loopback, the server's included, without the socket
		}
		args := []string{
			"run", "-d",
			"--name", name,
			"--restart", "unless-stopped",
			"--init",
			"--network", network,
			"--cap-drop", "ALL",
			"--security-opt", "no-new-privileges",
			"--pids-limit", strconv.Itoa(DefaultPIDsLimit),
			"--memory", fmt.Sprintf("%dm", memMB),
			"--cpus", strconv.FormatFloat(cpus, 'f', -1, 64),
			"--user", fmt.Sprintf("%d:%d", uid, gid),
			"--label", LabelManaged + "=true",
			"--label", LabelSandbox + "=" + opts.SessionID,
			"-v", workDir + ":" + workDir + ":rw",
			"-w", workDir,
			"-e", "DISABLE_AUTOUPDATER=1",
		}
		if home != "" {
			args = append(args,
				"-e", "HOME="+home,
				"--tmpfs", fmt.Sprintf("%s:rw,nosuid,uid=%d,gid=%d,mode=0700", home, uid, gid),
			)
		}
		if gitCommon != "" && !isSubpath(workDir, gitCommon) {
			args = append(args, "-v", gitCommon+":"+gitCommon+":rw")
		}
		if bin := m.resolveIntelligenceBin(); bin != "" {
			args = append(args, "-v", bin+":/usr/local/bin/intelligence:ro")
		}
		if agentSock {
			// the agent socket instead of the host key; the login's own directory, not every login's
			dir := m.agentSockDir(opts.SessionID)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return Meta{}, err
			}
			args = append(args, "-v", dir+":"+filepath.Dir(AgentSockPath)+":rw", "-e", AgentSockEnv+"="+AgentSockPath)
			if m.CredentialsDir != "" {
				if st, err := os.Lstat(m.CredentialsDir); err == nil && st.IsDir() {
					dir, err := devboxsecrets.Dir{Path: m.CredentialsDir}.MirrorDir(opts.SessionID)
					if err != nil {
						return Meta{}, fmt.Errorf("sandbox login mirror: %w", err)
					}
					args = append(args, "-v", dir+":"+m.CredentialsDir+":ro")
					credsMounted, mirror = m.CredentialsDir, dir
				}
			}
		} else if home != "" {
			intelCfg := filepath.Join(home, ".config", "intelligence")
			if _, err := os.Stat(intelCfg); err == nil {
				args = append(args, "-v", intelCfg+":"+intelCfg+":ro")
			}
		}
		if m.CredentialsDir != "" && !agentSock {
			if st, err := os.Lstat(m.CredentialsDir); err == nil && st.IsDir() {
				args = append(args, "-v", m.CredentialsDir+":"+m.CredentialsDir+":rw")
				credsMounted = m.CredentialsDir
			}
		}
		if strings.TrimSpace(m.AuthProxyURL) != "" {
			args = append(args,
				"-e", "ANTHROPIC_BASE_URL="+strings.TrimSpace(m.AuthProxyURL),
				"-e", "ANTHROPIC_AUTH_TOKEN=sandbox-proxy-token",
			)
		} else if home != "" {
			// Personal-use mode: bind-mount host provider login state rather than baking credentials into images.
			for _, rel := range []string{".claude", ".claude.json", ".codex"} {
				p := filepath.Join(home, rel)
				if _, err := os.Stat(p); err == nil {
					args = append(args, "-v", p+":"+p+":rw")
				}
			}
		}
		args = append(args, image, "sleep", "infinity")

		out, err := m.runner().Run(ctx, "docker", args...)
		if err != nil {
			return Meta{}, fmt.Errorf("docker run sandbox: %s: %w", strings.TrimSpace(string(out)), err)
		}
		containerID = strings.TrimSpace(string(out))
		if i := strings.LastIndex(containerID, "\n"); i >= 0 {
			containerID = strings.TrimSpace(containerID[i+1:])
		}
	}

	meta := Meta{
		SessionID:      opts.SessionID,
		ContainerName:  name,
		ContainerID:    containerID,
		Image:          image,
		WorkDir:        workDir,
		GitCommonDir:   gitCommon,
		CredentialsDir: credsMounted,
		LoginMirror:    mirror,
		AgentSock:      agentSock,
		CreatedAt:      m.now().UTC(),
	}
	if err := m.writeMeta(meta); err != nil {
		return Meta{}, err
	}
	if agentSock {
		if err := m.serveAgentSock(opts.SessionID); err != nil {
			return Meta{}, err
		}
	}
	return meta, nil
}

// Remove stops and removes the sandbox container and deletes its host metadata.
// It is idempotent: removing an already-gone container succeeds.
func (m *Manager) Remove(ctx context.Context, opts RemoveOpts) error {
	target := strings.TrimSpace(opts.ContainerID)
	var mirror, leases string
	if opts.SessionID != "" {
		meta, err := m.readMeta(opts.SessionID)
		if err == nil {
			mirror, leases = meta.LoginMirror, meta.CredentialsDir
		}
		if err == nil && meta.ContainerName != "" {
			target = meta.ContainerName
		} else if target == "" {
			target = ContainerName(opts.SessionID)
		}
	}
	if target != "" {
		out, err := m.runner().Run(ctx, "docker", "rm", "-f", target)
		if err != nil {
			msg := strings.ToLower(string(out))
			if !strings.Contains(msg, "no such container") && !strings.Contains(msg, "not found") {
				return fmt.Errorf("docker rm %s: %s: %w", target, strings.TrimSpace(string(out)), err)
			}
		}
	}
	if opts.SessionID != "" {
		m.stopAgentSock(opts.SessionID)
		if mirror != "" {
			if err := (devboxsecrets.Dir{Path: leases}).RemoveMirror(mirror); err != nil {
				return fmt.Errorf("wipe sandbox login mirror: %w", err)
			}
		}
		_ = os.RemoveAll(filepath.Join(m.stateDir(), opts.SessionID))
	}
	return nil
}

// List returns all active sandboxes recorded in StateDir.
func (m *Manager) List() ([]Meta, error) {
	entries, err := os.ReadDir(m.stateDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Meta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := m.readMeta(e.Name())
		if err != nil {
			continue
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// LookupByCwd finds the sandbox whose WorkDir contains cwd (choosing the longest match).
func (m *Manager) LookupByCwd(cwd string) (Meta, bool, error) {
	cwd = filepath.Clean(cwd)
	list, err := m.List()
	if err != nil {
		return Meta{}, false, err
	}
	var best Meta
	found := false
	for _, meta := range list {
		if isSubpath(meta.WorkDir, cwd) {
			if !found || len(meta.WorkDir) > len(best.WorkDir) {
				best = meta
				found = true
			}
		}
	}
	return best, found, nil
}

func isSubpath(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	if base == target {
		return true
	}
	if !strings.HasSuffix(base, string(filepath.Separator)) {
		base += string(filepath.Separator)
	}
	return strings.HasPrefix(target, base)
}

func (m *Manager) writeMeta(meta Meta) error {
	dir := filepath.Join(m.stateDir(), meta.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "meta.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "meta.json"))
}

func (m *Manager) readMeta(sessionID string) (Meta, error) {
	b, err := os.ReadFile(filepath.Join(m.stateDir(), sessionID, "meta.json"))
	if err != nil {
		return Meta{}, err
	}
	var meta Meta
	return meta, json.Unmarshal(b, &meta)
}

// forwardEnvExact are environment variables safe to forward into a sandboxed provider CLI.
var forwardEnvExact = map[string]bool{
	"PASEO_AGENT_ID": true,
	// a broker login's credential directory (a path; the sandbox mounts the lease directory)
	"CLAUDE_SECURESTORAGE_CONFIG_DIR": true,
	"CODEX_HOME":                      true,
	"TERM":                            true,
	"COLORTERM":                       true,
	"NO_COLOR":                        true,
	"FORCE_COLOR":                     true,
	"LANG":                            true,
	"LC_ALL":                          true,
	"ANTHROPIC_MODEL":                 true,
	// a devbox agent's US proxy (hostclient.AgentProxyEnv): the sandbox shares the host's network
	"HTTPS_PROXY":        true,
	"https_proxy":        true,
	"HTTP_PROXY":         true,
	"http_proxy":         true,
	"grpc_proxy":         true,
	"NO_PROXY":           true,
	"no_proxy":           true,
	"NODE_USE_ENV_PROXY": true,
}

func shouldForwardEnv(key string) bool {
	if forwardEnvExact[key] {
		return true
	}
	return strings.HasPrefix(key, "CLAUDE_CODE_") || strings.HasPrefix(key, "INTELLIGENCE_")
}

// Exec runs binary with args inside the matching sandbox container when cwd is under an active
// sandbox's WorkDir, or directly on the host otherwise. If the sandbox container has stopped,
// Exec starts it automatically before running docker exec.
func (m *Manager) Exec(ctx context.Context, cwd, binary string, args, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	meta, ok, err := m.LookupByCwd(cwd)
	if err != nil {
		return 1, err
	}
	if !ok {
		return m.runner().ExecInteractive(ctx, stdin, stdout, stderr, binary, args...)
	}
	if out, ierr := m.runner().Run(ctx, "docker", "inspect", "--format", "{{.State.Running}}", meta.ContainerName); ierr == nil {
		if strings.TrimSpace(string(out)) == "false" {
			if sout, serr := m.runner().Run(ctx, "docker", "start", meta.ContainerName); serr != nil {
				return 1, fmt.Errorf("restart stopped sandbox %s: %s: %w", meta.ContainerName, strings.TrimSpace(string(sout)), serr)
			}
		}
	}
	if err := mirrorLogin(meta, env); err != nil {
		return 1, err
	}
	if err := checkCredentialsMounted(meta, env); err != nil {
		return 1, err
	}
	dockerArgs := []string{"exec", "-i", "-w", filepath.Clean(cwd)}
	for _, kv := range env {
		k, _, hasEq := strings.Cut(kv, "=")
		if hasEq && shouldForwardEnv(k) {
			dockerArgs = append(dockerArgs, "-e", kv)
		}
	}
	dockerArgs = append(dockerArgs, meta.ContainerName, binary)
	dockerArgs = append(dockerArgs, args...)
	return m.runner().ExecInteractive(ctx, stdin, stdout, stderr, "docker", dockerArgs...)
}

// SetupPaseoConfig configures Paseo's agents.providers.<provider>.command override in configPath
// so Paseo routes provider launches through `intelligence sandbox exec -- <provider>`.
func SetupPaseoConfig(configPath, intelligenceBin, provider string) error {
	if strings.TrimSpace(intelligenceBin) == "" {
		intelligenceBin = "intelligence"
	}
	if strings.TrimSpace(provider) == "" {
		provider = "claude"
	}
	doc := map[string]any{}
	if raw, err := os.ReadFile(configPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse %s: %w", configPath, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	agents, ok := doc["agents"].(map[string]any)
	if !ok {
		agents = map[string]any{}
		doc["agents"] = agents
	}
	providers, ok := agents["providers"].(map[string]any)
	if !ok {
		providers = map[string]any{}
		agents["providers"] = providers
	}
	prov, ok := providers[provider].(map[string]any)
	if !ok {
		prov = map[string]any{}
		providers[provider] = prov
	}
	prov["command"] = []string{intelligenceBin, "sandbox", "exec", "--", provider}

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return err
	}
	tmp := configPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath)
}
