// Package runtimeimage is the V2 run container image, intelligence-runtime (Dockerfile.runner,
// deploy/runtime): its build manifest, the provider model catalog captured from the image at
// build time, and the runtime_images table that stores both under the image's digest, so a run's
// models are a property of the image it runs, not of whatever daemon a host happens to have.
package runtimeimage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// DefaultRegistry is the repository images are pushed to: a private GHCR package. Its visibility
// is set on GitHub; deploy/runtime/README.md says how to check it stays private.
const DefaultRegistry = "ghcr.io/zachlatta/intelligence-runtime"

// Name is the only name a manifest may carry: the server refuses any other image's manifest.
const Name = "intelligence-runtime"

// RequiredProviders must each be available in an image's catalog, with at least one model, for
// the image to be published. Claude Code and Codex list their models with no login and no
// network, so the image alone decides them. Antigravity is not required: agy asks its backend for
// the account's models (fetchAvailableModels), so its catalog is captured only when the build
// reaches a gateway (deploy/runtime/README.md), and is otherwise recorded with its error.
var RequiredProviders = []string{"claude", "codex"}

// requiredPins are the versions.env pins a manifest must record: the base image and the CLIs
// whose versions decide what a run can do.
var requiredPins = []string{"BASE_IMAGE", "CLAUDE_VERSION", "CODEX_VERSION", "PASEO_VERSION"}

var (
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hexRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pinRE    = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=([A-Za-z0-9._:@/+~-]*)$`)
	imageRE  = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$`)
)

// Manifest describes one build of the image. Its catalog is what the image's own Paseo daemon
// listed when the build ran it.
type Manifest struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Image    string `json:"image"`  // the repository, without a tag or digest
	Digest   string `json:"digest"` // sha256:<hex>: the registry's manifest digest once pushed, else the local image id
	Pushed   bool   `json:"pushed"`
	Platform string `json:"platform"`
	// SourceCommit is the commit Dockerfile.runner and deploy/runtime came from (-dirty: uncommitted changes).
	SourceCommit string            `json:"source_commit"`
	BaseImage    string            `json:"base_image"`
	Versions     map[string]string `json:"versions"` // every pin of deploy/devbox/versions.env the build used
	Inputs       map[string]string `json:"inputs"`   // sha256 of the binaries the build host supplied (agy)
	// GatewayCA is the sha256 of the DER of the gateway CA certificate the image trusts; "" none.
	GatewayCA         string                `json:"gateway_ca_sha256"`
	Catalog           []hostclient.Provider `json:"catalog"`
	CatalogCapturedAt time.Time             `json:"catalog_captured_at"`
}

// Ref pins the image by digest (repository@digest), never by tag: hosts pull exactly what was published.
func (m Manifest) Ref() string { return m.Image + "@" + m.Digest }

// ValidateForPublish checks that m can be recorded as a runtime image: pushed to its registry
// by digest, built from pinned inputs, trusting a gateway CA, and with a catalog that passes
// CheckCatalog.
func (m Manifest) ValidateForPublish() error {
	switch {
	case m.Name != Name:
		return fmt.Errorf("name is %q, want %q", m.Name, Name)
	case m.Version == "":
		return errors.New("no version")
	case !digestRE.MatchString(m.Digest):
		return fmt.Errorf("digest %q is not sha256:<64 hex>", m.Digest)
	case !m.Pushed:
		return errors.New("the image was not pushed: its digest is a local image id no host can pull")
	case !imageRE.MatchString(m.Image):
		return fmt.Errorf("image %q is not a repository without a tag", m.Image)
	case m.GatewayCA == "":
		return errors.New("the image trusts no gateway CA (build with RUNTIME_GATEWAY_CA)")
	case !hexRE.MatchString(m.GatewayCA):
		return fmt.Errorf("gateway_ca_sha256 %q is not a sha256", m.GatewayCA)
	case m.CatalogCapturedAt.IsZero():
		return errors.New("no catalog_captured_at")
	}
	for _, pin := range requiredPins {
		if m.Versions[pin] == "" {
			return fmt.Errorf("versions has no %s", pin)
		}
	}
	if !hexRE.MatchString(m.Inputs["agy"]) {
		return errors.New("inputs has no sha256 for agy")
	}
	if err := CheckCatalog(m.Catalog, RequiredProviders); err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	return nil
}

// CheckCatalog is the catalog contract the scheduler and quota rely on: each provider once, each
// model with an id, once per provider, its default thinking level one it takes; and each required
// provider available with at least one model.
func CheckCatalog(providers []hostclient.Provider, required []string) error {
	seen := map[string]bool{}
	for _, p := range providers {
		if p.Name == "" {
			return errors.New("a provider without a name")
		}
		if seen[p.Name] {
			return fmt.Errorf("provider %s listed twice", p.Name)
		}
		seen[p.Name] = true
		models := map[string]bool{}
		for _, m := range p.Models {
			if m.ID == "" {
				return fmt.Errorf("%s: a model without an id", p.Name)
			}
			if models[m.ID] {
				return fmt.Errorf("%s: model %s listed twice", p.Name, m.ID)
			}
			models[m.ID] = true
			if m.DefaultThinking != "" && !slices.Contains(m.Thinking, m.DefaultThinking) {
				return fmt.Errorf("%s: model %s defaults to thinking %q, which it does not take", p.Name, m.ID, m.DefaultThinking)
			}
		}
	}
	for _, name := range required {
		i := slices.IndexFunc(providers, func(p hostclient.Provider) bool { return p.Name == name })
		switch {
		case i < 0:
			return fmt.Errorf("no %s provider", name)
		case !providers[i].Available:
			return fmt.Errorf("%s is not available: %s", name, providers[i].Error)
		case len(providers[i].Models) == 0:
			return fmt.Errorf("%s lists no models", name)
		}
	}
	return nil
}

// CheckCA checks that b is exactly one PEM certificate of a CA that may sign certificates, with no
// private key, and returns the sha256 of its DER.
func CheckCA(b []byte) (string, error) {
	var der []byte
	for rest := b; ; {
		block, r := pem.Decode(rest)
		if block == nil {
			if strings.TrimSpace(string(rest)) != "" {
				return "", errors.New("the gateway CA file has text that is not PEM")
			}
			break
		}
		rest = r
		if block.Type != "CERTIFICATE" {
			return "", fmt.Errorf("the gateway CA file holds a %s block: it must hold only the certificate, never its key", block.Type)
		}
		if der != nil {
			return "", errors.New("the gateway CA file holds more than one certificate")
		}
		der = block.Bytes
	}
	if der == nil {
		return "", errors.New("the gateway CA file holds no certificate")
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", fmt.Errorf("the gateway CA certificate: %w", err)
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return "", errors.New("the gateway CA certificate is not a CA that may sign certificates")
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

// ParseVersions reads a versions.env: KEY=value lines (no quoting, no expansion), comments and
// blank lines.
func ParseVersions(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := pinRE.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("versions line %d is not KEY=value: %q", n, line)
		}
		out[m[1]] = m[2]
	}
	return out, sc.Err()
}

// ParseInputs reads a sha256sum file of plain file names.
func ParseInputs(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 || !hexRE.MatchString(f[0]) || strings.ContainsAny(f[1], `/\`) {
			return nil, fmt.Errorf("inputs line %q is not <sha256>  <name>", sc.Text())
		}
		out[strings.TrimPrefix(f[1], "*")] = f[0]
	}
	return out, sc.Err()
}

// Lister reads a Paseo daemon's provider catalog (paseo.Client).
type Lister interface {
	ProviderCatalog(ctx context.Context) ([]paseo.ProviderEntry, error)
}

// CatalogFile is what `intelligence runtime-image catalog` writes.
type CatalogFile struct {
	CapturedAt time.Time             `json:"captured_at"`
	Providers  []hostclient.Provider `json:"providers"`
}

// Capture reads the daemon's catalog every poll until no provider is still loading, or fails
// after timeout naming the ones that are, and returns each provider as hosts report it.
func Capture(ctx context.Context, l Lister, poll, timeout time.Duration) ([]hostclient.Provider, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		entries, err := l.ProviderCatalog(ctx)
		var loading []string
		if err == nil {
			for _, e := range entries {
				if e.Status == "loading" {
					loading = append(loading, e.Provider)
				}
			}
			if len(loading) == 0 {
				out := make([]hostclient.Provider, 0, len(entries))
				for _, e := range entries {
					out = append(out, hostclient.CatalogProvider(e))
				}
				return out, nil
			}
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("reading the provider catalog: %w", err)
			}
			return nil, fmt.Errorf("providers still loading after %s: %s", timeout, strings.Join(loading, ", "))
		case <-time.After(poll):
		}
	}
}

// BuildInputs are the files and facts deploy/runtime/build has for a manifest.
type BuildInputs struct {
	Version, Image, Digest, Commit string
	Pushed                         bool
	Versions, Inputs, Catalog, CA  string // paths; CA "" when the image trusts none
}

// BuildManifest assembles a manifest from the build's files. It checks the CA, but not that the
// manifest can be published (ValidateForPublish): a local build need not be.
func BuildManifest(in BuildInputs) (Manifest, error) {
	m := Manifest{Name: Name, Version: in.Version, Image: in.Image, Digest: in.Digest, Pushed: in.Pushed,
		Platform: "linux/amd64", SourceCommit: in.Commit}
	if !digestRE.MatchString(in.Digest) {
		return m, fmt.Errorf("digest %q is not sha256:<64 hex>", in.Digest)
	}
	read := func(path string, parse func(io.Reader) (map[string]string, error)) (map[string]string, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return parse(f)
	}
	var err error
	if m.Versions, err = read(in.Versions, ParseVersions); err != nil {
		return m, err
	}
	m.BaseImage = m.Versions["BASE_IMAGE"]
	if m.Inputs, err = read(in.Inputs, ParseInputs); err != nil {
		return m, err
	}
	raw, err := os.ReadFile(in.Catalog)
	if err != nil {
		return m, err
	}
	var cat CatalogFile
	if err := json.Unmarshal(raw, &cat); err != nil {
		return m, fmt.Errorf("%s: %w", in.Catalog, err)
	}
	m.Catalog, m.CatalogCapturedAt = cat.Providers, cat.CapturedAt.UTC()
	if in.CA != "" {
		b, err := os.ReadFile(in.CA)
		if err != nil {
			return m, err
		}
		if m.GatewayCA, err = CheckCA(b); err != nil {
			return m, err
		}
	}
	return m, nil
}
