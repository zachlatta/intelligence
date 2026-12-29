// Command refreshversions writes a copy of deploy/devbox/versions.env with every input moved to its
// newest release that is at least a day old (the cooldown keeps a just-published, possibly pulled
// release out of the image): the apt snapshot and npm cutoff, Codex, Claude Code, Go,
// Node (same major), Bun, uv, Docker CE, Tailscale, Chrome and the base image digest, each download's
// sha256 from its vendor. Paseo is not one of them: it takes the version in -paseo, the one the
// machines have proven (intelligence paseo proven-version). Go, Docker CE, Tailscale, Chrome and the base image publish no release time in
// the indexes read here, so they take the newest release without the cooldown. A source that
// cannot be read keeps its current pin, with a warning.
//
//	go run ./deploy/devbox/refreshversions -in deploy/devbox/versions.env -paseo <version> -out <file>
//
// deploy/devbox/rebuild builds the image from that file (DEVBOX_VERSIONS) without committing it;
// the build's manifest records every version.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Sources are the endpoints the resolvers read; tests point them at a fake.
type Sources struct {
	NPM          string // https://registry.npmjs.org
	ClaudeDist   string // the Claude Code release bucket
	GoDL         string // https://go.dev/dl
	NodeDist     string // https://nodejs.org/dist
	GitHubAPI    string // https://api.github.com
	GitHubDL     string // https://github.com
	DockerApt    string // https://download.docker.com/linux/ubuntu
	TailscaleApt string // https://pkgs.tailscale.com/stable/ubuntu
	ChromeApt    string // https://dl.google.com/linux/chrome/deb
	RegistryAuth string // https://auth.docker.io
	Registry     string // https://registry-1.docker.io
	HTTP         *http.Client
}

// DefaultSources are the public upstreams the Dockerfile downloads from.
var DefaultSources = Sources{
	NPM:          "https://registry.npmjs.org",
	ClaudeDist:   "https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases",
	GoDL:         "https://go.dev/dl",
	NodeDist:     "https://nodejs.org/dist",
	GitHubAPI:    "https://api.github.com",
	GitHubDL:     "https://github.com",
	DockerApt:    "https://download.docker.com/linux/ubuntu",
	TailscaleApt: "https://pkgs.tailscale.com/stable/ubuntu",
	ChromeApt:    "https://dl.google.com/linux/chrome/deb",
	RegistryAuth: "https://auth.docker.io",
	Registry:     "https://registry-1.docker.io",
}

func main() {
	in := flag.String("in", "deploy/devbox/versions.env", "the pinned versions to start from")
	out := flag.String("out", "", "where to write the refreshed versions (required)")
	paseo := flag.String("paseo", "", "the Paseo version the machines have proven: intelligence paseo proven-version (required)")
	cooldown := flag.Duration("cooldown", 24*time.Hour, "only releases at least this old")
	flag.Parse()
	if *out == "" || *paseo == "" {
		fmt.Fprintln(os.Stderr, "refreshversions: -out and -paseo are required")
		os.Exit(2)
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "refreshversions:", err)
		os.Exit(1)
	}
	src := DefaultSources
	src.HTTP = &http.Client{Timeout: 60 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	got, changes, warnings, err := Refresh(ctx, string(raw), src, *paseo, now.Add(-*cooldown), now)
	if err != nil {
		fmt.Fprintln(os.Stderr, "refreshversions:", err)
		os.Exit(1)
	}
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "refreshversions: warning:", w)
	}
	for _, c := range changes {
		fmt.Println(c)
	}
	if err := os.WriteFile(*out, []byte(got), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "refreshversions:", err)
		os.Exit(1)
	}
}

// Refresh returns versions.env text with Paseo at the version paseo and each other pin resolved as
// of cutoff, the changes made ("KEY: old -> new") and the sources that kept their pin (warnings).
// It errs when that Paseo cannot be installed.
func Refresh(ctx context.Context, env string, src Sources, paseo string, cutoff, now time.Time) (string, []string, []string, error) {
	cur := parseEnv(env)
	r := &resolver{src: src, cur: cur, cutoff: cutoff.UTC(), next: map[string]string{}}
	if r.src.HTTP == nil {
		r.src.HTTP = http.DefaultClient
	}
	day := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
	r.set("APT_SNAPSHOT", day.Format("20060102T150405Z"))
	r.set("NPM_BEFORE", day.Format("2006-01-02T15:04:05Z"))
	r.npmCutoff = day
	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"codex", func(ctx context.Context) error { return r.npm(ctx, "@openai/codex", "CODEX_VERSION") }},
		{"claude", r.claude},
		{"go", r.golang},
		{"node", r.node},
		{"bun", r.bun},
		{"uv", r.uv},
		{"docker-ce", r.dockerCE},
		{"tailscale", r.tailscale},
		{"chrome", r.chrome},
		{"base image", r.baseImage},
	}
	var warnings []string
	warning, err := r.paseo(ctx, paseo)
	if err != nil {
		return "", nil, nil, err
	}
	if warning != "" {
		warnings = append(warnings, warning)
	}
	for _, s := range steps {
		if err := s.fn(ctx); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v (kept the current pin)", s.name, err))
		}
	}
	var changes []string
	out := rewriteEnv(env, r.next, now)
	for _, k := range envOrder(env) {
		if v, ok := r.next[k]; ok && v != cur[k] {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", k, cur[k], v))
		}
	}
	return out, changes, warnings, nil
}

type resolver struct {
	src       Sources
	cur       map[string]string
	cutoff    time.Time
	npmCutoff time.Time
	next      map[string]string
}

func (r *resolver) set(k, v string) { r.next[k] = v }

func (r *resolver) get(ctx context.Context, url string, hdr map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "devbox-refreshversions")
	res, err := r.src.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 64<<20))
}

func (r *resolver) getJSON(ctx context.Context, url string, out any) error {
	b, err := r.get(ctx, url, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// paseo pins Paseo to version, whatever npm has newer. npm install --before (NPM_BEFORE) finds no
// version published later, so one inside the cooldown is refused here, with the reason. When npm
// does not answer that is left to the build, with a warning.
func (r *resolver) paseo(ctx context.Context, version string) (warning string, err error) {
	if _, ok := semver(version); !ok {
		return "", fmt.Errorf("%q is not a stable version of Paseo", version)
	}
	times, err := r.npmTimes(ctx, "@getpaseo/cli")
	if err != nil {
		r.set("PASEO_VERSION", version)
		return fmt.Sprintf("paseo: %v (took %s without a look at its age)", err, version), nil
	}
	at, ok := times[version]
	if !ok {
		return "", fmt.Errorf("npm has no Paseo %s", version)
	}
	if at.After(r.npmCutoff) {
		return "", fmt.Errorf("the proven Paseo %s was published %s, inside the cooldown (npm installs only what was out at %s): a later build takes it",
			version, at.Format(time.RFC3339), r.npmCutoff.Format(time.RFC3339))
	}
	r.set("PASEO_VERSION", version)
	return "", nil
}

// npmTimes is when each version of pkg was published.
func (r *resolver) npmTimes(ctx context.Context, pkg string) (map[string]time.Time, error) {
	var doc struct {
		Time map[string]time.Time `json:"time"`
	}
	if err := r.getJSON(ctx, r.src.NPM+"/"+strings.Replace(pkg, "/", "%2F", 1), &doc); err != nil {
		return nil, err
	}
	return doc.Time, nil
}

// npm pins pkg to its newest stable version published before the npm cutoff (NPM_BEFORE, which
// npm install --before also applies to the package itself).
func (r *resolver) npm(ctx context.Context, pkg, key string) error {
	times, err := r.npmTimes(ctx, pkg)
	if err != nil {
		return err
	}
	best := ""
	for v, at := range times {
		if _, ok := semver(v); !ok || at.After(r.npmCutoff) {
			continue
		}
		if best == "" || semverLess(best, v) {
			best = v
		}
	}
	if best == "" {
		return errors.New("no stable release before the cutoff")
	}
	r.set(key, best)
	return nil
}

// claude pins Claude Code's stable channel, if it was built before the cutoff.
func (r *resolver) claude(ctx context.Context) error {
	v, err := r.get(ctx, r.src.ClaudeDist+"/stable", nil)
	if err != nil {
		return err
	}
	version := strings.TrimSpace(string(v))
	if _, ok := semver(version); !ok {
		return fmt.Errorf("stable channel names %q", version)
	}
	var man struct {
		BuildDate time.Time `json:"buildDate"`
		Platforms map[string]struct {
			Checksum string `json:"checksum"`
		} `json:"platforms"`
	}
	if err := r.getJSON(ctx, r.src.ClaudeDist+"/"+version+"/manifest.json", &man); err != nil {
		return err
	}
	if man.BuildDate.After(r.cutoff) {
		return fmt.Errorf("stable %s was built %s, inside the cooldown", version, man.BuildDate.Format(time.RFC3339))
	}
	sum := man.Platforms["linux-x64"].Checksum
	if !isSHA256(sum) {
		return fmt.Errorf("%s has no linux-x64 checksum", version)
	}
	r.set("CLAUDE_VERSION", version)
	r.set("CLAUDE_SHA256", sum)
	return nil
}

// golang pins the newest stable Go release.
func (r *resolver) golang(ctx context.Context) error {
	var rel []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
		Files   []struct {
			OS, Arch, Kind, SHA256 string
		} `json:"files"`
	}
	if err := r.getJSON(ctx, r.src.GoDL+"/?mode=json", &rel); err != nil {
		return err
	}
	for _, g := range rel {
		if !g.Stable {
			continue
		}
		for _, f := range g.Files {
			if f.OS == "linux" && f.Arch == "amd64" && f.Kind == "archive" && isSHA256(f.SHA256) {
				r.set("GO_VERSION", strings.TrimPrefix(g.Version, "go"))
				r.set("GO_SHA256", f.SHA256)
				return nil
			}
		}
	}
	return errors.New("no stable linux-amd64 archive")
}

// node pins the newest release of the current major released before the cutoff.
func (r *resolver) node(ctx context.Context) error {
	major, _, _ := strings.Cut(r.cur["NODE_VERSION"], ".")
	if major == "" {
		return errors.New("NODE_VERSION is not set")
	}
	var idx []struct {
		Version string `json:"version"`
		Date    string `json:"date"`
	}
	if err := r.getJSON(ctx, r.src.NodeDist+"/index.json", &idx); err != nil {
		return err
	}
	best := ""
	for _, n := range idx {
		v := strings.TrimPrefix(n.Version, "v")
		d, err := time.Parse("2006-01-02", n.Date)
		// the index has only the day: count a release as out at that day's end
		if err != nil || !strings.HasPrefix(v, major+".") || d.Add(24*time.Hour).After(r.cutoff) {
			continue
		}
		if _, ok := semver(v); ok && (best == "" || semverLess(best, v)) {
			best = v
		}
	}
	if best == "" {
		return fmt.Errorf("no Node %s release before the cutoff", major)
	}
	sums, err := r.get(ctx, r.src.NodeDist+"/v"+best+"/SHASUMS256.txt", nil)
	if err != nil {
		return err
	}
	sum := shaFor(string(sums), "node-v"+best+"-linux-x64.tar.xz")
	if sum == "" {
		return fmt.Errorf("SHASUMS256.txt for %s has no linux-x64 tarball", best)
	}
	r.set("NODE_VERSION", best)
	r.set("NODE_SHA256", sum)
	return nil
}

type ghRelease struct {
	Tag       string    `json:"tag_name"`
	Published time.Time `json:"published_at"`
}

func (r *resolver) latestRelease(ctx context.Context, repo string) (ghRelease, error) {
	var rel ghRelease
	b, err := r.get(ctx, r.src.GitHubAPI+"/repos/"+repo+"/releases/latest", map[string]string{"Accept": "application/vnd.github+json"})
	if err != nil {
		return rel, err
	}
	if err := json.Unmarshal(b, &rel); err != nil {
		return rel, err
	}
	if rel.Published.After(r.cutoff) {
		return rel, fmt.Errorf("latest %s was published %s, inside the cooldown", rel.Tag, rel.Published.Format(time.RFC3339))
	}
	return rel, nil
}

func (r *resolver) bun(ctx context.Context) error {
	rel, err := r.latestRelease(ctx, "oven-sh/bun")
	if err != nil {
		return err
	}
	v := strings.TrimPrefix(rel.Tag, "bun-v")
	if _, ok := semver(v); !ok {
		return fmt.Errorf("tag %q", rel.Tag)
	}
	sums, err := r.get(ctx, r.src.GitHubDL+"/oven-sh/bun/releases/download/"+rel.Tag+"/SHASUMS256.txt", nil)
	if err != nil {
		return err
	}
	sum := shaFor(string(sums), "bun-linux-x64.zip")
	if sum == "" {
		return errors.New("SHASUMS256.txt has no bun-linux-x64.zip")
	}
	r.set("BUN_VERSION", v)
	r.set("BUN_SHA256", sum)
	return nil
}

func (r *resolver) uv(ctx context.Context) error {
	rel, err := r.latestRelease(ctx, "astral-sh/uv")
	if err != nil {
		return err
	}
	if _, ok := semver(rel.Tag); !ok {
		return fmt.Errorf("tag %q", rel.Tag)
	}
	b, err := r.get(ctx, r.src.GitHubDL+"/astral-sh/uv/releases/download/"+rel.Tag+"/uv-x86_64-unknown-linux-gnu.tar.gz.sha256", nil)
	if err != nil {
		return err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 || !isSHA256(f[0]) {
		return errors.New("unreadable .sha256")
	}
	r.set("UV_VERSION", rel.Tag)
	r.set("UV_SHA256", f[0])
	return nil
}

// aptNewest is the newest Version of pkg in an apt Packages index (Debian versions compared by
// their upstream part, which is what these vendors bump).
func (r *resolver) aptNewest(ctx context.Context, url, pkg string, keep func(string) bool) (string, error) {
	b, err := r.get(ctx, url, nil)
	if err != nil {
		return "", err
	}
	best := ""
	in := false
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if p, ok := strings.CutPrefix(line, "Package: "); ok {
			in = p == pkg
			continue
		}
		if v, ok := strings.CutPrefix(line, "Version: "); ok && in && keep(v) {
			if best == "" || semverLess(debUpstream(best), debUpstream(v)) {
				best = v
			}
		}
	}
	if best == "" {
		return "", fmt.Errorf("no %s in %s", pkg, url)
	}
	return best, nil
}

func (r *resolver) dockerCE(ctx context.Context) error {
	code := r.cur["UBUNTU_CODENAME"]
	suffix := "~ubuntu." + r.cur["UBUNTU_RELEASE"] + "~" + code
	v, err := r.aptNewest(ctx, r.src.DockerApt+"/dists/"+code+"/stable/binary-amd64/Packages", "docker-ce",
		func(v string) bool { return strings.HasSuffix(v, suffix) })
	if err != nil {
		return err
	}
	r.set("DOCKER_CE_VERSION", v)
	return nil
}

func (r *resolver) tailscale(ctx context.Context) error {
	v, err := r.aptNewest(ctx, r.src.TailscaleApt+"/dists/"+r.cur["UBUNTU_CODENAME"]+"/main/binary-amd64/Packages", "tailscale",
		func(v string) bool { _, ok := semver(v); return ok })
	if err != nil {
		return err
	}
	r.set("TAILSCALE_VERSION", v)
	return nil
}

var chromeVersionRe = regexp.MustCompile(`^\d+(\.\d+){3}-\d+$`)

// chrome pins the stable channel's package, whose index lists only its current version.
func (r *resolver) chrome(ctx context.Context) error {
	b, err := r.get(ctx, r.src.ChromeApt+"/dists/stable/main/binary-amd64/Packages", nil)
	if err != nil {
		return err
	}
	for _, stanza := range strings.Split(string(b), "\n\n") {
		f := map[string]string{}
		for _, line := range strings.Split(stanza, "\n") {
			if k, v, ok := strings.Cut(line, ": "); ok {
				f[k] = v
			}
		}
		if f["Package"] != "google-chrome-stable" {
			continue
		}
		if !chromeVersionRe.MatchString(f["Version"]) || !isSHA256(f["SHA256"]) {
			return fmt.Errorf("google-chrome-stable has version %q, sha256 %q", f["Version"], f["SHA256"])
		}
		r.set("CHROME_VERSION", f["Version"])
		r.set("CHROME_SHA256", f["SHA256"])
		return nil
	}
	return errors.New("no google-chrome-stable in the index")
}

// baseImage pins ubuntu:<release> to the digest of its current multi-platform index.
func (r *resolver) baseImage(ctx context.Context) error {
	release := r.cur["UBUNTU_RELEASE"]
	var tok struct {
		Token string `json:"token"`
	}
	if err := r.getJSON(ctx, r.src.RegistryAuth+"/token?service=registry.docker.io&scope=repository:library/ubuntu:pull", &tok); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.src.Registry+"/v2/library/ubuntu/manifests/"+release, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json")
	res, err := r.src.HTTP.Do(req)
	if err != nil {
		return errors.New("registry request failed")
	}
	_ = res.Body.Close()
	digest := res.Header.Get("Docker-Content-Digest")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(digest, "sha256:") || !isSHA256(strings.TrimPrefix(digest, "sha256:")) {
		return fmt.Errorf("ubuntu:%s manifest: %s %q", release, res.Status, digest)
	}
	r.set("BASE_IMAGE", "ubuntu:"+release+"@"+digest)
	return nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func isSHA256(s string) bool { return shaRe.MatchString(s) }

func shaFor(sums, name string) string {
	for _, line := range strings.Split(sums, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && isSHA256(f[0]) {
			return f[0]
		}
	}
	return ""
}

// semver parses a plain x.y.z release (no pre-release).
func semver(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func semverLess(a, b string) bool {
	x, _ := semver(a)
	y, _ := semver(b)
	return slices.Compare(x[:], y[:]) < 0
}

// debUpstream is a Debian version's upstream part: 5:29.10.1-1~ubuntu... is 29.10.1.
func debUpstream(v string) string {
	if _, rest, ok := strings.Cut(v, ":"); ok {
		v = rest
	}
	v, _, _ = strings.Cut(v, "-")
	v, _, _ = strings.Cut(v, "~")
	return v
}

func parseEnv(env string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(env, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

func envOrder(env string) []string {
	var keys []string
	for _, line := range strings.Split(env, "\n") {
		if k, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			keys = append(keys, strings.TrimSpace(k))
		}
	}
	return keys
}

// rewriteEnv replaces the values of keys in next, keeping every other line and comment.
func rewriteEnv(env string, next map[string]string, now time.Time) string {
	lines := strings.Split(env, "\n")
	for i, line := range lines {
		k, _, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if v, ok := next[strings.TrimSpace(k)]; ok {
			lines[i] = strings.TrimSpace(k) + "=" + v
		}
	}
	return "# Refreshed by deploy/devbox/refreshversions at " + now.UTC().Format(time.RFC3339) + "\n" + strings.Join(lines, "\n")
}
