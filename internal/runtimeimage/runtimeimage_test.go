package runtimeimage

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// certPEM is a throwaway self-signed certificate; isCA makes it a CA that may sign certificates.
func certPEM(t *testing.T, isCA bool) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test gateway CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if isCA {
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC " + "PRIVATE KEY", Bytes: kb})
}

func TestCheckCA(t *testing.T) {
	t.Parallel()
	ca, key := certPEM(t, true)
	leaf, _ := certPEM(t, false)
	sum, err := CheckCA(ca)
	if err != nil {
		t.Fatalf("a CA certificate: %v", err)
	}
	block, _ := pem.Decode(ca)
	want := sha256.Sum256(block.Bytes)
	if sum != hex.EncodeToString(want[:]) {
		t.Errorf("sha256 = %s, want the certificate's DER %x", sum, want)
	}
	for name, b := range map[string][]byte{
		"empty":            nil,
		"not PEM":          []byte("hello"),
		"a key with it":    append(append([]byte{}, ca...), key...),
		"a key alone":      key,
		"not a CA":         leaf,
		"two certificates": append(append([]byte{}, ca...), ca...),
	} {
		if _, err := CheckCA(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseVersions(t *testing.T) {
	t.Parallel()
	got, err := ParseVersions(strings.NewReader("# pins\n\nCLAUDE_VERSION=2.1.332\nBASE_IMAGE=ubuntu:26.04@sha256:ab\n  # indented comment\nCODEX_VERSION=0.173.0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["CLAUDE_VERSION"] != "2.1.332" || got["BASE_IMAGE"] != "ubuntu:26.04@sha256:ab" || got["CODEX_VERSION"] != "0.173.0" {
		t.Errorf("ParseVersions = %v", got)
	}
	for _, bad := range []string{"no equals sign\n", "lower=1\n", "X=$(whoami)\n", "X='quoted'\n"} {
		if _, err := ParseVersions(strings.NewReader(bad)); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestParseInputs(t *testing.T) {
	t.Parallel()
	h := strings.Repeat("ab", 32)
	got, err := ParseInputs(strings.NewReader(h + "  agy\n"))
	if err != nil || got["agy"] != h || len(got) != 1 {
		t.Fatalf("ParseInputs = %v, %v", got, err)
	}
	for _, bad := range []string{"xyz  agy\n", h + "\n", h + "  ../agy\n"} {
		if _, err := ParseInputs(strings.NewReader(bad)); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

// fakeLister answers each ProviderCatalog call with the next snapshot, then the last one again.
type fakeLister struct {
	snapshots [][]paseo.ProviderEntry
	calls     int
}

func (f *fakeLister) ProviderCatalog(context.Context) ([]paseo.ProviderEntry, error) {
	i := min(f.calls, len(f.snapshots)-1)
	f.calls++
	return f.snapshots[i], nil
}

func entry(provider, status string, models ...paseo.Model) paseo.ProviderEntry {
	return paseo.ProviderEntry{Provider: provider, Status: status, Label: provider, DefaultModeID: "full", Models: models,
		Modes: []paseo.Mode{{ID: "full", Label: "Full"}}}
}

func model(id string, thinking ...string) paseo.Model {
	m := paseo.Model{ID: id, Label: id}
	for _, th := range thinking {
		m.ThinkingOptions = append(m.ThinkingOptions, paseo.Option{ID: th})
	}
	if len(thinking) > 0 {
		m.DefaultThinking = thinking[0]
	}
	return m
}

// TestCaptureWaitsForLoadingProviders: the daemon warms providers in the background, so Capture
// reads until none is loading, and gives each provider in the hosts.providers shape the scheduler
// matches on (Antigravity's flat thinking models included).
func TestCaptureWaitsForLoadingProviders(t *testing.T) {
	t.Parallel()
	l := &fakeLister{snapshots: [][]paseo.ProviderEntry{
		{entry("claude", "loading"), entry("antigravity", "loading")},
		{entry("claude", "ready", model("claude-opus-5-5", "low", "high")), entry("antigravity", "loading")},
		{entry("claude", "ready", model("claude-opus-5-5", "low", "high")),
			entry("antigravity", "ready", model("gemini-4-neon", "low", "high")),
			{Provider: "copilot", Status: "unavailable", Error: "not installed"}},
	}}
	got, err := Capture(context.Background(), l, time.Millisecond, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if l.calls != 3 {
		t.Errorf("read the catalog %d times, want 3", l.calls)
	}
	if len(got) != 3 || got[0].Name != "claude" || !got[0].Available || got[2].Available || got[2].Error != "not installed" {
		t.Fatalf("Capture = %+v", got)
	}
	if m := got[0].Models; len(m) != 1 || m[0].ID != "claude-opus-5-5" || strings.Join(m[0].Thinking, ",") != "low,high" || m[0].DefaultThinking != "low" {
		t.Errorf("claude models = %+v", m)
	}
	var ids []string
	for _, m := range got[1].Models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "gemini-4-neon,gemini-4-neon-low,gemini-4-neon-high" {
		t.Errorf("antigravity models = %v, want the base model and its flat ones", ids)
	}
	if got[0].DefaultMode != "full" || len(got[0].Modes) != 1 {
		t.Errorf("claude modes = %q %+v", got[0].DefaultMode, got[0].Modes)
	}
}

func TestCaptureTimesOutNamingTheLoadingProvider(t *testing.T) {
	t.Parallel()
	l := &fakeLister{snapshots: [][]paseo.ProviderEntry{{entry("claude", "ready", model("m")), entry("codex", "loading")}}}
	_, err := Capture(context.Background(), l, time.Millisecond, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("Capture = %v, want a timeout naming codex", err)
	}
}

func catalog() []hostclient.Provider {
	p := func(name string, models ...hostclient.Model) hostclient.Provider {
		return hostclient.Provider{Name: name, Available: true, Models: models}
	}
	return []hostclient.Provider{
		p("claude", hostclient.Model{ID: "claude-opus-5-5", Thinking: []string{"low", "high"}, DefaultThinking: "high"}),
		p("codex", hostclient.Model{ID: "gpt-5.5"}),
		p("antigravity", hostclient.Model{ID: "gemini-4-neon", Thinking: []string{"high"}}),
	}
}

func TestCheckCatalog(t *testing.T) {
	t.Parallel()
	if err := CheckCatalog(catalog(), RequiredProviders); err != nil {
		t.Fatalf("a good catalog: %v", err)
	}
	cases := map[string]func(c []hostclient.Provider) []hostclient.Provider{
		"missing codex": func(c []hostclient.Provider) []hostclient.Provider { return c[:1] },
		"codex unavailable": func(c []hostclient.Provider) []hostclient.Provider {
			c[1].Available = false
			return c
		},
		"codex has no models": func(c []hostclient.Provider) []hostclient.Provider {
			c[1].Models = nil
			return c
		},
		"a model without an id": func(c []hostclient.Provider) []hostclient.Provider {
			c[0].Models = append(c[0].Models, hostclient.Model{})
			return c
		},
		"a repeated model": func(c []hostclient.Provider) []hostclient.Provider {
			c[0].Models = append(c[0].Models, c[0].Models[0])
			return c
		},
		"a default thinking level it does not take": func(c []hostclient.Provider) []hostclient.Provider {
			c[0].Models[0].DefaultThinking = "max"
			return c
		},
		"a repeated provider": func(c []hostclient.Provider) []hostclient.Provider { return append(c, c[0]) },
	}
	for name, mutate := range cases {
		if err := CheckCatalog(mutate(catalog()), RequiredProviders); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func manifest(t *testing.T) Manifest {
	t.Helper()
	ca, _ := certPEM(t, true)
	sum, err := CheckCA(ca)
	if err != nil {
		t.Fatal(err)
	}
	return Manifest{
		Name: "intelligence-runtime", Version: "20261203-abcdef012345", Image: DefaultRegistry,
		Digest: "sha256:" + strings.Repeat("0a", 32), Pushed: true, Platform: "linux/amd64",
		SourceCommit: strings.Repeat("a", 40),
		Versions:     map[string]string{"BASE_IMAGE": "ubuntu@sha256:x", "CLAUDE_VERSION": "2.1.332", "CODEX_VERSION": "0.173.0", "PASEO_VERSION": "0.18.2"},
		Inputs:       map[string]string{"agy": strings.Repeat("b", 64)},
		GatewayCA:    sum, Catalog: catalog(), CatalogCapturedAt: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
	}
}

func TestValidateForPublish(t *testing.T) {
	t.Parallel()
	if err := manifest(t).ValidateForPublish(); err != nil {
		t.Fatalf("a good manifest: %v", err)
	}
	if got := manifest(t).Ref(); got != DefaultRegistry+"@sha256:"+strings.Repeat("0a", 32) {
		t.Errorf("Ref = %s", got)
	}
	cases := map[string]func(m *Manifest){
		"not pushed":          func(m *Manifest) { m.Pushed = false },
		"no gateway CA":       func(m *Manifest) { m.GatewayCA = "" },
		"bad digest":          func(m *Manifest) { m.Digest = "sha256:abc" },
		"no image":            func(m *Manifest) { m.Image = "" },
		"an image with a tag": func(m *Manifest) { m.Image = DefaultRegistry + ":latest" },
		"no version":          func(m *Manifest) { m.Version = "" },
		"no claude pin":       func(m *Manifest) { delete(m.Versions, "CLAUDE_VERSION") },
		"no agy input":        func(m *Manifest) { m.Inputs = nil },
		"a bad catalog":       func(m *Manifest) { m.Catalog = m.Catalog[:1] },
		"no catalog time":     func(m *Manifest) { m.CatalogCapturedAt = time.Time{} },
	}
	for name, mutate := range cases {
		m := manifest(t)
		mutate(&m)
		if err := m.ValidateForPublish(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDefaultRegistryIsGHCR(t *testing.T) {
	t.Parallel()
	if !strings.HasPrefix(DefaultRegistry, "ghcr.io/") {
		t.Errorf("DefaultRegistry = %s, want the private GHCR package", DefaultRegistry)
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "runtime", "build"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "RUNTIME_REGISTRY:-"+DefaultRegistry+"}") {
		t.Errorf("deploy/runtime/build does not default RUNTIME_REGISTRY to %s", DefaultRegistry)
	}
}

func TestBuildManifestFromFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ca, _ := certPEM(t, true)
	cat, _ := json.Marshal(CatalogFile{CapturedAt: time.Date(2026, 12, 4, 1, 2, 3, 0, time.UTC), Providers: catalog()})
	m, err := BuildManifest(BuildInputs{
		Version: "v1", Image: DefaultRegistry, Digest: "sha256:" + strings.Repeat("0b", 32), Pushed: true,
		Commit:   strings.Repeat("c", 40),
		Versions: write("versions.env", "BASE_IMAGE=ubuntu@sha256:x\nCLAUDE_VERSION=1\nCODEX_VERSION=2\nPASEO_VERSION=3\n"),
		Inputs:   write("inputs.sha256", strings.Repeat("d", 64)+"  agy\n"),
		Catalog:  write("catalog.json", string(cat)),
		CA:       write("ca.crt", string(ca)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateForPublish(); err != nil {
		t.Fatalf("built manifest does not validate: %v", err)
	}
	if m.Name != "intelligence-runtime" || m.Platform != "linux/amd64" || m.BaseImage != "ubuntu@sha256:x" || m.Inputs["agy"] != strings.Repeat("d", 64) {
		t.Errorf("manifest = %+v", m)
	}
	// without a CA the manifest still builds, for a local image, but cannot be published
	m, err = BuildManifest(BuildInputs{Version: "v1", Image: DefaultRegistry, Digest: "sha256:" + strings.Repeat("0b", 32),
		Commit: "c", Versions: write("versions2.env", "CLAUDE_VERSION=1\n"), Inputs: write("i2", strings.Repeat("d", 64)+"  agy\n"),
		Catalog: write("c2.json", string(cat))})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateForPublish(); err == nil {
		t.Error("an unpushed manifest without a CA validated for publishing")
	}
	if _, err := BuildManifest(BuildInputs{Version: "v1", Commit: "c", Digest: "sha256:" + strings.Repeat("0b", 32),
		Versions: write("v3", "X=1\n"), Inputs: write("i3", strings.Repeat("d", 64)+"  agy\n"), Catalog: write("c3", "{}"),
		CA: write("bad.crt", "nope")}); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("a bad CA: %v", err)
	}
}
