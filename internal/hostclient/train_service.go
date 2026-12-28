package hostclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// A release service has its own pinned endpoint, server key and isolation
// provider. A member-only endpoint supplies just the checkout observer.
// Multi-repo/lane hosts populate Gits, ServerKeys, Members and Checks keyed by
// TrainLaneKey; single-repo callers may still use the singular fields.
type TrainService struct {
	Git        *runner.GitHubTrain
	Gits       map[TrainLaneKey]*runner.GitHubTrain
	ServerKey  ed25519.PublicKey
	ServerKeys map[TrainLaneKey]ed25519.PublicKey
	Server     string
	Key        func(context.Context) (string, error)
	Member     func(context.Context, string, string, int) (TrainObservation, error)
	Members    map[TrainLaneKey]func(context.Context, string, string, int) (TrainObservation, error)
	Check      func(context.Context, string, string) (TrainObservation, error)
	Checks     map[TrainLaneKey]func(context.Context, string, string) (TrainObservation, error)
	testTLS    *tls.Config
}

func (s *TrainService) gitFor(t runner.TrainTarget) *runner.GitHubTrain {
	if h := s.Gits[TrainLaneKey{Repo: t.Repo, Lane: t.Lane}]; h != nil && h.Target == t {
		return h
	}
	if s.Git != nil && s.Git.Target == t {
		return s.Git
	}
	return nil
}

func (s *TrainService) memberFor(t runner.TrainTarget) func(context.Context, string, string, int) (TrainObservation, error) {
	if fn := s.Members[TrainLaneKey{Repo: t.Repo, Lane: t.Lane}]; fn != nil {
		return fn
	}
	return s.Member
}

func (s *TrainService) checkFor(t runner.TrainTarget) func(context.Context, string, string) (TrainObservation, error) {
	if fn := s.Checks[TrainLaneKey{Repo: t.Repo, Lane: t.Lane}]; fn != nil {
		return fn
	}
	return s.Check
}

func (s *TrainService) serverKeyFor(t runner.TrainTarget) ed25519.PublicKey {
	if k := s.ServerKeys[TrainLaneKey{Repo: t.Repo, Lane: t.Lane}]; len(k) == ed25519.PublicKeySize {
		return k
	}
	return s.ServerKey
}

const releasesPath = "/api/queue/releases/" // the server's routes for release hosts

func (s *TrainService) ExecuteTrain(ctx context.Context, c Command, a TrainArgs) (TrainResult, error) {
	var r TrainResult
	if s == nil {
		return r, errTrain
	}
	if i := a.Inspect; i != nil && i.Kind == "member" {
		member := s.memberFor(a.Target)
		if member == nil {
			return r, errTrain
		}
		v, err := member(ctx, i.RunID, i.Workspace, i.Generation)
		if err != nil {
			v = TrainObservation{Result: "unknown", At: time.Now().UTC()}
		}
		r.Observation = &v
		return r, nil
	}
	h := s.gitFor(a.Target)
	if h == nil || a.Target != h.Target {
		return r, errTrain
	}
	switch a.Op {
	case "inspect":
		if a.Inspect == nil {
			return r, errTrain
		}
		v := s.inspect(ctx, h, *a.Inspect, s.checkFor(a.Target))
		r.Observation = &v
	case "assemble":
		return s.assemble(ctx, h, c.ID, a.Items)
	case "test":
		if a.Build == nil {
			return r, errTrain
		}
		p, err := h.Test(ctx, *a.Build)
		if r.Failure = checkFailure(err, "time_limit"); r.Failure != "" {
			return r, nil
		}
		if err != nil {
			return r, errTrain
		}
		r.Proof = &p
	case "triage":
		if a.Build == nil || a.Proof == nil {
			return r, errTrain
		}
		g := *h
		g.Before = func(ctx context.Context) error {
			var step TrainStep
			if s.post(ctx, c.ID+"/step", TrainClaim{Digest: a.Digest()}, &step) != nil || !step.OK {
				return errTrain
			}
			return nil
		}
		id, code, err := g.Triage(ctx, *a.Build, *a.Proof)
		if r.Failure = checkFailure(err, "no_verdict"); r.Failure != "" {
			return r, nil
		}
		if err != nil {
			return r, errTrain
		}
		r.Triage = &TrainTriage{RunID: id, Code: code}
	case "push":
		serverKey := s.serverKeyFor(a.Target)
		if a.Build == nil || a.Proof == nil || len(serverKey) != ed25519.PublicKeySize || s.Key == nil {
			return r, errTrain
		}
		intent := runner.TrainGrant{Target: a.Target, CommandID: c.ID, Digest: a.Digest(), Epoch: a.Epoch, TrainID: a.TrainID,
			Lease: a.Lease, Base: a.Build.Train.Base, Tip: a.Build.Train.Tip}
		relay := runner.TrainRelay{URL: strings.TrimRight(s.Server, "/") + releasesPath + c.ID + "/git", Key: s.Key}
		out, err := h.PushExact(ctx, intent, c.Attempt, *a.Build, *a.Proof, relay, func(ctx context.Context) (runner.TrainGrant, string, error) {
			var signed SignedTrainGrant
			if s.post(ctx, c.ID+"/claim", TrainClaim{Digest: intent.Digest, Lease: a.Lease}, &signed) != nil ||
				!a.MatchesGrant(c.ID, signed.Grant) || signed.Grant.Expires.After(c.ExpiresAt) ||
				!ed25519.Verify(serverKey, GrantBytes(signed.Grant), signed.Signature) {
				return runner.TrainGrant{}, "", errTrain
			}
			raw, err := json.Marshal(signed)
			if err != nil {
				return runner.TrainGrant{}, "", errTrain
			}
			return signed.Grant, base64.StdEncoding.EncodeToString(raw), nil
		})
		if err != nil {
			return r, errTrain
		}
		r.Push = &out
	default:
		return r, errTrain
	}
	return r, nil
}

// checkFailure is what a test or a triage that ended with err reports in place of a verdict: line when it
// never got its turn, timedOut when a check ran out of time, "" for any other error or none.
func checkFailure(err error, timedOut string) string {
	switch {
	case errors.Is(err, runner.ErrTrainLine):
		return "line"
	case errors.Is(err, runner.ErrTrainTimedOut):
		return timedOut
	}
	return ""
}

func (s *TrainService) inspect(ctx context.Context, h *runner.GitHubTrain, i TrainInspection, check func(context.Context, string, string) (TrainObservation, error)) TrainObservation {
	var v TrainObservation
	var err error
	switch i.Kind {
	case "current":
		v.Head, err = h.Current(ctx)
	case "history":
		var excludes bool
		v.Head, excludes, err = h.ExcludesPush(ctx, i.Base, i.Head)
		if !excludes {
			err = errTrain
		}
	case "contains":
		v.Head, err = h.ContainsPush(ctx, i.Head)
	case "clean":
		if err = h.Clean(ctx, i.Keep); errors.Is(err, runner.ErrTrainStuck) {
			return TrainObservation{Result: "fail", At: time.Now().UTC()}
		}
	case "range":
		if i.Build == nil {
			err = errTrain
		} else {
			v.Head = i.Build.Train.Tip
			err = h.CheckRange(ctx, *i.Build)
		}
	case "check":
		if check != nil {
			if observed, err := check(ctx, i.Head, i.Check); err == nil {
				return observed
			}
		}
		err = errTrain
	default:
		err = errTrain
	}
	v.At = time.Now().UTC()
	switch {
	case err == nil:
		v.Result = "pass"
	case errors.Is(err, runner.ErrTrainMismatch):
		v.Result = "fail"
	default:
		v.Result, v.Head = "unknown", ""
	}
	return v
}

func (s *TrainService) client() *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: s.testTLS}, Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *TrainService) post(ctx context.Context, path string, value, out any) error {
	if !strings.HasPrefix(s.Server, "https://") || s.Key == nil {
		return errTrain
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return errTrain
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.Server, "/")+releasesPath+path, bytes.NewReader(raw))
	if err != nil || req.URL.User != nil || req.URL.Host == "" || req.URL.RawQuery != "" || req.URL.Fragment != "" {
		return errTrain
	}
	key, err := s.Key(ctx)
	if err != nil || key == "" {
		return errTrain
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	client := s.client()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return errTrain
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != http.StatusOK || len(body) > 65536 || trainJSON(body, out) != nil {
		return errTrain
	}
	return nil
}

func (s *TrainService) assemble(ctx context.Context, h *runner.GitHubTrain, command string, items []runner.PlanItem) (TrainResult, error) {
	var r TrainResult
	if h.Isolation == nil || !filepath.IsAbs(h.Dir) {
		return r, errTrain
	}
	in, err := os.MkdirTemp(h.Dir, "incoming-")
	if err != nil {
		return r, errTrain
	}
	defer func() { _ = os.RemoveAll(in) }()
	client := s.client()
	defer client.CloseIdleConnections()
	sizes := map[string]int64{}
	for _, it := range items {
		sizes[it.Bundle] = it.Bytes
	}
	p := QueuePlanner{HTTP: client, BundleURL: func(ctx context.Context, command, id string) (string, error) {
		var out struct {
			URL string `json:"url"`
		}
		if s.post(ctx, command+"/bundles/"+id, struct{}{}, &out) != nil {
			return "", errTrain
		}
		u, err := url.Parse(out.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return "", errTrain
		}
		return out.URL, nil
	}}
	b, plan, err := h.Assemble(ctx, items, func(ctx context.Context, id string) (string, error) {
		if sizes[id] <= 0 || !runIDOK(id) {
			return "", errTrain
		}
		name := filepath.Join(in, id)
		return name, p.fetch(ctx, command, id, name, sizes[id])
	})
	if errors.Is(err, runner.ErrTrainTimedOut) {
		r.Failure = "time_limit"
		return r, nil
	}
	if err != nil {
		return r, errTrain
	}
	r.Plan = &plan
	if len(plan.Trains) > 0 {
		r.Build = &b
	}
	return r, nil
}
