package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// runTokenHeader carries a container's run credential to the server, beside the host key.
const runTokenHeader = "X-Intelligence-Run-Token"

// APIError is a refusal from the server: its status and message (never a token).
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("server answered %d: %s", e.Status, e.Message) }

// api calls the server's V2 run routes with the host key.
type api struct {
	server string
	key    func() (string, error)
	client *http.Client
}

func (a api) post(ctx context.Context, path, root string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	key, err := a.key()
	if err != nil || strings.TrimSpace(key) == "" {
		return errors.New("no host key to reach the server with")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.server, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	if root != "" {
		req.Header.Set(runTokenHeader, root)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct{ Message, Error string }
		_ = json.Unmarshal(body, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
			if len(msg) > 300 {
				msg = msg[:300]
			}
		}
		return &APIError{Status: resp.StatusCode, Message: msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

type rootCredential struct {
	Token         string    `json:"token"`
	Generation    int       `json:"generation"`
	HardExpiresAt time.Time `json:"hard_expires_at"`
}

// ownerPath is the server's V2 path of a run, or of a Grimm session (session) whose container the
// host runs keyed by the session's id.
func ownerPath(id string, session bool) string {
	if session {
		return "/api/v2/grimm/sessions/" + id
	}
	return "/api/v2/runs/" + id
}

func (a api) mintRoot(ctx context.Context, owner, container string, gen int, image string) (rootCredential, error) {
	var c rootCredential
	digest := ""
	if _, d, ok := strings.Cut(image, "@"); ok {
		digest = d
	}
	err := a.post(ctx, owner+"/credentials", "", map[string]any{"container_id": container, "generation": gen, "image_digest": digest}, &c)
	if err == nil && !strings.HasPrefix(c.Token, "irt_") {
		err = errors.New("the server minted no run credential")
	}
	return c, err
}

func (a api) deriveGateway(ctx context.Context, root, container string, providers, routes []string, capTokens int64) (GatewayToken, error) {
	var g struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	in := map[string]any{"container_id": container, "providers": providers, "routes": routes}
	if capTokens > 0 {
		in["cap_tokens"] = capTokens
	}
	err := a.post(ctx, "/api/v2/run-credentials/gateway-tokens", root, in, &g)
	if err == nil && !strings.HasPrefix(g.Token, "igt_") {
		err = errors.New("the server minted no gateway token")
	}
	return GatewayToken(g), err
}

// deriveLandToken derives a gateway token for one land: the git and land routes only, no
// provider, living at most ttl. The gateway and the broker push with it only while the run holds
// the repository's land lease.
func (a api) deriveLandToken(ctx context.Context, root, container string, ttl time.Duration) (GatewayToken, error) {
	var g struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	in := map[string]any{"container_id": container, "routes": []string{"git", "land"}, "ttl_seconds": int64(ttl / time.Second)}
	err := a.post(ctx, "/api/v2/run-credentials/gateway-tokens", root, in, &g)
	if err == nil && !strings.HasPrefix(g.Token, "igt_") {
		err = errors.New("the server minted no land token")
	}
	return GatewayToken(g), err
}

func (a api) heartbeat(ctx context.Context, root, container string) error {
	return a.post(ctx, "/api/v2/run-credentials/heartbeat", root, map[string]string{"container_id": container}, nil)
}

func (a api) revoke(ctx context.Context, root, container, reason string) error {
	return a.post(ctx, "/api/v2/run-credentials/revoke", root, map[string]string{"container_id": container, "reason": reason}, nil)
}

// phaseReport is POST /api/v2/runs/{id}/container (or a Grimm session's).
type phaseReport struct {
	ContainerID string `json:"container_id"`
	Generation  int    `json:"generation"`
	Image       string `json:"image,omitempty"`
	Phase       string `json:"phase"`
	Detail      string `json:"detail,omitempty"`
	Head        string `json:"head,omitempty"`
	Restored    string `json:"restored,omitempty"`
}

func (a api) report(ctx context.Context, owner string, p phaseReport) error {
	if len(p.Detail) > 4000 {
		p.Detail = p.Detail[:4000]
	}
	return a.post(ctx, owner+"/container", "", p, nil)
}

// usageReport is POST /api/v2/runs/{id}/container/usage: the container's cgroup CPU sample.
type usageReport struct {
	ContainerID  string `json:"container_id"`
	Generation   int    `json:"generation"`
	Running      bool   `json:"running"`
	CPUUsageUsec int64  `json:"cpu_usage_usec"`
}

func (a api) usage(ctx context.Context, runID string, u usageReport) error {
	return a.post(ctx, "/api/v2/runs/"+runID+"/container/usage", "", u, nil)
}

type checkpointFile struct {
	Kind   string `json:"kind"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url,omitempty"`
}

type checkpointRecord struct {
	CheckpointID string           `json:"checkpoint_id"`
	Head         string           `json:"head"`
	Branch       string           `json:"branch"`
	Base         string           `json:"base"`
	BaseCommit   string           `json:"base_commit"`
	Files        []checkpointFile `json:"files"`
}

func (a api) createCheckpoint(ctx context.Context, runID, root, container, reason string, step *int, m Meta) (checkpointRecord, error) {
	var files []checkpointFile
	if m.Bundle != nil {
		files = append(files, checkpointFile{Kind: "bundle", Bytes: m.Bundle.Bytes, SHA256: m.Bundle.SHA256})
	}
	if m.Diff != nil {
		files = append(files, checkpointFile{Kind: "diff", Bytes: m.Diff.Bytes, SHA256: m.Diff.SHA256})
	}
	var out checkpointRecord
	err := a.post(ctx, "/api/v2/runs/"+runID+"/checkpoints", root, map[string]any{"container_id": container, "reason": reason,
		"step": step, "head": m.Head, "branch": m.Branch, "base": m.Base, "base_commit": m.BaseCommit, "files": files}, &out)
	return out, err
}

func (a api) completeCheckpoint(ctx context.Context, runID, root, container, id string) error {
	return a.post(ctx, "/api/v2/runs/"+runID+"/checkpoints/"+id+"/complete", root, map[string]string{"container_id": container}, nil)
}

// latestCheckpoint is the run's newest complete checkpoint, or ok false when it has none.
func (a api) latestCheckpoint(ctx context.Context, runID, root, container string) (checkpointRecord, bool, error) {
	var out checkpointRecord
	err := a.post(ctx, "/api/v2/runs/"+runID+"/checkpoints/latest", root, map[string]string{"container_id": container}, &out)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return out, false, nil
	}
	return out, err == nil, err
}
