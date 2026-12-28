package hostclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

const MergeQueueReleaseKind = "merge_queue_release"

// Leave room for JSONB expansion and the signed command envelope.
const MaxTrainArgsBytes = 512 << 10

// MaxTrainKeep bounds the releases of a host that are not over: far more than any host has.
const MaxTrainKeep = 1000

var errTrain = errors.New("invalid or unauthorized release command")
var releaseDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type TrainInspection struct {
	Kind       string             `json:"kind"`
	RunID      string             `json:"runId,omitempty"`
	Workspace  string             `json:"workspace,omitempty"`
	Generation int                `json:"generation,omitempty"`
	Base       string             `json:"base,omitempty"`
	Head       string             `json:"head,omitempty"`
	Check      string             `json:"check,omitempty"`
	Build      *runner.TrainBuild `json:"build,omitempty"`
	// Keep is for clean: the checkouts of the releases that are not over.
	Keep []string `json:"keep,omitempty"`
}

// only says i has nothing beyond what want has.
func (i TrainInspection) only(want TrainInspection) bool { return reflect.DeepEqual(i, want) }

type TrainArgs struct {
	Protocol    int                `json:"protocol"`
	Target      runner.TrainTarget `json:"target"`
	Op          string             `json:"op"`
	Attempt     int                `json:"attempt"`
	TrainID     string             `json:"trainId,omitempty"`
	Epoch       string             `json:"epoch"`
	InputDigest string             `json:"inputDigest"`
	Lease       string             `json:"lease,omitempty"`
	Items       []runner.PlanItem  `json:"items,omitempty"`
	Build       *runner.TrainBuild `json:"build,omitempty"`
	Proof       *runner.TrainProof `json:"proof,omitempty"`
	Inspect     *TrainInspection   `json:"inspect,omitempty"`
}

type TrainObservation struct {
	Head   string    `json:"head,omitempty"`
	Result string    `json:"result"`
	At     time.Time `json:"at"`
}

type TrainTriage struct {
	RunID string `json:"runId,omitempty"`
	Code  string `json:"code"`
}

type TrainResult struct {
	CommandID     string                   `json:"commandId"`
	RequestDigest string                   `json:"requestDigest"`
	Observation   *TrainObservation        `json:"observation,omitempty"`
	Plan          *runner.PlanResult       `json:"plan,omitempty"`
	Build         *runner.TrainBuild       `json:"build,omitempty"`
	Proof         *runner.TrainProof       `json:"proof,omitempty"`
	Triage        *TrainTriage             `json:"triage,omitempty"`
	Push          *runner.TrainPushReceipt `json:"push,omitempty"`
	// Failure is a step that reached no verdict: time_limit (a rebuild or a check ran out of time) or
	// no_verdict (triage could not tell which change fails). The server caps how often it repeats.
	// line is a test or triage that never got its turn in the host's test line: it is asked again, uncounted.
	Failure string `json:"failure,omitempty"`
}

type TrainClaim struct {
	Digest string `json:"digest"`
	Lease  string `json:"lease"`
}

// TrainStep answers a host that asks whether the next check of its triage may start.
type TrainStep struct {
	OK bool `json:"ok"`
}

type SignedTrainGrant struct {
	Grant     runner.TrainGrant `json:"grant"`
	Signature []byte            `json:"signature"`
}

// Check duplicate keys before JSONB has a chance to discard one. Requiring
// a typed round trip also rejects case aliases, nulls and unrelated fields.
func trainJSON(raw []byte, dst any) error {
	if len(raw) == 0 || len(raw) > MaxPlanBytes {
		return errTrain
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var visit func(int) error
	visit = func(depth int) error {
		if depth > 32 {
			return errTrain
		}
		t, err := d.Token()
		if err != nil {
			return errTrain
		}
		if t != json.Delim('{') && t != json.Delim('[') {
			return nil
		}
		keys := map[string]bool{}
		for d.More() {
			if t == json.Delim('{') {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok || keys[key] {
					return errTrain
				}
				keys[key] = true
			}
			if err := visit(depth + 1); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if visit(0) != nil || d.Decode(new(any)) != io.EOF || json.Unmarshal(raw, dst) != nil {
		return errTrain
	}
	encoded, err := json.Marshal(dst)
	if err != nil {
		return errTrain
	}
	var a, b any
	left, right := json.NewDecoder(bytes.NewReader(raw)), json.NewDecoder(bytes.NewReader(encoded))
	left.UseNumber()
	right.UseNumber()
	if left.Decode(&a) != nil || right.Decode(&b) != nil || !reflect.DeepEqual(a, b) {
		return errTrain
	}
	return nil
}

func (i TrainInspection) valid(t runner.TrainTarget) bool {
	switch i.Kind {
	case "current":
		return i.only(TrainInspection{Kind: i.Kind})
	case "member":
		return runIDOK(i.RunID) && (i.Workspace != "") != (i.Generation > 0) && i.Generation >= 0 &&
			len(i.Workspace) <= 512 && i.only(TrainInspection{Kind: i.Kind, RunID: i.RunID, Workspace: i.Workspace, Generation: i.Generation})
	case "contains":
		return gitCommitSHARe.MatchString(i.Head) && i.only(TrainInspection{Kind: i.Kind, Head: i.Head})
	case "history":
		return gitCommitSHARe.MatchString(i.Base) && gitCommitSHARe.MatchString(i.Head) &&
			i.only(TrainInspection{Kind: i.Kind, Base: i.Base, Head: i.Head})
	case "check":
		return gitCommitSHARe.MatchString(i.Head) && i.Check != "" && len(i.Check) <= 4096 &&
			i.only(TrainInspection{Kind: i.Kind, Head: i.Head, Check: i.Check})
	case "range":
		return validTrainBuild(t, i.Build) && i.only(TrainInspection{Kind: i.Kind, Build: i.Build})
	case "clean":
		return len(i.Keep) <= MaxTrainKeep && !slices.ContainsFunc(i.Keep, func(id string) bool { return !releaseDigest.MatchString(id) }) &&
			i.only(TrainInspection{Kind: i.Kind, Keep: i.Keep})
	}
	return false
}

func validTrainBuild(t runner.TrainTarget, b *runner.TrainBuild) bool {
	if b == nil || b.Remote != t.Repo || b.Host != t.Host || b.Rules.Branch != t.Branch || b.Rules.Lane != t.Lane ||
		runner.TrainDigest(b.Rules) != t.PolicyDigest || !releaseDigest.MatchString(b.Checkout) ||
		len(b.Checks) == 0 || len(b.Post) == 0 || len(b.Train.Items) == 0 || len(b.Train.Items) > 100 {
		return false
	}
	base := b.Train.Base
	seen := map[string]bool{}
	for _, it := range b.Train.Items {
		if seen[it.RunID] || !runIDOK(it.RunID) || !gitCommitSHARe.MatchString(it.Sha) ||
			!gitCommitSHARe.MatchString(base) || !gitCommitSHARe.MatchString(it.Tip) || it.Base != base || it.Tip == base {
			return false
		}
		base, seen[it.RunID] = it.Tip, true
	}
	return base == b.Train.Tip && base != b.Train.Base
}

func DecodeTrainArgs(raw []byte) (TrainArgs, error) {
	var a TrainArgs
	if trainJSON(raw, &a) != nil || a.Protocol != 1 || !a.Target.Valid() || !runIDOK(a.Epoch) ||
		!releaseDigest.MatchString(a.InputDigest) || a.Attempt < 1 || a.Attempt > 2 {
		return TrainArgs{}, errTrain
	}
	encoded, err := json.Marshal(a)
	if err != nil || len(encoded) > MaxTrainArgsBytes {
		return TrainArgs{}, errTrain
	}
	if a.Op == "inspect" {
		if a.Inspect == nil || !a.Inspect.valid(a.Target) || a.TrainID != "" || len(a.Items) != 0 ||
			a.Build != nil || a.Proof != nil || a.Lease != "" || a.InputDigest != runner.TrainDigest(a.Inspect) {
			return TrainArgs{}, errTrain
		}
		return a, nil
	}
	if !runIDOK(a.TrainID) || a.Inspect != nil {
		return TrainArgs{}, errTrain
	}
	if a.Op == "assemble" {
		if len(a.Items) == 0 || len(a.Items) > 100 || a.Build != nil || a.Proof != nil || a.Lease != "" {
			return TrainArgs{}, errTrain
		}
		seen := map[string]bool{}
		for _, i := range a.Items {
			if !runIDOK(i.RunID) || seen[i.RunID] || !runIDOK(i.Bundle) || !gitCommitSHARe.MatchString(i.Sha) ||
				!gitCommitSHARe.MatchString(i.Base) || !releaseDigest.MatchString(i.SHA256) ||
				len(i.Patch) == 0 || i.Bytes < 1 || i.Bytes > runner.MaxChangeBundle {
				return TrainArgs{}, errTrain
			}
			seen[i.RunID] = true
		}
		return a, nil
	}
	if a.Build == nil || !validTrainBuild(a.Target, a.Build) || len(a.Items) != 0 {
		return TrainArgs{}, errTrain
	}
	switch a.Op {
	case "test":
		if a.Lease == "" && a.Proof == nil {
			return a, nil
		}
	case "triage":
		if a.Lease == "" && a.Proof != nil && a.Proof.Failed != "" && validTrainProof(*a.Build, *a.Proof) {
			return a, nil
		}
	case "push":
		if runIDOK(a.Lease) && a.Proof != nil && validTrainProof(*a.Build, *a.Proof) && a.Proof.Green(*a.Build) {
			return a, nil
		}
	}
	return TrainArgs{}, errTrain
}

func validTrainProof(b runner.TrainBuild, p runner.TrainProof) bool {
	n := len(p.Outcomes)
	if n == 0 || n > len(b.Checks) || p.Head != b.Train.Tip || p.Base != b.Train.Base || p.Host != b.Host || p.Checkout != b.Checkout {
		return false
	}
	for i, o := range p.Outcomes {
		if o.Output != "" || o.Run != b.Checks[i].Run || o.Name != b.Checks[i].Name {
			return false
		}
		if o.Result != runner.GatePass || o.ExitCode != 0 {
			return i == n-1 && o.Result == runner.GateFail && p.Failed == o.Name
		}
	}
	return p.Green(b)
}

func (a TrainArgs) Digest() string { return runner.TrainDigest(a) }

func (a TrainArgs) Budget() time.Duration {
	switch a.Op {
	case "inspect":
		return 10 * time.Second
	case "push":
		return 45 * time.Second
	case "assemble":
		return 20 * time.Minute
	}
	return 5 * time.Hour
}

func (a TrainArgs) SigningBytes(c Command) []byte {
	return []byte("intelligence/release/command/v1\n" + runner.TrainDigest([]any{
		c.ID, c.Kind, a.Target.Host, a.Digest(), c.Attempt, c.CreatedAt.UTC(), c.ServerTime.UTC(), c.ExpiresAt.UTC(),
	}))
}

func GrantBytes(g runner.TrainGrant) []byte {
	return []byte("intelligence/release/grant/v1\n" + runner.TrainDigest(g))
}

func (a TrainArgs) MatchesGrant(id string, g runner.TrainGrant) bool {
	return a.Op == "push" && a.Build != nil && g.Target == a.Target && g.CommandID == id &&
		g.Digest == a.Digest() && g.TrainID == a.TrainID && g.Epoch == a.Epoch && g.Lease == a.Lease &&
		g.Base == a.Build.Train.Base && g.Tip == a.Build.Train.Tip
}

// Accept a single typed result, never a command's free-text diagnostics.
func DecodeTrainResult(raw []byte, id string, a TrainArgs) (TrainResult, error) {
	var body struct {
		Train TrainResult `json:"train"`
	}
	if trainJSON(raw, &body) != nil {
		return TrainResult{}, errTrain
	}
	r := body.Train
	if r.CommandID != id || r.RequestDigest != a.Digest() {
		return TrainResult{}, errTrain
	}
	n := 0
	for _, present := range []bool{r.Observation != nil, r.Plan != nil, r.Proof != nil, r.Triage != nil, r.Push != nil, r.Failure != ""} {
		if present {
			n++
		}
	}
	if n != 1 || r.Build != nil && r.Plan == nil {
		return TrainResult{}, errTrain
	}
	if r.Failure != "" {
		if r.Failure == "time_limit" && (a.Op == "assemble" || a.Op == "test") || r.Failure == "no_verdict" && a.Op == "triage" ||
			r.Failure == "line" && (a.Op == "test" || a.Op == "triage") {
			return r, nil
		}
		return TrainResult{}, errTrain
	}
	switch a.Op {
	case "inspect":
		if v := r.Observation; v != nil && !v.At.IsZero() && slices.Contains([]string{"pass", "fail", "unknown", "waiting"}, v.Result) &&
			(gitCommitSHARe.MatchString(v.Head) || (v.Result == "unknown" || a.Inspect.Kind == "clean") && v.Head == "") {
			return r, nil
		}
	case "assemble":
		if p := r.Plan; p != nil && !p.NoFile && !p.Unchanged && p.ConfigError == "" && p.Mode == runner.QueueLand &&
			len(p.Steps) == 0 && p.Answers(runner.PlanRequest{Items: a.Items}) == nil {
			if len(p.Trains) == 0 && r.Build == nil || len(p.Trains) > 0 && r.Build != nil && validTrainBuild(a.Target, r.Build) &&
				reflect.DeepEqual(p.Trains[0], r.Build.Train) && reflect.DeepEqual(p.Out, r.Build.Out) {
				return r, nil
			}
		}
	case "test":
		if a.Build != nil && r.Proof != nil && validTrainProof(*a.Build, *r.Proof) {
			return r, nil
		}
	case "triage":
		if v := r.Triage; v != nil && a.Build != nil {
			if v.RunID == "" && slices.Contains([]string{"base", "flaky", "inconclusive"}, v.Code) ||
				v.Code == "member" && slices.ContainsFunc(a.Build.Train.Items, func(it runner.PlanOutcome) bool { return it.RunID == v.RunID }) {
				return r, nil
			}
		}
	case "push":
		if v := r.Push; v != nil && v.Valid(a.Target, id, a.Lease, a.Digest()) {
			return r, nil
		}
	}
	return TrainResult{}, errTrain
}

type TrainExecutor interface {
	ExecuteTrain(context.Context, Command, TrainArgs) (TrainResult, error)
}

// TrainLaneKey identifies a merge queue release lane on a host.
type TrainLaneKey struct {
	Repo string
	Lane string
}

// The member binding can inspect that member's checkout only.
type TrainEndpoint struct {
	Target    runner.TrainTarget
	ServerKey ed25519.PublicKey
	Member    bool
	// MemberKey, on a release host that has runs of its own, is what the server signs questions about
	// their checkouts with. Nil: such a host answers none.
	MemberKey ed25519.PublicKey
	Executor  TrainExecutor
	// Targets routes commands across multiple configured (repo, lane) endpoints on one host.
	Targets map[TrainLaneKey]*TrainEndpoint
}

func (h *TrainEndpoint) endpointFor(t runner.TrainTarget) *TrainEndpoint {
	if h == nil {
		return nil
	}
	if len(h.Targets) > 0 {
		if ep := h.Targets[TrainLaneKey{Repo: t.Repo, Lane: t.Lane}]; ep != nil && ep.Target == t {
			return ep
		}
	}
	if h.Target == t {
		return h
	}
	return nil
}

// keyFor is the key a must be signed with, nil when h does not answer such a command.
func (h *TrainEndpoint) keyFor(a TrainArgs) ed25519.PublicKey {
	key := h.ServerKey
	if member := a.Inspect != nil && a.Inspect.Kind == "member"; member && !h.Member {
		key = h.MemberKey
	} else if member != h.Member {
		key = nil
	}
	if len(key) != ed25519.PublicKeySize {
		return nil
	}
	return key
}

func (w *Watcher) executeTrain(ctx context.Context, c Command, a TrainArgs) (CommandResult, error) {
	h := w.Train.endpointFor(a.Target)
	now := time.Now()
	if h == nil || h.Executor == nil || h.Target != a.Target || h.keyFor(a) == nil ||
		c.Kind != MergeQueueReleaseKind || !runIDOK(c.ID) || c.Attempt < 1 || c.ServerTime.Before(c.CreatedAt) ||
		c.ServerTime.After(now.Add(5*time.Second)) || now.Sub(c.ServerTime) > 15*time.Second ||
		!now.Before(c.ExpiresAt) || c.ExpiresAt.Sub(c.CreatedAt) > a.Budget() ||
		!ed25519.Verify(h.keyFor(a), a.SigningBytes(c), c.TrainSignature) {
		return CommandResult{}, errTrain
	}
	ctx, cancel := context.WithDeadline(ctx, c.ExpiresAt)
	defer cancel()
	r, err := h.Executor.ExecuteTrain(ctx, c, a)
	if err != nil {
		return CommandResult{}, errTrain
	}
	r.CommandID, r.RequestDigest = c.ID, a.Digest()
	out := CommandResult{Train: &r}
	b, err := json.Marshal(out)
	if err != nil {
		return CommandResult{}, errTrain
	}
	if _, err := DecodeTrainResult(b, c.ID, a); err != nil {
		return CommandResult{}, errTrain
	}
	return out, nil
}
