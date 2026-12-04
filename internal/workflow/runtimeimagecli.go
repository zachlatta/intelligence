package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
)

// RuntimeImageCLIUsage is `intelligence runtime-image`'s help.
const RuntimeImageCLIUsage = `usage: intelligence runtime-image catalog [-paseo-home dir] [-start-paseo] [-timeout d] -o <catalog.json>
       intelligence runtime-image check-ca <ca.pem>
       intelligence runtime-image manifest -version v -image repo -digest sha256:... [-pushed] -commit c
                                           -versions versions.env -inputs inputs.sha256 -catalog catalog.json
                                           [-ca ca.pem] -o <manifest.json>
       intelligence runtime-image publish <manifest.json>

The V2 runtime image (intelligence-runtime, Dockerfile.runner; deploy/runtime/README.md).
deploy/runtime/build runs the first three; publish is the image builder's last step.

catalog reads the provider model catalog of a Paseo daemon (the one in -paseo-home, default
~/.paseo; -start-paseo starts one there first and stops it after), waiting until no provider is
loading, and writes it in the hosts.providers shape. The build runs it inside the image.

check-ca checks that a file holds exactly one CA certificate and no key, and prints its sha256.

manifest writes the build's manifest: its pins, inputs, gateway CA, digest and catalog.

publish records a pushed build in runtime_images (POST /api/runtime-images), with this host's
key; the server takes it only from a host named in RUNTIME_IMAGE_PUBLISHERS.
`

// RuntimeImageCLI is `intelligence runtime-image`.
func RuntimeImageCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, RuntimeImageCLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want catalog, check-ca, manifest or publish"))
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "runtime-image %s: %v\n", args[0], err)
		return 1
	}
	switch args[0] {
	case "catalog":
		fs := flag.NewFlagSet("catalog", flag.ContinueOnError)
		fs.SetOutput(stderr)
		home := fs.String("paseo-home", "", "the Paseo daemon's home (default ~/.paseo)")
		start := fs.Bool("start-paseo", false, "start a daemon in -paseo-home first, and stop it after")
		timeout := fs.Duration("timeout", 3*time.Minute, "how long to wait for providers still loading")
		out := fs.String("o", "", "the catalog file to write")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if *out == "" || fs.NArg() != 0 {
			return usage(errors.New("catalog needs -o <file> and no arguments"))
		}
		if *home == "" {
			*home = filepath.Join(getenv("HOME"), ".paseo")
		}
		if err := captureCatalog(ctx, *home, *start, *timeout, *out, stderr); err != nil {
			return fail(err)
		}
		return 0
	case "check-ca":
		if len(args) != 2 {
			return usage(errors.New("check-ca needs <ca.pem>"))
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return fail(err)
		}
		sum, err := runtimeimage.CheckCA(b)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "gateway CA certificate sha256 %s\n", sum)
		return 0
	case "manifest":
		fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var in runtimeimage.BuildInputs
		fs.StringVar(&in.Version, "version", "", "the build's version")
		fs.StringVar(&in.Image, "image", runtimeimage.DefaultRegistry, "the registry repository")
		fs.StringVar(&in.Digest, "digest", "", "the image digest (registry manifest digest once pushed)")
		fs.BoolVar(&in.Pushed, "pushed", false, "the digest is the registry's")
		fs.StringVar(&in.Commit, "commit", "", "the source commit")
		fs.StringVar(&in.Versions, "versions", "", "the versions.env the image was built from")
		fs.StringVar(&in.Inputs, "inputs", "", "the sha256sum file of the build host's binaries")
		fs.StringVar(&in.Catalog, "catalog", "", "the catalog file `catalog` wrote")
		fs.StringVar(&in.CA, "ca", "", "the gateway CA certificate the image trusts")
		out := fs.String("o", "", "the manifest file to write")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if *out == "" || in.Version == "" || in.Commit == "" || in.Versions == "" || in.Inputs == "" || in.Catalog == "" || fs.NArg() != 0 {
			return usage(errors.New("manifest needs -version, -digest, -commit, -versions, -inputs, -catalog and -o"))
		}
		m, err := runtimeimage.BuildManifest(in)
		if err != nil {
			return fail(err)
		}
		if err := writeJSON(*out, m); err != nil {
			return fail(err)
		}
		if err := m.ValidateForPublish(); err != nil {
			fmt.Fprintf(stderr, "runtime-image manifest: wrote %s, which cannot be published: %v\n", *out, err)
		}
		return 0
	case "publish":
		if len(args) != 2 {
			return usage(errors.New("publish needs <manifest.json>"))
		}
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return fail(err)
		}
		server, key, err := hostConfig(getenv)
		if err != nil {
			return fail(err)
		}
		api := imageAPI{server: strings.TrimRight(server, "/"), key: key, client: client}
		var res struct {
			Ref     string `json:"ref"`
			Created bool   `json:"created"`
		}
		if err := api.postStatus(ctx, "/api/runtime-images", raw, []int{http.StatusCreated, http.StatusOK}, &res); err != nil {
			return fail(err)
		}
		if res.Created {
			fmt.Fprintf(stdout, "published %s\n", res.Ref)
		} else {
			fmt.Fprintf(stdout, "%s was already published\n", res.Ref)
		}
		return 0
	}
	return usage(fmt.Errorf("unknown command %q", args[0]))
}

// captureCatalog reads the catalog of the daemon in home (started there first when start) into out.
func captureCatalog(ctx context.Context, home string, start bool, timeout time.Duration, out string, stderr io.Writer) error {
	if start {
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "paseo", "daemon", "start", "--home", home)
		cmd.Stdout, cmd.Stderr = stderr, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("starting the Paseo daemon: %w", err)
		}
		defer func() {
			stop := exec.Command("paseo", "daemon", "stop", "--home", home)
			stop.Stdout, stop.Stderr = io.Discard, io.Discard
			_ = stop.Run()
		}()
	}
	var c *paseo.Client
	deadline := time.Now().Add(timeout)
	for {
		target, err := paseo.LocalTarget(home, "intelligence-runtime-catalog")
		if err == nil {
			if c, err = paseo.Dial(ctx, target); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	defer c.Close()
	providers, err := runtimeimage.Capture(ctx, c, time.Second, time.Until(deadline))
	if err != nil {
		return err
	}
	for _, p := range providers {
		state := fmt.Sprintf("%d models", len(p.Models))
		if !p.Available {
			state = "unavailable: " + p.Error
		}
		fmt.Fprintf(stderr, "catalog: %s: %s\n", p.Name, state)
	}
	return writeJSON(out, runtimeimage.CatalogFile{CapturedAt: time.Now().UTC(), Providers: providers})
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
