package hostclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

func TestTrainDisabled(t *testing.T) {
	t.Parallel()
	w := new(Watcher)
	c := Command{Kind: MergeQueueReleaseKind, Args: []byte("{}")}
	if _, err := w.Execute(t.Context(), c); err == nil {
		t.Fatal("missing executor")
	}
	for _, raw := range []string{`{"op":"inspect","op":"push"}`, `{"op":"inspect","Op":"push"}`, `{} {}`, `{"extra":true}`} {
		if _, err := DecodeTrainArgs([]byte(raw)); err == nil {
			t.Fatal("accepted ambiguous input")
		}
	}
}

func TestTrainArgsLimit(t *testing.T) {
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000000001"
	target := runner.TrainTarget{Account: 1, Repo: "github.com/acme/app", GitHubRepoID: 1, Host: "builder", Branch: "main", Lane: "shared", Version: "v1", Authority: "pin", PolicyDigest: strings.Repeat("a", 64)}
	item := runner.PlanItem{RunID: id, Sha: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Bundle: id,
		Patch: []string{""}, Bytes: 1, SHA256: strings.Repeat("c", 64)}
	arg := TrainArgs{Target: target, Protocol: 1, Attempt: 1, Epoch: id, TrainID: id, Op: "assemble", Items: []runner.PlanItem{item}, InputDigest: runner.TrainDigest(item)}
	raw, err := json.Marshal(arg)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 512 << 10
	padding := limit - len(raw)
	for _, delta := range []int{-1, 0, 1} {
		arg.Items[0].Patch[0] = strings.Repeat("x", padding+delta)
		data, err := json.Marshal(arg)
		if err != nil || len(data) != limit+delta {
			t.Fatal("bad fixture", err)
		}
		if _, err := DecodeTrainArgs(data); (err == nil) != (delta <= 0) {
			t.Fatal("unexpected command limit", len(data), err)
		}
	}
}

// TestTrainResultFailure: a worker that reached no verdict says which kind, for the step it ran, and
// nothing else with it.
func TestTrainResultFailure(t *testing.T) {
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000000001"
	for _, c := range []struct {
		op, failure string
		ok          bool
	}{{"assemble", "time_limit", true}, {"test", "time_limit", true}, {"triage", "no_verdict", true},
		{"assemble", "no_verdict", false}, {"push", "time_limit", false}, {"triage", "anything", false}} {
		arg := TrainArgs{Op: c.op, Epoch: id}
		raw, err := json.Marshal(CommandResult{Train: &TrainResult{CommandID: id, RequestDigest: arg.Digest(), Failure: c.failure}})
		if err != nil {
			t.Fatal(err)
		}
		if r, err := DecodeTrainResult(raw, id, arg); (err == nil) != c.ok || err == nil && r.Failure != c.failure {
			t.Errorf("%s %s: %v", c.op, c.failure, err)
		}
		both, err := json.Marshal(CommandResult{Train: &TrainResult{CommandID: id, RequestDigest: arg.Digest(), Failure: c.failure, Triage: &TrainTriage{Code: "flaky"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeTrainResult(both, id, arg); err == nil {
			t.Errorf("%s: a failure came with a verdict", c.op)
		}
	}
}

func TestTrainSignedInspection(t *testing.T) {
	t.Parallel()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	target := runner.TrainTarget{Account: 1, Repo: "github.com/acme/app", GitHubRepoID: 1, Host: "builder", Branch: "main", Lane: "shared", Version: "v1", Authority: "pin", PolicyDigest: strings.Repeat("a", 64)}
	inspect := &TrainInspection{Kind: "member", RunID: "00000000-0000-4000-8000-000000000001", Workspace: "workspace"}
	a := TrainArgs{Target: target, Protocol: 1, Attempt: 1, Epoch: inspect.RunID, Op: "inspect", Inspect: inspect, InputDigest: runner.TrainDigest(inspect)}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{append(raw, '{'), bytes.Replace(raw, []byte(`"protocol":1`), []byte(`"protocol":2,"protocol":1`), 1), bytes.Repeat([]byte(" "), MaxPlanBytes+1), bytes.Replace(raw, []byte("workspace"), []byte("other"), 1)} {
		if _, err := DecodeTrainArgs(b); err == nil {
			t.Fatal("ambiguous payload")
		}
	}
	now := time.Now().UTC()
	command := Command{ID: inspect.RunID, Kind: MergeQueueReleaseKind, Args: raw, CreatedAt: now, ServerTime: now, ExpiresAt: now.Add(a.Budget()), Attempt: 1}
	command.TrainSignature = ed25519.Sign(key, a.SigningBytes(command))
	count := 0
	end := &TrainEndpoint{ServerKey: pub, Target: target, Member: true}
	w := &Watcher{Train: end}
	if _, err := w.Execute(t.Context(), command); err == nil {
		t.Fatal("missing executor")
	}
	end.Executor = &TrainService{Member: func(_ context.Context, run, workspace string, generation int) (TrainObservation, error) {
		count++
		if run != inspect.RunID || workspace != "workspace" || generation != 0 {
			t.Fatal("incorrect checkout")
		}
		return TrainObservation{Head: strings.Repeat("a", 40), Result: "pass", At: time.Now().UTC()}, nil
	}}
	for _, bad := range []func(*Command){
		func(c *Command) { c.TrainSignature = nil },
		func(c *Command) { c.Attempt++ },
		func(c *Command) { c.ExpiresAt = now },
		func(c *Command) { c.Args = bytes.Replace(c.Args, []byte("builder"), []byte("owner"), 1) },
		func(c *Command) { c.ID = "00000000-0000-4000-8000-000000000002" },
	} {
		c := command
		bad(&c)
		if _, err := w.Execute(t.Context(), c); err == nil || count != 0 {
			t.Fatal("unsigned or altered request")
		}
	}
	end.Member = false
	if _, err := w.Execute(t.Context(), command); err == nil {
		t.Fatal("wrong endpoint role")
	}
	end.Member = true
	out, err := w.Execute(t.Context(), command)
	if err != nil || out.Train == nil || out.Train.Observation == nil || out.Train.Observation.Result != "pass" || count != 1 {
		t.Fatalf("signed inspection failed: %v", err)
	}
}

// TestTrainEndpointRoles: a release host that also has runs takes each kind of command only with that
// kind's own key, and a host with runs alone takes no release command at all.
func TestTrainEndpointRoles(t *testing.T) {
	t.Parallel()
	server, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	question := TrainArgs{Op: "inspect", Inspect: &TrainInspection{Kind: "member"}}
	current := TrainArgs{Op: "inspect", Inspect: &TrainInspection{Kind: "current"}}
	push := TrainArgs{Op: "push"}
	for name, c := range map[string]struct {
		end                     TrainEndpoint
		question, current, push ed25519.PublicKey
	}{
		"release host":           {TrainEndpoint{ServerKey: server}, nil, server, server},
		"release host with runs": {TrainEndpoint{ServerKey: server, MemberKey: member}, member, server, server},
		"host with runs":         {TrainEndpoint{ServerKey: member, Member: true}, member, nil, nil},
		"no keys":                {TrainEndpoint{}, nil, nil, nil},
		"half a key":             {TrainEndpoint{ServerKey: server[:16], MemberKey: member[:16]}, nil, nil, nil},
	} {
		if !bytes.Equal(c.end.keyFor(question), c.question) || !bytes.Equal(c.end.keyFor(current), c.current) || !bytes.Equal(c.end.keyFor(push), c.push) {
			t.Errorf("%s: takes a command with the wrong key", name)
		}
	}
}

func TestTrainMultiRepoRouting(t *testing.T) {
	t.Parallel()
	pubA, keyA, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubB, keyB, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	targetA := runner.TrainTarget{Account: 1, Repo: "github.com/acme/alpha", GitHubRepoID: 1, Host: "builder", Branch: "main", Lane: "lane-a", Version: "v1", Authority: "pin", PolicyDigest: strings.Repeat("a", 64)}
	targetB := runner.TrainTarget{Account: 1, Repo: "github.com/acme/beta", GitHubRepoID: 2, Host: "builder", Branch: "main", Lane: "lane-b", Version: "v1", Authority: "pin", PolicyDigest: strings.Repeat("b", 64)}

	keyLaneA := TrainLaneKey{Repo: targetA.Repo, Lane: targetA.Lane}
	keyLaneB := TrainLaneKey{Repo: targetB.Repo, Lane: targetB.Lane}

	hits := map[string]int{}
	svc := &TrainService{
		Members: map[TrainLaneKey]func(context.Context, string, string, int) (TrainObservation, error){
			keyLaneA: func(context.Context, string, string, int) (TrainObservation, error) {
				hits["alpha"]++
				return TrainObservation{Head: strings.Repeat("1", 40), Result: "pass", At: time.Now().UTC()}, nil
			},
			keyLaneB: func(context.Context, string, string, int) (TrainObservation, error) {
				hits["beta"]++
				return TrainObservation{Head: strings.Repeat("2", 40), Result: "pass", At: time.Now().UTC()}, nil
			},
		},
	}
	end := &TrainEndpoint{
		Targets: map[TrainLaneKey]*TrainEndpoint{
			keyLaneA: {Target: targetA, ServerKey: pubA, Member: true, Executor: svc},
			keyLaneB: {Target: targetB, ServerKey: pubB, Member: true, Executor: svc},
		},
	}
	w := &Watcher{Train: end}

	sign := func(id string, target runner.TrainTarget, key ed25519.PrivateKey) Command {
		t.Helper()
		inspect := &TrainInspection{Kind: "member", RunID: id, Workspace: "ws"}
		a := TrainArgs{Target: target, Protocol: 1, Attempt: 1, Epoch: id, Op: "inspect", Inspect: inspect, InputDigest: runner.TrainDigest(inspect)}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		c := Command{ID: id, Kind: MergeQueueReleaseKind, Args: raw, CreatedAt: now, ServerTime: now, ExpiresAt: now.Add(a.Budget()), Attempt: 1}
		c.TrainSignature = ed25519.Sign(key, a.SigningBytes(c))
		return c
	}

	outA, err := w.Execute(t.Context(), sign("00000000-0000-4000-8000-000000000001", targetA, keyA))
	if err != nil || outA.Train == nil || outA.Train.Observation.Head != strings.Repeat("1", 40) {
		t.Fatalf("alpha route failed: %v %+v", err, outA)
	}
	outB, err := w.Execute(t.Context(), sign("00000000-0000-4000-8000-000000000002", targetB, keyB))
	if err != nil || outB.Train == nil || outB.Train.Observation.Head != strings.Repeat("2", 40) {
		t.Fatalf("beta route failed: %v %+v", err, outB)
	}
	// Cross-signed command (targetA signed with keyB) must fail.
	if _, err := w.Execute(t.Context(), sign("00000000-0000-4000-8000-000000000003", targetA, keyB)); err == nil {
		t.Fatal("accepted cross-signed repo command")
	}
	if hits["alpha"] != 1 || hits["beta"] != 1 {
		t.Fatalf("unexpected hit counts: %v", hits)
	}
}
