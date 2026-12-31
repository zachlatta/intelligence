// Package v2rig provides the in-process V2 run-container test harness (fakeEngine, fakeS3,
// fakeGitCreds, fakeNetwork, published runtime image helpers, and Rig) shared between
// internal/web and external V2 test packages such as internal/web/v2web.
package v2rig

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

const RunTokenHeader = "X-Intelligence-Run-Token"

func SQLString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// SignedRequest checks whether r's query string is SigV4-signed with secret for this request.
func SignedRequest(r *http.Request, secret string) error {
	q := r.URL.Query()
	cred := strings.Split(q.Get("X-Amz-Credential"), "/")
	if len(cred) != 5 {
		return errors.New("no credential")
	}
	var headers strings.Builder
	for _, h := range strings.Split(q.Get("X-Amz-SignedHeaders"), ";") {
		v := r.Header.Get(h)
		switch h {
		case "host":
			v = r.Host
		case "content-length":
			v = fmt.Sprint(r.ContentLength)
		}
		headers.WriteString(h + ":" + v + "\n")
	}
	query := q
	sig := query.Get("X-Amz-Signature")
	query.Del("X-Amz-Signature")
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), strings.ReplaceAll(query.Encode(), "+", "%20"), headers.String(), q.Get("X-Amz-SignedHeaders"), "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	mac := func(key []byte, s string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(s))
		return m.Sum(nil)
	}
	k := []byte("AWS4" + secret)
	for _, part := range cred[1:] {
		k = mac(k, part)
	}
	if want := hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+q.Get("X-Amz-Date")+"\n"+strings.Join(cred[1:], "/")+"\n"+hex.EncodeToString(sum[:]))); want != sig {
		return errors.New("the signature is not this request's")
	}
	return nil
}

// FakeS3 is an in-memory SigV4-verified bucket for checkpoint and change-bundle tests.
type FakeS3 struct {
	Mu      sync.Mutex
	Objects map[string][]byte
	Srv     *httptest.Server
}

func NewFakeS3(t *testing.T) *FakeS3 {
	t.Helper()
	f := &FakeS3{Objects: map[string][]byte{}}
	f.Srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := SignedRequest(r, "test-secret"); err != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
			return
		}
		f.Mu.Lock()
		defer f.Mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			f.Objects[r.URL.Path] = b
		case http.MethodGet, http.MethodHead:
			b, ok := f.Objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", Itoa(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		case http.MethodDelete:
			delete(f.Objects, r.URL.Path)
		}
	}))
	t.Cleanup(f.Srv.Close)
	return f
}

func Itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func SHA256Hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (f *FakeS3) Store() *devbox.ObjectStore {
	return &devbox.ObjectStore{Endpoint: f.Srv.URL, Region: "test", Bucket: "checkpoints", AccessKeyID: "AKIDTEST",
		SecretAccessKey: "test-secret", HTTP: f.Srv.Client()}
}

func (f *FakeS3) Count() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Objects)
}

type FakeGitCreds struct {
	Mu   sync.Mutex
	Reqs []secretbroker.GitHubCredentialRequest
	Err  error
}

func (f *FakeGitCreds) GitHubCredential(_ context.Context, req secretbroker.GitHubCredentialRequest) (secretbroker.GitHubToken, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Reqs = append(f.Reqs, req)
	if f.Err != nil {
		return secretbroker.GitHubToken{}, f.Err
	}
	return secretbroker.GitHubToken{Repo: req.Repo, Profile: "read", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// TestImageDigest is the runtime image digest tests publish so a host may mint a run credential.
var TestImageDigest = "sha256:" + strings.Repeat("1", 64)

// PublishTestImage records a runtime image by digest; a second call for the same digest is a no-op.
func PublishTestImage(t *testing.T, d dbtest.DB, digest string) string {
	t.Helper()
	ref := "ghcr.io/acme/intelligence-runtime@" + digest
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions,
		gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', $2, 'test', 'abc', 'linux/amd64', '{}'::jsonb, $3, '[]'::jsonb, now(), '{}'::jsonb, 'builder', now())
		ON CONFLICT (digest) DO NOTHING`, digest, ref, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	return ref
}

func PublishTestImageDigest(t *testing.T, d dbtest.DB) string {
	t.Helper()
	PublishTestImage(t, d, TestImageDigest)
	return TestImageDigest
}
