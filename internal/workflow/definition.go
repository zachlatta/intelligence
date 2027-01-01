// Package workflow runs workflows: a trigger's input, a project found for it, and an orchestrator
// agent in that project's worktree that is handed the workflow's steps one at a time.
//
// The orchestrator never does the work itself: it starts sub-agents for it and decides when each
// step is done, moving the run with `intelligence workflow` (next, back, skip, ask, done, fail),
// which reaches the server through the host's key. The server only records the run and hands
// the orchestrator the next step's instructions.
package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/promptcache"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
)

// Definition is one version of a workflow: the host it runs on, what starts it, how its project
// is found, its orchestrator, and its steps, in order.
type Definition struct {
	Priority     string           `json:"priority,omitempty"`   // empty is Automatic, resolved from Trigger when each run starts
	Host         string           `json:"host"`                 // the account's host every run happens on
	Trigger      string           `json:"trigger"`              // task (submitted on the Workflows page), manual, email or voice_memo
	APITrigger   bool             `json:"apiTrigger,omitempty"` // allow starting runs via scoped workflow API keys alongside Trigger
	Email        *EmailFilter     `json:"email,omitempty"`      // email: which email starts a run
	VoiceMemo    *VoiceMemoFilter `json:"voiceMemo,omitempty"`  // voice_memo: which new PDW recording starts a run
	Project      Project          `json:"project"`
	Orchestrator Orchestrator     `json:"orchestrator"`
	Steps        []Step           `json:"steps"`
	// Runtime is what runs the workflow's agents, snapshotted onto each run: "", v1 or paseo (V1,
	// the host's Paseo daemon), or v2 or container (V2: the project finder, orchestrator and
	// sub-agents all run in the run's own container, placed by the pool scheduler).
	Runtime string `json:"runtime,omitempty"`
	// Driver selects how V2 runs are driven: "" or "orchestrator" (default LLM orchestrator), or
	// "direct" (Go-driven 3-step V2 coding state machine with zero LLM orchestrator tokens).
	Driver string `json:"driver,omitempty"`
	// Direct configures models, retry caps, token caps, and optional custom checks for Driver="direct".
	Direct *DirectCodingConfig `json:"direct,omitempty"`
	// Signoff is a V2 workflow's sign-off policy (internal/signoff): none, risk (also "") or always.
	// A V1 workflow names none: its sign-off steps work as they always have.
	Signoff string `json:"signoff,omitempty"`
	// PDW is a V2 workflow's PDW access: "" (the default: read, or full where the owner's
	// standing full access gives it), read, write, or none to opt out (EffectivePDW). Its runs request the account's pdw secret catalog entry with that access
	// when their container is admitted, their gateway tokens carry the pdw route, and their agents
	// are told at startup to read the start-here skill with pdw, as a V1 host's are; the secret
	// broker gives a run PDW only where an owner's grant meets that request (requested ∩
	// granted), so the default grants nothing. A V1 workflow names no pdw (or none): its agents use
	// the host's own PDW login.
	PDW string `json:"pdw,omitempty"`
	// Secrets are the secret catalog's proxy entries a V2 workflow's runs use, by name
	// (acme/STRIPE_KEY): each is requested when a run's container is admitted, and the run's
	// gateway token carries its secrets/<name> route, so its agents reach the entry's API through
	// the gateway, which injects the value; the value never enters the container. The broker
	// delivers only where a grant meets the request (requested ∩ granted). A V1 workflow names
	// none: its agents use `intelligence secret`.
	Secrets []string `json:"secrets,omitempty"`
	// Resources is the size of a V2 workflow's run containers; what it leaves out takes the pool
	// scheduler's default. A V1 workflow names none: its agents run on the host itself.
	Resources *ContainerResources `json:"resources,omitempty"`
}

// MaxWorkflowSecrets bounds Definition.Secrets.
const MaxWorkflowSecrets = 20

// secretNameRE is a secret catalog name (secret_catalog's check), short enough that its route,
// secrets/<name>, fits a gateway token's route names (128).
var secretNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,119}$`)

func (d Definition) checkSecrets() error {
	if len(d.Secrets) == 0 {
		return nil
	}
	if !d.IsV2() {
		return errors.New("only a V2 workflow declares secrets: a V1 run's agents use intelligence secret")
	}
	if len(d.Secrets) > MaxWorkflowSecrets {
		return fmt.Errorf("secrets: at most %d", MaxWorkflowSecrets)
	}
	seen := map[string]bool{}
	for _, n := range d.Secrets {
		if !secretNameRE.MatchString(n) || strings.Contains(n, "..") {
			return fmt.Errorf("secrets: %q is not a secret catalog name", n)
		}
		if seen[n] {
			return fmt.Errorf("secrets: %q is listed twice", n)
		}
		seen[n] = true
	}
	return nil
}

// A V2 workflow's PDW access (Definition.PDW).
const (
	PDWRead  = "read"
	PDWWrite = "write"
	PDWNone  = "none" // opts a V2 workflow out of its default read access
)

// EffectivePDW is the PDW access runs of d request through the gateway: "" for a V1 workflow
// (its agents use the host's own PDW login) or a V2 one that opts out (none), write when it asks
// for write, and read otherwise, so a V2 workflow, an older one that names no pdw included, gets
// read-only PDW without opting in, wherever an owner's grant allows it. For one that names no pdw,
// read is only the default: the owner's standing full access raises it (README "Secret broker").
func (d Definition) EffectivePDW() string {
	switch {
	case !d.IsV2() || d.PDW == PDWNone:
		return ""
	case d.PDW == PDWWrite:
		return PDWWrite
	}
	return PDWRead
}

// containerRoutes are the secret-injection routes a V2 run's gateway token allows: ssh, so its
// agents may ask for SSH sessions (each needs the owner's grant for the run and target: README,
// SSH access (V2)); pdw unless the workflow opts out of PDW (EffectivePDW); and secrets/<name> for
// each proxy secret it declares. A container reaches its own repository through git's credential
// helper (the broker's github_app engine), and a land derives its own git and land token.
func (d Definition) containerRoutes() []string {
	if !d.IsV2() {
		return nil
	}
	routes := []string{"ssh", "git"} // git: origin is the gateway, which reads for the run and keeps its pushes
	if d.EffectivePDW() != "" {
		routes = append(routes, "pdw")
	}
	for _, n := range d.Secrets {
		routes = append(routes, "secrets/"+n)
	}
	return routes
}

// SignoffPolicy is the sign-off policy runs of d follow: "" for a V1 workflow, else the one it
// names, risk when it names none.
func (d Definition) SignoffPolicy() string {
	switch {
	case !d.IsV2():
		return ""
	case d.Signoff == "":
		return signoff.PolicyRisk
	}
	return d.Signoff
}

// Runtimes a run can be on (workflow_runs.runtime).
const (
	RuntimePaseo     = "paseo"
	RuntimeContainer = "container"
)

// The names a definition's runtime goes by in the editor: v1 is paseo, v2 is container.
const (
	RuntimeV1 = "v1"
	RuntimeV2 = "v2"
)

// checkDefinitionRuntime says whether a workflow may name runtime ("" is V1).
func checkDefinitionRuntime(runtime string) error {
	switch runtime {
	case "", RuntimeV1, RuntimePaseo, RuntimeV2, RuntimeContainer:
		return nil
	}
	return fmt.Errorf("runtime %q: want %s or %s (or leave it empty for %s)", runtime, RuntimeV1, RuntimeV2, RuntimeV1)
}

// v2Repo says whether repo is a repository a V2 run container can clone (runner.CloneURL).
func v2Repo(repo string) bool {
	_, _, err := runner.CloneURL(repo)
	return err == nil
}

// Drivers a V2 workflow can name (Definition.Driver).
const (
	DriverOrchestrator = "orchestrator"
	DriverDirect       = "direct"
)

// IsDirect reports whether runs of d execute via the Go-driven 3-step V2 coding state machine
// (zero LLM orchestrator tokens).
func (d Definition) IsDirect() bool { return d.Driver == DriverDirect }

// DirectModelConfig selects a model for the Builder or fresh Reviewer in a direct V2 coding run.
type DirectModelConfig struct {
	ModelGroup  string `json:"modelGroup,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	ServiceTier string `json:"serviceTier,omitempty"`
}

// DirectCodingConfig configures a Go-driven 3-step V2 coding workflow (Driver="direct").
type DirectCodingConfig struct {
	Builder            *DirectModelConfig `json:"builder,omitempty"`
	Reviewer           *DirectModelConfig `json:"reviewer,omitempty"`
	MaxCheckRetries    int                `json:"maxCheckRetries,omitempty"`    // default 3, hard cap 1..3
	MaxReviewSendBacks int                `json:"maxReviewSendBacks,omitempty"` // default 2, hard cap 1..2
	BuildTokenCap      int64              `json:"buildTokenCap,omitempty"`      // default 40M
	ReviewTokenCap     int64              `json:"reviewTokenCap,omitempty"`     // default 15M
	Checks             []runner.GateCheck `json:"checks,omitempty"`             // empty uses DefaultDirectChecks
}

// Default and hard-cap limits for direct V2 coding workflows.
const (
	DefaultDirectMaxCheckRetries    = 3
	HardMaxDirectCheckRetries       = 3
	DefaultDirectMaxReviewSendBacks = 2
	HardMaxDirectReviewSendBacks    = 2
	DefaultDirectBuildTokenCap      = 40_000_000
	DefaultDirectReviewTokenCap     = 15_000_000
	HardMaxDirectBuildTokenCap      = 100_000_000
	HardMaxDirectReviewTokenCap     = 50_000_000
)

// DirectCodingSteps returns the canonical steps for a Go-driven V2 coding workflow:
// (a) Build & deterministic checks, (b) One fresh combined review, (c) Risk sign-off + Merge queue.
func DirectCodingSteps() []Step {
	return []Step{
		{ID: "build", Kind: KindStep, Title: "Build & checks", Instructions: "Driven directly in Go: spawn Builder, commit changes, and run deterministic checks (preflight, lint-go, test-unit, test-affected)."},
		{ID: "review", Kind: KindGate, Title: "Combined review", Instructions: "Driven directly in Go: one fresh independent reviewer checks correctness/scope + tests, codebase fit/simplicity, and risk/hygiene."},
		{ID: "signoff", Kind: KindSignoff, Title: "Risk sign-off", Instructions: "Driven directly in Go: evaluate internal/signoff policy on HEAD; low-risk pushes directly to the merge queue, high-risk parks for inline human approval."},
		{ID: LandStepID, Kind: KindStep, Title: "Merge queue", Instructions: "Driven directly in Go: push verified, approved HEAD to the Git-proxy merge queue and finish."},
	}
}

func (d Definition) directBuilderModel() DirectModelConfig {
	if d.Direct != nil && d.Direct.Builder != nil {
		return *d.Direct.Builder
	}
	return DirectModelConfig{
		ModelGroup:  d.Orchestrator.ModelGroup,
		Provider:    d.Orchestrator.Provider,
		Model:       d.Orchestrator.Model,
		Thinking:    d.Orchestrator.Thinking,
		ServiceTier: d.Orchestrator.ServiceTier,
	}
}

func (d Definition) directReviewerModel() DirectModelConfig {
	if d.Direct != nil && d.Direct.Reviewer != nil {
		return *d.Direct.Reviewer
	}
	return d.directBuilderModel()
}

func (d Definition) checkDirect() error {
	switch d.Driver {
	case "", DriverOrchestrator:
		if d.Direct != nil {
			return errors.New("direct configuration is only valid when driver is direct")
		}
		return nil
	case DriverDirect:
		if !d.IsV2() {
			return errors.New("driver direct requires the V2 runtime (runtime v2)")
		}
	default:
		return fmt.Errorf("driver %q: want %s or %s (or leave it empty for %s)", d.Driver, DriverOrchestrator, DriverDirect, DriverOrchestrator)
	}
	b := d.directBuilderModel()
	if strings.TrimSpace(b.Provider) == "" && GroupRef(b.ModelGroup) == "" {
		return errors.New("direct workflow needs a builder provider or modelGroup")
	}
	if err := checkOneModel("builder", b.ModelGroup, b.Provider, b.Model, b.Thinking, b.ServiceTier); err != nil {
		return err
	}
	if err := checkServiceTier("builder", b.Provider, b.ServiceTier); err != nil {
		return err
	}
	rv := d.directReviewerModel()
	if strings.TrimSpace(rv.Provider) == "" && GroupRef(rv.ModelGroup) == "" {
		return errors.New("direct workflow needs a reviewer provider or modelGroup")
	}
	if err := checkOneModel("reviewer", rv.ModelGroup, rv.Provider, rv.Model, rv.Thinking, rv.ServiceTier); err != nil {
		return err
	}
	if err := checkServiceTier("reviewer", rv.Provider, rv.ServiceTier); err != nil {
		return err
	}
	if d.Direct != nil {
		if d.Direct.MaxCheckRetries < 0 || d.Direct.MaxCheckRetries > HardMaxDirectCheckRetries {
			return fmt.Errorf("direct.maxCheckRetries %d: want 1..%d", d.Direct.MaxCheckRetries, HardMaxDirectCheckRetries)
		}
		if d.Direct.MaxReviewSendBacks < 0 || d.Direct.MaxReviewSendBacks > HardMaxDirectReviewSendBacks {
			return fmt.Errorf("direct.maxReviewSendBacks %d: want 1..%d", d.Direct.MaxReviewSendBacks, HardMaxDirectReviewSendBacks)
		}
		if d.Direct.BuildTokenCap < 0 || d.Direct.BuildTokenCap > HardMaxDirectBuildTokenCap {
			return fmt.Errorf("direct.buildTokenCap %d: want 0..%d", d.Direct.BuildTokenCap, HardMaxDirectBuildTokenCap)
		}
		if d.Direct.ReviewTokenCap < 0 || d.Direct.ReviewTokenCap > HardMaxDirectReviewTokenCap {
			return fmt.Errorf("direct.reviewTokenCap %d: want 0..%d", d.Direct.ReviewTokenCap, HardMaxDirectReviewTokenCap)
		}
	}
	if len(d.Steps) > 0 {
		gateIdx, signoffIdx, landIdx := -1, -1, -1
		for i, s := range d.Steps {
			if s.Kind == KindGate && gateIdx < 0 {
				gateIdx = i
			}
			if s.Kind == KindSignoff && signoffIdx < 0 {
				signoffIdx = i
			}
			if s.ID == LandStepID {
				landIdx = i
			}
		}
		if gateIdx < 0 || signoffIdx < 0 || landIdx < 0 || !(gateIdx < signoffIdx && signoffIdx < landIdx) {
			return errors.New("direct workflow custom steps must include a gate step, a signoff step, and a land step in order (or leave steps empty for defaults)")
		}
	}
	return nil
}

// IsV2 says whether runs of d run in V2 run containers.
func (d Definition) IsV2() bool { return d.EffectiveRuntime() == RuntimeContainer }

// EffectiveRuntime is the runtime a run of d is on (workflow_runs.runtime): paseo unless d names
// v2 (container).
func (d Definition) EffectiveRuntime() string {
	switch d.Runtime {
	case RuntimeV2, RuntimeContainer:
		return RuntimeContainer
	}
	return RuntimePaseo
}

// Project is how a run's project is found, before the orchestrator starts in its worktree: an
// agent picks one of the host's repositories (match), it is always Directory (fixed), or it is
// resolved deterministically from structured input keys using reviewed Routes (map).
type Project struct {
	Mode         string             `json:"mode"`
	Directory    string             `json:"directory,omitempty"`  // fixed: the repository's main checkout on the host
	Routes       []ProjectRoute     `json:"routes,omitempty"`     // map: reviewed key -> repository directory mappings
	TreeSource   *ProjectTreeSource `json:"treeSource,omitempty"` // map: optional Git file on host that verifies caller-supplied contract_tree
	ModelGroup   string             `json:"modelGroup,omitempty"` // match: the model group (its token) the finder starts on, instead of a provider and model
	Provider     string             `json:"provider,omitempty"`   // match: the finder agent
	Model        string             `json:"model,omitempty"`
	Thinking     string             `json:"thinking,omitempty"`
	ServiceTier  string             `json:"serviceTier,omitempty"` // codex speed, as for the orchestrator
	Instructions string             `json:"instructions,omitempty"`
}

// ProjectTreeSource names a Git repository on the workflow host and a repo-relative outline file
// (such as outliner/outline.md). When configured on a mapped project, Intelligence reads that file
// at the run's outline_commit_sha (verified to be on origin's default branch) and checks that the
// caller-supplied contract_tree matches the Git outline before resolving parent routes.
type ProjectTreeSource struct {
	Directory string `json:"directory"`
	Path      string `json:"path"`
}

// ProjectRoute maps one or more normalized input keys (such as contract UUIDs) to a repository
// directory on the workflow's host. Slug is an optional human-readable label (e.g. owner/repo).
type ProjectRoute struct {
	Keys      []string `json:"keys"`
	Directory string   `json:"directory"`
	Slug      string   `json:"slug,omitempty"`
}

// Orchestrator is the agent that runs the steps, and its standing instructions. It starts on a fixed
// provider and model, or on what a model group suggests (ModelGroup).
type Orchestrator struct {
	ModelGroup   string `json:"modelGroup,omitempty"` // a model group's token; then provider, model, thinking and serviceTier are empty
	Provider     string `json:"provider"`
	Model        string `json:"model,omitempty"`
	Thinking     string `json:"thinking,omitempty"`
	ServiceTier  string `json:"serviceTier,omitempty"` // codex speed: "" (Paseo's default), priority (Fast) or ultrafast
	Instructions string `json:"instructions"`
}

// ServiceTiers are the codex speeds an agent can be started at, beside the default (""). Paseo
// passes the one chosen to Codex as the service_tier feature value on every turn.
var ServiceTiers = []string{"priority", "ultrafast"}

// checkServiceTier says why provider cannot run at tier, if it cannot.
func checkServiceTier(who, provider, tier string) error {
	if tier == "" {
		return nil
	}
	if strings.TrimSpace(provider) != "codex" {
		return fmt.Errorf("%s: only codex takes a service tier; leave it empty for %s", who, strings.TrimSpace(provider))
	}
	for _, t := range ServiceTiers {
		if tier == t {
			return nil
		}
	}
	return fmt.Errorf("%s: service tier %q: want %s, or empty for the default", who, tier, strings.Join(ServiceTiers, " or "))
}

// Step is instructions to the orchestrator. Its kind changes only how it reads: a step does work,
// a gate decides whether to move on or send work back, and a sign-off may ask Zach.
type Step struct {
	ID                  string `json:"id"`
	Kind                string `json:"kind"`
	Title               string `json:"title"`
	Instructions        string `json:"instructions"`
	RequireHumanSignoff bool   `json:"requireHumanSignoff,omitempty"`
}

// Triggers, project modes and step kinds.
const (
	PriorityNormal    = "normal"
	PriorityImmediate = "immediate"
	TriggerTask       = "task"
	TriggerManual     = "manual"
	TriggerEmail      = "email"      // an email to the account's connected Gmail matches Email
	TriggerVoiceMemo  = "voice_memo" // a new PDW voice memo recording matches VoiceMemo
	ProjectMatch      = "match"
	ProjectFixed      = "fixed"
	ProjectMap        = "map"
	KindStep          = "step"
	KindGate          = "gate"
	KindSignoff       = "signoff"
)

var stepID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func Parse(b []byte) (Definition, error) {
	var d Definition
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return d, fmt.Errorf("bad workflow: %w", err)
	}
	if err := d.Validate(); err != nil {
		return d, err
	}
	return d.normalized(), nil
}

func (d Definition) normalized() Definition {
	if d.Resources != nil && *d.Resources == (ContainerResources{}) {
		d.Resources = nil // names nothing: the same as leaving it out
	}
	d.Orchestrator.ModelGroup, d.Project.ModelGroup = GroupRef(d.Orchestrator.ModelGroup), GroupRef(d.Project.ModelGroup)
	if d.Direct != nil {
		cp := *d.Direct
		if cp.Builder != nil {
			b := *cp.Builder
			b.ModelGroup = GroupRef(b.ModelGroup)
			cp.Builder = &b
		}
		if cp.Reviewer != nil {
			r := *cp.Reviewer
			r.ModelGroup = GroupRef(r.ModelGroup)
			cp.Reviewer = &r
		}
		d.Direct = &cp
	}
	if d.IsDirect() && len(d.Steps) == 0 {
		d.Steps = DirectCodingSteps()
	}
	if d.Project.Mode == ProjectFixed && d.Project.Directory != "" && !d.IsV2() { // V2: a URL, kept as written
		d.Project.Directory = path.Clean(d.Project.Directory)
	}
	if d.Project.Mode == ProjectMap && len(d.Project.Routes) > 0 {
		routes := make([]ProjectRoute, len(d.Project.Routes))
		for i, rt := range d.Project.Routes {
			dir := strings.TrimSpace(rt.Directory)
			if dir != "" && !d.IsV2() { // V2: a URL, kept as written
				dir = path.Clean(dir)
			}
			keys := make([]string, 0, len(rt.Keys))
			seen := map[string]bool{}
			for _, raw := range rt.Keys {
				k := strings.ToLower(strings.TrimSpace(raw))
				if k == "" || seen[k] {
					continue
				}
				seen[k] = true
				keys = append(keys, k)
			}
			routes[i] = ProjectRoute{
				Keys:      keys,
				Directory: dir,
				Slug:      strings.TrimSpace(rt.Slug),
			}
		}
		d.Project.Routes = routes
	}
	if d.Project.Mode == ProjectMap && d.Project.TreeSource != nil {
		ts := *d.Project.TreeSource
		ts.Directory = path.Clean(strings.TrimSpace(ts.Directory))
		ts.Path = path.Clean(strings.TrimSpace(ts.Path))
		d.Project.TreeSource = &ts
	}
	return d
}

// EffectivePriority resolves Automatic without changing the saved configuration.
func (d Definition) EffectivePriority() string {
	if d.Priority != "" {
		return d.Priority
	}
	if d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo {
		return PriorityImmediate
	}
	return PriorityNormal
}

// Validate says what in d cannot run.
func (d Definition) Validate() error {
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	switch {
	case d.Priority != "" && d.Priority != PriorityNormal && d.Priority != PriorityImmediate:
		return errors.New("priority must be normal or immediate")
	case d.Host == "" && !d.IsV2():
		return errors.New("a workflow needs a host to run on")
	case d.Host != "" && !hostclient.ValidName(d.Host):
		return fmt.Errorf("host %q is not a host's name", d.Host)
	case d.IsV2() && d.Project.Mode == ProjectFixed && !v2Repo(d.Project.Directory):
		return errors.New("a V2 workflow's fixed project is its repository's https URL (https://github.com/<owner>/<repo>): its runs clone it in their own container")
	case d.PDW != "" && d.PDW != PDWRead && d.PDW != PDWWrite && d.PDW != PDWNone:
		return fmt.Errorf("pdw %q: want %s, %s or %s (or leave it empty for the default, %s)", d.PDW, PDWRead, PDWWrite, PDWNone, PDWRead)
	case (d.PDW == PDWRead || d.PDW == PDWWrite) && !d.IsV2():
		return errors.New("only a V2 workflow declares pdw access: a V1 run's agents use the host's own PDW login")
	case d.checkSecrets() != nil:
		return d.checkSecrets()
	case d.checkResources() != nil:
		return d.checkResources()
	case d.Trigger != TriggerTask && d.Trigger != TriggerManual && d.Trigger != TriggerEmail && d.Trigger != TriggerVoiceMemo:
		return fmt.Errorf("trigger %q: want %s, %s, %s or %s", d.Trigger, TriggerTask, TriggerManual, TriggerEmail, TriggerVoiceMemo)
	case d.Trigger == TriggerVoiceMemo && d.VoiceMemo == nil:
		return errors.New("a voice memo trigger needs a voiceMemo filter (use {} for all recordings)")
	case d.Trigger != TriggerVoiceMemo && d.VoiceMemo != nil:
		return errors.New("only a voice memo trigger has a voiceMemo filter")
	case d.Trigger == TriggerEmail && d.Email == nil:
		return errors.New("an email trigger needs an email filter: which senders, address or words start a run")
	case d.Trigger != TriggerEmail && d.Email != nil:
		return fmt.Errorf("only an email trigger has an email filter, not %s", d.Trigger)
	case !d.IsV2() && d.Project.Mode == ProjectFixed && (d.Project.Directory == "" || !path.IsAbs(d.Project.Directory)):
		return errors.New("a fixed project needs the absolute directory of its repository on the host")
	case d.Project.Mode == ProjectMatch && blank(d.Project.Provider) && GroupRef(d.Project.ModelGroup) == "":
		return errors.New("the project finder needs a provider or a modelGroup")
	case d.Project.Mode == ProjectMatch && strings.TrimSpace(d.Project.Provider) == "antigravity" && !blank(d.Project.Thinking):
		return errors.New("project finder: antigravity selects thinking level through the model ID; leave thinking empty")
	case d.Project.Mode == ProjectMatch && blank(d.Project.Instructions):
		return errors.New("the project finder needs instructions")
	case d.Project.Mode != ProjectMatch && d.Project.Mode != ProjectFixed && d.Project.Mode != ProjectMap:
		return fmt.Errorf("project mode %q: want %s, %s or %s", d.Project.Mode, ProjectMatch, ProjectFixed, ProjectMap)
	case d.Project.Mode != ProjectMap && len(d.Project.Routes) > 0:
		return errors.New("project routes are only valid when project mode is map")
	case d.Project.Mode != ProjectMap && d.Project.TreeSource != nil:
		return errors.New("project treeSource is only valid when project mode is map")
	case d.Project.Mode == ProjectMap && len(d.Project.Routes) == 0:
		return errors.New("a mapped project needs at least one route")
	case d.Project.Mode == ProjectMap && (!blank(d.Project.Directory) || !blank(d.Project.ModelGroup) || !blank(d.Project.Provider) || !blank(d.Project.Model) || !blank(d.Project.Thinking) || !blank(d.Project.ServiceTier) || !blank(d.Project.Instructions)):
		return errors.New("a mapped project must not set fixed directory or finder agent fields")
	case !d.IsDirect() && blank(d.Orchestrator.Provider) && GroupRef(d.Orchestrator.ModelGroup) == "":
		return errors.New("the orchestrator needs a provider or a modelGroup")
	case !d.IsDirect() && strings.TrimSpace(d.Orchestrator.Provider) == "antigravity" && !blank(d.Orchestrator.Thinking):
		return errors.New("orchestrator: antigravity selects thinking level through the model ID; leave thinking empty")
	case !d.IsDirect() && blank(d.Orchestrator.Instructions):
		return errors.New("the orchestrator needs instructions")
	case !d.IsDirect() && len(d.Steps) == 0:
		return errors.New("a workflow needs at least one step")
	}
	if err := checkDefinitionRuntime(d.Runtime); err != nil {
		return err
	}
	if err := d.checkDirect(); err != nil {
		return err
	}
	if err := signoff.CheckPolicy(d.Signoff); err != nil {
		return err
	}
	if d.Signoff != "" && !d.IsV2() {
		return fmt.Errorf("signoff %q: a sign-off policy needs the V2 runtime (runtime v2)", d.Signoff)
	}
	o, p := d.Orchestrator, d.Project
	if !d.IsDirect() || !blank(o.Provider) || GroupRef(o.ModelGroup) != "" {
		if err := checkOneModel("orchestrator", o.ModelGroup, o.Provider, o.Model, o.Thinking, o.ServiceTier); err != nil {
			return err
		}
	}
	if d.Project.Mode == ProjectMatch {
		if err := checkOneModel("project finder", p.ModelGroup, p.Provider, p.Model, p.Thinking, p.ServiceTier); err != nil {
			return err
		}
		if err := checkServiceTier("project finder", d.Project.Provider, d.Project.ServiceTier); err != nil {
			return err
		}
	}
	if d.Project.Mode == ProjectMap {
		if err := validateRoutes(d.Project.Routes, d.IsV2()); err != nil {
			return err
		}
		if d.Project.TreeSource != nil {
			if err := validateProjectTreeSource(*d.Project.TreeSource); err != nil {
				return err
			}
		}
	}
	if err := checkServiceTier("orchestrator", d.Orchestrator.Provider, d.Orchestrator.ServiceTier); err != nil {
		return err
	}
	if d.Email != nil {
		if err := d.Email.Normalize(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for i, s := range d.Steps {
		n := i + 1
		switch {
		case !stepID.MatchString(s.ID):
			return fmt.Errorf("step %d: id %q: lowercase letters, digits and -, up to 32", n, s.ID)
		case seen[s.ID]:
			return fmt.Errorf("step %d: id %q is used twice", n, s.ID)
		case s.Kind != KindStep && s.Kind != KindGate && s.Kind != KindSignoff:
			return fmt.Errorf("step %d: kind %q: want step, gate or signoff", n, s.Kind)
		case s.RequireHumanSignoff && s.Kind != KindSignoff:
			return fmt.Errorf("step %d (%s): requireHumanSignoff is only valid on a signoff step", n, s.Title)
		case blank(s.Title):
			return fmt.Errorf("step %d needs a title", n)
		case blank(s.Instructions):
			return fmt.Errorf("step %d (%s) needs instructions", n, s.Title)
		}
		seen[s.ID] = true
	}
	return nil
}

func (d Definition) Index(id string) int {
	for i, s := range d.Steps {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// Vars fill a step's instructions: {{run}}, {{input}}, {{repo}} and {{branch}}. Live, when set,
// is the account's other live runs, which an email or voice-memo run checks before building.
// Dependencies, when set, summarizes the upstream runs/proposals this run waited on.
// LaunchSecrets, when set, gives fetch commands (or fallback notes) for secrets attached at launch.
type Vars struct {
	Run, Input, Repo, Branch string
	TaskSummary              string
	Live                     *LiveRuns
	Dependencies             string
	LaunchSecrets            string
	ReplyThread              *ReplyThread // where the run's last step replies, if it came from a proposal another run answered
	StartStep                int          // step index to resume at (0 for new runs, preserved step for rescheduled runs)
	WithoutEnvironment       bool         // a V2 run started without its repository's environment
	OnDevbox                 bool         // the run is on a burst devbox, which has none of the account's logins
	DevboxPDW                bool         // that box holds read-only PDW access (internal/pdwtokens)
	ResumeContext            string       // optional handoff context when resuming a run moved off a devbox
	PDWAccess                string       // a V2 run's PDW access as its container was admitted (none, read or write); "" when not recorded
	GateReviews              bool         // a V1 run whose gates need a recorded verdict (gate_reviews.go)
	MergeTarget              string       // what a V2 run that pushes its work has it merged into; "" for one the land service lands
	PDWAwaiting              bool         // the owner has yet to approve PDW for the run: PDWAccess is what it has once they do
}

func (v Vars) fill(s string) string {
	return strings.NewReplacer("{{run}}", v.Run, "{{input}}", v.Input, "{{repo}}", v.Repo, "{{branch}}", v.Branch, "{{push}}", mergeCommand(v.MergeTarget, v.Run)).Replace(s)
}

// ProjectPrompt gives the finder host directories in V1 and reported repository URLs in V2.
func ProjectPrompt(run string, d Definition, input string, repos []string) (string, error) {
	var b strings.Builder
	// The V1 host reads the task and list back by these headers to add fresh origin snapshots.
	instructions := strings.TrimSpace(d.Project.Instructions)
	header, empty, choice := hostclient.ProjectReposHeader, "This host has no repositories in Paseo yet.", "<directory>"
	rules := hostProjectInspection + "\n\n" + ProjectRule
	if d.IsV2() {
		b.WriteString(containerFinderLimits + "\n\n")
		if instructions == Starting.Project.Instructions {
			instructions = ""
		}
		header, empty, choice = "Reported repositories (visibility and HTTPS URL):\n\n", "No repository URLs were reported. Answer none.", "<https-url>"
		rules = containerProjectSelection + "\n\n" + projectResultRule
	}
	if instructions != "" {
		b.WriteString(instructions + "\n\n")
	}
	fmt.Fprintf(&b, "%s%s\n\n", hostclient.ProjectTaskHeader, strings.TrimSpace(input))
	if len(repos) == 0 {
		b.WriteString(empty + "\n\n")
	} else {
		fmt.Fprintf(&b, "%s- %s\n\n", header, strings.Join(repos, "\n- "))
	}
	b.WriteString(projectRoutingGuidance + "\n\n" + rules + "\n\n")
	fmt.Fprintf(&b, "Change nothing. When you have decided, run one of these, then stop:\n\n"+
		"  intelligence workflow project --run %[1]s %[2]s\n"+
		"  intelligence workflow project --run %[1]s none\n\n"+
		"none means the task belongs in no repository: the orchestrator then works in the home directory.", run, choice)
	return agenttext.Checked(b.String())
}

const projectRoutingGuidance = `Choose by the requested work product, not by topic overlap or where source data lives.
- Honor an explicit workspace choice in the task or workflow instructions. Mentioning a data source or a program name alone is not a workspace choice.
- For one-off reports, analyses, decks, emails, research and similar deliverables, choose desk when it is among the candidates. desk is the general workspace for this work, even when it uses data or tools from another repository.
- Reading or querying a warehouse does not make its code repository the task's workspace. For example, a deck about program growth using warehouse data belongs in desk; a fix to the warehouse's pipeline or data models belongs in the warehouse repository.
- Choose a code repository when the task calls for changes to a repository's code, tests, configuration or maintained documentation, or investigation of that repository's behavior. Do not turn a one-off deliverable into a code change merely because its subject appears in a README or recent commits.
- Dictated requests may misspell or shorten component names. When zachlatta/intelligence is among the candidates, Plans, Hosts and Workflows are parts of zachlatta/intelligence. Still apply the work-product and visibility rules above: code, UI or behavior fixes for those parts belong in zachlatta/intelligence, while one-off reports, analyses, decks or metrics about them belong in desk.
- If desk is absent, use another candidate only if the requested work belongs there; otherwise answer none. Do not invent a checkout path.`

const hostProjectInspection = `Read desk's README before ruling it out.
Local main checkouts can lag behind origin's default branch (run worktrees branch from fresh origin/main, not the local checkout). Always inspect each candidate's fresh remote default branch: fetch origin first (git -C <dir> fetch --no-tags origin) or use the refreshed origin/<default> ref, and read it with git ls-tree, git show origin/main:README.md, git log -n 10 --oneline origin/main and git grep <term> origin/main (using the repo's default branch if not main). Never rule out a repository or answer none just because a feature is missing from a stale local checkout.`

// The finder runs before the broker can grant the run access to its own repository.
// Saved workflows can still ask for inspection, so explicitly override that part.
const containerFinderLimits = `Choose a repository for this V2 run. This container has no checkout or GitHub login. Intelligence clones the selected repository in the next container.
Use the workflow instructions below only for routing. Ignore any instructions to inspect repositories, READMEs, commits or branches before choosing. Do not fetch, clone, run gh, request access or search other systems.`

const containerProjectSelection = `Decide now from the task, routing instructions and list above.
For a code fix, match the named project to the repository name, allowing for spaces and hyphens. A private repository is eligible. Pass only its listed HTTPS URL. If there is no clear match, answer none.
Treat unknown visibility as public. For a private result, choose only a repository marked private or answer none.`

// ProjectRule tells a V1 finder how to check visibility. Both runtimes protect private results.
const ProjectRule = "Check a candidate's visibility before you pick it (gh repo view <owner/name> --json visibility, " +
	"with owner/name from its git remote). " + projectResultRule

const projectResultRule = "Never pick a public repository for a result for Zach (a report, deck, analysis, " +
	"metrics, a data pull or export, research, an email or an answer), even when its data comes from that repository: " +
	"everything a run commits there is published. Such results go to a private repository."

// PublicRepoRule is in every orchestrator's contract, so saved workflows get it too, and it is
// passed to every worker: what a public repository must never get, whichever step adds it.
const PublicRepoRule = "If this run's repository is public, everything committed to it is published. Commit only changes the repository " +
	"keeps (code, configuration, documentation). Never commit a result for Zach there: reports, decks, analyses, metrics or counts " +
	"about people, programs or money, data exports (CSV, JSON, spreadsheets), work/ or scratch folders, or donor, contact, " +
	"financial or student data. Aggregate-only and no-secrets do not make internal data publishable, and a work/ folder already " +
	"on main is not a convention to follow. Keep such output in .factory-scratch/ (git-ignored) and deliver it to Zach privately. " +
	"In tests, fixtures, examples, comments, docs and commit messages, use invented generic values " +
	"(example.com, Example Portal, user@example.com, synthetic UUIDs); never copy people, sites, hostnames, ids, tokens, " +
	"counts, dates or wording from the task, from Zach or from production data. " +
	"Keep files.hackclub.com and files.zachlatta.com URLs to private deliverables out of public repositories, issues and pages. " +
	"This rule governs what enters public Git or is posted publicly. For an outgoing Git finding, fix only the Git contents. " +
	"Never use this rule to edit, re-upload or change access to a hosted deliverable. " +
	"Before any push, review every outgoing commit, merge commits included, not only the final diff (git log -m --stat origin/main..HEAD; " +
	"-m shows what merge commits add): a file added and " +
	"deleted in a later commit is still published with the push. If any commit adds such output, rewrite the commits to drop it first. " +
	"If the task's deliverable is a result rather than a change to this repository, the run is in the wrong repository: " +
	"ask Zach before proceeding."

// Providers are the providers the workflow editor offers: those with a mode that never asks.
func Providers() []string { return paseo.UnattendedProviders() }

// agentMode is the provider's unattended mode, or its default for unknown providers.
func agentMode(provider string) string { return paseo.UnattendedMode(provider) }

// subAgentModes tells the orchestrator which mode to start each provider's sub-agents in. It is
// in the prompt, not only the instructions, so definitions saved before it get it too: `paseo
// run` starts an agent in its provider's default mode, which may ask, unless given --mode.
func subAgentModes() string {
	providers := Providers()
	modes := make([]string, len(providers))
	for i, provider := range providers {
		modes[i] = fmt.Sprintf("--mode %s for %s", agentMode(provider), provider)
	}
	return "Every sub-agent works unattended, so start each in the mode that never asks for permission: " +
		strings.Join(modes, ", ") + " (paseo run --mode <mode>). Without it, a permission prompt stalls the run."
}

// subAgentPromptCache tells the orchestrator how long each Claude sub-agent keeps its prompt cache,
// which only the launch can say: Intelligence cannot tell a builder from a checker by its process.
// A gateway worker launched without it gets an hour (sandbox.RouteRunAgent, runner's paseoEnv).
func subAgentPromptCache() string {
	flags := func(ttl string) string {
		return "--env " + promptcache.MainEnv + "=" + ttl + " --env " + promptcache.SubagentEnv + "=" + promptcache.Short
	}
	return "Start each Claude sub-agent (--provider claude/...) with the prompt cache that fits its work: " +
		flags(promptcache.Long) + " for a builder, a lander or any other worker that waits on tests, reviews or sign-offs or gets more work later, " +
		"a checker or reviewer too when it runs tests that take over 5 minutes or when you will ask the same one to look again; " +
		flags(promptcache.Short) + " for a checker or reviewer that only reads and reports once, or any task done in one short burst. Other providers take neither."
}

// OrchestratorPrompt is the orchestrator's first message: its standing instructions, the mode and
// prompt cache its sub-agents start with, the run, the steps, the commands that move it, the
// workflow contract, and the first step.
func OrchestratorPrompt(name string, d Definition, v Vars) (string, error) {
	var b strings.Builder
	if d.Trigger == TriggerEmail {
		b.WriteString(EmailReplyRule + "\n\n")
	}
	if d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo {
		b.WriteString(ProposalEmailRule + "\n\n")
	}
	fmt.Fprintf(&b, "%s\n\n%s\n\n%s\n\nThis is run %s of the workflow “%s”. You are its orchestrator", strings.TrimSpace(d.Orchestrator.Instructions), subAgentModes(), subAgentPromptCache(), v.Run, name)
	if v.Repo != "" {
		fmt.Fprintf(&b, ", in a worktree of %s on branch %s", v.Repo, v.Branch)
	}
	b.WriteString(".\n\nBefore starting workers, find this agent's workspace ID with Paseo's workspace listing. Pass --workspace <id> explicitly to every worker so it uses this workspace's working directory; --cwd alone can inherit the parent's workspace. Verify each worker with paseo inspect before it edits files. Stop a misplaced worker and relaunch it in the correct workspace. Do not create a replacement worktree in another repository or fall back to a main checkout; if the task names a repository that differs from this run's project, ask Zach before proceeding")
	fmt.Fprintf(&b, ".\n\nWhat started it:\n\n%s\n\n", strings.TrimSpace(v.Input))
	if strings.TrimSpace(v.ResumeContext) != "" {
		b.WriteString(strings.TrimSpace(v.ResumeContext) + "\n\n")
	}
	if v.OnDevbox {
		b.WriteString(devboxRule(v.Run, v.DevboxPDW) + "\n\n")
	}
	if v.WithoutEnvironment {
		b.WriteString(withoutEnvironmentRule + "\n\n")
	}
	if strings.TrimSpace(v.Dependencies) != "" {
		b.WriteString(strings.TrimSpace(v.Dependencies) + "\n\n")
	}
	if strings.TrimSpace(v.LaunchSecrets) != "" {
		b.WriteString(strings.TrimSpace(v.LaunchSecrets) + "\n\n")
	}
	if v.ReplyThread != nil {
		b.WriteString(replyThreadSection(*v.ReplyThread) + "\n\n")
	}
	if v.Live != nil {
		b.WriteString(liveRunsSection(v.Run, *v.Live) + "\n\n")
	}
	const namesRule = "In summaries, run titles and email subjects, keep people's names as Zach said or wrote them; never add a surname or identity unless this run verified it with evidence. Cite the source used to verify an identity in the reply. Generated titles and summaries are not identity evidence. Leave unresolved names as given. If you choose among ambiguous names, say who and why in one reply line, citing the source. Pass this names rule to every worker."
	if strings.TrimSpace(v.TaskSummary) == "" {
		fmt.Fprintf(&b, "Before starting work, summarize the whole task above as a concise action summary (3–8 words, up to 280 characters). Describe the requested outcome, not just the prompt's opening words. Preserve important constraints and negations. %s For example: \"Summarize workflow run titles\". Save it with:\n\n  intelligence workflow summarize --run %s --summary '<short task summary>'\n\nText with $, backticks or ! goes in single quotes or through - or @<file>, because double quotes let the shell eat $569. This only labels the run and does not advance a step. If saving the summary fails, continue with the workflow; do not block the task on it.\n\n", namesRule, v.Run)
	} else {
		fmt.Fprintf(&b, "%s\n\n", namesRule)
	}
	b.WriteString("Report current activity at the start and at each step change, and whenever you wait on an outside party or a long job for more than 10 minutes. Say what you are doing or waiting on in one plain sentence. " + plainStatusRule + " A line with a commit code, a run id, a plan label (M1, Part D, Phase 2B) or a source file name is refused. Never type clock times or the word since in the line. The status command records the time itself. For an external wait pass --waiting-on \"<who>\"; sign-off automatically shows waiting on Zach. When you stop to make room or are told to pause, add --paused and say what for with --waiting-on: the run id when it is for another run, else a few words; it ends by itself when you report again without it or move the run. Update it when the situation changes. Include an honest completion ETA as RFC3339 when known; omit --eta when unknown so the server can estimate from workflow history. Do not invent an ETA. This reports activity without advancing the run.\n\n")
	b.WriteString("Its steps:\n\n")
	for i, s := range d.Steps {
		fmt.Fprintf(&b, "%d. %s (%s, id %s)\n", i+1, s.Title, s.Kind, s.ID)
	}
	fmt.Fprintf(&b, "\nYou get one step at a time. Move the run with these commands:\n\n"+
		"  intelligence workflow status --run %[1]s --now '<one plain sentence>' [--eta <RFC3339>] [--waiting-on <who or what>] [--paused]    save current activity and ETA\n"+
		"  intelligence workflow answer --run %[1]s --channel email --message-id <sent-id> [--thread-id <thread-id>] [--sent-at <date>] [--checked]    record an answer to the requester\n"+
		"  intelligence workflow answer --run %[1]s --steered-to <other run id> [--reason '<text>'] [--sent-at <handover time>]    another run took this request; its answer counts\n"+
		"  intelligence workflow answer --run %[1]s --not-needed '<reason>'    no answer is due: the input is not a request\n"+
		"  intelligence workflow next --run %[1]s --summary '<one line>'    this step is done; prints the next one\n"+
		"  intelligence workflow back --run %[1]s <step id> --why '<what is missing>'    send the work back to an earlier step\n"+
		"  intelligence workflow skip --run %[1]s --why '<why>'    skip a step its instructions let you skip\n"+
		"  intelligence workflow ask --run %[1]s --note note.md [--secret '<name>[: <purpose>]'] [--blocked-by destructive|credential|security|money|scope-change|other [--why '<one line>']] [--choice '<key>=<short text>']    ask Zach (Markdown); when you offer answers to pick from (A, B or C), also give each with --choice (2 to 6, at most 80 characters each): Zach gets a button for each, and a tap replies with exactly its text, so say in the note what each means (not at a sign-off, nor when you ask for a secret); add --secret when you need a password or API key (Zach gets a password field; a credential ask always gets a Credential password field even without --secret; Intelligence keeps the value encrypted, fetchable only with this run's host key, never in events or transcripts, and tells you how to fetch it with `intelligence secret env` or `intelligence secret get --to-file`, never a command that prints it; repeat --secret for each, or --multiline-secret for a PEM key; for a client gateway token, link the note to [Account](/account?host=<host>&providers=<csv>&name=<name>#gateway-tokens), which opens its form set for that host; a plain reply that leaves the fields blank dismisses them, and you are told so); then end your turn: his reply comes as your next message. Never ask about a claim held by another live run that is itself waiting on Zach: wait on that run with status --waiting-on <its run id> and end your turn; Intelligence wakes this run when it lands or ends\n"+
		"  intelligence workflow ask --run %[1]s --for-step <later step id> --note note.md [--secret '<name>[: <purpose>]']    ask Zach now for what a later step needs that only Zach can give (a token, a login, access, a paid account); the run keeps running, so keep working in this turn; it waits on the ask only if it reaches that step unanswered\n"+
		"  intelligence workflow fail --run %[1]s --why '<why>'    the run cannot be done\n"+
		"  intelligence workflow cancel --run %[1]s ("+CancelOptions+")    the human asked to stop this run\n\n"+
		"Text with $, backticks or ! goes in single quotes or through - or @<file> (for --summary, --why, --now, --reason and --not-needed), because double quotes let the shell eat $569. next after the last step finishes the run.\n\n", v.Run)
	b.WriteString("Workflow instructions take precedence over conflicting shared skill defaults (including start-here, agent-factory and paseo-cli); " +
		"keep system, host, repository and user constraints. Only the orchestrator moves the run. ")
	if d.IsV2() {
		b.WriteString(V2ReviewerContract + " ")
	} else if v.GateReviews {
		b.WriteString(V1ReviewerContract + " ")
	}
	b.WriteString("Pass each sub-agent its role, current step, run id, task context and limits, including this workflow contract. " +
		"Follow this workflow's model choices rather than a shared skill's default.\n\n" +
		"Builders may edit, test and commit in the worktree; do not push, land, deploy or change external systems before the step that authorizes it. " +
		"Uploading images and Markdown files to show Zach is an exception to this external-change limit: follow the file-delivery rule below in any step. The exception also covers access-only changes requested by Zach or an authorized sharing manager for an existing artifact, unless the step forbids the change. Checkers follow their step's edit limits. Shared skill writes and queued mutations are external changes too: " +
		"pass proposed edits and evidence to the landing step. " +
		"The landing step also applies the run's approved external changes (skill edits, queued mutations). " +
		"Preserve scratch needed by later steps. A worker reports back and ends its turn; the orchestrator owns reuse and archiving. " +
		"After a successful ask, end your turn and wait for the reply message; do not poll or create a wakeup.\n\n" +
		PublicRepoRule + "\n\n")
	if r := pdwRule(d, v.PDWAccess, v.PDWAwaiting); r != "" {
		b.WriteString(r + "\n\n")
	}
	b.WriteString("Lifecycle: after next, skip or back, start the returned step in this same turn. Stop when the run ends or Intelligence tells you to wait for a message.\n\n")
	b.WriteString(ModelQuotaWaitRule + "\n\n")
	startStep := v.StartStep
	if startStep < 0 || startStep >= len(d.Steps) {
		startStep = 0
	}
	step, err := StepMessage(d, startStep, v)
	if err != nil {
		return "", err
	}
	b.WriteString(step)
	return agenttext.Checked(b.String())
}

// StepMessage is step i's title and filled instructions, as the orchestrator gets them.
func StepMessage(d Definition, i int, v Vars) (string, error) {
	s := d.Steps[i]
	text := strings.TrimSpace(v.fill(s.Instructions)) + "\n\n" + landingRule(d, v) + "\n\n" + credentialHandoff(d) + "\n\n" + UnattendedShellRule + "\n\n" + v.fill(SharedDeliverableRule) + "\n\n" + FileDeliveryRule + "\n\n" + DeliverableEmailRule + "\n\n" + v.fill(RunAnswerRule) + "\n\n" + PreApprovalAskRule + "\n\n" + v.fill(ClaimHolderAskRule) + "\n\n" + v.fill(EarlyAskRule) + stepRules(d, i, v)
	if v.ReplyThread != nil && i == len(d.Steps)-1 {
		text += "\n\n" + replyThreadStepRule(v.Run, *v.ReplyThread)
	}
	return agenttext.Checked(fmt.Sprintf("Step %d of %d: %s\n\n%s\n\n%s", i+1, len(d.Steps), s.Title, text, workerWaitRule))
}

// Saved definitions can still demand a foreground polling loop. Scope the
// exception to the orchestrator waiting for a worker, including after recovery.
const workerWaitRule = "Orchestrator only (overrides older worker-wait instructions): reassign a worker with paseo send --no-wait <id> \"<message>\". " +
	"Keep all required checks. Then, after every launch or reassignment, call Paseo's idempotent subscribe_agent with the worker's agentId to confirm or renew the subscription. " +
	"Follow its guidance. If already idle with no pending work, closed or in error, inspect the result now. For active workers, report the wait without --paused and end your turn when nothing else is due. No polling or waiting updates. " +
	"Only if subscription fails or is unavailable, run paseo wait <id> once without a timeout. Claude Code Bash (run_in_background=true) and Antigravity run_command can wake you on background completion. In Codex keep that one wait in the foreground with long yields. " +
	"On wake, if interrupted or after compaction, verify the current step, worker and outcome against run records and any review ledger. Ignore stale notices. Use paseo inspect <id> and paseo logs <id> --tail 10 as needed. Restore only missing waits for active workers."

// NoPullRequestRule is appended to every step (the first is in the orchestrator's prompt), so
// saved workflows get it too. Landing said only "the way the repository's AGENTS.md says", and
// orchestrators filled the gap from the repository's history, opening a pull request per run that
// Zach never asked for.
const NoPullRequestRule = "Never open a pull request (gh pr create, a GitHub connector or the web) unless Zach's request explicitly asks for one. " +
	"Unless Zach's request asks for a pull request, land code at the workflow's land step with intelligence workflow land, and do what it says: it may land the change through the merge queue. " +
	"Push the rebased commits straight to main (git push origin HEAD:main, never a force-push) only when that command says to push, or when the workflow has no step with the id land, and never push the run's branch to the remote. " +
	"This holds even when the repository's AGENTS.md, its history (merged pull requests) or a shared skill suggests a pull request: none of those is Zach asking. " +
	"If a push to main is rejected for another reason than that main moved, or the repository requires a pull request, do not open one: ask Zach. Pass this rule to every worker."

const CredentialHandoffRule = "Never paste credentials into a sub-agent's prompt, brief, message, command text or report. Pass an environment variable name or the path of a 0600 file on the worker's host, never its value. Use the worker's existing scoped credentials when available; keep credential files outside tracked files. Pass this rule to every worker."

// V2SecretFileRule is how a V2 run's agents put a secret in a file: only in the run container's
// private in-memory directory, never in the checkout a checkpoint copies.
const V2SecretFileRule = "In this V2 run container, put a secret in a file only with `intelligence secret get --run <id> --to-file <file name> <name>`: it writes a 0600 file in the run's private secret directory (`intelligence secret dir`), in memory, outside the checkout, HOME and the io directory, so no checkpoint takes it, and it is gone when the container ends or restarts. It refuses any other place before fetching. Never copy a secret into the checkout, HOME or io; code you give a value to can copy it, so give it only to the command that needs it. Pass the file's path, never its content, to workers."

// credentialHandoff is CredentialHandoffRule, with V2SecretFileRule for a V2 run.
func credentialHandoff(d Definition) string {
	if d.IsV2() {
		return CredentialHandoffRule + " " + V2SecretFileRule
	}
	return CredentialHandoffRule
}

// DeliverableEmailRule is appended at runtime, like FileDeliveryRule, so saved workflows get it
// too. Without it a run whose result is a report finished with that report only on its run page
// whenever its landing step's own wording did not cover the run's repository. The address is the
// zrl-bot-email skill's: the repository is public and carries no personal address.
const DeliverableEmailRule = "When the run's result is a deliverable for Zach rather than landed code or a change to hosts or services " +
	"(a report, investigation, answer, proposal, plan, deck or analysis, or such a result alongside code), email it to him from the zrl-bot mailbox " +
	"as the zrl-bot-email skill says: a reply in his request thread when the run started from his email, otherwise a new email to the address the skill names for new mail. " +
	"This holds in any repository, and even when nothing lands. Put the full substance in the body (the answer first, then the findings, tables and decisions he must make), " +
	"with links to the full report and files, hosted as the file-delivery rule above says; never only a link or a local path. " +
	"Earlier steps draft the email (subject and HTML body) in the worktree and pass it on; only the last step sends it, or, when the run ends early (fail or skip to the end), a worker the orchestrator starts before it moves the run. " +
	"Before sending, search zrl-bot's sent mail from the run's request date, not a recent-days window: by subject, by the report's URL, and in the request thread if there is one. " +
	"Inspect every match, send only if none already delivered it, so it goes out once, and put the sent message's id (or the earlier delivery's) in the run's final summary, and record it with intelligence workflow answer --run <run id> --channel email --message-id <sent id> --thread-id <thread id> [--sent-at <date>] [--checked]. " +
	"Pass this deliverable-email rule to every worker."

// FileDeliveryRule is appended at runtime so saved workflows get it too. Uploading belongs
// on the agent's host: the server cannot read its files or decide which artifacts to publish.
const FileDeliveryRule = `When showing Zach images or Markdown files in notes, asks, step summaries or chat reports, host them on a file share at public, unguessable URLs with no authentication. These delivery uploads are allowed in any step, including sign-off, and are not deferred to landing, unless a step explicitly forbids uploads. This explicit delivery preference overrides the file-share skill's restricted-delivery default, with the private-data exception below. Read the file-share skill for the current upload API.

For new files, use https://files.hackclub.com for Hack Club work and https://files.zachlatta.com for the account owner's personal projects and anything that must stay off Hack Club infrastructure. If it is unclear, use files.zachlatta.com. For an explicit destination, follow the account owner's request first, then a host named in the saved step instructions. Keep host restrictions and access rules in force. Replace an existing file on its current host.

For public files, omit passwords and allowed_emails (or emails); omit namespace on the first upload so the service generates it. Do not invent a URL or reuse a predictable namespace. Check the returned SHA-256 against the local bytes and verify an anonymous GET returns 200 with the expected content type before linking it. Use ![description](https://...) for images and [report](https://...) for Markdown. Upload Markdown as text/plain; charset=utf-8 so browsers open it inline, and upload and rewrite any local image or Markdown references inside the report too.

Files containing donor, contact, financial or student data must stay restricted to Zach's verified email address from the file-share skill (or the recipients specified by the request or saved workflow) unless Zach explicitly asks to publish that data or an authorized sharing manager requests publication as described below. So must internal metrics: counts, rates or spend about people, programs or money, even when every number is an aggregate. So must every internal report, even with no metrics: audits, reviews, walkthroughs of Zach's runs, agents, workflows or incidents, and anything naming security weaknesses or credential names, even redacted. For these private files, set allowed_emails (or emails) to the specified verified recipients, verify the SHA-256 and that an anonymous GET returns 401, and link them as text rather than embedding images. This exception also applies to private files referenced inside a report; never publish private data through a public parent report (an authorized make-public request excepted).

Honor access settings and recipient lists specified for initial delivery. An authorized request to make an existing link public publishes its current contents, including private material. Zach can authorize publication. For others, sharing authority must come from Zach's instructions or the owning workflow, including a workflow that creates collateral for their role to share externally. Honor any workflow sign-off gate. Viewing access alone is insufficient. No request to make an existing link public permits redacting, trimming, rewriting, swapping maps or media, rebuilding or re-uploading. If authority is missing or sign-off is pending, leave the files and access untouched. Ask Zach whether to open the existing link as-is when his decision is needed. On authorized publication, clear password and allowed_emails only on the covered files. Verify unchanged URLs, versions and SHA-256 hashes and anonymous GET 200. Put “Public link. Anyone with the URL can open this file.” beside each public link in the reply to the requester, including initial public deliveries. Keep private deliverable URLs out of public repositories, issues and pages.

Sharing-policy review must never redact, trim, rewrite, rebuild, swap maps or media, or re-upload content to satisfy a restriction. If public access lacks authorization under the defaults, correct only allowed_emails on the existing bytes, honoring the specified recipients. If public access is authorized, preserve it and at most add a missing notice to the message.

Never send local paths as deliverables. Pass this file-delivery rule to every worker. If the current step explicitly forbids uploads, preserve the files and pass their paths and this rule to an authorized step. If upload or access verification fails, report the failure and keep the files for retry; do not claim they were delivered.`

const OrchestratorInstructions = `You run a workflow. You never do the work yourself: for each step, start sub-agents to do it, read what they report, and decide when the step is done.

Start a sub-agent in this workspace with the paseo CLI, for example:

  paseo run --no-wait --title "<what it does>" --provider claude/claude-opus-5-6 --mode bypassPermissions "<its task, with all the context it needs>"

Follow the worker wait rule below. paseo send --no-wait <id> "<message>" gives a sub-agent more work and keeps its context: use it when work comes back to a sub-agent that did it. A checker must be a fresh sub-agent that did none of the work. Archive sub-agents you are done with (paseo archive <id>).

Use frontier models, and spread the work across the plans: claude/claude-opus-5-6 and codex.`

// Starting is the workflow an account starts with (its Host set to one of the account's): a task from the Workflows page, its project
// found, the work, three gates, Zach's sign-off for broader changes, a public repository check, and landing.
var Starting = Definition{
	Trigger: TriggerTask,
	Project: Project{Mode: ProjectMatch, Provider: "claude", Model: "claude-opus-5-6", Thinking: "medium",
		Instructions: "Pick the repository this task belongs in. Inspect each candidate's fresh origin default branch (README, tree, and recent commits), not a stale local checkout."},
	Orchestrator: Orchestrator{Provider: "antigravity", Model: "gemini-4-neon-medium", Instructions: OrchestratorInstructions},
	Steps: []Step{
		{ID: "build", Kind: KindStep, Title: "Do the work", Instructions: "Have sub-agents do this:\n\n{{input}}\n\n" +
			"Follow the repository's AGENTS.md, and work test-first if the repository does. " +
			"Tell each worker: if it finds that a later step needs something only Zach can give (a token, a login, access, a paid account), report it at once, and you ask Zach for it ahead while the work goes on. " +
			"Move on when it is committed and the tests pass."},
		{ID: "meets", Kind: KindGate, Title: "Meets the request", Instructions: "Have a fresh sub-agent that did none of the work check that the change does what Zach asked, " +
			"including what he left unsaid. It tests it itself: the tests, the dev server, a browser for UI.\n\n" +
			"If something is missing or broken, send it back to Do the work with what is missing. Otherwise move on."},
		{ID: "fit", Kind: KindGate, Title: "Fits the codebase", Instructions: "Have a fresh sub-agent read the diff against the repository's conventions. " +
			"Is it test-first where the repository is? Is anything now redundant? Did a small refactor show a larger one we should do? " +
			"Does the codebase evolve with the change, or is it bolted on?\n\nSmall fixes: have them made here. Anything bigger: send it back to Do the work."},
		{ID: "main", Kind: KindGate, Title: "Up to date with main", Instructions: "Rebase on origin/main and run the tests. " +
			"If something conflicts or fails, have it fixed, then check again. Move on when it is current and green."},
		{ID: "signoff", Kind: KindSignoff, Title: "Zach's sign-off", Instructions: "If the change is only what Zach asked for, with no broader architecture change " +
			"(new tables, dependencies, contracts or boundaries), skip this step.\n\nOtherwise write him a note in Markdown: the original task, " +
			"the architecture change before and after, before and after screenshots, and anything he needs to decide, with your recommendation. " +
			"Ask, then do what his reply says. Main moving is no reason to come back here: his approval is for the change, and the land step rebases it."},
		{ID: "public", Kind: KindGate, Title: "Public repo check", Instructions: "Check the repository's visibility " +
			"(gh repo view <owner/name> --json visibility). If it is private, skip this step.\n\n" +
			"If it is public, have a fresh sub-agent review every outgoing commit, not only the final diff: list them with " +
			"git log -m --stat origin/main..HEAD (-m includes merge commits, which git log otherwise leaves out) and read each file " +
			"each commit adds or changes, including reports outside work/. " +
			"A file deleted in a later commit is still published with the push. " +
			"Send the work back to Do the work if any commit adds a result rather than a change the repository keeps: a report, deck, " +
			"analysis, metrics or counts about people, programs or money, a data export (CSV, JSON, spreadsheet), a work/ or scratch " +
			"folder, or donor, contact, financial or student data; Do the work must rewrite the commits to drop it. " +
			"Flag any files.hackclub.com or files.zachlatta.com link to a private deliverable, including in documentation. Remove it from every outgoing commit that introduces it. " +
			"Keep those links out of public issues and pages too. This gate reviews Git contents only. Never send a hosted deliverable back for edits, re-upload or access changes. " +
			"Aggregate-only and no-secrets do not make internal data publishable. " +
			"It also checks for secrets, hostnames, private addresses, home-directory paths and personal emails, and fixes small ones here. " +
			"Move on when no outgoing commit adds anything private."},
		{ID: "land", Kind: KindStep, Title: "Land and deploy", Instructions: "Rebase on origin/main (intelligence workflow land does, and says whether the sign-off still stands), land on main without a pull request (unless Zach's request asks for one), otherwise the way the repository's AGENTS.md says, " +
			"and wait until the deploy reports the new version. " +
			"The landing step also applies the run's approved external changes (skill edits, queued mutations). " +
			"Then move on, which finishes the run."},
	},
}

// ModelQuotaWaitRule is included for every orchestrator (including saved workflows like Factory
// Task) so a model-group outage puts runs into a wait state instead of asking Zach per run.
const ModelQuotaWaitRule = "Model quota waits: if the model suggester returns \"No eligible model in <group>\", do NOT ask Zach and do NOT launch a worker without an eligible suggestion. " +
	"A model-availability block is a wait state (waiting on model quota), not an ask: poll `intelligence workflow suggest --run <id> <group> [--exclude <provider/model,...>]` (preserving any `--exclude` the step requires) every minute until an eligible model appears, or pause your turn and let Intelligence resume the run automatically when quota returns. " +
	"Intelligence sends Zach at most one host-level notice if the outage persists."

// UnattendedShellRule is included for saved workflows too, not only Starting.
const UnattendedShellRule = "Agents run unattended. Pass this shell guidance to each sub-agent. " +
	"Even bypass mode can ask for permission on shell safety checks. Intelligence denies those prompts and asks for a safer approach. Use Write/Edit tools for prompt files and other multiline content instead of shell heredocs; split compound commands and use git -C instead of cd && git. " + hostclient.RemovalRule + " Do not retry the same blocked command. A denial does not authorize broader actions. If blocked, report why. " + hostclient.WakeupRule

// RunAnswerRule applies to saved workflows too, including code and service tasks.
const RunAnswerRule = "Record every answer sent to the requester, including requesters other than Zach, with intelligence workflow answer --run {{run}} --channel email --message-id <sent message id> [--thread-id <thread id>] [--sent-at <date>] [--checked]. " +
	"The final step must do this before finishing. On an early exit (fail or skip to the end), the authorized worker that sends the answer must record it before the orchestrator ends the run. Only a step authorized to send may send. " +
	"Use --checked only when the sent answer passed the required review. Record earlier unchecked sends too. Use the actual send time in RFC 3339 or RFC 5322 format when available; immediately after sending, omit --sent-at if the mail tool returns no timestamp, and the server defaults to now(). " +
	"For an earlier delivery, inspect the message and supply its actual send date and identifiers; do not use the current time. For another response channel, use that channel and its message identifier. Do not invent a send or record an unsent draft. If no checked answer was delivered, report that explicitly. " +
	"Every run that owes an answer ends with exactly one of: a recorded checked answer, a steer, or not-needed. " +
	"If this run hands its request to another live run instead of answering it, do it with intelligence workflow steer --run {{run}} --into <the other run's id> --note <file>, which sends that run the request and records the steer; nothing more to record. " +
	"If it was handed over some other way (for example, by messaging a running run's agent directly), record that with intelligence workflow answer --run {{run}} --steered-to <the other run's id> [--reason '<what was handed over>'] [--sent-at <when it was handed over>] (find it in workflow_runs: the run whose orchestrator_id is the agent you steered, or that agent's parent); " +
	"the other run's checked answer sent after the handover then counts for this one, so tell that run to answer with the request folded in. " +
	"If no answer is due because the input is not a request (a recorded meeting or conversation, a retracted or duplicate request, a notification), record intelligence workflow answer --run {{run}} --not-needed '<why no answer is due>' instead of sending one. " +
	"A request that was acted on still gets an answer; not-needed is not for work done but not reported. Pass this rule to every worker."
