package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// runTokenHeader carries a container's run credential to the server, beside the host key.
const runTokenHeader = "X-Intelligence-Run-Token"

// CollectCommandHeader carries, in place of a run credential, the id of the run_container_remove
// (a run) or bot_workspace_collect (a bot's turn) command the host is running for one that has ended
// (its credentials revoked the moment it ended): the server takes it, from that host, for one thing
// only, the removal's last checkpoint or the last of a run's or turn's transcripts (README, Run containers (V2), Remove).
const CollectCommandHeader = "X-Intelligence-Collect-Command"

// checkpointAuth is how the host records a checkpoint or bot transcript: with the container's run credential, or,
// once the run has ended, with its removal command's id (Collect).
type checkpointAuth struct {
	Root    string
	Collect string
}

func (c checkpointAuth) header() (string, string) {
	if c.Collect != "" {
		return CollectCommandHeader, c.Collect
	}
	return runTokenHeader, c.Root
}

// APIError is a refusal from the server: its status and message (never a token).
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("server answered %d: %s", e.Status, e.Message) }

// API calls the server's V2 run and container train routes with the host key.
type API struct {
	server string
	key    func() (string, error)
	client *http.Client
}

type api = API

// NewAPI constructs an API client for V2 run and train routes.
func NewAPI(server string, key func() (string, error), client *http.Client) API {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	return API{server: server, key: key, client: client}
}

func (a api) post(ctx context.Context, path, root string, in, out any) error {
	return a.postAs(ctx, path, runTokenHeader, root, in, out)
}

// encoded is a body that is JSON already.
type encoded []byte

// postAs is post with the credential val in header name ("" for none).
func (a api) postAs(ctx context.Context, path, name, val string, in, out any) error {
	b, ready := in.(encoded)
	if !ready {
		var err error
		if b, err = json.Marshal(in); err != nil {
			return err
		}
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
	if val != "" {
		req.Header.Set(name, val)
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
	// AccountID is the run's account; 0 from a server that does not say.
	AccountID int64 `json:"account_id"`
}

// ownerPath is the server's V2 path of a run.
func ownerPath(id string) string {
	return "/api/v2/runs/" + id
}

// botTurnPath is the server's V2 path of a container bot's turn.
func botTurnPath(id string) string {
	return "/api/v2/bot-turns/" + id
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

// deriveLandToken derives a gateway token for one land, living at most LandTokenTTL and for no provider: the
// git route, to read, and for push the land route too. The gateway and the broker push with it only while the
// run holds the repository's land lease. Each ask may mint: a token whose answer was lost is only a hash at the
// server, which nobody can present, and ends with its time.
func (a api) deriveLandToken(ctx context.Context, root, container string, push bool) (g GatewayToken, err error) {
	routes := []string{"git"}
	if push {
		routes = append(routes, "land")
	}
	err = whileServerAway(ctx, func() error {
		g, err = a.deriveRoutes(ctx, root, container, routes, LandTokenTTL)
		return err
	})
	return g, err
}

// whileServerAway asks for what a land needs of the server. One that restarts does not fail the land: after a
// 502, a 503 or a refused connection it asks again, for landTokenWait at most and never past ctx. Any other
// answer stands.
func whileServerAway(ctx context.Context, ask func() error) error {
	until := time.Now().Add(landTokenWait)
	var said error
	for wait := 500 * time.Millisecond; ; wait = min(2*wait, 8*time.Second) {
		err := ask()
		if err != nil && said != nil && ctx.Err() != nil {
			return said // ctx cut the last ask short: what the server said before says more
		}
		said = err
		if err == nil || !serverAway(err) || time.Now().Add(wait).After(until) || sleepFor(ctx, wait) != nil {
			return err
		}
	}
}

// landTokenWait is how long a land waits for a server that is away: an ordinary restart takes seconds.
const landTokenWait = 2 * time.Minute

// serverAway says that err is of a server that is down or starting, not its word on what was asked.
func serverAway(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusBadGateway || ae.Status == http.StatusServiceUnavailable
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// deriveRoutes derives a gateway token for routes only, no provider, living at most ttl.
func (a api) deriveRoutes(ctx context.Context, root, container string, routes []string, ttl time.Duration) (GatewayToken, error) {
	var g struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	in := map[string]any{"container_id": container, "routes": routes, "ttl_seconds": int64(ttl / time.Second)}
	err := a.post(ctx, "/api/v2/run-credentials/gateway-tokens", root, in, &g)
	if err == nil && !strings.HasPrefix(g.Token, "igt_") {
		err = errors.New("the server minted no gateway token")
	}
	return GatewayToken(g), err
}

func (a api) heartbeat(ctx context.Context, root, container string) error {
	return a.post(ctx, "/api/v2/run-credentials/heartbeat", root, map[string]string{"container_id": container}, nil)
}

func (a api) revoke(ctx context.Context, root, container, reason string) error {
	return a.post(ctx, "/api/v2/run-credentials/revoke", root, map[string]string{"container_id": container, "reason": reason}, nil)
}

// phaseReport is POST /api/v2/runs/{id}/container.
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
	_, err := a.reportPhase(ctx, owner, p)
	return err
}

// phaseAnswer is the server's answer to a phase report. CollectCommand is, for a collecting
// report of an ended run, the removal command the host may record the last checkpoint with.
type phaseAnswer struct {
	CollectCommand string `json:"collect_command,omitempty"`
}

func (a api) reportPhase(ctx context.Context, owner string, p phaseReport) (phaseAnswer, error) {
	if len(p.Detail) > 4000 {
		p.Detail = p.Detail[:4000]
	}
	var out phaseAnswer
	err := a.post(ctx, owner+"/container", "", p, &out)
	return out, err
}

// usageReport is POST /api/v2/runs/{id}/container/usage: the container's cgroup CPU sample.
type usageReport struct {
	ContainerID  string `json:"container_id"`
	Generation   int    `json:"generation"`
	Running      bool   `json:"running"`
	CPUUsageUsec int64  `json:"cpu_usage_usec"`
	// Of the runner's status (Status), as the container wrote it.
	DaemonRestarts int  `json:"daemon_restarts,omitempty"`
	DaemonGone     bool `json:"daemon_gone,omitempty"`
}

func (a api) usage(ctx context.Context, runID string, u usageReport) error {
	return a.post(ctx, "/api/v2/runs/"+runID+"/container/usage", "", u, nil)
}

// agentSessionsReport is POST /api/v2/runs/{id}/container/agent-sessions: the session each agent
// of the run's Paseo daemon holds.
type agentSessionsReport struct {
	ContainerID string         `json:"container_id"`
	Generation  int            `json:"generation"`
	Agents      []agentSession `json:"agents"`
}

type agentSession struct {
	ID        string `json:"id"`
	Parent    string `json:"parent,omitempty"`
	Provider  string `json:"provider"`
	SessionID string `json:"session_id"`
}

// key identifies the report's content, to skip sending it again unchanged.
func (r agentSessionsReport) key() string {
	parts := make([]string, 0, len(r.Agents))
	for _, a := range r.Agents {
		parts = append(parts, a.ID+"\x00"+a.Parent+"\x00"+a.Provider+"\x00"+a.SessionID)
	}
	sort.Strings(parts)
	return r.ContainerID + "\x01" + strconv.Itoa(r.Generation) + "\x01" + strings.Join(parts, "\x01")
}

func (a api) agentSessions(ctx context.Context, runID string, r agentSessionsReport) error {
	return a.post(ctx, "/api/v2/runs/"+runID+"/container/agent-sessions", "", r, nil)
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
	StartBase    string           `json:"start_base,omitempty"` // "" from a server before start bases
	Files        []checkpointFile `json:"files"`
}

func (a api) createCheckpoint(ctx context.Context, runID string, auth checkpointAuth, container, reason string, step *int, m Meta) (checkpointRecord, error) {
	var files []checkpointFile
	if m.Bundle != nil {
		files = append(files, checkpointFile{Kind: "bundle", Bytes: m.Bundle.Bytes, SHA256: m.Bundle.SHA256})
	}
	if m.Diff != nil {
		files = append(files, checkpointFile{Kind: "diff", Bytes: m.Diff.Bytes, SHA256: m.Diff.SHA256})
	}
	var out checkpointRecord
	name, val := auth.header()
	err := a.postAs(ctx, "/api/v2/runs/"+runID+"/checkpoints", name, val, map[string]any{"container_id": container, "reason": reason,
		"step": step, "head": m.Head, "branch": m.Branch, "base": m.Base, "base_commit": m.BaseCommit, "start_base": m.StartBase, "files": files}, &out)
	return out, err
}

func (a api) completeCheckpoint(ctx context.Context, runID string, auth checkpointAuth, container, id string) error {
	name, val := auth.header()
	return a.postAs(ctx, "/api/v2/runs/"+runID+"/checkpoints/"+id+"/complete", name, val, map[string]string{"container_id": container}, nil)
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

// ContainerHeader names, beside a run credential, the container that presents it: a bot turn's
// routes bind the credential to it.
const ContainerHeader = "X-Intelligence-Container"

// postBotTurn posts in to the bot turn's /api/bot-turns/{id}/<action> with the turn's run
// credential or collection command and its container.
func (a api) postBotTurn(ctx context.Context, turnID string, auth checkpointAuth, container, action string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	if action == "transcript" && len(b) > MaxBotTranscriptBytes {
		return errors.New("bot transcript too large")
	}
	key, err := a.key()
	if err != nil || strings.TrimSpace(key) == "" {
		return errors.New("no host key to reach the server with")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.server, "/")+"/api/bot-turns/"+turnID+"/"+action, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	req.Header.Set(auth.header())
	req.Header.Set(ContainerHeader, container)
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

var trainBundleIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidTrainBundleID reports whether id is a safe bundle identifier usable in URLs and file names.
func ValidTrainBundleID(id string) bool {
	return trainBundleIDRE.MatchString(id) && !strings.Contains(id, "..")
}

// TrainCredentialRequest is the request body for POST /api/v2/trains/{id}/credentials.
type TrainCredentialRequest struct {
	Host        string `json:"host,omitempty"`
	ContainerID string `json:"container_id"`
	Image       string `json:"image"`
	ImageDigest string `json:"image_digest,omitempty"`
}

// TrainCredential is the response from POST /api/v2/trains/{id}/credentials: an ephemeral
// train root token (irt_) and a read-only git gateway token (igt_, routes: ["git"]).
type TrainCredential struct {
	RootToken    string    `json:"root_token"`
	GatewayToken string    `json:"gateway_token"`
	GatewayURL   string    `json:"gateway_url,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	AccountID    int64     `json:"account_id,omitempty"`
}

// TrainLeaseRequest is the request body for POST /api/v2/trains/{id}/acquire-lease.
type TrainLeaseRequest struct {
	ContainerID string                     `json:"container_id"`
	CommandID   string                     `json:"command_id"`
	Base        string                     `json:"base"`
	Tip         string                     `json:"tip"`
	RulesDigest string                     `json:"rules_digest,omitempty"`
	Items       []ContainerTrainItemResult `json:"items,omitempty"`
	Checks      []GateOutcome              `json:"checks,omitempty"`
	Deploy      *DeployConfig              `json:"deploy,omitempty"` // of a merge: how its commit says that it is live
	// RootToken, when set, is forwarded in X-Intelligence-Run-Token beside the host key.
	RootToken string `json:"-"`
}

// TrainLeaseResponse is the response from POST /api/v2/trains/{id}/acquire-lease.
type TrainLeaseResponse struct {
	Acquired         bool      `json:"acquired"`
	LaneBusy         bool      `json:"lane_busy,omitempty"`
	Waiting          bool      `json:"waiting,omitempty"` // a member is temporarily unavailable
	LeaseID          string    `json:"lease_id,omitempty"`
	PushGatewayToken string    `json:"push_gateway_token,omitempty"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
	RefusedReason    string    `json:"refused_reason,omitempty"`
}

// TrainRevokeRequest is the request body for POST /api/v2/trains/{id}/revoke-credentials.
type TrainRevokeRequest struct {
	Reason string `json:"reason,omitempty"`
}

// MintTrainCredentials calls POST /api/v2/trains/{id}/credentials to mint an ephemeral train
// root credential (irt_) and read-only git gateway token (igt_).
func (a API) MintTrainCredentials(ctx context.Context, trainID, host, containerID, image string) (TrainCredential, error) {
	if !runIDRE.MatchString(trainID) {
		return TrainCredential{}, errors.New("train id must be a UUID")
	}
	if strings.TrimSpace(containerID) == "" || !imageRE.MatchString(image) {
		return TrainCredential{}, errors.New("train credentials require a container id and digest-pinned image")
	}
	_, digest, _ := strings.Cut(image, "@")
	var out TrainCredential
	err := a.post(ctx, "/api/v2/trains/"+trainID+"/credentials", "", TrainCredentialRequest{
		Host:        host,
		ContainerID: containerID,
		Image:       image,
		ImageDigest: digest,
	}, &out)
	if err != nil {
		return TrainCredential{}, err
	}
	if !strings.HasPrefix(out.RootToken, "irt_") {
		return TrainCredential{}, errors.New("the server minted no train root credential")
	}
	if !strings.HasPrefix(out.GatewayToken, "igt_") {
		return TrainCredential{}, errors.New("the server minted no train gateway token")
	}
	return out, nil
}

// DownloadTrainBundle streams POST /api/queue/trains/{id}/bundles/{bundle} to dstPath and
// verifies its exact byte size and SHA-256 checksum before atomically moving it into place.
func (a API) DownloadTrainBundle(ctx context.Context, trainID, bundleID, expectedSHA string, expectedBytes int64, dstPath string) error {
	if !runIDRE.MatchString(trainID) {
		return errors.New("train id must be a UUID")
	}
	if !ValidTrainBundleID(bundleID) {
		return errors.New("invalid train bundle id")
	}
	if !sha256RE.MatchString(expectedSHA) || expectedBytes <= 0 || expectedBytes > MaxChangeBundle {
		return errors.New("invalid expected bundle size or sha256")
	}
	key, err := a.key()
	if err != nil || strings.TrimSpace(key) == "" {
		return errors.New("no host key to reach the server with")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(a.server, "/")+"/api/queue/trains/"+trainID+"/bundles/"+bundleID,
		bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(key))
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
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
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".bundle-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, expectedBytes+1))
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if n != expectedBytes {
		return fmt.Errorf("train bundle %s size mismatch: got %d, want %d", bundleID, n, expectedBytes)
	}
	if gotSHA := hex.EncodeToString(h.Sum(nil)); gotSHA != expectedSHA {
		return fmt.Errorf("train bundle %s checksum mismatch", bundleID)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// AcquireTrainLease calls POST /api/v2/trains/{id}/acquire-lease after Phase 1 checks pass.
func (a API) AcquireTrainLease(ctx context.Context, trainID string, req TrainLeaseRequest) (TrainLeaseResponse, error) {
	if !runIDRE.MatchString(trainID) {
		return TrainLeaseResponse{}, errors.New("train id must be a UUID")
	}
	var out TrainLeaseResponse
	if err := a.post(ctx, "/api/v2/trains/"+trainID+"/acquire-lease", req.RootToken, req, &out); err != nil {
		return TrainLeaseResponse{}, err
	}
	if !out.Acquired && out.RefusedReason == "" && out.LeaseID != "" && out.PushGatewayToken != "" {
		out.Acquired = true
	}
	if out.Acquired {
		if out.LeaseID == "" || !strings.HasPrefix(out.PushGatewayToken, "igt_") {
			return TrainLeaseResponse{}, errors.New("the server granted a lease without a valid lease id or push gateway token")
		}
	}
	return out, nil
}

// RevokeTrainCredentials calls POST /api/v2/trains/{id}/revoke-credentials (best-effort teardown).
func (a API) RevokeTrainCredentials(ctx context.Context, trainID string) error {
	if !runIDRE.MatchString(trainID) {
		return errors.New("train id must be a UUID")
	}
	return a.post(ctx, "/api/v2/trains/"+trainID+"/revoke-credentials", "", TrainRevokeRequest{Reason: "container_exit"}, nil)
}
