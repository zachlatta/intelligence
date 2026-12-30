package runner

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// Outcomes of a V2 container merge queue train.
const (
	TrainOutcomeReady          = "ready"         // Phase 1 internal verdict: checks green, ready for Phase 2 lease + push
	TrainOutcomeNeedServices   = "need_services" // Phase 1 internal verdict: environment.yaml declares services to start before checks
	TrainOutcomePushed         = "pushed"
	TrainOutcomeTriageEjected  = "triage_ejected"
	TrainOutcomeConflict       = "conflict"
	TrainOutcomeBaseMoved      = "base_moved"
	TrainOutcomeLaneTimeout    = "lane_timeout"
	TrainOutcomePolicyMismatch = "policy_mismatch"
	TrainOutcomeChecksFailed   = "checks_failed"
	TrainOutcomeUncertain      = "uncertain"
	TrainOutcomeNotRun         = "not_run"
)

// MaxContainerTrainItems bounds the items a single run_container_train command may carry.
const MaxContainerTrainItems = 32

const (
	trainPrepareInName       = "prepare.json"
	trainPrepareOutName      = "prepare-out.json"
	trainPrepareCheckInName  = "prepare-check.json"
	trainPrepareCheckOutName = "prepare-check-out.json"
	trainPushInName          = "push.json"
	trainPushOutName         = "push-out.json"
	trainPushSubdir          = "push"
	trainBundlesSubdir       = "bundles"
	trainWorkSubdir          = "train"
	trainRecordVersion       = 1

	trainStatePreparing = "preparing"
	trainStatePushing   = "pushing"
	trainStateFinished  = "finished"
)

// ContainerTrainItem is one ordered change in a V2 container merge queue train.
type ContainerTrainItem struct {
	ReviewDigest string   `json:"reviewDigest,omitempty"`
	RequestID    int64    `json:"requestId,omitempty"`
	RunID        string   `json:"runId"`
	BundleID     string   `json:"bundleId"`
	BundleSHA    string   `json:"bundleSha"`
	BundleBytes  int64    `json:"bundleBytes"`
	BaseSHA      string   `json:"baseSha,omitempty"`
	HeadSHA      string   `json:"headSha"`
	Patch        []string `json:"patch,omitempty"`
	Title        string   `json:"title,omitempty"`
	SoloWhy      string   `json:"soloWhy,omitempty"`
	Priority     int      `json:"priority,omitempty"`
	ReviewedOn   string   `json:"reviewedOn,omitempty"`
}

// ContainerTrainArgs is the payload of the run_container_train host command.
type ContainerTrainArgs struct {
	TrainID   string               `json:"trainId"`
	Repo      string               `json:"repo"`
	Branch    string               `json:"branch"`
	Image     string               `json:"image"`
	Rules     ReleaseRules         `json:"rules"`
	Items     []ContainerTrainItem `json:"items"`
	CPUs      float64              `json:"cpus,omitempty"`
	MemoryMB  int                  `json:"memoryMb,omitempty"`
	PidsLimit int                  `json:"pidsLimit,omitempty"`
	Deadline  time.Time            `json:"deadline,omitempty"`
	Merge     *MergeSpec           `json:"merge,omitempty"` // one pushed branch (merge.go), and no release
}

// ContainerTrainItemResult is the per-item outcome of a container train.
type ContainerTrainItemResult struct {
	RequestID     int64           `json:"requestId,omitempty"`
	RunID         string          `json:"runId"`
	Status        string          `json:"status"`
	BaseSHA       string          `json:"baseSha,omitempty"`
	HeadSHA       string          `json:"headSha,omitempty"`
	RebasedSHA    string          `json:"rebasedSha,omitempty"`
	Commits       int             `json:"commits,omitempty"`
	Culprit       bool            `json:"culprit,omitempty"`
	ConflictFiles []string        `json:"conflictFiles,omitempty"`
	ConflictWith  []string        `json:"conflictWith,omitempty"`
	Migrations    []MigrationMove `json:"migrations,omitempty"`
	Why           string          `json:"why,omitempty"`
	SoloWhy       string          `json:"soloWhy,omitempty"` // applied: why the train is its own
}

// ContainerTrainResult is the result returned by Manager.Train and run_container_train.
type ContainerTrainResult struct {
	Outcome          string                     `json:"outcome"`
	LeaseWaiting     bool                       `json:"leaseWaiting,omitempty"`
	Base             string                     `json:"base,omitempty"`
	Tip              string                     `json:"tip,omitempty"`
	Items            []ContainerTrainItemResult `json:"items,omitempty"`
	CulpritRunID     string                     `json:"culpritRunId,omitempty"`
	CulpritRequestID int64                      `json:"culpritRequestId,omitempty"`
	Checks           []GateOutcome              `json:"checks,omitempty"`
	Probes           CheckHistory               `json:"probes,omitempty"`
	Detail           string                     `json:"detail,omitempty"`
	ReceiptDigest    string                     `json:"receiptDigest,omitempty"`
	Replayed         bool                       `json:"replayed,omitempty"`
	LeaseID          string                     `json:"leaseId,omitempty"`
	Deploy           *DeployConfig              `json:"deploy,omitempty"` // of a merge: how to look at its deploy
}

// ValidImageRef reports whether image is a digest-pinned container image reference.
func ValidImageRef(image string) bool {
	return imageRE.MatchString(image)
}

// Validate checks a ContainerTrainArgs payload as received from the server.
func (a ContainerTrainArgs) Validate() error {
	switch {
	case !runIDRE.MatchString(a.TrainID):
		return errors.New("trainId must be a UUID")
	case a.Repo == "":
		return errors.New("repo is required")
	case !ValidBranch(a.Branch):
		return errors.New("branch is not a valid branch name")
	case !ValidImageRef(a.Image):
		return errors.New("image must be pinned by digest (image@sha256:...)")
	case (len(a.Items) == 0 || len(a.Items) > MaxContainerTrainItems) && a.Merge == nil:
		return fmt.Errorf("items must contain between 1 and %d items", MaxContainerTrainItems)
	case a.CPUs < 0 || a.CPUs > 256 || a.MemoryMB < 0 || a.MemoryMB > 1<<21 || a.PidsLimit < 0:
		return errors.New("resources out of range")
	}
	if _, _, err := CloneURL(a.Repo); err != nil {
		return err
	}
	if a.Merge != nil {
		if err := a.Merge.valid(len(a.Items)); err != nil {
			return err
		}
	}
	seenRuns := make(map[string]bool, len(a.Items))
	for i, it := range a.Items {
		switch {
		case !runIDRE.MatchString(it.RunID):
			return fmt.Errorf("item %d: runId must be a UUID", i)
		case seenRuns[it.RunID]:
			return fmt.Errorf("item %d: duplicate runId %s", i, it.RunID)
		case !ValidTrainBundleID(it.BundleID):
			return fmt.Errorf("item %d: invalid bundleId", i)
		case !sha256RE.MatchString(it.BundleSHA):
			return fmt.Errorf("item %d: bundleSha must be a sha256 hex digest", i)
		case it.BundleBytes <= 0 || it.BundleBytes > MaxChangeBundle:
			return fmt.Errorf("item %d: bundleBytes out of range", i)
		case !shaRE.MatchString(it.HeadSHA):
			return fmt.Errorf("item %d: headSha must be a commit sha", i)
		case it.BaseSHA != "" && !shaRE.MatchString(it.BaseSHA):
			return fmt.Errorf("item %d: baseSha must be a commit sha", i)
		case it.ReviewedOn != "" && !shaRE.MatchString(it.ReviewedOn):
			return fmt.Errorf("item %d: reviewedOn must be a commit sha", i)
		}
		seenRuns[it.RunID] = true
	}
	return nil
}

func trainBundleFile(bundleID string) string {
	return bundleID + ".bundle"
}

type trainReceiptBinding struct {
	TrainID     string `json:"trainId"`
	CommandID   string `json:"commandId"`
	Repo        string `json:"repo"`
	Branch      string `json:"branch"`
	Image       string `json:"image"`
	RulesDigest string `json:"rulesDigest"`
	ItemsDigest string `json:"itemsDigest"`
}

type trainRecord struct {
	Version    int                   `json:"version"`
	Binding    trainReceiptBinding   `json:"binding"`
	State      string                `json:"state"`
	StartedAt  time.Time             `json:"startedAt"`
	FinishedAt *time.Time            `json:"finishedAt,omitempty"`
	LeaseID    string                `json:"leaseId,omitempty"`
	Base       string                `json:"base,omitempty"`
	Tip        string                `json:"tip,omitempty"`
	Result     *ContainerTrainResult `json:"result,omitempty"`
	Digest     string                `json:"digest"`
}

func trainBindingFor(cmdID string, args ContainerTrainArgs) trainReceiptBinding {
	return trainReceiptBinding{
		TrainID:     args.TrainID,
		CommandID:   cmdID,
		Repo:        args.Repo,
		Branch:      args.Branch,
		Image:       args.Image,
		RulesDigest: TrainDigest(args.Rules),
		ItemsDigest: args.itemsDigest(),
	}
}

func trainRecordDigest(rec trainRecord) string {
	rec.Digest = ""
	b, _ := json.Marshal(rec)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func readTrainRecord(path string) (trainRecord, error) {
	var rec trainRecord
	b, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, fmt.Errorf("train receipt is not JSON: %w", err)
	}
	switch {
	case rec.Version != trainRecordVersion:
		return rec, fmt.Errorf("train receipt has unsupported version %d", rec.Version)
	case rec.State != trainStatePreparing && rec.State != trainStatePushing && rec.State != trainStateFinished:
		return rec, fmt.Errorf("train receipt has invalid state %q", rec.State)
	case !runIDRE.MatchString(rec.Binding.TrainID) || rec.Binding.CommandID == "":
		return rec, errors.New("train receipt has invalid binding")
	case rec.State == trainStateFinished && (rec.Result == nil || rec.Result.Outcome == ""):
		return rec, errors.New("finished train receipt has no result")
	case rec.Digest == "" || rec.Digest != trainRecordDigest(rec):
		return rec, errors.New("train receipt checksum mismatch")
	}
	return rec, nil
}

func writeTrainRecord(path string, rec trainRecord) error {
	rec.Version = trainRecordVersion
	if rec.Result != nil {
		kept := *rec.Result
		kept.Replayed = false
		kept.ReceiptDigest = ""
		kept.Checks = nil
		for _, c := range rec.Result.Checks {
			c.Output = ""
			kept.Checks = append(kept.Checks, c)
		}
		rec.Result = &kept
	}
	rec.Digest = trainRecordDigest(rec)
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeReceiptFile(path, b)
}

func validTrainPushOutcome(o string) bool {
	return slices.Contains([]string{TrainOutcomePushed, TrainOutcomeBaseMoved, TrainOutcomeUncertain, TrainOutcomeNotRun}, o)
}

func validTrainPrepareOutcome(o string) bool {
	return slices.Contains([]string{
		TrainOutcomeReady, TrainOutcomeTriageEjected, TrainOutcomeConflict,
		TrainOutcomePolicyMismatch, TrainOutcomeChecksFailed, TrainOutcomeNotRun,
		TrainOutcomeLive, TrainOutcomeNotLive,
	}, o)
}

// Train executes a V2 container merge queue train end-to-end inside an ephemeral fenced container:
//   - Flock-protected durable receipt at <stateDir>/train/<trainID>.json prevents double pushes.
//   - Phase 1 runs `intelligence runner train prepare` with read-only git access (NO push token,
//     NO lease acquired). Any conflict, policy mismatch, or check/bisect failure exits immediately.
//   - Phase 2 (only on Phase 1 "ready") acquires the land lease, writes an in-flight receipt,
//     delivers the short-lived push token to io/push/land-token.json, runs `intelligence runner
//     train push` with --force-with-lease, immediately removes the push token, records the final
//     receipt, and tears down the container, network fence, and train credentials.
func (m *Manager) Train(ctx context.Context, cmdID string, attempt int, args ContainerTrainArgs) (ContainerTrainResult, error) {
	if !ValidCommandID(cmdID) {
		return ContainerTrainResult{}, errors.New("train needs a valid command id")
	}
	if err := args.Validate(); err != nil {
		return ContainerTrainResult{}, err
	}
	if attempt <= 0 {
		attempt = 1
	}
	if !args.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, args.Deadline)
		defer cancel()
	}

	receiptDir := filepath.Join(m.cfg.StateDir, "train")
	if err := os.MkdirAll(receiptDir, 0o700); err != nil {
		if attempt > 1 {
			return ContainerTrainResult{Outcome: TrainOutcomeUncertain, Detail: "cannot reach train receipts on redelivery: " + err.Error()}, nil
		}
		return ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "creating train receipt directory: " + err.Error()}, nil
	}
	unlock, err := lockFile(ctx, filepath.Join(receiptDir, args.TrainID+".lock"))
	if err != nil {
		return ContainerTrainResult{Outcome: TrainOutcomeUncertain, Detail: "another delivery of this train holds its lock: " + err.Error()}, nil
	}
	defer unlock()

	names, err := netfw.NamesFor(args.TrainID)
	if err != nil {
		return ContainerTrainResult{}, err
	}
	containerName := "it-" + names.Short
	trainDir := filepath.Join(m.cfg.StateDir, "train-work-"+names.Short)
	ioDir := filepath.Join(trainDir, "io")
	workDir := filepath.Join(trainDir, "work")
	bundlesDir := filepath.Join(ioDir, trainBundlesSubdir)
	pushDir := filepath.Join(ioDir, trainPushSubdir)

	// The lock covers teardown too. A crash can leave work behind even
	// after the final receipt, or before Run returned a container ID.
	_, statErr := os.Lstat(trainDir)
	leftover := !errors.Is(statErr, os.ErrNotExist)
	cleanup := leftover
	containerStarted := false
	defer func() {
		// A previous teardown may have removed the mounts while leaving
		// Docker resources behind. Even a stopped container or a network
		// alone needs the idempotent removal below.
		if !cleanup {
			probe, cancel := m.cleanupContext(ctx)
			running, err := m.cfg.Engine.Running(probe, containerName)
			cancel()
			cleanup = running || err != nil
		}
		if cleanup {
			removeAttemptToken(ioDir, trainPushSubdir)
			removeAttemptDirSafe(ioDir, trainPushSubdir, true)
			// A stalled server must not consume the time for local cleanup.
			revokeCtx, stop := m.cleanupContext(ctx)
			defer stop()
			if err := m.api.RevokeTrainCredentials(revokeCtx, args.TrainID); err != nil {
				var ae *APIError
				if !errors.As(err, &ae) || (ae.Status != http.StatusUnauthorized && ae.Status != http.StatusNotFound && ae.Status != http.StatusConflict) {
					m.cfg.Logf("runner: train %s: revoking train credentials: %v", args.TrainID, err)
				}
			}
		}
		removeCtx, done := m.cleanupContext(ctx)
		defer done()
		if containerStarted {
			_ = m.cfg.Engine.Stop(removeCtx, containerName, m.cfg.StopGrace)
		}
		if err := m.removeTrain(removeCtx, args.TrainID, trainDir); err != nil {
			m.cfg.Logf("runner: train %s: removing train: %v", args.TrainID, err)
		}
	}()

	binding := trainBindingFor(cmdID, args)
	receiptPath := filepath.Join(receiptDir, args.TrainID+".json")
	started := m.now().UTC()

	rec, rerr := readTrainRecord(receiptPath)
	switch {
	case rerr == nil && rec.Binding != binding:
		return ContainerTrainResult{
			Outcome:       TrainOutcomeUncertain,
			ReceiptDigest: rec.Digest,
			Detail:        "train receipt is bound to another command, target or item list: nothing ran again",
		}, nil
	case rerr == nil && rec.State == trainStateFinished && rec.Result != nil:
		res := *rec.Result
		res.Replayed = true
		res.ReceiptDigest = rec.Digest
		return res, nil
	case rerr == nil && rec.State == trainStatePushing:
		return ContainerTrainResult{
			Outcome:       TrainOutcomeUncertain,
			Base:          rec.Base,
			Tip:           rec.Tip,
			LeaseID:       rec.LeaseID,
			Replayed:      true,
			ReceiptDigest: rec.Digest,
			Detail:        "an earlier delivery entered Phase 2 push and did not record a final outcome: nothing ran again",
		}, nil
	case rerr != nil && !errors.Is(rerr, os.ErrNotExist):
		return ContainerTrainResult{
			Outcome: TrainOutcomeUncertain,
			Detail:  "train receipt could not be read (" + rerr.Error() + "): nothing ran again",
		}, nil
	case errors.Is(rerr, os.ErrNotExist) && attempt > 1:
		return ContainerTrainResult{
			Outcome: TrainOutcomeUncertain,
			Detail:  "redelivered train command has no local receipt: an earlier delivery may have pushed, nothing ran again",
		}, nil
	}

	if err := writeTrainRecord(receiptPath, trainRecord{
		Binding:   binding,
		State:     trainStatePreparing,
		StartedAt: started,
	}); err != nil {
		return ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "recording train start receipt: " + err.Error()}, nil
	}

	finish := func(res ContainerTrainResult) ContainerTrainResult {
		res.Detail = Redact(res.Detail)
		now := m.now().UTC()
		rec := trainRecord{
			Binding:    binding,
			State:      trainStateFinished,
			StartedAt:  started,
			FinishedAt: &now,
			LeaseID:    res.LeaseID,
			Base:       res.Base,
			Tip:        res.Tip,
			Result:     &res,
		}
		if err := writeTrainRecord(receiptPath, rec); err != nil {
			m.cfg.Logf("runner: train %s: writing final receipt: %v", args.TrainID, err)
		} else {
			if saved, err := readTrainRecord(receiptPath); err == nil {
				res.ReceiptDigest = saved.Digest
			}
		}
		return res
	}

	cleanup = true
	if leftover || rec.State == trainStatePreparing {
		// Only preparation can be repeated. Mint renews the credential of
		// this generation. Revoking it first would permanently disable it.
		if err := m.removeTrain(ctx, args.TrainID, trainDir); err != nil {
			return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "removing previous train: " + err.Error()}), nil
		}
	}
	for _, d := range []string{ioDir, bundlesDir, workDir, filepath.Join(workDir, "home"), filepath.Join(workDir, GoTmpDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "preparing train workdir: " + err.Error()}), nil
		}
	}

	hostName, _ := os.Hostname()
	if args.Merge != nil {
		hostName = "" // the host's key says which it is, whatever the machine calls itself
	}
	cred, err := m.api.MintTrainCredentials(ctx, args.TrainID, hostName, containerName, args.Image)
	if err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "minting train credentials: " + Redact(err.Error())}), nil
	}

	// Download and SHA-256 verify every item bundle into host-owned io/bundles/.
	for _, it := range args.Items {
		dst := filepath.Join(bundlesDir, trainBundleFile(it.BundleID))
		if err := m.api.DownloadTrainBundle(ctx, args.TrainID, it.BundleID, it.BundleSHA, it.BundleBytes, dst); err != nil {
			return finish(ContainerTrainResult{
				Outcome: TrainOutcomeNotRun,
				Detail:  fmt.Sprintf("downloading bundle %s for %s: %s", it.BundleID, short(it.RunID), Redact(err.Error())),
			}), nil
		}
	}

	// Best-effort seed from host's verified SavedCopies if present.
	savedCommit := ""
	if m.saved != nil && cred.AccountID > 0 {
		if id, ok := repoCopyID(cred.AccountID, args.Repo); ok {
			gctx, gcancel := context.WithTimeout(ctx, giveCopyTimeout)
			if rec, gerr := m.saved.give(gctx, id, filepath.Join(workDir, RepoCopyDir)); gerr == nil && rec.Commit != "" {
				savedCommit = rec.Commit
			}
			gcancel()
		}
	}

	// Write read-only gateway token (routes: ["git"]) — NO push token yet.
	gwBytes, err := json.Marshal(GatewayToken{Token: cred.GatewayToken, ExpiresAt: cred.ExpiresAt})
	if err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: err.Error()}), nil
	}
	if err := writeFileAtomic(filepath.Join(ioDir, GatewayName), gwBytes, 0o600); err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "writing read-only gateway token: " + err.Error()}), nil
	}

	// Create fenced network and start ephemeral V2 container (NoPaseo, no host secrets).
	if _, err := m.cfg.Network.Create(ctx, args.TrainID, m.cfg.Policy); err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "creating train network: " + err.Error()}), nil
	}

	netArgs, err := netfw.ContainerArgs(args.TrainID)
	if err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "train network args: " + err.Error()}), nil
	}
	gwURL := cmp.Or(strings.TrimSpace(cred.GatewayURL), strings.TrimSpace(m.cfg.GatewayURL))
	env := map[string]string{
		EnvIO:        IODir,
		EnvWork:      WorkDir,
		EnvPaseo:     "off",
		"HOME":       filepath.Join(WorkDir, "home"),
		"GOTMPDIR":   filepath.Join(WorkDir, GoTmpDir),
		EnvSecretDir: SecretDir,
	}
	for k, v := range map[string]string{
		EnvGitName:                   m.cfg.GitName,
		EnvGitEmail:                  m.cfg.GitEmail,
		"INTELLIGENCE_GATEWAY_URL":   gwURL,
		"INTELLIGENCE_GATEWAY_PROXY": m.cfg.GatewayProxy,
	} {
		if v != "" {
			env[k] = v
		}
	}
	if v := gatewayNoProxy(gwURL); v != "" && m.cfg.GatewayProxy != "" {
		env["NO_PROXY"], env["no_proxy"] = v, v
	}

	mounts := []Mount{
		{Source: workDir, Target: WorkDir},
		{Source: ioDir, Target: IODir},
	}
	if m.cfg.Binary != "" {
		mounts = append(mounts, Mount{Source: m.cfg.Binary, Target: RunnerBinary, ReadOnly: true})
	}
	if m.cfg.ToolsDir != "" {
		mounts = append(mounts, Mount{Source: m.cfg.ToolsDir, Target: ToolsDir, ReadOnly: true})
	}
	pids := args.PidsLimit
	if pids <= 0 {
		pids = 4096
	}
	ttl := 2 * time.Hour
	if !args.Deadline.IsZero() {
		if rem := time.Until(args.Deadline); rem > 0 {
			ttl = rem + 10*time.Minute
		}
	}
	cs := ContainerSpec{
		Name:   containerName,
		Image:  args.Image,
		User:   m.cfg.User,
		Env:    env,
		Mounts: mounts,
		Labels: map[string]string{
			LabelRun:             args.TrainID,
			"intelligence.train": args.TrainID,
			LabelExpires:         m.now().Add(ttl).UTC().Format(time.RFC3339),
		},
		Tmpfs:      []string{"/tmp:rw,nosuid,size=2g"},
		Network:    netArgs,
		Hosts:      m.cfg.Hosts,
		CPUs:       args.CPUs,
		MemoryMB:   args.MemoryMB,
		PidsLimit:  pids,
		Entrypoint: RunnerBinary,
		Cmd:        []string{"runner", "train", "wait"},
	}
	if err := m.cfg.Engine.Run(ctx, cs); err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "starting train container: " + Redact(err.Error())}), nil
	}
	containerStarted = true

	// Phase 1: prepare (read-only git, policy verification, rebase/stack, env services+setup, checks, O(log B) bisect).
	prepIn := TrainPrepareInput{
		TrainID:           args.TrainID,
		Repo:              args.Repo,
		Branch:            args.Branch,
		Rules:             args.Rules,
		RulesDigest:       binding.RulesDigest,
		Items:             args.Items,
		BundlesDir:        filepath.Join(IODir, trainBundlesSubdir),
		WorkDir:           filepath.Join(WorkDir, trainWorkSubdir),
		GatewayPath:       filepath.Join(IODir, GatewayName),
		GatewayURL:        gwURL,
		SavedCopy:         savedCommit,
		AllowNeedServices: true,
		Merge:             args.Merge,
	}
	prepOut, prepDone := m.execTrainPrepare(ctx, containerName, ioDir, trainPrepareInName, trainPrepareOutName, prepIn)
	if prepDone != nil {
		return finish(*prepDone), nil
	}
	if prepOut.Outcome == TrainOutcomeNeedServices {
		if prepOut.Environment == nil || len(prepOut.Environment.Services) == 0 {
			return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, Items: prepOut.Items, Detail: "train prepare requested services without an environment"}), nil
		}
		if err := m.startTrainServices(ctx, args.TrainID, args.CPUs, *prepOut.Environment); err != nil {
			return finish(ContainerTrainResult{
				Outcome: TrainOutcomeNotRun,
				Base:    prepOut.Base,
				Tip:     prepOut.Tip,
				Items:   prepOut.Items,
				Detail:  "starting train environment services: " + Redact(err.Error()),
			}), nil
		}
		checkIn := prepIn
		checkIn.Stage = "check"
		checkIn.AllowNeedServices = false
		prepOut, prepDone = m.execTrainPrepare(ctx, containerName, ioDir, trainPrepareCheckInName, trainPrepareCheckOutName, checkIn)
		if prepDone != nil {
			return finish(*prepDone), nil
		}
	}
	if prepOut.Outcome != TrainOutcomeReady {
		if !validTrainPrepareOutcome(prepOut.Outcome) {
			return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: fmt.Sprintf("unknown prepare outcome %q", prepOut.Outcome)}), nil
		}
		// Zero lease acquired, zero push token created.
		return finish(trainResultFromPrepare(prepOut)), nil
	}
	if !shaRE.MatchString(prepOut.Base) || !shaRE.MatchString(prepOut.Tip) || prepOut.Base == prepOut.Tip {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "train prepare returned invalid base/tip commits"}), nil
	}

	// Phase 2: Acquire land lease ONLY after Phase 1 is completely green.
	leaseChecks := slices.Clone(prepOut.Checks)
	for i := range leaseChecks {
		leaseChecks[i].Tests = nil
	}
	lease, err := m.waitTrainLease(ctx, args.TrainID, TrainLeaseRequest{
		ContainerID: containerName,
		CommandID:   cmdID,
		Base:        prepOut.Base,
		Tip:         prepOut.Tip,
		RulesDigest: binding.RulesDigest,
		Items:       prepOut.Items,
		Checks:      leaseChecks,
		RootToken:   cred.RootToken,
	})
	if err != nil {
		return finish(ContainerTrainResult{
			Outcome: TrainOutcomeNotRun,
			Base:    prepOut.Base,
			Tip:     prepOut.Tip,
			Items:   prepOut.Items,
			Checks:  prepOut.Checks,
			Detail:  "acquiring train lease: " + Redact(err.Error()),
		}), nil
	}
	if !lease.Acquired {
		if lease.LaneBusy {
			res := trainResultFromPrepare(prepOut)
			res.Outcome = TrainOutcomeLaneTimeout
			res.Detail = "Timed out waiting for the deployment lane. Nothing was pushed."
			return finish(res), nil
		}
		outcome := classifyLeaseRefusal(lease.RefusedReason)
		if lease.Waiting {
			outcome = TrainOutcomeNotRun
		}
		return finish(ContainerTrainResult{
			LeaseWaiting: lease.Waiting,
			Outcome:      outcome,
			Base:         prepOut.Base,
			Tip:          prepOut.Tip,
			Items:        prepOut.Items,
			Checks:       prepOut.Checks,
			Detail:       "lease refused: " + Redact(cmp.Or(lease.RefusedReason, "not acquired")),
		}), nil
	}

	// Write durable in-flight receipt BEFORE delivering push token or invoking push.
	if err := writeTrainRecord(receiptPath, trainRecord{
		Binding:   binding,
		State:     trainStatePushing,
		StartedAt: started,
		LeaseID:   lease.LeaseID,
		Base:      prepOut.Base,
		Tip:       prepOut.Tip,
	}); err != nil {
		return finish(ContainerTrainResult{
			Outcome: TrainOutcomeNotRun,
			Base:    prepOut.Base,
			Tip:     prepOut.Tip,
			LeaseID: lease.LeaseID,
			Items:   prepOut.Items,
			Checks:  prepOut.Checks,
			Detail:  "recording in-flight push receipt: " + err.Error(),
		}), nil
	}

	// Prepare symlink-safe Phase 2 push directory inside ioDir (unlinks any symlink or stale
	// directory planted by untrusted Phase 1 code without following it).
	pushTokBytes, err := json.Marshal(GatewayToken{Token: lease.PushGatewayToken, ExpiresAt: lease.ExpiresAt})
	if err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, LeaseID: lease.LeaseID, Detail: err.Error()}), nil
	}
	pushIn := TrainPushInput{
		TrainID:    args.TrainID,
		Repo:       args.Repo,
		Branch:     args.Branch,
		Base:       prepOut.Base,
		Tip:        prepOut.Tip,
		WorkDir:    filepath.Join(WorkDir, trainWorkSubdir),
		TokenPath:  filepath.Join(IODir, trainPushSubdir, LandTokenName),
		GatewayURL: gwURL,
		Merge:      args.Merge,
	}
	if args.Merge != nil {
		pushIn.Head = args.Items[0].HeadSHA
	}
	pushInBytes, err := json.Marshal(pushIn)
	if err != nil {
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, LeaseID: lease.LeaseID, Detail: err.Error()}), nil
	}

	ioRoot, subRoot, dirInfo, err := prepareAttemptDir(ioDir, trainPushSubdir)
	if err != nil {
		return finish(ContainerTrainResult{
			Outcome: TrainOutcomeNotRun,
			Base:    prepOut.Base,
			Tip:     prepOut.Tip,
			LeaseID: lease.LeaseID,
			Items:   prepOut.Items,
			Checks:  prepOut.Checks,
			Detail:  "preparing push directory: " + err.Error(),
		}), nil
	}
	closePushRoots := func() {
		_ = subRoot.Close()
		_ = ioRoot.Close()
	}
	if err := writeRootFileAtomic(subRoot, LandTokenName, pushTokBytes, 0o600); err != nil {
		closePushRoots()
		removeAttemptDirSafe(ioDir, trainPushSubdir, true)
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, LeaseID: lease.LeaseID, Detail: "writing push token: " + err.Error()}), nil
	}
	if err := writeRootFileAtomic(subRoot, trainPushInName, pushInBytes, 0o600); err != nil {
		_ = subRoot.Remove(LandTokenName)
		closePushRoots()
		removeAttemptDirSafe(ioDir, trainPushSubdir, true)
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, LeaseID: lease.LeaseID, Detail: "writing push input: " + err.Error()}), nil
	}
	if err := verifyAttemptDirUnchanged(ioRoot, trainPushSubdir, dirInfo); err != nil {
		_ = subRoot.Remove(LandTokenName)
		closePushRoots()
		removeAttemptDirSafe(ioDir, trainPushSubdir, true)
		return finish(ContainerTrainResult{Outcome: TrainOutcomeNotRun, Base: prepOut.Base, Tip: prepOut.Tip, LeaseID: lease.LeaseID, Detail: "push directory was tampered with: " + err.Error()}), nil
	}
	closePushRoots()

	pushExec, pushErr := m.cfg.Engine.Exec(ctx, containerName, m.cfg.User, WorkDir, []string{
		"intelligence", "runner", "train", "push",
		"--in", filepath.Join(IODir, trainPushSubdir, trainPushInName),
		"--out", filepath.Join(IODir, trainPushSubdir, trainPushOutName),
	})
	// Immediately delete the short-lived push token without following symlinks, read the bounded
	// non-symlink push output, then safely remove the push directory.
	removeAttemptToken(ioDir, trainPushSubdir)
	pushOut, pushReadErr := readTrainPushOutput(pushDir)
	removeAttemptDirSafe(ioDir, trainPushSubdir, true)

	baseRes := ContainerTrainResult{
		Base:    prepOut.Base,
		Tip:     prepOut.Tip,
		LeaseID: lease.LeaseID,
		Items:   slices.Clone(prepOut.Items),
		Checks:  prepOut.Checks,
		Deploy:  prepOut.Deploy,
	}
	if pushErr != nil {
		baseRes.Outcome = TrainOutcomeUncertain
		baseRes.Detail = "exec train push failed: " + Redact(pushErr.Error())
		return finish(baseRes), nil
	}
	if pushExec.ExitCode != 0 {
		if pushReadErr == nil && pushOut.Outcome == TrainOutcomeNotRun && pushOut.Base == prepOut.Base && pushOut.Tip == prepOut.Tip {
			baseRes.Outcome = TrainOutcomeNotRun
			baseRes.Detail = Redact(pushOut.Detail)
			return finish(baseRes), nil
		}
		baseRes.Outcome = TrainOutcomeUncertain
		baseRes.Detail = fmt.Sprintf("train push exited %d: %s", pushExec.ExitCode, lastLines(Redact(pushExec.Output), 20))
		return finish(baseRes), nil
	}
	if pushReadErr != nil || !validTrainPushOutcome(pushOut.Outcome) {
		baseRes.Outcome = TrainOutcomeUncertain
		baseRes.Detail = "train push left no valid result: push outcome uncertain"
		if pushReadErr != nil {
			baseRes.Detail = "reading train push output: " + pushReadErr.Error()
		}
		return finish(baseRes), nil
	}
	if pushOut.Base != prepOut.Base || pushOut.Tip != prepOut.Tip {
		baseRes.Outcome = TrainOutcomeUncertain
		baseRes.Detail = fmt.Sprintf("train push reported base/tip (%s/%s) mismatched Phase 1 (%s/%s): outcome uncertain",
			short(pushOut.Base), short(pushOut.Tip), short(prepOut.Base), short(prepOut.Tip))
		return finish(baseRes), nil
	}

	baseRes.Outcome = pushOut.Outcome
	baseRes.Detail = Redact(pushOut.Detail)
	if pushOut.Outcome == TrainOutcomePushed {
		for i := range baseRes.Items {
			if baseRes.Items[i].Status == "applied" {
				baseRes.Items[i].Status = "pushed"
			}
		}
	}
	return finish(baseRes), nil
}

// RemoveRun selects the full train ID label, including any services.
// Remove them before their network and before reusing the bind mounts.
func (m *Manager) removeTrain(ctx context.Context, id, dir string) error {
	if err := errors.Join(m.cfg.Engine.RemoveRun(ctx, id), m.cfg.Network.Remove(ctx, id)); err != nil {
		return err
	}
	return removeRunDir(dir)
}

func trainResultFromPrepare(p TrainPrepareOutput) ContainerTrainResult {
	return ContainerTrainResult{
		Outcome:          p.Outcome,
		Base:             p.Base,
		Tip:              p.Tip,
		Items:            p.Items,
		CulpritRunID:     p.CulpritRunID,
		CulpritRequestID: p.CulpritRequestID,
		Checks:           p.Checks,
		Probes:           p.Probes,
		Detail:           Redact(p.Detail),
		Deploy:           p.Deploy,
	}
}

// Retry only an explicit busy reply. No transaction or push permission
// spans the wait. Each request revalidates the same checked range.
func (m *Manager) waitTrainLease(ctx context.Context, trainID string, req TrainLeaseRequest) (TrainLeaseResponse, error) {
	const poll = 5 * time.Second
	until := m.now().Add(30 * time.Minute)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(until) {
		until = deadline
	}
	for {
		lease, err := m.api.AcquireTrainLease(ctx, trainID, req)
		if err != nil || lease.Acquired || !lease.LaneBusy || !m.now().Add(poll).Before(until) {
			return lease, err
		}
		select {
		case <-ctx.Done():
			return lease, nil
		case <-time.After(poll):
		}
	}
}

func classifyLeaseRefusal(reason string) string {
	lower := strings.ToLower(reason)
	switch {
	case strings.Contains(lower, "policy"), strings.Contains(lower, "seal"), strings.Contains(lower, "rules"):
		return TrainOutcomePolicyMismatch
	case strings.Contains(lower, "base"), strings.Contains(lower, "moved"):
		return TrainOutcomeBaseMoved
	default:
		return TrainOutcomeNotRun
	}
}

func (m *Manager) execTrainPrepare(ctx context.Context, containerName, ioDir, inName, outName string, in TrainPrepareInput) (TrainPrepareOutput, *ContainerTrainResult) {
	inBytes, err := json.Marshal(in)
	if err != nil {
		res := ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: err.Error()}
		return TrainPrepareOutput{}, &res
	}
	if err := writeFileAtomic(filepath.Join(ioDir, inName), inBytes, 0o600); err != nil {
		res := ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "writing prepare input: " + err.Error()}
		return TrainPrepareOutput{}, &res
	}
	prepExec, err := m.cfg.Engine.Exec(ctx, containerName, m.cfg.User, WorkDir, []string{
		"intelligence", "runner", "train", "prepare",
		"--in", filepath.Join(IODir, inName),
		"--out", filepath.Join(IODir, outName),
	})
	if err != nil {
		res := ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "exec train prepare: " + Redact(err.Error())}
		return TrainPrepareOutput{}, &res
	}
	prepOut, prepReadErr := readTrainPrepareOutputNamed(ioDir, outName)
	if prepExec.ExitCode != 0 {
		if prepReadErr == nil && prepOut.Outcome != "" && prepOut.Outcome != TrainOutcomeReady && prepOut.Outcome != TrainOutcomeNeedServices && validTrainPrepareOutcome(prepOut.Outcome) {
			res := trainResultFromPrepare(prepOut)
			return TrainPrepareOutput{}, &res
		}
		res := ContainerTrainResult{
			Outcome: TrainOutcomeNotRun,
			Detail:  fmt.Sprintf("train prepare failed (exit %d): %s", prepExec.ExitCode, lastLines(Redact(prepExec.Output), 20)),
		}
		return TrainPrepareOutput{}, &res
	}
	if prepReadErr != nil {
		res := ContainerTrainResult{Outcome: TrainOutcomeNotRun, Detail: "reading train prepare output: " + prepReadErr.Error()}
		return TrainPrepareOutput{}, &res
	}
	return prepOut, nil
}

// startTrainServices pulls and starts the services declared in .intelligence/environment.yaml on
// the train container's fenced network, waiting until each service reports ready. All service
// containers carry LabelRun=trainID so RemoveRun cleans them up with the train container.
func (m *Manager) startTrainServices(ctx context.Context, trainID string, cpus float64, env Environment) error {
	if len(env.Services) == 0 {
		return nil
	}
	eng, ok := m.cfg.Engine.(ServiceEngine)
	if !ok {
		return errors.New("this host's container engine cannot run services")
	}
	netArgs, err := netfw.ContainerArgs(trainID)
	if err != nil {
		return err
	}
	for _, s := range env.Services {
		if !eng.HasImage(ctx, s.Image) {
			pctx, cancel := context.WithTimeout(ctx, pullAllowance)
			perr := eng.PullPublic(pctx, s.Image)
			cancel()
			if perr != nil {
				return fmt.Errorf("service %s: pulling %s: %w", s.Name, s.Image, perr)
			}
		}
	}
	specs := make([]ServiceSpec, 0, len(env.Services))
	for _, s := range env.Services {
		specs = append(specs, ServiceSpec{
			RunID:      trainID,
			Generation: 1,
			Service:    s,
			Network:    netArgs,
			CPUs:       cpus,
		})
	}
	for _, s := range specs {
		if err := eng.RunService(ctx, s); err != nil {
			return fmt.Errorf("service %s: %w", s.Service.Name, err)
		}
	}
	started := time.Now()
	for _, s := range specs {
		if err := m.waitTrainService(ctx, s, started); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) waitTrainService(ctx context.Context, s ServiceSpec, started time.Time) error {
	name, container := s.Service.Name, s.Name()
	limit := DefaultReadyTimeout
	if s.Service.Ready != nil && s.Service.Ready.TimeoutSeconds > 0 {
		limit = time.Duration(s.Service.Ready.TimeoutSeconds) * time.Second
	}
	last := ""
	for {
		running, err := m.cfg.Engine.Running(ctx, container)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && !running {
			return fmt.Errorf("service %s stopped before it was ready%s", name, m.serviceLogs(ctx, container))
		}
		if err == nil && s.Service.Ready == nil {
			return nil
		}
		if err == nil {
			tctx, cancel := context.WithTimeout(ctx, readyTry)
			res, eerr := m.cfg.Engine.Exec(tctx, container, "", "", []string{"sh", "-c", s.Service.Ready.Run})
			cancel()
			if eerr == nil && res.ExitCode == 0 {
				return nil
			}
			last = res.Output
		}
		if time.Since(started) > limit {
			why := ""
			if t := outputTail(last); t != "" {
				why = ": " + t
			}
			return fmt.Errorf("service %s was not ready within %s: `%s`%s%s", name, seconds(int(limit/time.Second)),
				readyRun(s.Service), why, m.serviceLogs(ctx, container))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyEvery):
		}
	}
}

func readTrainPrepareOutputNamed(ioDir, name string) (TrainPrepareOutput, error) {
	var out TrainPrepareOutput
	b, err := readGuest(ioDir, name, maxAttemptResultBytes)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

func readTrainPushOutput(pushDir string) (TrainPushOutput, error) {
	var out TrainPushOutput
	b, err := readGuestResult(pushDir, trainPushOutName, maxAttemptResultBytes)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}
