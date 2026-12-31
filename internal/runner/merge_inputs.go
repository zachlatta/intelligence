package runner

import (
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
	"strconv"
	"strings"
)

// MergeInputsName is the directory under IODir where the host places waiting-branch bundles for a
// merge-agent V2 run container.
const MergeInputsName = "merge-inputs"

// MergeInputSpec describes one waiting branch delivered into a merge-agent container checkout as
// refs/heads/merge-input/<branch_id>.
type MergeInputSpec struct {
	BranchID int64  `json:"branch_id"`
	RunID    string `json:"run_id"`
	SHA      string `json:"sha"`
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
	Title    string `json:"title,omitempty"`
	Target   string `json:"target,omitempty"`
}

func mergeInputBundleFile(branchID int64) string {
	return fmt.Sprintf("branch-%d.bundle", branchID)
}

func (a api) listMergeInputs(ctx context.Context, runID, root, container string) ([]MergeInputSpec, error) {
	var resp struct {
		Inputs []MergeInputSpec `json:"inputs"`
	}
	err := a.post(ctx, ownerPath(runID)+"/merge-inputs", root, map[string]string{"container_id": container}, &resp)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil, nil // older server without merge-inputs route
	}
	return resp.Inputs, err
}

func (a api) downloadMergeInput(ctx context.Context, runID, root, container string, branchID int64, dst string, wantBytes int64, wantSHA string) error {
	key, err := a.key()
	if err != nil || strings.TrimSpace(key) == "" {
		return errors.New("no host key to reach the server with")
	}
	body, err := json.Marshal(map[string]string{"container_id": container})
	if err != nil {
		return err
	}
	url := strings.TrimRight(a.server, "/") + ownerPath(runID) + "/merge-inputs/" + strconv.FormatInt(branchID, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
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
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	if wantBytes <= 0 || wantBytes > MaxChangeBundle {
		return fmt.Errorf("merge input %d has invalid size %d", branchID, wantBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, wantBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != wantBytes {
		return fmt.Errorf("merge input %d size mismatch: got %d, want %d", branchID, len(data), wantBytes)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantSHA {
		return fmt.Errorf("merge input %d sha256 mismatch", branchID)
	}
	return writeFileAtomic(dst, data, 0o600)
}

// fetchMergeInputs downloads any waiting-branch bundles assigned to a merge-agent run into dir.
func (m *Manager) fetchMergeInputs(ctx context.Context, r *run, dir string) error {
	inputs, err := m.api.listMergeInputs(ctx, r.st.RunID, r.currentRoot(), r.st.Container)
	if err != nil || len(inputs) == 0 {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, in := range inputs {
		if in.BranchID <= 0 || !shaRE.MatchString(in.SHA) || !sha256RE.MatchString(in.SHA256) {
			return fmt.Errorf("invalid merge input metadata for branch %d", in.BranchID)
		}
		dst := filepath.Join(dir, mergeInputBundleFile(in.BranchID))
		if err := m.api.downloadMergeInput(ctx, r.st.RunID, r.currentRoot(), r.st.Container, in.BranchID, dst, in.Bytes, in.SHA256); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, MetaName), raw, 0o600)
}

// applyMergeInputs unbundles verified waiting-branch bundles placed in dir by the host into
// refs/heads/merge-input/<branch_id> in repo. No-op when dir/meta.json does not exist.
func applyMergeInputs(ctx context.Context, env []string, repo, dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, MetaName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var inputs []MergeInputSpec
	if err := json.Unmarshal(raw, &inputs); err != nil {
		return fmt.Errorf("reading merge inputs manifest: %w", err)
	}
	for _, in := range inputs {
		if in.BranchID <= 0 || !shaRE.MatchString(in.SHA) || !sha256RE.MatchString(in.SHA256) {
			return fmt.Errorf("invalid merge input %d in manifest", in.BranchID)
		}
		bundlePath := filepath.Join(dir, mergeInputBundleFile(in.BranchID))
		data, err := os.ReadFile(bundlePath)
		if err != nil {
			return fmt.Errorf("reading merge input %d bundle: %w", in.BranchID, err)
		}
		if int64(len(data)) != in.Bytes {
			return fmt.Errorf("merge input %d bundle size %d != manifest %d", in.BranchID, len(data), in.Bytes)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != in.SHA256 {
			return fmt.Errorf("merge input %d bundle sha256 mismatch", in.BranchID)
		}
		if _, err := git(ctx, env, repo, "bundle", "unbundle", bundlePath); err != nil {
			return fmt.Errorf("unbundling merge input %d: %w", in.BranchID, err)
		}
		if _, err := git(ctx, env, repo, "rev-parse", "--verify", in.SHA+"^{commit}"); err != nil {
			return fmt.Errorf("merge input %d missing commit %s: %w", in.BranchID, short(in.SHA), err)
		}
		ref := fmt.Sprintf("refs/heads/merge-input/%d", in.BranchID)
		if _, err := git(ctx, env, repo, "update-ref", ref, in.SHA); err != nil {
			return fmt.Errorf("setting %s: %w", ref, err)
		}
	}
	return nil
}
