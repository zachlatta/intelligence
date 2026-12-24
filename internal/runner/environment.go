package runner

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

// A repository's environment (README, Repository environments). A repository says in one committed
// file, .intelligence/environment.yaml, which services its work needs, how a checkout is set up and
// how to tell that it works. A V2 run starts with that done: ParseEnvironment reads the file, the
// host pins it for the run and starts its services (services.go), and the runner runs its setup and
// check before any agent exists (environment_inside.go).

// EnvironmentFile is where a repository declares its environment.
const EnvironmentFile = ".intelligence/environment.yaml"

// AgentsSetup is the script run as the setup of a file with no setup key, when it is executable.
const AgentsSetup = ".agents/setup"

// Limits on what a repository may declare.
const (
	DefaultSetupTimeout = 20 * time.Minute
	MaxSetupTimeout     = 45 * time.Minute
	DefaultCheckTimeout = 5 * time.Minute
	MaxCheckTimeout     = 15 * time.Minute
	DefaultReadyTimeout = time.Minute
	MaxReadyTimeout     = 10 * time.Minute
	// MaxEnvironmentTotal bounds the timeouts together (the services are waited for at once): a
	// start's command lives an hour, and the clone is in it.
	MaxEnvironmentTotal = 50 * time.Minute

	MaxServices            = 8
	DefaultServiceMemoryMB = 512
	MinServiceMemoryMB     = 32
	MaxServiceMemoryMB     = 32 << 10
	MaxServicesMemoryMB    = 64 << 10 // all of a run's services together

	MaxEnvironmentValues = 64 // in env, and in each service's
	maxEnvironmentFile   = 64 << 10
	maxEnvironmentList   = 64      // setup commands, command arguments, packages, inputs, secrets
	maxEnvironmentValue  = 4 << 10 // one value or command
)

type Environment struct {
	Version  int               `json:"version"`
	Services []Service         `json:"services,omitempty"`
	Env      map[string]string `json:"env,omitempty"` // for setup, check, gates and agents; never a secret
	Setup    *EnvSetup         `json:"setup,omitempty"`
	Check    *EnvCommand       `json:"check,omitempty"`
	// Inputs are files whose change makes a saved setup out of date (setupcopy.go); none: the lock files at
	// the top of the checkout.
	Inputs    []string      `json:"inputs,omitempty"`
	Resources *EnvResources `json:"resources,omitempty"`

	// Parsed, checked and recorded, but not applied yet (NotApplied).
	Packages []string `json:"packages,omitempty"`

	// Asked of the secret broker for each run (docs/runtime-and-security.md, Repository secrets); the file grants none.
	Secrets []SecretNeed `json:"secrets,omitempty"`
}

// Service is a container the host starts beside the run's, reachable there by its name.
type Service struct {
	Name     string            `json:"name"`
	Image    string            `json:"image"` // docker.io or ghcr.io, pinned by digest
	Env      map[string]string `json:"env,omitempty"`
	Command  []string          `json:"command,omitempty"` // in place of the image's
	Ready    *EnvCommand       `json:"ready,omitempty"`   // run in the service until it succeeds
	MemoryMB int               `json:"memoryMB"`
}

// EnvCommand is one shell command and how long it may take.
type EnvCommand struct {
	Run            string `json:"run"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
}

// EnvSetup is the commands that make a checkout ready, in order, with one timeout for them all.
type EnvSetup struct {
	Run            []string `json:"run"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
}

// EnvResources is what the repository's runs need of a host, under the names a workflow's own
// resources use.
type EnvResources struct {
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int     `json:"memoryMB,omitempty"`
	DiskGB   int     `json:"diskGB,omitempty"`
}

// SecretNeed names a secret the repository's work needs and why. It has no value of any kind.
type SecretNeed struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// NotApplied are the keys the file sets that nothing acts on yet.
func (e Environment) NotApplied() []string {
	if len(e.Packages) > 0 {
		return []string{"packages"}
	}
	return nil
}

// ServicesMemoryMB is the memory all the services may use, which the scheduler books beside the
// run's own.
func (e Environment) ServicesMemoryMB() int {
	n := 0
	for _, s := range e.Services {
		n += s.MemoryMB
	}
	return n
}

func (e Environment) serviceNames() []string {
	var out []string
	for _, s := range e.Services {
		out = append(out, s.Name)
	}
	return out
}

// timeouts is the longest the services' readiness, the setup and the check may take together.
func (e Environment) timeouts() time.Duration {
	ready := 0
	for _, s := range e.Services {
		if s.Ready != nil {
			ready = max(ready, s.Ready.TimeoutSeconds)
		}
	}
	setup := int(DefaultSetupTimeout / time.Second) // the checkout may have a .agents/setup
	if e.Setup != nil {
		setup = e.Setup.TimeoutSeconds
	}
	check := 0
	if e.Check != nil {
		check = e.Check.TimeoutSeconds
	}
	return time.Duration(ready+setup+check) * time.Second
}

var (
	envKeyRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	serviceNameRE = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,30}[a-z0-9])?$`)
	// serviceImageRE is a public registry's image by digest: a tag beside the digest is allowed.
	serviceImageRE    = regexp.MustCompile(`^(docker\.io|ghcr\.io)(/[a-z0-9]+([._-]+[a-z0-9]+)*){1,6}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@sha256:[0-9a-f]{64}$`)
	serviceRegistryRE = regexp.MustCompile(`^(docker\.io|ghcr\.io)/`)
	packageRE         = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,99}$`)
	secretNameRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,119}$`) // a secret catalog name
	// credentialRE is the shape of well-known tokens and keys, beside Intelligence's own
	// (agenttext): a value that has one is a secret, whatever its key says.
	credentialRE = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-[A-Za-z0-9_-]{20,}|` +
		`AKIA[A-Z0-9]{16}|xox[abprs]-[A-Za-z0-9-]{10,}|AIza[A-Za-z0-9_-]{30,}|-----BEGIN [A-Z ]*PRIVATE KEY`)
)

// writtenCredentialRE is credentialRE for any text of a file, its comments too, where a word may hold what a
// token starts with; and either end of a private key.
var writtenCredentialRE = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|\bsk-[A-Za-z0-9_-]{20,}|` +
	`\bAKIA[A-Z0-9]{16}|\bxox[abprs]-[A-Za-z0-9-]{10,}|\bAIza[A-Za-z0-9_-]{30,}|-----(BEGIN|END) [A-Z ]*PRIVATE KEY`)

// credentialLine is the first line of src that holds a credential or a mark of a private key, 0 for none.
func credentialLine(src string) int {
	for i, line := range strings.Split(src, "\n") {
		if writtenCredentialRE.MatchString(line) || agenttext.Validate(line) != nil {
			return i + 1
		}
	}
	return 0
}

func looksLikeCredential(v string) bool {
	return credentialRE.MatchString(v) || agenttext.Validate(v) != nil
}

// reservedEnv are names env may not set: those the runner, git, the loader and the agents' CLIs
// read for the run's own logins, routes and paths.
var (
	reservedEnv = map[string]bool{"HOME": true, "PATH": true, "USER": true, "SHELL": true, "ENV": true, "BASH_ENV": true, "GOTMPDIR": true,
		"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "NODE_EXTRA_CA_CERTS": true, "NODE_OPTIONS": true, "CLOUD_CODE_URL": true,
		"PDW_API_URL": true, "PDW_SECRET_TOKEN": true, "PDW_CLIENT_NAME": true, "PDW_NO_AUTO_UPDATE": true}
	reservedEnvPrefixes = []string{"INTELLIGENCE_", "ANTHROPIC_", "CLAUDE_", "CODEX_", "OPENAI_", "GEMINI_", "PASEO_", "GIT_", "LD_", "DOCKER_"}
)

// setupKeeps are the reserved names a setup keeps from the runner's own environment: they describe the
// container. It gets no other (setupEnv), so a name reserved for a login is one no setup sees, whatever
// the runner was started with.
var setupKeeps = map[string]bool{"HOME": true, "PATH": true, "USER": true, "SHELL": true, "GOTMPDIR": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "NODE_EXTRA_CA_CERTS": true, "NO_PROXY": true, "no_proxy": true}

func isReservedEnv(k string) bool {
	if reservedEnv[k] || strings.HasSuffix(strings.ToUpper(k), "_PROXY") {
		return true
	}
	return slices.ContainsFunc(reservedEnvPrefixes, func(p string) bool { return strings.HasPrefix(k, p) })
}

// ParseEnvironment reads an environment.yaml. Like ParseGates it takes the small part of YAML such
// a file needs (mappings, lists and one-line scalars, in block or one-line form) and refuses the
// rest, an unknown key included, rather than guess. Its errors name the line and never repeat a
// value that looks like a credential.
func ParseEnvironment(src []byte) (Environment, error) {
	var e Environment
	if len(src) > maxEnvironmentFile {
		return e, fmt.Errorf("%s is over %d KiB", EnvironmentFile, maxEnvironmentFile>>10)
	}
	root, err := parseYAML(string(src))
	if err != nil {
		return e, err
	}
	if root == nil {
		return e, errors.New("the file is empty: it needs version: 1")
	}
	m, err := root.mapping("the file")
	if err != nil {
		return e, err
	}
	if err := m.only("version", "services", "env", "setup", "check", "packages", "inputs", "resources", "secrets"); err != nil {
		return e, err
	}
	v := m.get("version")
	if v == nil {
		return e, errors.New("the file needs version: 1")
	}
	if s, err := v.scalar("version"); err != nil || s != "1" {
		return e, v.errorf("version is 1")
	}
	e.Version = 1
	for _, k := range []struct {
		name string
		read func(*ynode) error
	}{
		{"services", e.readServices},
		{"env", func(n *ynode) (err error) { e.Env, err = n.values("env", true); return err }},
		{"setup", e.readSetup},
		{"check", func(n *ynode) (err error) {
			e.Check, err = n.command("check", DefaultCheckTimeout, MaxCheckTimeout)
			return err
		}},
		{"packages", func(n *ynode) (err error) {
			e.Packages, err = n.strings("packages", "a package's name", packageRE.MatchString)
			return err
		}},
		{"inputs", func(n *ynode) (err error) {
			e.Inputs, err = n.strings("inputs", "a path in the repository", validInput)
			return err
		}},
		{"resources", e.readResources},
		{"secrets", e.readSecrets},
	} {
		if n := m.get(k.name); n != nil {
			if err := k.read(n); err != nil {
				return Environment{}, err
			}
		}
	}
	// The values' own errors name their key; this is of all that is written, comments too.
	if n := credentialLine(string(src)); n != 0 {
		return Environment{}, fmt.Errorf("line %d looks like a credential or a private key: this file holds no secrets, in its comments either", n)
	}
	if total := e.timeouts(); total > MaxEnvironmentTotal {
		return Environment{}, fmt.Errorf("the ready, setup and check timeouts add up to %s, more than %s", total, MaxEnvironmentTotal)
	}
	return e, nil
}

func validInput(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != "." && p != ".." && !strings.HasPrefix(p, "../") && !strings.Contains(p, `\`)
}

func (e *Environment) readServices(n *ynode) error {
	items, err := n.sequence("services")
	if err != nil {
		return err
	}
	if len(items) > MaxServices {
		return n.errorf("%d services, more than %d", len(items), MaxServices)
	}
	seen := map[string]bool{}
	for _, it := range items {
		s, err := readService(it)
		if err != nil {
			return err
		}
		if seen[s.Name] {
			return it.errorf("the name %q is taken", s.Name)
		}
		seen[s.Name] = true
		e.Services = append(e.Services, s)
	}
	if mb := e.ServicesMemoryMB(); mb > MaxServicesMemoryMB {
		return n.errorf("the services' memoryMB is %d in all, more than %d", mb, MaxServicesMemoryMB)
	}
	return nil
}

func readService(it *ynode) (Service, error) {
	s := Service{MemoryMB: DefaultServiceMemoryMB}
	m, err := it.mapping("a service")
	if err != nil {
		return s, err
	}
	if err := m.only("name", "image", "env", "command", "ready", "memoryMB"); err != nil {
		return s, err
	}
	name := m.get("name")
	if name == nil {
		return s, it.errorf("a service needs a name")
	}
	if s.Name, err = name.scalar("name"); err != nil {
		return s, err
	}
	if !serviceNameRE.MatchString(s.Name) || s.Name == "localhost" {
		return s, name.errorf("the name %q: want a host name of lower-case letters, digits and '-', starting with a letter", s.Name)
	}
	image := m.get("image")
	if image == nil {
		return s, it.errorf("%s needs an image", s.Name)
	}
	if s.Image, err = image.scalar("image"); err != nil {
		return s, err
	}
	switch {
	case !serviceRegistryRE.MatchString(s.Image):
		return s, image.errorf("%s: the image must be a public one from docker.io or ghcr.io, named with its registry (docker.io/library/postgres@sha256:...)", s.Name)
	case !serviceImageRE.MatchString(s.Image):
		return s, image.errorf("%s: the image must be pinned by digest (docker.io/library/postgres@sha256:...)", s.Name)
	}
	if n := m.get("env"); n != nil {
		if s.Env, err = n.values("env", false); err != nil {
			return s, err
		}
	}
	if n := m.get("command"); n != nil {
		if s.Command, err = n.strings("command", "an argument", func(string) bool { return true }); err != nil {
			return s, err
		}
	}
	if n := m.get("ready"); n != nil {
		if s.Ready, err = n.command("ready", DefaultReadyTimeout, MaxReadyTimeout); err != nil {
			return s, err
		}
	}
	if n := m.get("memoryMB"); n != nil {
		if s.MemoryMB, err = n.integer("memoryMB", MinServiceMemoryMB, MaxServiceMemoryMB); err != nil {
			return s, err
		}
	}
	return s, nil
}

func (e *Environment) readSetup(n *ynode) error {
	s := &EnvSetup{TimeoutSeconds: int(DefaultSetupTimeout / time.Second)}
	run := n
	if n.kind == yMap {
		if err := n.only("run", "timeout"); err != nil {
			return err
		}
		if t := n.get("timeout"); t != nil {
			d, err := t.duration("timeout", MaxSetupTimeout)
			if err != nil {
				return err
			}
			s.TimeoutSeconds = d
		}
		if run = n.get("run"); run == nil {
			return n.errorf("setup needs run: a list of commands")
		}
	}
	var err error
	s.Run, err = run.strings("setup", "a command", validCommand)
	e.Setup = s
	return err
}

func validCommand(s string) bool { return strings.TrimSpace(s) != "" }

// Only the repository file has these ceilings. A workflow or a service has its own.
const (
	maxEnvironmentCPUs     = 16
	maxEnvironmentMemoryMB = 32 << 10
	maxEnvironmentDiskGB   = 100
)

func (e *Environment) readResources(n *ynode) error {
	if _, err := n.mapping("resources"); err != nil {
		return err
	}
	if err := n.only("cpus", "memoryMB", "diskGB"); err != nil {
		return err
	}
	r := &EnvResources{}
	var err error
	if v := n.get("cpus"); v != nil {
		s, serr := v.scalar("cpus")
		c, perr := strconv.ParseFloat(s, 64)
		if serr != nil || perr != nil || !(c > 0 && c <= maxEnvironmentCPUs) {
			return v.errorf("cpus: want a number over 0, up to %d", maxEnvironmentCPUs)
		}
		r.CPUs = c
	}
	if v := n.get("memoryMB"); v != nil {
		if r.MemoryMB, err = v.integer("memoryMB", 1, maxEnvironmentMemoryMB); err != nil {
			return err
		}
	}
	if v := n.get("diskGB"); v != nil {
		if r.DiskGB, err = v.integer("diskGB", 1, maxEnvironmentDiskGB); err != nil {
			return err
		}
	}
	e.Resources = r
	return nil
}

func (e *Environment) readSecrets(n *ynode) error {
	items, err := n.sequence("secrets")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, it := range items {
		if _, err := it.mapping("a secret"); err != nil {
			return err
		}
		if err := it.only("name", "why"); err != nil {
			return err
		}
		var s SecretNeed
		name, why := it.get("name"), it.get("why")
		if name == nil {
			return it.errorf("a secret needs a name (and never a value)")
		}
		if s.Name, err = name.scalar("name"); err != nil {
			return err
		}
		if !secretNameRE.MatchString(s.Name) || strings.Contains(s.Name, "..") || seen[s.Name] {
			return name.errorf("a secret's name is its name in the secret catalog (letters, digits, '.', '_', '/' or '-'), each once")
		}
		seen[s.Name] = true
		if why == nil {
			return it.errorf("%s needs why: what the secret is for", s.Name)
		}
		if s.Why, err = why.scalar("why"); err != nil {
			return err
		}
		if strings.TrimSpace(s.Why) == "" {
			return why.errorf("%s needs why: what the secret is for", s.Name)
		}
		e.Secrets = append(e.Secrets, s)
	}
	return nil
}

// Plan says what a run with this environment would start, for `intelligence environment check`.
func (e Environment) Plan() string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	if len(e.Services) == 0 {
		p("Services: none")
	} else {
		p("Services, started on the run's own network (%d MB booked beside the run's memory):", e.ServicesMemoryMB())
	}
	for _, s := range e.Services {
		p("  %s", s.Name)
		p("    image: %s", s.Image)
		if len(s.Command) > 0 {
			p("    command: %q", s.Command)
		}
		for _, k := range sortedKeys(s.Env) {
			p("    env: %s=%s", k, s.Env[k])
		}
		p("    memory: %d MB", s.MemoryMB)
		if s.Ready != nil {
			p("    ready when: %s (within %s)", s.Ready.Run, seconds(s.Ready.TimeoutSeconds))
		} else {
			p("    ready when: it is running (no ready command)")
		}
	}
	if len(e.Services) > 0 {
		p("  Each has no mounts, no published ports, no logins and no way out to the internet, and only these capabilities: %s", strings.Join(ServiceCapabilities, ", "))
	}
	if len(e.Env) > 0 {
		p("Environment, for setup, check, gates and agents:")
		for _, k := range sortedKeys(e.Env) {
			p("  %s=%s", k, e.Env[k])
		}
	}
	if e.Setup != nil {
		p("Setup, from the top of the checkout (%s in all):", seconds(e.Setup.TimeoutSeconds))
		for _, c := range e.Setup.Run {
			p("  %s", c)
		}
	} else {
		p("Setup: %s, if the checkout has it and it is executable (%s)", AgentsSetup, seconds(int(DefaultSetupTimeout/time.Second)))
	}
	if e.Check != nil {
		p("Check: %s (within %s)", e.Check.Run, seconds(e.Check.TimeoutSeconds))
	} else {
		p("Check: none")
	}
	if e.Setup == nil || len(e.Setup.Run) > 0 {
		inputs := "the lock files at the top of the checkout"
		if len(e.Inputs) > 0 {
			inputs = strings.Join(e.Inputs, ", ")
		}
		p("Saved setup: made again when this file, the run image or an input changes. Inputs: %s", inputs)
	}
	if r := e.Resources; r != nil {
		var parts []string
		if r.CPUs > 0 {
			parts = append(parts, fmt.Sprintf("cpus %g", r.CPUs))
		}
		if r.MemoryMB > 0 {
			parts = append(parts, fmt.Sprintf("memoryMB %d", r.MemoryMB))
		}
		if r.DiskGB > 0 {
			parts = append(parts, fmt.Sprintf("diskGB %d", r.DiskGB))
		}
		p("Minimum resources: %s", strings.Join(parts, ", "))
	}
	if len(e.Secrets) > 0 {
		p("Secrets it asks for (each reaches a run only once the owner registers and grants it to this repository, on Intelligence's Proxy secrets page):")
		for _, s := range e.Secrets {
			p("  %s: %s", s.Name, s.Why)
		}
	}
	if len(e.Packages) > 0 {
		p("Not applied yet (read, checked and recorded, but nothing acts on it):")
		p("  packages: %s", strings.Join(e.Packages, ", "))
	}
	return b.String()
}

// seconds is n seconds as people write it: 90s, 20m.
func seconds(n int) string {
	if n >= 60 && n%60 == 0 {
		return fmt.Sprintf("%dm", n/60)
	}
	return fmt.Sprintf("%ds", n)
}

// The part of YAML an environment.yaml is written in: block mappings and lists, one-line {…} and
// […], and one-line scalars (scalar, stripComment).

type ykind int

const (
	yScalar ykind = iota
	yList
	yMap
)

const maxYAMLDepth = 6

type ynode struct {
	line int
	kind ykind
	s    string
	list []*ynode
	keys []string
	m    map[string]*ynode
}

func (n *ynode) errorf(format string, args ...any) error {
	return fmt.Errorf("line %d: "+format, append([]any{n.line}, args...)...)
}

func (n *ynode) get(k string) *ynode { return n.m[k] }

func (n *ynode) mapping(what string) (*ynode, error) {
	if n.kind != yMap {
		return nil, n.errorf("%s is a mapping (key: value)", what)
	}
	return n, nil
}

func (n *ynode) sequence(what string) ([]*ynode, error) {
	if n.kind != yList {
		return nil, n.errorf("%s is a list", what)
	}
	if len(n.list) > maxEnvironmentList {
		return nil, n.errorf("%s has %d items, more than %d", what, len(n.list), maxEnvironmentList)
	}
	return n.list, nil
}

// only refuses any key of the mapping n but keys.
func (n *ynode) only(keys ...string) error {
	for _, k := range n.keys {
		if v := n.m[k]; v != nil && !slices.Contains(keys, k) {
			return v.errorf("unknown key %q (want %s)", k, strings.Join(keys, ", "))
		}
	}
	return nil
}

// scalar is n's one value, within the size limit and with nothing a command line or an environment
// cannot carry.
func (n *ynode) scalar(what string) (string, error) {
	if n.kind != yScalar {
		return "", n.errorf("%s is one value", what)
	}
	if len(n.s) > maxEnvironmentValue {
		return "", n.errorf("%s is over %d KiB", what, maxEnvironmentValue>>10)
	}
	if strings.ContainsAny(n.s, "\n\r\x00") {
		return "", n.errorf("%s is one line", what)
	}
	if looksLikeCredential(n.s) {
		return "", n.errorf("%s looks like a credential: this file holds no secrets", what)
	}
	return n.s, nil
}

func (n *ynode) integer(what string, low, high int) (int, error) {
	s, err := n.scalar(what)
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < low || v > high {
		return 0, n.errorf("%s: want a whole number from %d to %d", what, low, high)
	}
	return v, nil
}

// duration is a timeout in whole seconds, up to most.
func (n *ynode) duration(what string, most time.Duration) (int, error) {
	s, err := n.scalar(what)
	if err != nil {
		return 0, err
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < time.Second || d > most {
		return 0, n.errorf("%s %q: want a duration from 1s to %s, like 5m", what, s, seconds(int(most/time.Second)))
	}
	return int(d / time.Second), nil
}

// command is a command line, or {run, timeout}.
func (n *ynode) command(what string, def, most time.Duration) (*EnvCommand, error) {
	c := &EnvCommand{TimeoutSeconds: int(def / time.Second)}
	run := n
	if n.kind == yMap {
		if err := n.only("run", "timeout"); err != nil {
			return nil, err
		}
		if t := n.get("timeout"); t != nil {
			d, err := t.duration("timeout", most)
			if err != nil {
				return nil, err
			}
			c.TimeoutSeconds = d
		}
		if run = n.get("run"); run == nil {
			return nil, n.errorf("%s needs run: one command line", what)
		}
	}
	var err error
	if c.Run, err = run.scalar(what); err != nil {
		return nil, err
	}
	if !validCommand(c.Run) {
		return nil, run.errorf("%s needs a command", what)
	}
	return c, nil
}

// strings is a list, not empty, of scalars ok takes.
func (n *ynode) strings(what, each string, ok func(string) bool) ([]string, error) {
	items, err := n.sequence(what)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, n.errorf("%s is an empty list: leave it out", what)
	}
	var out []string
	for _, it := range items {
		s, err := it.scalar(each)
		if err != nil {
			return nil, err
		}
		if !ok(s) {
			return nil, it.errorf("%s: %q is not %s", what, s, each)
		}
		out = append(out, s)
	}
	return out, nil
}

// values is a mapping of environment variables; reserved refuses the names the run sets itself.
func (n *ynode) values(what string, reserved bool) (map[string]string, error) {
	if _, err := n.mapping(what); err != nil {
		return nil, err
	}
	if len(n.keys) > MaxEnvironmentValues {
		return nil, n.errorf("%s has %d values, more than %d", what, len(n.keys), MaxEnvironmentValues)
	}
	out := map[string]string{}
	for _, k := range n.keys {
		v := n.m[k]
		if v == nil {
			continue
		}
		if reserved && isReservedEnv(k) {
			return nil, v.errorf("env may not set %s: the run sets it itself", k)
		}
		s, err := v.scalar(k)
		if err != nil {
			return nil, err
		}
		out[k] = s
	}
	return out, nil
}

type yline struct {
	n, indent int
	text      string
}

type yparser struct {
	lines []yline
	at    int
}

// parseYAML is src's top node, nil when it has nothing in it.
func parseYAML(src string) (*ynode, error) {
	p := &yparser{}
	for i, raw := range strings.Split(src, "\n") {
		raw = strings.TrimRight(raw, "\r")
		body := strings.TrimLeft(raw, " ")
		if strings.HasPrefix(body, "\t") {
			return nil, fmt.Errorf("line %d: indent with spaces, not tabs", i+1)
		}
		text := stripComment(body)
		if text == "" || (text == "---" && len(p.lines) == 0) {
			continue
		}
		p.lines = append(p.lines, yline{i + 1, len(raw) - len(body), text})
	}
	if len(p.lines) == 0 {
		return nil, nil
	}
	n, err := p.block(0)
	if err != nil {
		return nil, err
	}
	if p.at < len(p.lines) {
		return nil, fmt.Errorf("line %d: at the wrong indent", p.lines[p.at].n)
	}
	return n, nil
}

func isItem(text string) bool { return text == "-" || strings.HasPrefix(text, "- ") }

// pairKey is the key of a "key: value" or "key:" line.
func pairKey(text string) (key, value string, ok bool) {
	k, v, found := strings.Cut(text, ":")
	if !found || (v != "" && v[0] != ' ') {
		return "", "", false
	}
	k = strings.TrimSpace(k)
	if !envKeyRE.MatchString(k) {
		return "", "", false
	}
	return k, strings.TrimSpace(v), true
}

// block is the mapping or list that starts at the current line, at that line's indent.
func (p *yparser) block(depth int) (*ynode, error) {
	first := p.lines[p.at]
	if depth > maxYAMLDepth {
		return nil, fmt.Errorf("line %d: nested too deep", first.n)
	}
	if isItem(first.text) {
		return p.items(first, depth)
	}
	n := &ynode{line: first.n, kind: yMap, m: map[string]*ynode{}}
	for p.at < len(p.lines) {
		l := p.lines[p.at]
		if l.indent < first.indent || (l.indent == first.indent && isItem(l.text)) {
			break
		}
		if l.indent > first.indent {
			return nil, fmt.Errorf("line %d: at the wrong indent", l.n)
		}
		k, v, ok := pairKey(l.text)
		if !ok {
			return nil, fmt.Errorf("line %d: want key: value", l.n)
		}
		if n.m[k] != nil {
			return nil, fmt.Errorf("line %d: %s is given twice", l.n, k)
		}
		p.at++
		var val *ynode
		var err error
		if v != "" {
			val, err = inline(l.n, v, depth+1)
		} else {
			// A nested block, or a list at the key's own indent.
			if p.at == len(p.lines) || p.lines[p.at].indent < l.indent || (p.lines[p.at].indent == l.indent && !isItem(p.lines[p.at].text)) {
				return nil, fmt.Errorf("line %d: %s needs a value", l.n, k)
			}
			val, err = p.block(depth + 1)
		}
		if err != nil {
			return nil, err
		}
		n.keys = append(n.keys, k)
		n.m[k] = val
	}
	return n, nil
}

func (p *yparser) items(first yline, depth int) (*ynode, error) {
	n := &ynode{line: first.n, kind: yList}
	for p.at < len(p.lines) {
		l := p.lines[p.at]
		if l.indent < first.indent || (l.indent == first.indent && !isItem(l.text)) {
			break
		}
		if l.indent > first.indent {
			return nil, fmt.Errorf("line %d: at the wrong indent", l.n)
		}
		rest := strings.TrimLeft(l.text[1:], " ")
		var it *ynode
		var err error
		switch _, _, pair := pairKey(rest); {
		case rest == "":
			p.at++
			if p.at == len(p.lines) || p.lines[p.at].indent <= l.indent {
				return nil, fmt.Errorf("line %d: an empty list item", l.n)
			}
			it, err = p.block(depth + 1)
		case pair || isItem(rest):
			// The item is a block that starts on the dash's own line.
			p.lines[p.at] = yline{l.n, l.indent + len(l.text) - len(rest), rest}
			it, err = p.block(depth + 1)
		default:
			p.at++
			it, err = inline(l.n, rest, depth+1)
		}
		if err != nil {
			return nil, err
		}
		n.list = append(n.list, it)
	}
	return n, nil
}

// inline is a value on one line: {…}, […] or a scalar.
func inline(line int, v string, depth int) (*ynode, error) {
	if v[0] != '{' && v[0] != '[' {
		return yamlScalar(line, v)
	}
	f := &yflow{line: line, s: v}
	n, err := f.value(depth)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(f.s[f.at:]) != "" {
		return nil, fmt.Errorf("line %d: something after the closing bracket", line)
	}
	return n, nil
}

func yamlScalar(line int, v string) (*ynode, error) {
	if v[0] != '"' && v[0] != '\'' && strings.Contains(v, ": ") {
		return nil, fmt.Errorf("line %d: quote a value that has ': ' in it", line)
	}
	s, err := scalar(v)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", line, err)
	}
	return &ynode{line: line, kind: yScalar, s: s}, nil
}

type yflow struct {
	line int
	s    string
	at   int
}

func (f *yflow) errorf(format string, args ...any) error {
	return fmt.Errorf("line %d: "+format, append([]any{f.line}, args...)...)
}

func (f *yflow) space() {
	for f.at < len(f.s) && f.s[f.at] == ' ' {
		f.at++
	}
}

func (f *yflow) value(depth int) (*ynode, error) {
	if depth > maxYAMLDepth {
		return nil, f.errorf("nested too deep")
	}
	f.space()
	if f.at == len(f.s) {
		return nil, f.errorf("a {…} or […] must close on its line")
	}
	open := f.s[f.at]
	if open != '{' && open != '[' {
		t, err := f.token(",]}")
		if err != nil {
			return nil, err
		}
		return yamlScalar(f.line, t)
	}
	f.at++
	n := &ynode{line: f.line, kind: yList}
	end := byte(']')
	if open == '{' {
		n.kind, n.m, end = yMap, map[string]*ynode{}, '}'
	}
	for {
		f.space()
		if f.at < len(f.s) && f.s[f.at] == end {
			f.at++
			return n, nil
		}
		key := ""
		if open == '{' {
			k, err := f.token(":,}")
			if err != nil {
				return nil, err
			}
			if !envKeyRE.MatchString(k) || f.s[f.at] != ':' {
				return nil, f.errorf("want {key: value, ...}")
			}
			if n.m[k] != nil {
				return nil, f.errorf("%s is given twice", k)
			}
			key = k
			f.at++
		}
		v, err := f.value(depth + 1)
		if err != nil {
			return nil, err
		}
		if open == '{' {
			n.keys = append(n.keys, key)
			n.m[key] = v
		} else {
			n.list = append(n.list, v)
		}
		f.space()
		switch {
		case f.at == len(f.s):
			return nil, f.errorf("a {…} or […] must close on its line")
		case f.s[f.at] == ',':
			f.at++
		case f.s[f.at] != end:
			return nil, f.errorf("want ',' or %q", string(end))
		}
	}
}

// token is the text up to one of stops, a quoted value whole.
func (f *yflow) token(stops string) (string, error) {
	start := f.at
	if err := f.closed(); err != nil {
		return "", err
	}
	if q := f.s[f.at]; q == '"' || q == '\'' {
		for f.at++; f.at < len(f.s); f.at++ {
			if f.s[f.at] == '\\' && q == '"' {
				f.at++
			} else if f.s[f.at] == q {
				if q == '\'' && f.at+1 < len(f.s) && f.s[f.at+1] == '\'' {
					f.at++
					continue
				}
				f.at++
				return f.s[start:f.at], f.closed()
			}
		}
		return "", f.errorf("an unclosed quote")
	}
	for f.at < len(f.s) && strings.IndexByte(stops, f.s[f.at]) < 0 {
		if c := f.s[f.at]; c == '{' || c == '[' {
			return "", f.errorf("quote a value that has %q in it", string(c))
		}
		f.at++
	}
	t := strings.TrimSpace(f.s[start:f.at])
	if t == "" {
		return "", f.errorf("an empty value")
	}
	return t, f.closed()
}

func (f *yflow) closed() error {
	if f.at >= len(f.s) {
		return f.errorf("a {…} or […] must close on its line")
	}
	return nil
}
