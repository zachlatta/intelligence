package cli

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
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DevboxImageCLIUsage is `intelligence devbox-image`'s help.
const DevboxImageCLIUsage = `usage: intelligence devbox-image publish [--no-activate] <manifest.json>
       intelligence devbox-image activate <version>

publish checks a build from deploy/devbox/image/build (the tarball beside the manifest must match
its sha256 and size, and so must the .sha256 file), registers it with the server, uploads the
tarball, the manifest and then the .sha256 to the presigned URLs the server answers, and activates
it: new burst devboxes install it, the image active before is retired, and old ones are pruned.
The server prunes after it has answered; this waits up to 15 seconds to say what became of each.
--no-activate stops after the upload.

activate makes a registered or retired build the active image again (a rollback).

Both run with this host's key, and the server takes them only from a host named in
DEVBOXES_IMAGE_PUBLISHERS. The object storage keys stay on the server.
`

type devboxImageUpload struct {
	Version string `json:"version"`
	Key     string `json:"key"`
	Uploads []struct {
		Name string `json:"name"`
		Key  string `json:"key"`
		URL  string `json:"url"`
	} `json:"uploads"`
}

type devboxImageActivation struct {
	Version string   `json:"version"`
	SHA256  string   `json:"sha256"`
	Retired string   `json:"retired"`
	Pruning []string `json:"pruning"` // deleted after the answer: images says how it went
}

// DevboxImageCLI is `intelligence devbox-image`.
func DevboxImageCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, DevboxImageCLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want publish or activate"))
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	api := imageAPI{server: strings.TrimRight(server, "/"), key: key, client: client,
		pruneWait: 15 * time.Second, pruneEvery: 500 * time.Millisecond}
	switch args[0] {
	case "publish":
		activate, rest := true, args[1:]
		if len(rest) > 0 && rest[0] == "--no-activate" {
			activate, rest = false, rest[1:]
		}
		if len(rest) != 1 {
			return usage(errors.New("publish needs <manifest.json>"))
		}
		if err := publishImage(ctx, api, rest[0], activate, stdout); err != nil {
			fmt.Fprintln(stderr, "devbox-image publish:", err)
			return 1
		}
		return 0
	case "activate":
		if len(args) != 2 {
			return usage(errors.New("activate needs <version>"))
		}
		if err := api.activateAndReport(ctx, args[1], stdout); err != nil {
			fmt.Fprintln(stderr, "devbox-image activate:", err)
			return 1
		}
		return 0
	}
	return usage(fmt.Errorf("unknown command %q", args[0]))
}

type buildManifest struct {
	Version         string `json:"version"`
	Artifact        string `json:"artifact"`
	SHA256          string `json:"sha256"`
	CompressedBytes int64  `json:"compressed_bytes"`
}

// checkBuild reads the manifest and checks the tarball and .sha256 beside it against it.
func checkBuild(manifestPath string) (raw []byte, man buildManifest, tarball, shaFile string, err error) {
	raw, err = os.ReadFile(manifestPath)
	if err != nil {
		return nil, man, "", "", err
	}
	if err := json.Unmarshal(raw, &man); err != nil {
		return nil, man, "", "", fmt.Errorf("%s: %w", manifestPath, err)
	}
	if man.Artifact == "" || filepath.Base(man.Artifact) != man.Artifact {
		return nil, man, "", "", fmt.Errorf("%s: bad artifact name %q", manifestPath, man.Artifact)
	}
	dir := filepath.Dir(manifestPath)
	tarball = filepath.Join(dir, man.Artifact)
	shaFile = tarball + ".sha256"
	f, err := os.Open(tarball)
	if err != nil {
		return nil, man, "", "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, man, "", "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != man.SHA256 || n != man.CompressedBytes {
		return nil, man, "", "", fmt.Errorf("%s is %d bytes with sha256 %s; the manifest says %d bytes, %s",
			man.Artifact, n, got, man.CompressedBytes, man.SHA256)
	}
	line, err := os.ReadFile(shaFile)
	if err != nil {
		return nil, man, "", "", err
	}
	if fields := strings.Fields(string(line)); len(fields) < 2 || fields[0] != man.SHA256 || fields[1] != man.Artifact {
		return nil, man, "", "", fmt.Errorf("%s does not name sha256 %s for %s", filepath.Base(shaFile), man.SHA256, man.Artifact)
	}
	return raw, man, tarball, shaFile, nil
}

func publishImage(ctx context.Context, api imageAPI, manifestPath string, activate bool, stdout io.Writer) error {
	raw, man, tarball, shaFile, err := checkBuild(manifestPath)
	if err != nil {
		return err
	}
	var up devboxImageUpload
	if err := api.post(ctx, "/api/devbox-images", raw, http.StatusCreated, &up); err != nil {
		return fmt.Errorf("register %s: %w", man.Version, err)
	}
	files := map[string]string{"artifact": tarball, "manifest": manifestPath, "sha256": shaFile}
	// The server lists them in order: the tarball, the manifest, then the .sha256 that marks the
	// upload finished.
	for _, u := range up.Uploads {
		path, ok := files[u.Name]
		if !ok {
			return fmt.Errorf("server asked for an unknown upload %q", u.Name)
		}
		fmt.Fprintf(stdout, "uploading %s to %s\n", filepath.Base(path), u.Key)
		if err := putFile(ctx, api.client, u.URL, path); err != nil {
			return fmt.Errorf("upload %s: %w", u.Key, err)
		}
	}
	fmt.Fprintf(stdout, "uploaded %s (%d bytes, sha256 %s)\n", man.Version, man.CompressedBytes, man.SHA256)
	if !activate {
		return nil
	}
	return api.activateAndReport(ctx, man.Version, stdout)
}

// activateAndReport activates version and prints what that did, the deletions of old images included.
func (a imageAPI) activateAndReport(ctx context.Context, version string, w io.Writer) error {
	res, err := a.activate(ctx, version)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s is the active devbox image (sha256 %s)\n", res.Version, res.SHA256)
	if res.Retired != "" {
		fmt.Fprintf(w, "retired %s (kept for rollback: intelligence devbox-image activate %s)\n", res.Retired, res.Retired)
	}
	if len(res.Pruning) == 0 {
		return nil
	}
	images := a.awaitPruned(ctx, res.Pruning)
	var pruned []string
	for _, v := range res.Pruning {
		if images[v].state == "pruned" {
			pruned = append(pruned, v)
		}
	}
	if len(pruned) > 0 {
		fmt.Fprintf(w, "pruned %s\n", strings.Join(pruned, ", "))
	}
	if len(pruned) == len(res.Pruning) {
		return nil
	}
	for _, v := range res.Pruning {
		switch image := images[v]; {
		case image.state == "pruned":
		case image.lastError != "":
			fmt.Fprintf(w, "%s is not deleted yet (the server tries again): %s\n", v, image.lastError)
		default:
			fmt.Fprintf(w, "%s is still being deleted\n", v)
		}
	}
	fmt.Fprintln(w, `see how it went: intelligence sql "SELECT version, status, last_error FROM images WHERE kind = 'devbox'"`)
	return nil
}

type prunedImage struct{ state, lastError string }

// awaitPruned reads what became of images the server is deleting, until all are pruned or pruneWait
// has passed. What cannot be read is left out: the activation itself is done.
func (a imageAPI) awaitPruned(ctx context.Context, versions []string) map[string]prunedImage {
	ctx, cancel := context.WithTimeout(ctx, a.pruneWait)
	defer cancel()
	quoted := make([]string, len(versions))
	for i, v := range versions {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	query, _ := json.Marshal(map[string]string{"query": "SELECT version, status, last_error FROM images WHERE kind = 'devbox' AND version IN (" + strings.Join(quoted, ",") + ")"})
	images := map[string]prunedImage{}
	for {
		var res struct {
			Rows [][]string `json:"rows"`
		}
		if err := a.post(ctx, "/api/sql", query, http.StatusOK, &res); err == nil {
			pruned := 0
			for _, row := range res.Rows {
				if len(row) != 3 {
					continue
				}
				images[row[0]] = prunedImage{row[1], row[2]}
				if row[1] == "pruned" {
					pruned++
				}
			}
			if pruned == len(versions) {
				return images
			}
		}
		select {
		case <-ctx.Done():
			return images
		case <-time.After(a.pruneEvery):
		}
	}
}

// putFile PUTs the file at path to a presigned URL with its Content-Length (S3 needs one).
func putFile(ctx context.Context, client *http.Client, signed, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signed, f)
	if err != nil {
		return errors.New("bad upload URL")
	}
	req.ContentLength = st.Size()
	res, err := client.Do(req)
	if err != nil {
		// The error carries the presigned URL; say only that the request failed.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("PUT failed: %w", uerr.Err)
		}
		return errors.New("PUT failed")
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("PUT: %s %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

type imageAPI struct {
	server, key string
	client      *http.Client
	// how long to wait for the server to prune old images, and how often to look
	pruneWait, pruneEvery time.Duration
}

func (a imageAPI) activate(ctx context.Context, version string) (devboxImageActivation, error) {
	var res devboxImageActivation
	err := a.post(ctx, "/api/devbox-images/"+url.PathEscape(version)+"/activate", []byte(`{}`), http.StatusOK, &res)
	if err != nil {
		return res, fmt.Errorf("activate %s: %w", version, err)
	}
	return res, nil
}

func (a imageAPI) post(ctx context.Context, path string, body []byte, want int, out any) error {
	return a.postStatus(ctx, path, body, []int{want}, out)
}

// postStatus posts body with the host key and decodes the answer into out if its status is one
// of want.
func (a imageAPI) postStatus(ctx context.Context, path string, body []byte, want []int, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.server+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.key)
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	msg, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if !slices.Contains(want, res.StatusCode) {
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return json.Unmarshal(msg, out)
}
