package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
)

func runtimeCLI(t *testing.T, env map[string]string, client *http.Client, args ...string) (string, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := RuntimeImageCLI(context.Background(), args, func(k string) string { return env[k] }, &out, &errb, client)
	return out.String(), errb.String(), code
}

// TestRuntimeImageCatalogReadsTheLocalDaemon: catalog reads the Paseo daemon of a home (its
// paseo.pid and local credential) and writes the providers as hosts report them.
func TestRuntimeImageCatalogReadsTheLocalDaemon(t *testing.T) {
	t.Parallel()
	const tok = "local-cred"
	d := paseotest.New(t, tok)
	d.SetCatalog(paseotest.CatalogEntry("claude"), paseotest.CatalogEntry("codex"))
	home := t.TempDir()
	listen := strings.TrimSuffix(strings.TrimPrefix(d.URL(), "ws://"), "/ws")
	if err := os.WriteFile(filepath.Join(home, "paseo.pid"), []byte(`{"listen":"`+listen+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "local-credential"), []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "catalog.json")
	_, errOut, code := runtimeCLI(t, nil, nil, "catalog", "-paseo-home", home, "-timeout", "10s", "-o", outFile)
	if code != 0 {
		t.Fatalf("catalog exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	var cat runtimeimage.CatalogFile
	if err := json.Unmarshal(b, &cat); err != nil {
		t.Fatal(err)
	}
	if len(cat.Providers) != 2 || cat.Providers[0].Name != "claude" || !cat.Providers[0].Available || len(cat.Providers[0].Models) == 0 ||
		cat.CapturedAt.IsZero() {
		t.Fatalf("catalog = %s", b)
	}
	if err := runtimeimage.CheckCatalog(cat.Providers, runtimeimage.RequiredProviders); err != nil {
		t.Errorf("captured catalog fails the contract: %v", err)
	}
}

func TestRuntimeImageCheckCA(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	notCA := filepath.Join(dir, "x.pem")
	if err := os.WriteFile(notCA, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := runtimeCLI(t, nil, nil, "check-ca", notCA); code == 0 || !strings.Contains(errOut, "not PEM") {
		t.Errorf("check-ca of junk: exit %d, %s", code, errOut)
	}
}

// TestRuntimeImageManifestAndPublish: manifest assembles the build's files; publish posts the
// manifest with the host key to /api/runtime-images.
func TestRuntimeImageManifestAndPublish(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cat, _ := json.Marshal(runtimeimage.CatalogFile{CapturedAt: time.Now(), Providers: []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "m"}}},
	}})
	digest := "sha256:" + strings.Repeat("3d", 32)
	manifest := filepath.Join(dir, "out.manifest.json")
	_, errOut, code := runtimeCLI(t, nil, nil, "manifest", "-version", "v1", "-image", runtimeimage.DefaultRegistry, "-digest", digest,
		"-pushed=true", "-commit", "abc", "-versions", write("versions.env", "CLAUDE_VERSION=1\n"),
		"-inputs", write("inputs.sha256", strings.Repeat("e", 64)+"  agy\n"), "-catalog", write("catalog.json", string(cat)), "-o", manifest)
	if code != 0 {
		t.Fatalf("manifest exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var m runtimeimage.Manifest
	if err := json.Unmarshal(b, &m); err != nil || m.Digest != digest || !m.Pushed || m.Versions["CLAUDE_VERSION"] != "1" || len(m.Catalog) != 1 {
		t.Fatalf("manifest = %s (%v)", b, err)
	}

	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/runtime-images" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"digest": digest, "ref": m.Ref(), "version": "v1", "created": true})
	}))
	t.Cleanup(srv.Close)
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile(t), "HOME": t.TempDir()}
	out, errOut, code := runtimeCLI(t, env, srv.Client(), "publish", manifest)
	if code != 0 {
		t.Fatalf("publish exit %d: %s", code, errOut)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") || gotBody != string(b) || !strings.Contains(out, m.Ref()) {
		t.Errorf("publish sent auth %q body %q; printed %q", gotAuth, gotBody, out)
	}
}
