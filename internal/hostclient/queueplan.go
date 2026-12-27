package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// MergeQueuePlanKind plans a repository's trains (README, Merge queue): the host puts its signed changes
// together in a copy of the repository of its own (runner.PlanQueue) and answers with the plan. It
// pushes nothing, and running it twice makes the same plan twice.
const MergeQueuePlanKind = "merge_queue_plan"

// MaxPlanBytes leaves room in the host frame for JSONB formatting and the envelope.
const MaxPlanBytes = 1 << 20

func parseQueuePlan(decode func(any) error) (any, error) {
	var a runner.PlanRequest
	if err := decode(&a); err != nil {
		return nil, err
	}
	if a.Remote == "" || strings.HasPrefix(a.Remote, "-") || a.Branch != "" && !runner.ValidBranch(a.Branch) {
		return nil, errors.New("merge_queue_plan needs a remote and a valid optional branch")
	}
	for _, it := range a.Items {
		if !runIDOK(it.RunID) || !runIDOK(it.Bundle) || !gitCommitSHARe.MatchString(it.Sha) {
			return nil, errors.New("merge_queue_plan: each change needs its run, its commit and its bundle")
		}
	}
	return a, nil
}

// QueuePlanner plans trains on this host.
type QueuePlanner struct {
	Dir string // where it keeps its copies of repositories
	// BundleURL gives a URL to read a bundle that plan command names (PlanBundleURL).
	BundleURL func(ctx context.Context, command, bundle string) (string, error)
	HTTP      *http.Client // for object storage; nil: a client of its own
}

func (p *QueuePlanner) plan(ctx context.Context, command string, q runner.PlanRequest) (*runner.PlanResult, error) {
	if p == nil {
		return nil, errors.New("this host does not plan merge queues")
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return nil, err
	}
	in, err := os.MkdirTemp(p.Dir, "incoming-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(in) }()
	size := map[string]int64{}
	for _, it := range q.Items {
		size[it.Bundle] = it.Bytes
	}
	res, err := runner.PlanQueue(ctx, q, runner.PlanOptions{Dir: p.Dir, Env: os.Environ(), Bundle: func(ctx context.Context, id string) (string, error) {
		file := filepath.Join(in, id)
		return file, p.fetch(ctx, command, id, file, min(size[id], runner.MaxChangeBundle))
	}})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// fetch brings bundle id to file: at most one byte over limit, which the planner then refuses.
func (p *QueuePlanner) fetch(ctx context.Context, command, id, file string, limit int64) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	url, err := p.BundleURL(ctx, command, id)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("object storage gave no usable URL")
	}
	client := p.HTTP
	if client == nil {
		client = &http.Client{}
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("object storage did not answer") // the error names the URL
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("object storage: %s", res.Status)
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(res.Body, limit+1))
	return errors.Join(err, f.Close())
}

// PlanBundleURL asks the server, with the host's key, for the URL of a bundle that a plan it asked of
// this host names.
func PlanBundleURL(client *http.Client, server string, key func(context.Context) (string, error)) func(ctx context.Context, command, bundle string) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context, command, bundle string) (string, error) {
		k, err := key(ctx)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/queue/plans/"+command+"/bundles/"+bundle, bytes.NewReader([]byte("{}")))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+k)
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var out struct {
			URL string `json:"url"`
		}
		if res.StatusCode != http.StatusOK || json.Unmarshal(b, &out) != nil || out.URL == "" {
			return "", fmt.Errorf("the server gave no URL for the bundle: %s", res.Status)
		}
		return out.URL, nil
	}
}
