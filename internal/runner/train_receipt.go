package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (h GitHubTrain) Assemble(ctx context.Context, items []PlanItem, bundle func(context.Context, string) (string, error)) (TrainBuild, PlanResult, error) {
	if h.Isolation == nil || bundle == nil || len(items) == 0 {
		return TrainBuild{}, PlanResult{}, errTrainRead
	}
	base, err := h.Current(ctx)
	if err != nil {
		return TrainBuild{}, PlanResult{}, err
	}
	local := h.local()
	local.Bundle = bundle
	b, plan, err := local.assemble(ctx, items, base, PlanOptions{isolation: h.Isolation, fetch: func(ctx context.Context, repo, dst string) error {
		if err := h.fetch(ctx, repo, dst, base); err != nil {
			return err
		}
		return local.policyAt(ctx, repo, base)
	}})
	if err != nil {
		if TrainTimedOut(err) {
			return TrainBuild{}, PlanResult{}, ErrTrainTimedOut
		}
		if errors.Is(err, ErrTrainLine) {
			return TrainBuild{}, PlanResult{}, ErrTrainLine
		}
		return TrainBuild{}, PlanResult{}, errTrainRead
	}
	plan.Steps = nil
	for i := range plan.Out {
		plan.Out[i].Why = plan.Out[i].State
		plan.Out[i].Files = nil
	}
	if len(plan.Trains) == 0 {
		return b, plan, nil
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return TrainBuild{}, PlanResult{}, errTrainRead
	}
	b.Checkout = hex.EncodeToString(id[:])
	if err := writeReceiptFile(filepath.Join(h.Dir, b.Checkout+".build"), []byte(TrainDigest(b))); err != nil {
		return TrainBuild{}, PlanResult{}, errTrainRead
	}
	return b, plan, nil
}

func (h GitHubTrain) matches(b TrainBuild, suffix string, value any) bool {
	if !trainHash.MatchString(b.Checkout) {
		return false
	}
	name := filepath.Join(h.Dir, b.Checkout+suffix)
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 64 {
		return false
	}
	data, err := os.ReadFile(name)
	return err == nil && string(data) == TrainDigest(value)
}

func (h GitHubTrain) CheckRange(ctx context.Context, b TrainBuild) error {
	if !h.bound() {
		return errTrainRead
	}
	if b.Host != h.Target.Host || b.Remote != h.Target.Repo || TrainDigest(b.Rules) != h.Target.PolicyDigest {
		return ErrTrainMismatch
	}
	if !h.matches(b, ".build", b) {
		return errTrainRead
	}
	local := h.local()
	b.Checkout = filepath.Join(h.Dir, b.Checkout)
	if err := local.checkRange(ctx, local.repo(), b); err != nil {
		return err
	}
	at := b.Train.Base
	for _, it := range b.Train.Items {
		if it.Base != at || it.Tip == at || !shaRE.MatchString(it.Tip) {
			return ErrTrainMismatch
		}
		count, err := git(ctx, local.env(), local.repo(), "rev-list", "--count", at+".."+it.Tip)
		if err != nil {
			return errTrainRead
		}
		if err := trainAncestor(ctx, local.env(), local.repo(), at, it.Tip); err != nil {
			return err
		}
		if count != strconv.Itoa(it.Commits) {
			return ErrTrainMismatch
		}
		at = it.Tip
	}
	if at != b.Train.Tip {
		return ErrTrainMismatch
	}
	return nil
}

// detached makes a checkout of head at path, in use until the function it returns is called. Its
// origin/<branch> is base, the train's, so checks that compare with it need no network.
func (h GitHubTrain) detached(ctx context.Context, path, base, head string) (func(), error) {
	if err := os.Mkdir(path, 0o700); err != nil {
		return nil, errTrainRead
	}
	unlock, err := useCheckout(path)
	if err != nil {
		_ = os.RemoveAll(path) // a later try makes it again
		return nil, errTrainRead
	}
	local := h.local()
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"fetch", "--no-tags", "--no-recurse-submodules", "--", local.repo(), head},
		{"checkout", "--quiet", "--detach", head},
		{"update-ref", "refs/remotes/origin/" + h.Target.Branch, base},
	} {
		if _, err := git(ctx, local.env(), path, args...); err != nil {
			_ = os.RemoveAll(path)
			unlock()
			return nil, errTrainRead
		}
	}
	return unlock, nil
}

// WatchCheckout is a checkout of the release head for one command that looks at its deployment, and the
// function that removes it.
func (h GitHubTrain) WatchCheckout(ctx context.Context, head string) (string, func(), error) {
	if !h.bound() || !shaRE.MatchString(head) {
		return "", nil, errTrainRead
	}
	dir, err := os.MkdirTemp(h.Dir, "watch-")
	if err != nil {
		return "", nil, errTrainRead
	}
	remove := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "checkout")
	unlock, err := h.detached(ctx, path, head, head)
	if err != nil {
		remove()
		return "", nil, err
	}
	return path, func() { unlock(); remove() }, nil
}

func (h GitHubTrain) clean(ctx context.Context, path, head string) bool {
	for _, dir := range []string{path, filepath.Join(path, ".git")} {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return false
		}
	}
	return h.local().clean(ctx, path, head)
}

func (h GitHubTrain) check(ctx context.Context, before func(context.Context) error, dir, base, head string, c GateCheck) (GateOutcome, error) {
	if h.Isolation == nil || !h.clean(ctx, dir, head) {
		return GateOutcome{}, errTrainRead
	}
	o, err := h.Isolation.Run(ctx, before, dir, append(trainCheckEnv(), "INTELLIGENCE_LAND_RANGE="+base+".."+head), c)
	if errors.Is(err, ErrTrainStep) {
		return GateOutcome{}, err
	}
	if err == nil && o.Name == c.Name && o.Run == c.Run && o.Result == GateTimeout && ctx.Err() == nil {
		return GateOutcome{}, ErrTrainTimedOut
	}
	if errors.Is(err, ErrTrainLine) {
		return GateOutcome{}, ErrTrainLine // the check never started, which is not missing evidence
	}
	if err != nil || o.Name != c.Name || o.Run != c.Run || o.Result != GatePass && o.Result != GateFail ||
		ctx.Err() != nil || !h.clean(ctx, dir, head) {
		return GateOutcome{}, errTrainRead
	}
	o.Output = ""
	return o, nil
}

func (h GitHubTrain) Test(ctx context.Context, b TrainBuild) (TrainProof, error) {
	if h.Isolation == nil || h.CheckRange(ctx, b) != nil {
		return TrainProof{}, errTrainRead
	}
	p := TrainProof{Head: b.Train.Tip, Base: b.Train.Base, Host: b.Host, Checkout: b.Checkout}
	dir := filepath.Join(h.Dir, b.Checkout)
	unlock, err := h.detached(ctx, dir, p.Base, p.Head)
	if err != nil {
		return TrainProof{}, err
	}
	defer unlock()
	// This attempt created the checkout exclusively. Only a completed
	// receipt may keep it across retries of the same build.
	recorded := false
	defer func() {
		if !recorded {
			_ = os.RemoveAll(dir)
		}
	}()
	for _, c := range b.Checks {
		o, err := h.check(ctx, nil, dir, p.Base, p.Head, c)
		if err != nil {
			return TrainProof{}, err
		}
		p.Outcomes = append(p.Outcomes, o)
		if o.Result != GatePass {
			p.Failed = c.Name
			break
		}
	}
	if err := writeReceiptFile(dir+".proof", []byte(TrainDigest([]any{b, p}))); err != nil {
		return TrainProof{}, err
	}
	recorded = true
	return p, nil
}

func (h GitHubTrain) Triage(ctx context.Context, b TrainBuild, p TrainProof) (string, string, error) {
	n := len(p.Outcomes) - 1
	if h.Isolation == nil || h.Before == nil || n < 0 || n >= len(b.Checks) || p.Failed == "" || b.Checks[n].Name != p.Failed ||
		!h.matches(b, ".proof", []any{b, p}) || h.CheckRange(ctx, b) != nil {
		return "", "", errTrainRead
	}
	before := func(ctx context.Context) error {
		if err := h.Before(ctx); err != nil {
			return errors.Join(ErrTrainStep, err)
		}
		return nil
	}
	fails := func(head string) (bool, error) {
		dir, err := os.MkdirTemp(h.Dir, "triage-")
		if err != nil {
			return false, errTrainRead
		}
		defer func() { _ = os.RemoveAll(dir) }()
		held, err := useCheckout(dir)
		if err != nil {
			return false, errTrainRead
		}
		defer held()
		path := filepath.Join(dir, "checkout")
		unlock, err := h.detached(ctx, path, p.Base, head)
		if err != nil {
			return false, err
		}
		defer unlock()
		o, err := h.check(ctx, before, path, p.Base, head, b.Checks[n])
		return o.Result == GateFail, err
	}
	if red, err := fails(p.Head); err != nil {
		return "", "", err
	} else if !red {
		return "", "flaky", nil
	}
	if red, err := fails(p.Base); err != nil {
		return "", "", err
	} else if red {
		return "", "base", nil
	}
	culprit, found, err := BisectTrain(b.Train.Items, p.Head, fails)
	if err != nil {
		return "", "", err
	}
	if found {
		return culprit.RunID, "member", nil
	}
	return "", "inconclusive", nil
}

type TrainPushReceipt struct {
	Target    TrainTarget `json:"target"`
	CommandID string      `json:"commandId"`
	Lease     string      `json:"lease"`
	Request   string      `json:"request"`
	Result    string      `json:"result"`
	Digest    string      `json:"digest"`
}

func (r TrainPushReceipt) checksum() string {
	r.Digest = ""
	return TrainDigest(r)
}

func (r TrainPushReceipt) Valid(t TrainTarget, id, lease, request string) bool {
	return r.Target == t && r.CommandID == id && r.Lease == lease && r.Request == request && r.Digest == r.checksum() &&
		slices.Contains([]string{"sent", "unknown", "unsent"}, r.Result)
}

// Mark the lease durably before requesting authority. A missing record on
// redelivery, or any unfinished record, leaves the outcome unknown.
// claim returns the grant, and the grant with its signature as ReleaseGrantHeader has it.
func (h GitHubTrain) PushExact(ctx context.Context, intent TrainGrant, attempt int, b TrainBuild, p TrainProof, relay TrainRelay, claim func(context.Context) (TrainGrant, string, error)) (TrainPushReceipt, error) {
	if !h.bound() || h.Isolation == nil || claim == nil || relay.Key == nil || !strings.HasPrefix(relay.URL, "https://") || attempt < 1 || !runIDRE.MatchString(intent.Lease) ||
		!runIDRE.MatchString(intent.CommandID) || !runIDRE.MatchString(intent.TrainID) || !runIDRE.MatchString(intent.Epoch) ||
		!trainHash.MatchString(intent.Digest) || intent.Target != h.Target || intent.Base != b.Train.Base || intent.Tip != b.Train.Tip {
		return TrainPushReceipt{}, errTrainRead
	}
	path := filepath.Join(h.Dir, "send-"+intent.Lease)
	unlock, err := lockFile(ctx, path+".lock")
	if err != nil {
		return TrainPushReceipt{}, errTrainRead
	}
	defer unlock()
	var r TrainPushReceipt
	data, err := os.ReadFile(path)
	if err == nil && json.Unmarshal(data, &r) == nil && r.Valid(h.Target, intent.CommandID, intent.Lease, intent.Digest) {
		return r, nil
	}
	if attempt != 1 || !errors.Is(err, os.ErrNotExist) || writeReceiptFile(path, []byte("started")) != nil {
		return TrainPushReceipt{}, errTrainRead
	}
	r = TrainPushReceipt{Target: h.Target, CommandID: intent.CommandID, Lease: intent.Lease, Request: intent.Digest, Result: "unsent"}
	valid := func() bool {
		return p.Green(b) && h.matches(b, ".proof", []any{b, p}) && h.CheckRange(ctx, b) == nil &&
			h.clean(ctx, filepath.Join(h.Dir, b.Checkout), intent.Tip)
	}
	if held, err := useCheckout(filepath.Join(h.Dir, b.Checkout)); err == nil {
		defer held()
	}
	if valid() {
		g, signed, err := claim(ctx)
		intent.Expires = g.Expires
		if err != nil || intent != g || !time.Now().Before(g.Expires) || time.Until(g.Expires) > 45*time.Second {
			r.Result = "unknown"
		} else if valid() {
			r.Result = h.send(ctx, g, signed, relay)
		}
	}
	r.Digest = r.checksum()
	data, err = json.Marshal(r)
	if err != nil || writeReceiptFile(path, data) != nil {
		return TrainPushReceipt{}, errTrainRead
	}
	return r, nil
}

// trainPostBuffer is above the largest push that the broker takes, so that git sends a push in one request.
// For one that does not fit, git first sends an empty push, and the broker refuses that.
const trainPostBuffer = 64 << 20

// headerValue says whether v fits on one header line: a line break in it would make another header.
func headerValue(v string) bool {
	return v != "" && len(v) <= 8<<10 && !strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r > '~' })
}

// send makes the push that g grants, through the relay. "sent" and "unsent" are certain. A push that the
// relay refused is "unknown" too: an earlier one for the same lease may have gone through.
func (h GitHubTrain) send(ctx context.Context, g TrainGrant, signed string, relay TrainRelay) string {
	ctx, cancel := context.WithDeadline(ctx, g.Expires)
	defer cancel()
	if tip, err := h.Current(ctx); err != nil || tip != g.Base {
		return "unsent"
	}
	dir, err := os.MkdirTemp(h.Dir, "guard-")
	if err != nil {
		return "unsent"
	}
	defer func() { _ = os.RemoveAll(dir) }()
	dst := "refs/heads/" + h.Target.Branch
	guard := "#!/bin/sh\nset -eu\nread -r src new dst old extra || exit 1\n" +
		"[ \"$new\" = '" + g.Tip + "' ] && [ \"$dst\" = '" + dst + "' ] && [ \"$old\" = '" + g.Base + "' ] && [ -z \"$extra\" ] || exit 1\n" +
		"if read -r more; then exit 1; fi\nexit 0\n"
	hook := filepath.Join(dir, "pre-push")
	if os.WriteFile(hook, []byte(guard), 0o500) != nil || !probeTrainGuard(ctx, hook, g.Tip, dst, g.Base) {
		return "unsent"
	}
	key, err := relay.Key(ctx)
	if err != nil || !headerValue(key) || !headerValue(signed) || ctx.Err() != nil {
		return "unsent"
	}
	info, err := os.Lstat(hook)
	if err != nil || info == nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o500 {
		return "unsent"
	}
	if data, err := os.ReadFile(hook); err != nil || string(data) != guard {
		return "unsent"
	}
	out, err := h.transport(ctx, relay.URL, []string{"Authorization: Bearer " + key, ReleaseGrantHeader + ": " + signed}, h.local().repo(), dir,
		"-c", fmt.Sprintf("http.postBuffer=%d", trainPostBuffer), "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", "--", relay.URL, g.Tip+":"+dst)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err == nil && len(lines) == 3 && strings.HasPrefix(lines[0], "To ") && strings.HasPrefix(lines[1], " \t"+g.Tip+":"+dst+"\t") && lines[2] == "Done" {
		return "sent"
	}
	return "unknown"
}

// Git can skip a non-executable hook even when its mode bits look right.
// Exercise both outcomes before sending anything.
func probeTrainGuard(ctx context.Context, hook, tip, dst, base string) bool {
	run := func(old string) error {
		input := tip + " " + tip + " " + dst + " " + old + "\n"
		for attempt := 1; ; attempt++ {
			cmd := exec.CommandContext(ctx, hook)
			cmd.Env = trainCheckEnv()
			cmd.Stdin = strings.NewReader(input)
			err := cmd.Run()
			// A concurrent fork can briefly retain the hook's write descriptor.
			if !errors.Is(err, syscall.ETXTBSY) || attempt >= 10 {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if run(base) != nil {
		return false
	}
	var exit *exec.ExitError
	return errors.As(run(tip), &exit) && exit != nil && exit.ExitCode() == 1 && ctx.Err() == nil
}
