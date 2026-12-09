//go:build lint

package hygiene

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every image a Dockerfile builds from is pinned by digest. On 2026-12-08 the floating
// postgres:18-alpine tag moved to BusyBox 1.38 and every production image build failed in the
// test stage with no change to main. A tag says which image was meant; only the digest says which
// image is used, so a base image changes only in a commit that bumps it (scripts/base-images).
// A FROM may name an earlier stage, scratch, or a build argument: an argument's default must be
// pinned, and an argument with none comes from deploy/devbox/versions.env, whose value must be.
func TestDockerfilesPinBaseImagesByDigest(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	versions := envFile(t, filepath.Join(root, "deploy/devbox/versions.env"))
	var dockerfiles []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".factory-scratch", "work":
				return filepath.SkipDir
			}
			return nil
		}
		if n := d.Name(); n == "Dockerfile" || strings.HasPrefix(n, "Dockerfile.") || strings.HasSuffix(n, ".Dockerfile") {
			dockerfiles = append(dockerfiles, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dockerfiles) < 2 {
		t.Fatalf("found only %d Dockerfiles", len(dockerfiles))
	}
	for _, path := range dockerfiles {
		rel, _ := filepath.Rel(root, path)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range unpinnedBaseImages(string(b), versions) {
			t.Errorf("%s: FROM %s is not pinned by digest: pin it as <image>:<tag>@sha256:<index digest> (scripts/base-images prints them)", rel, p)
		}
	}
}

var (
	fromLine = regexp.MustCompile(`(?mi)^FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?\s*$`)
	argLine  = regexp.MustCompile(`(?mi)^ARG\s+(\w+)(?:=(\S+))?\s*$`)
	argRef   = regexp.MustCompile(`^\$\{?(\w+)\}?$`)
	digested = regexp.MustCompile(`^[^@\s]+:[^@\s]+@sha256:[0-9a-f]{64}$`)
)

// unpinnedBaseImages returns the FROM references in a Dockerfile that name an external image
// without a tag and an @sha256 digest.
func unpinnedBaseImages(dockerfile string, env map[string]string) []string {
	args := map[string]string{}
	for _, m := range argLine.FindAllStringSubmatch(dockerfile, -1) {
		args[m[1]] = m[2]
	}
	stages := map[string]bool{"scratch": true}
	var bad []string
	for _, m := range fromLine.FindAllStringSubmatch(dockerfile, -1) {
		ref := m[1]
		if a := argRef.FindStringSubmatch(ref); a != nil {
			if v := args[a[1]]; v != "" {
				ref = v
			} else {
				ref = env[a[1]]
			}
		}
		if !stages[strings.ToLower(ref)] && !digested.MatchString(ref) {
			bad = append(bad, m[1])
		}
		if m[2] != "" {
			stages[strings.ToLower(m[2])] = true
		}
	}
	return bad
}

// envFile reads a KEY=value file such as deploy/devbox/versions.env.
func envFile(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	env := map[string]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(s.Text()), "=")
		if ok && !strings.HasPrefix(k, "#") {
			env[k] = strings.Trim(v, `"'`)
		}
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestUnpinnedBaseImages(t *testing.T) {
	t.Parallel()
	const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for name, tc := range map[string]struct {
		dockerfile string
		env        map[string]string
		want       []string
	}{
		"floating tag":       {"FROM alpine:3\n", nil, []string{"alpine:3"}},
		"digest":             {"FROM alpine:3@sha256:" + sum + "\n", nil, nil},
		"digest without tag": {"FROM alpine@sha256:" + sum + "\n", nil, []string{"alpine@sha256:" + sum}},
		"short digest":       {"FROM alpine:3@sha256:abc\n", nil, []string{"alpine:3@sha256:abc"}},
		"stage alias":        {"FROM golang:1@sha256:" + sum + " AS go\nFROM go AS modules\nFROM modules\n", nil, nil},
		"alias before AS":    {"FROM go AS modules\nFROM golang:1 AS go\n", nil, []string{"go", "golang:1"}},
		"scratch":            {"FROM scratch AS source\n", nil, nil},
		"platform flag":      {"FROM --platform=$BUILDPLATFORM alpine:3 AS x\n", nil, []string{"alpine:3"}},
		"arg default pinned": {"ARG B=alpine:3@sha256:" + sum + "\nFROM ${B}\n", nil, nil},
		"arg default floats": {"ARG B=alpine:3\nFROM $B\n", nil, []string{"$B"}},
		"arg from env":       {"ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n", map[string]string{"BASE_IMAGE": "ubuntu:26.04@sha256:" + sum}, nil},
		"arg env floats":     {"ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n", map[string]string{"BASE_IMAGE": "ubuntu:26.04"}, []string{"${BASE_IMAGE}"}},
		"arg unset":          {"ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n", nil, []string{"${BASE_IMAGE}"}},
	} {
		got := unpinnedBaseImages(tc.dockerfile, tc.env)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%s: unpinnedBaseImages = %q, want %q", name, got, tc.want)
		}
	}
}

// The base images stay pinned, so an upstream change reaches the build only in a commit that bumps
// a digest. A weekly CI job (and on demand) runs the BusyBox option table check against the
// latest upstream postgres:18-alpine instead, so drift there shows as a red scheduled run, never a
// failed deploy. It runs on a schedule and workflow_dispatch only: it gates no push or deploy.
func TestCIChecksBaseImageDriftWeekly(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, ".github/workflows/base-image-drift.yml"))
	if err != nil {
		t.Fatalf("no weekly base image drift check: %v", err)
	}
	wf := string(b)
	on := regexp.MustCompile(`(?ms)^on:\n(.*?)^\S`).FindStringSubmatch(wf)
	if on == nil {
		t.Fatal("base-image-drift.yml has no on: block")
	}
	if !regexp.MustCompile(`(?m)^\s+- cron: '[^']+'`).MatchString(on[1]) {
		t.Error("base-image-drift.yml does not run on a schedule")
	}
	if !strings.Contains(on[1], "workflow_dispatch") {
		t.Error("base-image-drift.yml cannot be run on demand (workflow_dispatch)")
	}
	if regexp.MustCompile(`(?m)^\s+(push|pull_request):`).MatchString(on[1]) {
		t.Error("base-image-drift.yml runs on push or pull_request: upstream drift must not gate a push or deploy")
	}
	if !strings.Contains(wf, "scripts/base-images drift") {
		t.Error("base-image-drift.yml does not run scripts/base-images drift")
	}
}
