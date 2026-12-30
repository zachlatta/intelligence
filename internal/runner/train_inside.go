package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
)

// TrainPrepareInput is the JSON input for `intelligence runner train prepare`.
type TrainPrepareInput struct {
	TrainID           string               `json:"trainId"`
	Repo              string               `json:"repo"`
	Branch            string               `json:"branch"`
	Rules             ReleaseRules         `json:"rules"`
	RulesDigest       string               `json:"rulesDigest,omitempty"`
	Items             []ContainerTrainItem `json:"items"`
	BundlesDir        string               `json:"bundlesDir"`
	WorkDir           string               `json:"workDir"`
	GatewayPath       string               `json:"gatewayPath,omitempty"`
	GatewayURL        string               `json:"gatewayUrl,omitempty"`
	SavedCopy         string               `json:"savedCopy,omitempty"`
	Stage             string               `json:"stage,omitempty"`
	AllowNeedServices bool                 `json:"allowNeedServices,omitempty"`
	Merge             *MergeSpec           `json:"merge,omitempty"` // one pushed branch (merge.go), and no release
}

// TrainPrepareOutput is the JSON output of `intelligence runner train prepare`.
type TrainPrepareOutput struct {
	Outcome          string                     `json:"outcome"`
	Base             string                     `json:"base,omitempty"`
	Tip              string                     `json:"tip,omitempty"`
	Items            []ContainerTrainItemResult `json:"items,omitempty"`
	CulpritRunID     string                     `json:"culpritRunId,omitempty"`
	CulpritRequestID int64                      `json:"culpritRequestId,omitempty"`
	Checks           []GateOutcome              `json:"checks,omitempty"`
	Probes           CheckHistory               `json:"probes,omitempty"`
	Detail           string                     `json:"detail,omitempty"`
	Environment      *Environment               `json:"environment,omitempty"`
	Deploy           *DeployConfig              `json:"deploy,omitempty"` // of a merge that is ready: how to look at its deploy
}

type trainPlanState struct {
	Train       PlannedTrain               `json:"train"`
	ItemResults []ContainerTrainItemResult `json:"itemResults"`
	Checks      []GateCheck                `json:"checks"`
	Environment *Environment               `json:"environment,omitempty"`
}

// TrainPushInput is the JSON input for `intelligence runner train push`.
type TrainPushInput struct {
	TrainID    string `json:"trainId"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Base       string `json:"base"`
	Tip        string `json:"tip"`
	WorkDir    string `json:"workDir"`
	TokenPath  string `json:"tokenPath,omitempty"`
	GatewayURL string `json:"gatewayUrl,omitempty"`
	// Of a merge: its spec, and the approved commit it is of. The merge is made again, and only that commit is pushed.
	Merge *MergeSpec `json:"merge,omitempty"`
	Head  string     `json:"head,omitempty"`
}

// TrainPushOutput is the JSON output of `intelligence runner train push`.
type TrainPushOutput struct {
	Outcome string `json:"outcome"`
	Base    string `json:"base,omitempty"`
	Tip     string `json:"tip,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// containerTrainIsolation runs a rebuild of generated files directly inside the fenced V2 container,
// with the environment the train's checks have there: a build needs the container's tools and home, and
// its way out to fetch what it lacks, none of which the bare environment of a host's release has.
type containerTrainIsolation struct{ env []string }

func (i *containerTrainIsolation) Run(ctx context.Context, before func(context.Context) error, dir string, env []string, check GateCheck) (GateOutcome, error) {
	if i.env != nil {
		env = i.env
	}
	if before != nil {
		if err := before(ctx); err != nil {
			return GateOutcome{}, err
		}
	}
	return runCheck(ctx, env, dir, check), nil
}

// mainTrain implements `intelligence runner train prepare|push|wait`.
func mainTrain(ctx context.Context, args []string, getenv func(string) string, environ []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: intelligence runner train prepare|push --in ABSOLUTE_FILE --out ABSOLUTE_FILE | wait")
		return 2
	}
	if environ == nil {
		environ = os.Environ()
	}
	switch args[0] {
	case "wait":
		work := cmp.Or(getenv(EnvWork), WorkDir)
		_ = os.MkdirAll(filepath.Join(work, "home"), 0o700)
		if d := getenv("GOTMPDIR"); d != "" {
			_ = os.MkdirAll(d, 0o700)
		}
		if sd := cmp.Or(getenv(EnvSecretDir), SecretDir); sd != "" {
			_ = makeSecretDir(sd)
		}
		<-ctx.Done()
		return 0
	case "prepare":
		inPath, outPath, ok := trainIOArgs(args[1:])
		if !ok {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner train prepare --in ABSOLUTE_FILE --out ABSOLUTE_FILE")
			return 2
		}
		raw, err := os.ReadFile(inPath)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		var in TrainPrepareInput
		if err := json.Unmarshal(raw, &in); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		if in.GatewayURL == "" {
			in.GatewayURL = getenv("INTELLIGENCE_GATEWAY_URL")
		}
		out, err := trainPrepareWithEnv(ctx, environ, in)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		b, err := json.Marshal(out)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		if err := writeFileAtomic(outPath, b, 0o600); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train prepare: "+Redact(err.Error()))
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	case "push":
		inPath, outPath, ok := trainIOArgs(args[1:])
		if !ok {
			_, _ = fmt.Fprintln(stderr, "usage: intelligence runner train push --in ABSOLUTE_FILE --out ABSOLUTE_FILE")
			return 2
		}
		raw, err := os.ReadFile(inPath)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		var in TrainPushInput
		if err := json.Unmarshal(raw, &in); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		if in.GatewayURL == "" {
			in.GatewayURL = getenv("INTELLIGENCE_GATEWAY_URL")
		}
		out, err := trainPushWithEnv(ctx, environ, in)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		b, err := json.Marshal(out)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		if err := writeFileAtomic(outPath, b, 0o600); err != nil {
			_, _ = fmt.Fprintln(stderr, "intelligence runner train push: "+Redact(err.Error()))
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(b))
		return 0
	default:
		_, _ = fmt.Fprintln(stderr, "usage: intelligence runner train prepare|push --in ABSOLUTE_FILE --out ABSOLUTE_FILE | wait")
		return 2
	}
}

func trainIOArgs(args []string) (inPath, outPath string, ok bool) {
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "--in":
			inPath = args[i+1]
		case "--out":
			outPath = args[i+1]
		default:
			return "", "", false
		}
	}
	if len(args) != 4 || !filepath.IsAbs(inPath) || !filepath.IsAbs(outPath) {
		return "", "", false
	}
	return filepath.Clean(inPath), filepath.Clean(outPath), true
}

// TrainPrepare executes Phase 1 of a V2 container merge queue train:
// fetch base via read-only gateway /git/, verify queue.txt & release.json against sealed rules,
// stack item bundles via PlanQueue/migrationPolicy, run required + public checks, bisect on
// failure in O(log B) clean worktrees, and leave the verified tip checkout at in.WorkDir.
func TrainPrepare(ctx context.Context, in TrainPrepareInput) (TrainPrepareOutput, error) {
	return trainPrepareWithEnv(ctx, os.Environ(), in)
}

func trainPrepareWithEnv(ctx context.Context, baseEnv []string, in TrainPrepareInput) (TrainPrepareOutput, error) {
	out, err := prepareTrain(ctx, baseEnv, in)
	if err != nil || in.Merge == nil || out.Outcome != TrainOutcomeReady {
		return out, err
	}
	if out.Deploy, err = deployAt(ctx, trainCleanEnv(baseEnv), in.WorkDir, out.Tip); err != nil {
		out.Outcome, out.Detail = TrainOutcomeNotRun, Redact(err.Error())
	}
	return out, nil
}

func prepareTrain(ctx context.Context, baseEnv []string, in TrainPrepareInput) (TrainPrepareOutput, error) {
	if in.Merge != nil {
		if err := in.Merge.valid(len(in.Items)); err != nil {
			return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: err.Error()}, nil
		}
	}
	if !ValidBranch(in.Branch) || len(in.Items) == 0 && in.Merge == nil || !filepath.IsAbs(in.WorkDir) || !filepath.IsAbs(in.BundlesDir) {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: "invalid prepare arguments"}, nil
	}
	cloneURL, _, err := CloneURL(in.Repo)
	if err != nil {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: err.Error()}, nil
	}
	if in.RulesDigest != "" && TrainDigest(in.Rules) != in.RulesDigest {
		return TrainPrepareOutput{Outcome: TrainOutcomePolicyMismatch, Detail: "sealed rules digest does not match rules payload"}, nil
	}

	remoteURL, netExtra, err := trainGitRemote(cloneURL, in.GatewayURL, in.GatewayPath, false)
	if err != nil {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: Redact(err.Error())}, nil
	}
	baseCleanEnv := trainCleanEnv(baseEnv)
	netEnv := withEnv(baseCleanEnv, netExtra...)

	parent := filepath.Dir(in.WorkDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: err.Error()}, nil
	}
	planDir := filepath.Join(parent, ".train-plan")
	reqByRun := make(map[string]ContainerTrainItem, len(in.Items))
	planItems := make([]PlanItem, 0, len(in.Items))
	for _, it := range in.Items {
		reqByRun[it.RunID] = it
		planItems = append(planItems, PlanItem{
			ReviewDigest: it.ReviewDigest,
			RunID:        it.RunID,
			Sha:          it.HeadSHA,
			Base:         it.BaseSHA,
			Patch:        it.Patch,
			Bundle:       it.BundleID,
			Bytes:        it.BundleBytes,
			SHA256:       it.BundleSHA,
			SoloWhy:      it.SoloWhy,
			ReviewedOn:   it.ReviewedOn,
		})
	}

	statePath := filepath.Join(planDir, "train-state.json")
	if in.Stage == "check" {
		rawState, err := os.ReadFile(statePath)
		if err != nil {
			return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: "reading saved train plan state: " + err.Error()}, nil
		}
		var st trainPlanState
		if err := json.Unmarshal(rawState, &st); err != nil {
			return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: "decoding saved train plan state: " + err.Error()}, nil
		}
		bareRepo := queueRepoDir(planDir, cloneURL)
		return runTrainChecksWithEnv(ctx, baseCleanEnv, bareRepo, parent, in, st.Train, reqByRun, st.ItemResults, st.Checks, st.Environment)
	}

	_ = os.RemoveAll(planDir)
	if err := os.MkdirAll(planDir, 0o700); err != nil {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: err.Error()}, nil
	}

	if in.Merge != nil {
		bare := queueRepoDir(planDir, cloneURL)
		if in.Merge.Sha != "" {
			return mergeDeploy(ctx, baseCleanEnv, netEnv, remoteURL, bare, in)
		}
		return mergePrepare(ctx, baseCleanEnv, netEnv, remoteURL, bare, statePath, in)
	}

	proxyAddr, stopProxy, err := serveTrainEgress(baseCleanEnv, in.GatewayPath)
	if err != nil {
		return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Detail: Redact(err.Error())}, nil
	}
	defer stopProxy()
	iso := &containerTrainIsolation{}
	var policyErr error
	var baseSHA string
	fetchFn := func(ctx context.Context, repo, dst string) error {
		// Optionally seed objects from host's saved copy if present beside WorkDir.
		savedCopyDir := filepath.Join(parent, RepoCopyDir)
		if info, serr := os.Stat(savedCopyDir); serr == nil && info.IsDir() {
			_, _ = git(ctx, baseCleanEnv, repo, "fetch", "-q", "--no-tags", "--", savedCopyDir, "HEAD")
		}
		if _, ferr := git(ctx, netEnv, repo, "fetch", "-q", "--no-tags", "--no-recurse-submodules", "--", remoteURL, "+refs/heads/"+in.Branch+":"+dst); ferr != nil {
			return fmt.Errorf("fetching %s: %w", in.Branch, ferr)
		}
		sha, rerr := git(ctx, baseCleanEnv, repo, "rev-parse", "--verify", dst+"^{commit}")
		if rerr != nil {
			return rerr
		}
		baseSHA = sha
		if perr := verifyTrainPolicyAt(ctx, baseCleanEnv, repo, sha, in.Branch, in.Rules); perr != nil {
			policyErr = perr
			return perr
		}
		buildEnv, eerr := readTrainEnvironmentAt(ctx, baseCleanEnv, repo, sha)
		if eerr != nil {
			return fmt.Errorf("reading %s: %w", EnvironmentFile, eerr)
		}
		iso.env = containerTrainExecEnv(baseCleanEnv, buildEnv, proxyAddr)
		return nil
	}

	planReq := PlanRequest{
		Remote: cloneURL,
		Branch: in.Branch,
		Items:  planItems,
	}
	rebaseFn := func(ctx context.Context, env []string, dir, head, onto string) (RebaseResult, error) {
		if _, err := git(ctx, env, dir, "checkout", "-q", "--detach", "--force", head); err != nil {
			return RebaseResult{}, err
		}
		if _, err := git(ctx, env, dir, "clean", "-ffdxq"); err != nil {
			return RebaseResult{}, err
		}
		merges, err := hasMerges(ctx, env, dir, onto, head)
		if err != nil {
			return RebaseResult{}, err
		}
		r, err := ontoBase(ctx, env, dir, onto, head, merges, RebaseOptions{ListAt: baseSHA, isolation: iso})
		return RebaseResult{Head: r.Head, Conflicts: r.Conflict}, err
	}

	planRes, err := PlanQueue(ctx, planReq, PlanOptions{
		Dir:            planDir,
		Env:            baseCleanEnv,
		MaxBatch:       len(in.Items),
		release:        true,
		reviewFirst:    true,
		fetch:          fetchFn,
		isolation:      iso,
		schema:         in.Rules.Schema,
		migrations:     in.Rules.Migrations,
		migrationOrder: in.Rules.MigrationOrder,
		Rebase:         rebaseFn,
		Bundle: func(_ context.Context, id string) (string, error) {
			if !ValidTrainBundleID(id) {
				return "", errors.New("invalid bundle id")
			}
			return filepath.Join(in.BundlesDir, trainBundleFile(id)), nil
		},
	})
	if policyErr != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomePolicyMismatch,
			Base:    baseSHA,
			Detail:  Redact(policyErr.Error()),
		}, nil
	}
	if err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    baseSHA,
			Detail:  "planning train: " + Redact(err.Error()),
		}, nil
	}
	if planRes.Mode != QueueLand {
		return TrainPrepareOutput{
			Outcome: TrainOutcomePolicyMismatch,
			Base:    planRes.Base,
			Detail:  fmt.Sprintf("%s mode is %q, want %q", QueueFile, planRes.Mode, QueueLand),
		}, nil
	}

	itemResults := buildTrainItemResults(in.Items, planRes)
	// A change that conflicts stays out of the train, and the others go on in it. Only when nothing is left
	// does the conflict end the release.
	planned := len(planRes.Trains) > 0 && len(planRes.Trains[0].Items) > 0
	hasConflict := !planned && slices.ContainsFunc(planRes.Out, func(o PlanOutcome) bool { return o.State == PlanConflict })
	if hasConflict {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeConflict,
			Base:    planRes.Base,
			Items:   itemResults,
			Detail:  conflictSummary(planRes.Out),
		}, nil
	}
	if !planned {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    planRes.Base,
			Items:   itemResults,
			Detail:  nonTrainSummary(planRes.Out),
		}, nil
	}

	return prepareChecks(ctx, baseCleanEnv, queueRepoDir(planDir, cloneURL), statePath, in, planRes.Trains[0], reqByRun, itemResults)
}

// prepareChecks checks train out and runs its checks, or says that the host has to start services first.
func prepareChecks(ctx context.Context, baseCleanEnv []string, bareRepo, statePath string, in TrainPrepareInput, train PlannedTrain,
	reqByRun map[string]ContainerTrainItem, itemResults []ContainerTrainItemResult) (TrainPrepareOutput, error) {
	parent := filepath.Dir(in.WorkDir)
	checks, err := containerTrainChecks(ctx, baseCleanEnv, bareRepo, in.Rules, train)
	if err != nil {
		outcome := TrainOutcomeNotRun
		if errors.Is(err, ErrTrainMismatch) {
			outcome = TrainOutcomePolicyMismatch
		}
		return TrainPrepareOutput{
			Outcome: outcome,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Detail:  Redact(err.Error()),
		}, nil
	}

	// Materialize clean detached checkout of verified tip in in.WorkDir (/work/train).
	if err := checkoutTrainWorktree(ctx, baseCleanEnv, bareRepo, in.WorkDir, in.Branch, train.Base, train.Tip); err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Detail:  "checking out train worktree: " + Redact(err.Error()),
		}, nil
	}

	repoEnv, err := readTrainEnvironmentAt(ctx, baseCleanEnv, bareRepo, train.Base)
	if err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Detail:  "reading " + EnvironmentFile + ": " + Redact(err.Error()),
		}, nil
	}
	if in.AllowNeedServices && repoEnv != nil && len(repoEnv.Services) > 0 {
		stateBytes, err := json.Marshal(trainPlanState{
			Train:       train,
			ItemResults: itemResults,
			Checks:      checks,
			Environment: repoEnv,
		})
		if err != nil {
			return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Base: train.Base, Tip: train.Tip, Items: itemResults, Detail: err.Error()}, nil
		}
		if err := writeFileAtomic(statePath, stateBytes, 0o600); err != nil {
			return TrainPrepareOutput{Outcome: TrainOutcomeNotRun, Base: train.Base, Tip: train.Tip, Items: itemResults, Detail: err.Error()}, nil
		}
		return TrainPrepareOutput{
			Outcome:     TrainOutcomeNeedServices,
			Base:        train.Base,
			Tip:         train.Tip,
			Items:       itemResults,
			Environment: repoEnv,
		}, nil
	}

	return runTrainChecksWithEnv(ctx, baseCleanEnv, bareRepo, parent, in, train, reqByRun, itemResults, checks, repoEnv)
}

func readTrainEnvironmentAt(ctx context.Context, env []string, bareRepo, base string) (*Environment, error) {
	if _, err := git(ctx, env, bareRepo, "cat-file", "-e", base+":"+EnvironmentFile); err != nil {
		return nil, nil
	}
	src, err := configBlob(ctx, env, bareRepo, base+":"+EnvironmentFile)
	if err != nil {
		return nil, err
	}
	parsed, err := ParseEnvironment(src)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func serveTrainEgress(baseEnv []string, gatewayPath string) (addr string, stop func(), err error) {
	proxy := envOf(baseEnv, "INTELLIGENCE_GATEWAY_PROXY")
	if proxy == "" || gatewayPath == "" {
		return "", func() {}, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("starting train egress relay: %w", err)
	}
	relay := &gatewayrelay.Relay{
		Gateway: &url.URL{Scheme: "https", Host: "gateway.invalid"},
		Proxy:   proxy,
		Token: func(context.Context) (string, error) {
			g, err := readTrainTokenFile(gatewayPath)
			if err != nil {
				return "", err
			}
			return g.Token, nil
		},
	}
	srv := &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "only tunnels (CONNECT) during train environment setup and checks", http.StatusForbidden)
				return
			}
			relay.ServeHTTP(w, r)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

func containerTrainExecEnv(baseEnv []string, repoEnv *Environment, proxyAddr string) []string {
	env := slices.Clone(baseEnv)
	noProxy := loopbackNoProxy(envOf(env, "NO_PROXY"))
	env = withEnv(env, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	if proxyAddr != "" {
		p := "http://run:" + RelayPlaceholder + "@" + proxyAddr
		env = withEnv(env, "HTTPS_PROXY="+p, "https_proxy="+p)
	}
	if repoEnv != nil {
		env = repoEnv.forChecks().apply(env)
		if tmp := strings.TrimSpace(repoEnv.Env["TMPDIR"]); tmp != "" && filepath.IsAbs(tmp) {
			_ = os.MkdirAll(tmp, 0o700)
		}
	}
	return env
}

func runTrainRepoSetup(ctx context.Context, execEnv []string, dir string, repoEnv *Environment) error {
	var cmds []string
	limit := DefaultSetupTimeout
	if repoEnv != nil && repoEnv.Setup != nil {
		cmds = repoEnv.Setup.Run
		if repoEnv.Setup.TimeoutSeconds > 0 {
			limit = time.Duration(repoEnv.Setup.TimeoutSeconds) * time.Second
		}
	} else if isScript(filepath.Join(dir, AgentsSetup)) {
		cmds = []string{"./" + AgentsSetup}
	}
	if len(cmds) == 0 {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for _, cmd := range cmds {
		if err := runEnvironmentCommand(sctx, execEnv, dir, "setup", cmd, limit); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	}
	return nil
}

func runTrainChecksWithEnv(
	ctx context.Context,
	baseCleanEnv []string,
	bareRepo, parent string,
	in TrainPrepareInput,
	train PlannedTrain,
	reqByRun map[string]ContainerTrainItem,
	itemResults []ContainerTrainItemResult,
	checks []GateCheck,
	repoEnv *Environment,
) (TrainPrepareOutput, error) {
	proxyAddr, stopProxy, err := serveTrainEgress(baseCleanEnv, in.GatewayPath)
	if err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Detail:  Redact(err.Error()),
		}, nil
	}
	defer stopProxy()

	execEnv := containerTrainExecEnv(baseCleanEnv, repoEnv, proxyAddr)
	if err := runTrainRepoSetup(ctx, execEnv, in.WorkDir, repoEnv); err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Detail:  "environment setup failed: " + Redact(err.Error()),
		}, nil
	}

	checkEnv := withEnv(execEnv, "INTELLIGENCE_LAND_RANGE="+train.Base+".."+train.Tip)
	var outcomes []GateOutcome
	var failedCheck *GateCheck
	for _, c := range checks {
		if !isCleanHead(ctx, baseCleanEnv, in.WorkDir, train.Tip) {
			return TrainPrepareOutput{
				Outcome: TrainOutcomeChecksFailed,
				Base:    train.Base,
				Tip:     train.Tip,
				Items:   itemResults,
				Checks:  outcomes,
				Detail:  "train checkout was modified before check " + c.Name,
			}, nil
		}
		o := runCheck(ctx, withEnv(checkEnv, "INTELLIGENCE_GATE_CHECK="+c.Name), in.WorkDir, c)
		outcomes = append(outcomes, o)
		if ctx.Err() != nil {
			return TrainPrepareOutput{
				Outcome: TrainOutcomeChecksFailed,
				Base:    train.Base,
				Tip:     train.Tip,
				Items:   itemResults,
				Checks:  outcomes,
				Detail:  "train checks canceled: " + ctx.Err().Error(),
			}, nil
		}
		if c.Required && o.Result != GatePass {
			cc := c
			failedCheck = &cc
			break
		}
	}

	if failedCheck != nil {
		return triageFailedTrain(ctx, baseCleanEnv, execEnv, bareRepo, parent, in.Branch, train, reqByRun, itemResults, outcomes, *failedCheck, repoEnv)
	}

	if !isCleanHead(ctx, baseCleanEnv, in.WorkDir, train.Tip) {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeChecksFailed,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Checks:  outcomes,
			Detail:  "train checks left uncommitted modifications in worktree",
		}, nil
	}

	return TrainPrepareOutput{
		Outcome: TrainOutcomeReady,
		Base:    train.Base,
		Tip:     train.Tip,
		Items:   itemResults,
		Checks:  outcomes,
	}, nil
}

func triageFailedTrain(
	ctx context.Context,
	gitEnv, execEnv []string,
	bareRepo, scratchParent, branch string,
	train PlannedTrain,
	reqByRun map[string]ContainerTrainItem,
	itemResults []ContainerTrainItemResult,
	outcomes []GateOutcome,
	failedCheck GateCheck,
	repoEnv *Environment,
) (result TrainPrepareOutput, err error) {
	var probes []CheckEvidence
	defer func() { result.Probes = probes }()
	failsAt := func(head string) (bool, error) {
		dir, err := os.MkdirTemp(scratchParent, ".train-bisect-")
		if err != nil {
			return false, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		if err := checkoutTrainWorktree(ctx, gitEnv, bareRepo, dir, branch, train.Base, head); err != nil {
			return false, err
		}
		if err := runTrainRepoSetup(ctx, execEnv, dir, repoEnv); err != nil {
			return false, fmt.Errorf("environment setup at %s: %w", short(head), err)
		}
		o := runCheck(ctx, withEnv(execEnv, "INTELLIGENCE_LAND_RANGE="+train.Base+".."+head, "INTELLIGENCE_GATE_CHECK="+failedCheck.Name), dir, failedCheck)
		probes = append(probes, o.Evidence(len(probes)+1))
		if o.Result != GatePass && o.Result != GateFail {
			return false, fmt.Errorf("check %s was inconclusive (%s)", failedCheck.Name, o.Result)
		}
		return o.Result == GateFail, nil
	}

	// Single-item train: verify base to distinguish red-on-base from item failure.
	if len(train.Items) == 1 {
		baseFails, err := failsAt(train.Base)
		if err != nil {
			return TrainPrepareOutput{
				Outcome: TrainOutcomeChecksFailed,
				Base:    train.Base,
				Tip:     train.Tip,
				Items:   itemResults,
				Checks:  outcomes,
				Detail:  fmt.Sprintf("check %s failed: %s", failedCheck.Name, Redact(err.Error())),
			}, nil
		}
		if baseFails {
			return TrainPrepareOutput{
				Outcome: TrainOutcomeChecksFailed,
				Base:    train.Base,
				Tip:     train.Tip,
				Items:   itemResults,
				Checks:  outcomes,
				Detail:  fmt.Sprintf("check %s failed on base %s", failedCheck.Name, short(train.Base)),
			}, nil
		}
		only := train.Items[0]
		reqID := reqByRun[only.RunID].RequestID
		for i := range itemResults {
			if itemResults[i].RunID == only.RunID {
				itemResults[i].Culprit = true
				itemResults[i].Status = "culprit"
				itemResults[i].Why = "failed check " + failedCheck.Name
			}
		}
		return TrainPrepareOutput{
			Outcome:          TrainOutcomeChecksFailed,
			Base:             train.Base,
			Tip:              train.Tip,
			Items:            itemResults,
			CulpritRunID:     only.RunID,
			CulpritRequestID: reqID,
			Checks:           outcomes,
			Detail:           fmt.Sprintf("change %s failed check %s", short(only.RunID), failedCheck.Name),
		}, nil
	}

	// Multi-item batch: verify base passes, then run O(log B) BisectTrain.
	baseFails, err := failsAt(train.Base)
	if err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeChecksFailed,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Checks:  outcomes,
			Detail:  fmt.Sprintf("bisect base check %s errored: %s", failedCheck.Name, Redact(err.Error())),
		}, nil
	}
	if baseFails {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeChecksFailed,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Checks:  outcomes,
			Detail:  fmt.Sprintf("check %s already fails on base %s", failedCheck.Name, short(train.Base)),
		}, nil
	}

	culprit, found, err := BisectTrain(train.Items, train.Tip, failsAt)
	if err != nil {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeChecksFailed,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Checks:  outcomes,
			Detail:  fmt.Sprintf("bisect errored on %s: %s", failedCheck.Name, Redact(err.Error())),
		}, nil
	}
	if !found {
		return TrainPrepareOutput{
			Outcome: TrainOutcomeChecksFailed,
			Base:    train.Base,
			Tip:     train.Tip,
			Items:   itemResults,
			Checks:  outcomes,
			Detail:  fmt.Sprintf("bisect could not isolate a culprit for %s", failedCheck.Name),
		}, nil
	}

	reqID := reqByRun[culprit.RunID].RequestID
	for i := range itemResults {
		if itemResults[i].RunID == culprit.RunID {
			itemResults[i].Culprit = true
			itemResults[i].Status = "culprit"
			itemResults[i].Why = "isolated by bisect: failed " + failedCheck.Name
		}
	}
	return TrainPrepareOutput{
		Outcome:          TrainOutcomeTriageEjected,
		Base:             train.Base,
		Tip:              train.Tip,
		Items:            itemResults,
		CulpritRunID:     culprit.RunID,
		CulpritRequestID: reqID,
		Checks:           outcomes,
		Detail:           fmt.Sprintf("bisect isolated culprit %s (failed %s)", short(culprit.RunID), failedCheck.Name),
	}, nil
}

// TrainPush executes Phase 2 of a V2 container merge queue train:
// verifies /work/train HEAD == in.Tip and origin/<branch> == in.Base, loads the short-lived push
// token from in.TokenPath, and pushes using --force-with-lease=refs/heads/<branch>:<base>.
func TrainPush(ctx context.Context, in TrainPushInput) (TrainPushOutput, error) {
	return trainPushWithEnv(ctx, os.Environ(), in)
}

func trainPushWithEnv(ctx context.Context, baseEnv []string, in TrainPushInput) (TrainPushOutput, error) {
	if !ValidBranch(in.Branch) || !shaRE.MatchString(in.Base) || !shaRE.MatchString(in.Tip) || in.Base == in.Tip || !filepath.IsAbs(in.WorkDir) {
		return TrainPushOutput{Outcome: TrainOutcomeNotRun, Base: in.Base, Tip: in.Tip, Detail: "invalid push arguments"}, nil
	}
	cloneURL, _, err := CloneURL(in.Repo)
	if err != nil {
		return TrainPushOutput{Outcome: TrainOutcomeNotRun, Base: in.Base, Tip: in.Tip, Detail: err.Error()}, nil
	}

	env := trainCleanEnv(baseEnv)
	head, err := git(ctx, env, in.WorkDir, "rev-parse", "--verify", "HEAD")
	if err != nil || head != in.Tip {
		return TrainPushOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  fmt.Sprintf("worktree HEAD %q does not match verified tip %s", short(head), short(in.Tip)),
		}, nil
	}
	baseRef, err := git(ctx, env, in.WorkDir, "rev-parse", "--verify", "refs/remotes/origin/"+in.Branch)
	if err != nil || baseRef != in.Base {
		return TrainPushOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  fmt.Sprintf("worktree base %q does not match verified base %s", short(baseRef), short(in.Base)),
		}, nil
	}
	if err := trainAncestor(ctx, env, in.WorkDir, in.Base, in.Tip); err != nil {
		return TrainPushOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  "verified tip does not descend from verified base",
		}, nil
	}
	if !isCleanHead(ctx, env, in.WorkDir, in.Tip) {
		return TrainPushOutput{
			Outcome: TrainOutcomeNotRun,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  "worktree is dirty before push",
		}, nil
	}

	if in.Merge != nil {
		if err := sameMerge(ctx, env, in.WorkDir, in.Base, in.Head, in.Tip, in.Merge.Message); err != nil {
			return TrainPushOutput{Outcome: TrainOutcomeNotRun, Base: in.Base, Tip: in.Tip, Detail: "not the approved merge: " + Redact(err.Error())}, nil
		}
	}

	pushURL, pushExtra, err := trainGitRemote(cloneURL, in.GatewayURL, in.TokenPath, true)
	if err != nil {
		return TrainPushOutput{Outcome: TrainOutcomeNotRun, Base: in.Base, Tip: in.Tip, Detail: Redact(err.Error())}, nil
	}
	// A push goes from a repository of the runner's own, with the runner's own configuration.
	own, ownEnv, cleanup, err := ownRepo(ctx, env, in.WorkDir, cloneURL, filepath.Dir(in.WorkDir))
	if err != nil {
		return TrainPushOutput{Outcome: TrainOutcomeNotRun, Base: in.Base, Tip: in.Tip, Detail: "preparing the push: " + Redact(err.Error())}, nil
	}
	defer cleanup()
	pushEnv := asPushed(withEnv(ownEnv, pushExtra...))

	dstRef := "refs/heads/" + in.Branch
	push := append([]string{"-c", fmt.Sprintf("http.postBuffer=%d", trainPostBuffer)}, pushArgs(pushURL, in.Branch, in.Base, in.Tip)...)
	out, err := gitOutput(ctx, pushEnv, own, push...)

	flag, summary, reported := pushStatus(out, dstRef)
	switch {
	case reported && (flag == ' ' || flag == '*'):
		return TrainPushOutput{
			Outcome: TrainOutcomePushed,
			Base:    in.Base,
			Tip:     in.Tip,
		}, nil
	case reported && flag == '!' && gitRejected(summary): // the server reads the branch before it believes this
		return TrainPushOutput{
			Outcome: TrainOutcomeBaseMoved,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  "branch moved before push: " + lastLines(cleanOutput(out), 10),
		}, nil
	case reported && flag == '=':
		return TrainPushOutput{
			Outcome: TrainOutcomeUncertain,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  fmt.Sprintf("%s was already at %s when pushed: outcome uncertain", in.Branch, short(in.Tip)),
		}, nil
	default:
		why := "git reported no outcome for " + dstRef
		if err != nil {
			why = "push failed with no conclusive status: " + lastLines(cleanOutput(out), 10)
		}
		return TrainPushOutput{
			Outcome: TrainOutcomeUncertain,
			Base:    in.Base,
			Tip:     in.Tip,
			Detail:  why,
		}, nil
	}
}

func trainCleanEnv(base []string) []string {
	return asPushed(queueIdentity(withEnv(base,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_EDITOR=true",
		"GIT_SEQUENCE_EDITOR=true",
	)))
}

// trainGitRemote resolves the remote URL and extra git auth env for read-only (push=false) or
// lease-authorized push (push=true) gateway transport. For file:// repos (local tests), push
// goes directly to the local repo while still validating tokenPath if provided.
func trainGitRemote(cloneURL, gatewayURL, tokenPath string, push bool) (string, []string, error) {
	u, err := url.Parse(cloneURL)
	if err != nil {
		return "", nil, err
	}
	if u.Scheme == "file" {
		if tokenPath != "" {
			if _, err := readTrainTokenFile(tokenPath); err != nil {
				return "", nil, err
			}
		}
		return cloneURL, nil, nil
	}
	if tokenPath == "" {
		if push {
			return "", nil, errors.New("missing push token path")
		}
		return "", nil, errors.New("missing read-only gateway token path")
	}
	tok, err := readTrainTokenFile(tokenPath)
	if err != nil {
		return "", nil, err
	}
	gw := strings.TrimRight(strings.TrimSpace(gatewayURL), "/")
	gu, err := url.Parse(gw)
	if gw == "" || err != nil || gu.Host == "" || (gu.Scheme != "https" && gu.Scheme != "http") {
		return "", nil, errors.New("train container has no valid gateway URL")
	}
	repoPath := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	remote := gw + "/git/" + repoPath + ".git"
	auth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("run:"+tok.Token))
	return remote, []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http." + gw + "/.extraHeader",
		"GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=http." + gw + "/.extraHeader",
		"GIT_CONFIG_VALUE_1=" + auth,
		"NO_PROXY=" + gu.Hostname(),
		"no_proxy=" + gu.Hostname(),
	}, nil
}

func readTrainTokenFile(path string) (GatewayToken, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return GatewayToken{}, fmt.Errorf("reading gateway token: %w", err)
	}
	var g GatewayToken
	if err := json.Unmarshal(b, &g); err != nil || !strings.HasPrefix(g.Token, "igt_") ||
		strings.ContainsAny(g.Token, " \t\r\n\"'\\$`") {
		return GatewayToken{}, errors.New("gateway token file does not hold a valid igt_ token")
	}
	return g, nil
}

// verifyTrainPolicyAt checks base:.intelligence/queue.txt (mode land) and base:.intelligence/release.json
// against the sealed ReleaseRules, mirroring TrainHost.policyAt.
func verifyTrainPolicyAt(ctx context.Context, env []string, repo, base, branch string, rules ReleaseRules) error {
	if rules.Branch != "" && rules.Branch != branch {
		return fmt.Errorf("%w: sealed branch %q does not match train branch %q", ErrTrainMismatch, rules.Branch, branch)
	}
	if len(rules.Migrations) > 0 && !rules.validMigrations() {
		return fmt.Errorf("%w: invalid migration roots or order", ErrTrainMismatch)
	}
	for _, p := range rules.Schema {
		if !validRepoPattern(p) {
			return fmt.Errorf("%w: invalid schema pattern %q", ErrTrainMismatch, p)
		}
	}
	for p := range rules.Conditional {
		if !validRepoPattern(p) {
			return fmt.Errorf("%w: invalid conditional pattern %q", ErrTrainMismatch, p)
		}
	}
	for _, a := range rules.Ancestors {
		if !shaRE.MatchString(a) {
			return fmt.Errorf("%w: invalid required ancestor %q", ErrTrainMismatch, a)
		}
		if err := trainAncestor(ctx, env, repo, a, base); err != nil {
			return fmt.Errorf("%w: required ancestor %s missing from base", ErrTrainMismatch, short(a))
		}
	}
	queueSrc, err := configBlob(ctx, env, repo, base+":"+QueueFile)
	if err != nil {
		return fmt.Errorf("%w: missing or unreadable %s", ErrTrainMismatch, QueueFile)
	}
	if cfg, err := ParseQueueFile(queueSrc); err != nil || cfg.Mode != QueueLand {
		return fmt.Errorf("%w: base %s is not in mode land", ErrTrainMismatch, QueueFile)
	}
	relSrc, err := configBlob(ctx, env, repo, base+":"+ReleaseFile)
	if err != nil {
		return fmt.Errorf("%w: missing or unreadable %s", ErrTrainMismatch, ReleaseFile)
	}
	var file ReleaseRules
	d := json.NewDecoder(bytes.NewReader(relSrc))
	d.DisallowUnknownFields()
	if d.Decode(&file) != nil || !errors.Is(d.Decode(new(any)), io.EOF) {
		return fmt.Errorf("%w: %s is invalid JSON", ErrTrainMismatch, ReleaseFile)
	}
	if !reflect.DeepEqual(rules, file) || TrainDigest(rules) != TrainDigest(file) {
		return fmt.Errorf("%w: base %s differs from sealed rules", ErrTrainMismatch, ReleaseFile)
	}
	return nil
}

// containerTrainChecks collects the ordered checks to run inside the container:
// Preflight, Compatibility (if schema/migration files touched), .intelligence/gates.yaml required +
// public checks (from both base and tip so changes cannot weaken checks), and Suite if set.
func containerTrainChecks(ctx context.Context, env []string, repo string, r ReleaseRules, t PlannedTrain) ([]GateCheck, error) {
	files, err := changedPaths(ctx, env, repo, t.Base, t.Tip)
	if err != nil {
		return nil, err
	}
	if slices.Contains(files, EnvironmentFile) {
		return nil, fmt.Errorf("%w: %s", ErrTrainMismatch, EnvironmentLandReason)
	}
	if slices.ContainsFunc(files, IsWorkflowFile) {
		return nil, fmt.Errorf("%w: %s", ErrTrainMismatch, WorkflowLandReason)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: empty train", ErrTrainMismatch)
	}

	var checks []GateCheck
	join := func(c GateCheck, policy bool) {
		if strings.TrimSpace(c.Run) == "" {
			return
		}
		if c.Timeout <= 0 {
			c.Timeout = DefaultGateTimeout
		}
		i := slices.IndexFunc(checks, func(have GateCheck) bool { return have.Run == c.Run })
		if i < 0 {
			checks = append(checks, c)
			return
		}
		have := checks[i]
		have.Timeout = max(have.Timeout, c.Timeout)
		have.Required = have.Required || c.Required
		have.Heavy = have.Heavy || c.Heavy
		have.Public = have.Public || c.Public
		if policy {
			have.Name = c.Name
			checks = append(slices.Delete(checks, i, i+1), have)
		} else {
			checks[i] = have
		}
	}
	addPolicy := func(name, command string) {
		if strings.TrimSpace(command) == "" {
			return
		}
		join(GateCheck{Name: name, Run: command, Timeout: time.Hour, Required: true}, true)
	}

	addPolicy("preflight", r.Preflight)

	policy := migrationPolicy{roots: r.Migrations, schema: r.Schema, orderName: r.MigrationOrder, live: t.Base}
	if why, alone, err := policy.screen(ctx, env, repo, t.Base, t.Tip, files, true); err != nil {
		return nil, err
	} else if why != "" {
		return nil, fmt.Errorf("%w: %s", ErrTrainMismatch, why)
	} else if alone != "" && len(t.Items) != 1 {
		return nil, fmt.Errorf("%w: a change with this migration goes alone: %s", ErrTrainMismatch, alone)
	}
	if len(r.Migrations) > 0 && policy.sensitive(files) {
		if len(t.Items) != 1 {
			return nil, fmt.Errorf("%w: schema change requires isolation", ErrTrainMismatch)
		}
		addPolicy("compatibility", r.Compatibility)
	}

	for _, at := range []string{t.Base, t.Tip} {
		cfg, _, err := gatesConfigAt(ctx, env, repo, at)
		if err != nil {
			return nil, err
		}
		for _, c := range cfg.Checks {
			if c.Smoke {
				continue
			}
			if !c.Required && !c.Public {
				continue
			}
			if c.Public {
				c.Required = true
			}
			join(r.trainGate(checks, c), false)
		}
	}

	addPolicy("suite", r.Suite)
	return checks, nil
}

func checkoutTrainWorktree(ctx context.Context, env []string, bareRepo, dst, branch, base, head string) error {
	_ = os.RemoveAll(dst)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--", bareRepo, head, base},
		{"checkout", "--quiet", "--detach", head},
		{"update-ref", "refs/remotes/origin/" + branch, base},
	} {
		if _, err := git(ctx, env, dst, args...); err != nil {
			return err
		}
	}
	return nil
}

func isCleanHead(ctx context.Context, env []string, dir, head string) bool {
	at, err := git(ctx, env, dir, "rev-parse", "HEAD")
	if err != nil || at != head {
		return false
	}
	status, err := git(ctx, env, dir, "status", "--porcelain", "--untracked-files=all")
	return err == nil && status == ""
}

func buildTrainItemResults(items []ContainerTrainItem, plan PlanResult) []ContainerTrainItemResult {
	byRun := make(map[string]ContainerTrainItemResult, len(items))
	for _, it := range items {
		byRun[it.RunID] = ContainerTrainItemResult{
			RequestID: it.RequestID,
			RunID:     it.RunID,
			Status:    "queued",
			BaseSHA:   it.BaseSHA,
			HeadSHA:   it.HeadSHA,
		}
	}
	if len(plan.Trains) > 0 {
		for _, o := range plan.Trains[0].Items {
			r := byRun[o.RunID]
			r.Status = "applied"
			r.BaseSHA = o.Base
			r.RebasedSHA = o.Tip
			r.Commits = o.Commits
			r.Migrations = o.Migrations
			r.Why = o.Why
			r.SoloWhy = o.SoloWhy
			byRun[o.RunID] = r
		}
	}
	for _, o := range plan.Out {
		r := byRun[o.RunID]
		r.Status = o.State
		r.ConflictFiles = o.Files
		r.ConflictWith = o.With
		r.Why = o.Why
		byRun[o.RunID] = r
	}
	out := make([]ContainerTrainItemResult, 0, len(items))
	for _, it := range items {
		out = append(out, byRun[it.RunID])
	}
	return out
}

func conflictSummary(out []PlanOutcome) string {
	var parts []string
	for _, o := range out {
		if o.State == PlanConflict {
			msg := short(o.RunID)
			if len(o.Files) > 0 {
				msg += " (" + listed(o.Files, 5) + ")"
			}
			parts = append(parts, msg)
		}
	}
	if len(parts) == 0 {
		return "train assembly conflicted"
	}
	return "conflict in train items: " + strings.Join(parts, ", ")
}

func nonTrainSummary(out []PlanOutcome) string {
	var parts []string
	for _, o := range out {
		parts = append(parts, fmt.Sprintf("%s: %s (%s)", short(o.RunID), o.State, o.Why))
	}
	if len(parts) == 0 {
		return "no train assembled"
	}
	return strings.Join(parts, "; ")
}
