package runtimedeploy

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBuild stands in for deploy/runtime/build: it records its environment and writes a manifest.
const fakeBuild = `#!/bin/sh
set -eu
{
  echo "RUNTIME_PUSH=${RUNTIME_PUSH:-}"
  echo "RUNTIME_VERSIONS=${RUNTIME_VERSIONS:-}"
  echo "RUNTIME_GATEWAY_CA=${RUNTIME_GATEWAY_CA:-}"
  echo "RUNTIME_OUT=${RUNTIME_OUT:-}"
} > "$CALLS/build"
[ -z "${FAIL_BUILD:-}" ] || { echo "build: broken" >&2; exit 1; }
mkdir -p "$RUNTIME_OUT"
echo '{}' > "$RUNTIME_OUT/intelligence-runtime-20261205-abc-v1.manifest.json"
echo "build: digest sha256:feed"
`

// fakeRecorder records its arguments, one call per line, in $CALLS/<name>.
const fakeRecorder = `#!/bin/sh
echo "$*" >> "$CALLS/$(basename "$0")"
`

// fakeIntelligence is fakeRecorder with 0.22.4 as the proven Paseo version, or $PROVEN (nothing:
// none is proven), and $PROVEN_LATER once the image is built.
const fakeIntelligence = fakeRecorder + `case "$1 $2" in "paseo proven-version")
  proven=${PROVEN-0.22.4}
  [ ! -e "$CALLS/build" ] || proven=${PROVEN_LATER:-$proven}
  [ -n "$proven" ] || { echo "no version is proven" >&2; exit 1; }
  [ "$#" -eq 2 ] || [ "$3 $4" = "--installed $proven" ] || { echo "the image has Paseo $4, not $proven" >&2; exit 1; }
  echo "$proven" ;;
esac
`

// fakeDocker is fakeRecorder with an image whose paseo --version says 0.22.4, or $IMAGE_PASEO.
const fakeDocker = fakeRecorder + `case "$*" in *"--entrypoint paseo "*) echo "${IMAGE_PASEO-0.22.4}" ;; esac
`

// fakeGo stands in for go run ./deploy/devbox/refreshversions: it writes the Paseo it is given.
const fakeGo = fakeRecorder + `while [ "$#" -gt 1 ]; do
  case "$1" in -paseo) paseo=$2 ;; -out) out=$2 ;; esac
  shift
done
printf 'APT_SNAPSHOT=20261205T000000Z\nPASEO_VERSION=%s\n' "$paseo" > "$out"
`

// published is the intelligence calls that publish, without those that ask for the proven Paseo.
func published(t *testing.T, calls string) string {
	t.Helper()
	var out strings.Builder
	for line := range strings.Lines(callsOf(t, calls, "intelligence")) {
		if !strings.HasPrefix(line, "paseo proven-version") {
			out.WriteString(line)
		}
	}
	return out.String()
}

// rebuildCheckout is a committed checkout holding the rebuild script, as the builder's clone does.
func rebuildCheckout(t *testing.T) (repo, calls, bin string) {
	t.Helper()
	for _, c := range []string{"bash", "git", "flock"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("no %s", c)
		}
	}
	root := t.TempDir()
	repo, calls, bin = filepath.Join(root, "repo"), filepath.Join(root, "calls"), filepath.Join(root, "bin")
	for _, d := range []string{filepath.Join(repo, "deploy", "runtime"), filepath.Join(repo, "deploy", "devbox"), calls, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(repo, "deploy", "runtime", "rebuild"), read(t, "rebuild"), 0o755)
	write(filepath.Join(repo, "deploy", "runtime", "build"), fakeBuild, 0o755)
	write(filepath.Join(repo, "deploy", "devbox", "versions.env"), "APT_SNAPSHOT=20261205T000000Z\nPASEO_VERSION=0.22.4\n", 0o644)
	write(filepath.Join(repo, ".gitignore"), ".factory-scratch/\n", 0o644)
	write(filepath.Join(bin, "docker"), fakeDocker, 0o755)
	write(filepath.Join(bin, "intelligence"), fakeIntelligence, 0o755)
	write(filepath.Join(bin, "go"), fakeGo, 0o755)
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo, calls, bin
}

func runRebuild(t *testing.T, repo, calls, bin string, env ...string) (out string, code int) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repo, "deploy", "runtime", "rebuild"))
	cmd.Env = append([]string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + filepath.Dir(repo),
		"CALLS=" + calls,
		"RUNTIME_REBUILD_SKIP_REFRESH=1",
		"RUNTIME_REBUILD_CLI=" + filepath.Join(bin, "intelligence"),
	}, env...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return b.String(), code
}

func callsOf(t *testing.T, calls, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(calls, name))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRebuildPushesAndPublishes: the scheduled rebuild builds with RUNTIME_PUSH=1, the gateway CA
// and the pins, publishes the one manifest it wrote, keeps the manifest and drops the local tags.
func TestRebuildPushesAndPublishes(t *testing.T) {
	t.Parallel()
	repo, calls, bin := rebuildCheckout(t)
	ca := filepath.Join(filepath.Dir(repo), "gateway-ca.crt")
	if err := os.WriteFile(ca, []byte("cert"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, code := runRebuild(t, repo, calls, bin, "RUNTIME_GATEWAY_CA="+ca)
	if code != 0 {
		t.Fatalf("rebuild exited %d:\n%s", code, out)
	}
	build := callsOf(t, calls, "build")
	scratch := filepath.Join(repo, ".factory-scratch", "runtime")
	for _, want := range []string{
		"RUNTIME_PUSH=1\n",
		"RUNTIME_GATEWAY_CA=" + ca + "\n",
		"RUNTIME_VERSIONS=" + filepath.Join(scratch, "versions.rebuild.env") + "\n",
		"RUNTIME_OUT=" + filepath.Join(scratch, "rebuild-out") + "\n",
	} {
		if !strings.Contains(build, want) {
			t.Errorf("build ran without %q:\n%s", want, build)
		}
	}
	manifest := filepath.Join(scratch, "rebuild-out", "intelligence-runtime-20261205-abc-v1.manifest.json")
	if got, want := published(t, calls), "runtime-image publish "+manifest+"\n"; got != want {
		t.Errorf("intelligence calls = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(scratch, "intelligence-runtime-20261205-abc-v1.manifest.json")); err != nil {
		t.Errorf("the manifest was not kept: %v", err)
	}
	if got := callsOf(t, calls, "docker"); !strings.Contains(got, "image rm intelligence-runtime:20261205-abc-v1 ghcr.io/zachlatta/intelligence-runtime:20261205-abc-v1") {
		t.Errorf("rebuild did not drop the local tags; docker calls:\n%s", got)
	}
	if !strings.Contains(out, "rebuild: done") {
		t.Errorf("no done line:\n%s", out)
	}
}

// TestRebuildRefusesWhatCannotBePublished: no gateway CA (the server refuses such an image), a
// missing CA file and a checkout with local changes each stop it before anything is built.
func TestRebuildRefusesWhatCannotBePublished(t *testing.T) {
	t.Parallel()
	repo, calls, bin := rebuildCheckout(t)
	if out, code := runRebuild(t, repo, calls, bin); code == 0 || !strings.Contains(out, "RUNTIME_GATEWAY_CA") {
		t.Errorf("without a CA: exit %d:\n%s", code, out)
	}
	if out, code := runRebuild(t, repo, calls, bin, "RUNTIME_GATEWAY_CA="+filepath.Join(repo, "nope.crt")); code == 0 || !strings.Contains(out, "nope.crt") {
		t.Errorf("with a missing CA file: exit %d:\n%s", code, out)
	}
	ca := filepath.Join(filepath.Dir(repo), "gateway-ca.crt")
	if err := os.WriteFile(ca, []byte("cert"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "deploy", "runtime", "build"), []byte(fakeBuild+"# local change\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := runRebuild(t, repo, calls, bin, "RUNTIME_GATEWAY_CA="+ca); code == 0 || !strings.Contains(out, "local changes") {
		t.Errorf("with local changes: exit %d:\n%s", code, out)
	}
	if b := callsOf(t, calls, "build"); b != "" {
		t.Errorf("build ran:\n%s", b)
	}
	if p := published(t, calls); p != "" {
		t.Errorf("publish ran: %s", p)
	}
}

// TestRebuildNoPublishBuildsLocally: RUNTIME_REBUILD_NO_PUBLISH=1 builds and checks the image
// without pushing or publishing, so a builder can be tried out before it may publish.
func TestRebuildNoPublishBuildsLocally(t *testing.T) {
	t.Parallel()
	repo, calls, bin := rebuildCheckout(t)
	out, code := runRebuild(t, repo, calls, bin, "RUNTIME_REBUILD_NO_PUBLISH=1")
	if code != 0 {
		t.Fatalf("rebuild exited %d:\n%s", code, out)
	}
	if b := callsOf(t, calls, "build"); !strings.Contains(b, "RUNTIME_PUSH=\n") {
		t.Errorf("build pushed:\n%s", b)
	}
	if p := published(t, calls); p != "" {
		t.Errorf("publish ran: %s", p)
	}
}

// TestRebuildStopsWhenTheBuildFails: a failed build publishes nothing.
func TestRebuildStopsWhenTheBuildFails(t *testing.T) {
	t.Parallel()
	repo, calls, bin := rebuildCheckout(t)
	ca := filepath.Join(filepath.Dir(repo), "gateway-ca.crt")
	if err := os.WriteFile(ca, []byte("cert"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := runRebuild(t, repo, calls, bin, "RUNTIME_GATEWAY_CA="+ca, "FAIL_BUILD=1"); code == 0 {
		t.Errorf("rebuild succeeded after a failed build:\n%s", out)
	}
	if p := published(t, calls); p != "" {
		t.Errorf("publish ran: %s", p)
	}
}

// TestRebuildTakesOnlyTheProvenPaseo: the image is built with the version the machines have
// proven, and nothing is published when none is, when the committed pin is another one, when the
// built image has another one, or when what is proven changed during the build.
func TestRebuildTakesOnlyTheProvenPaseo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env   []string
		built string // the PASEO_VERSION built with, "" when nothing may be built
		why   string // in the output of a refusal, "" when it publishes
	}{
		"the proven one, not npm's newest":  {[]string{"RUNTIME_REBUILD_SKIP_REFRESH=", "PROVEN=0.23.1", "IMAGE_PASEO=0.23.1"}, "0.23.1", ""},
		"none is proven":                    {[]string{"PROVEN="}, "", "no version is proven"},
		"the committed pin is older":        {[]string{"PROVEN=0.23.1"}, "", "0.23.1 is the proven version"},
		"the image has an older one":        {[]string{"IMAGE_PASEO=0.18.2"}, "0.22.4", "the image has Paseo 0.18.2"},
		"the image has none":                {[]string{"IMAGE_PASEO="}, "0.22.4", "nothing is published"},
		"a newer one was proven in between": {[]string{"PROVEN_LATER=0.23.1"}, "0.22.4", "the image has Paseo 0.22.4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, calls, bin := rebuildCheckout(t)
			ca := filepath.Join(filepath.Dir(repo), "gateway-ca.crt")
			if err := os.WriteFile(ca, []byte("cert"), 0o644); err != nil {
				t.Fatal(err)
			}
			out, code := runRebuild(t, repo, calls, bin, append([]string{"RUNTIME_GATEWAY_CA=" + ca}, tc.env...)...)
			if (code == 0) != (tc.why == "") || !strings.Contains(out, tc.why) || (published(t, calls) == "") != (tc.why != "") {
				t.Errorf("exit %d, published %q, want %q:\n%s", code, published(t, calls), tc.why, out)
			}
			if tc.built == "" {
				if b := callsOf(t, calls, "build"); b != "" {
					t.Errorf("build ran:\n%s", b)
				}
				return
			}
			pins, err := os.ReadFile(filepath.Join(repo, ".factory-scratch", "runtime", "versions.rebuild.env"))
			if err != nil || !strings.Contains(string(pins), "PASEO_VERSION="+tc.built+"\n") {
				t.Errorf("built with %q, %v; want Paseo %s", pins, err, tc.built)
			}
		})
	}
}

// The rebuild units run deploy/runtime/rebuild from their own clone, moved to origin/main before
// each run, on the devbox image's days but after it, and catch up on a run missed while off.
func TestRuntimeRebuildUnitsRunTheRebuildScript(t *testing.T) {
	t.Parallel()
	svc := read(t, "systemd/runtime-image-rebuild.service")
	timer := read(t, "systemd/runtime-image-rebuild.timer")
	for _, want := range []string{
		"EnvironmentFile=-%h/.config/intelligence/runtime-image-rebuild.env",
		"ExecStartPre=/usr/bin/git -C %h/.local/share/intelligence-runtime-image fetch --quiet origin main",
		"ExecStartPre=/usr/bin/git -C %h/.local/share/intelligence-runtime-image checkout --quiet --force --detach origin/main",
		"ExecStart=%h/.local/share/intelligence-runtime-image/deploy/runtime/rebuild",
		"Type=oneshot",
	} {
		if !strings.Contains(svc, want) {
			t.Errorf("service lacks %q", want)
		}
	}
	for _, want := range []string{"OnCalendar=Mon,Wed,Fri 10:00:00 UTC", "Persistent=true", "WantedBy=timers.target"} {
		if !strings.Contains(timer, want) {
			t.Errorf("timer lacks %q", want)
		}
	}
	for _, s := range []string{"rebuild", "registry-login"} {
		st, err := os.Stat(s)
		if err != nil || st.Mode()&0o111 == 0 {
			t.Errorf("%s is not an executable file: %v", s, err)
		}
	}
}

// registryLogin runs registry-login with a fake docker and HOME.
func registryLogin(t *testing.T, env ...string) (home, calls, out string, code int) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	root := t.TempDir()
	home, calls = filepath.Join(root, "home"), filepath.Join(root, "calls")
	bin := filepath.Join(root, "bin")
	for _, d := range []string{filepath.Join(home, ".config", "intelligence"), calls, bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// the fake docker records its arguments and what it read on stdin
	docker := "#!/bin/sh\necho \"$*\" >> \"$CALLS/docker\"\ncase \"$1\" in login) cat > \"$CALLS/stdin\" ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "registry-login")
	cmd.Env = append([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + home, "CALLS=" + calls}, env...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return home, calls, b.String(), code
}

// TestRegistryLoginReadsTheTokenFromAPrivateFile: the token reaches docker login on stdin, never
// as an argument or in the output, and only from a file nobody else can read.
func TestRegistryLoginReadsTheTokenFromAPrivateFile(t *testing.T) {
	t.Parallel()
	secret := "not-a-real-pull-token"
	tokenFile := func(home string, mode os.FileMode) string {
		p := filepath.Join(home, ".config", "intelligence", "ghcr-pull.token")
		if err := os.WriteFile(p, []byte(secret+"\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// no token file
	_, calls, out, code := registryLogin(t, "RUNTIME_REGISTRY_USER=someone")
	if code == 0 || !strings.Contains(out, "ghcr-pull.token") || callsOf(t, calls, "docker") != "" {
		t.Errorf("without a token file: exit %d, docker %q:\n%s", code, callsOf(t, calls, "docker"), out)
	}

	// a token file others can read: refused before docker runs
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".config", "intelligence"), 0o700); err != nil {
		t.Fatal(err)
	}
	open := tokenFile(root, 0o644)
	_, calls, out, code = registryLogin(t, "RUNTIME_REGISTRY_USER=someone", "RUNTIME_REGISTRY_TOKEN_FILE="+open)
	if code == 0 || !strings.Contains(out, "600") || callsOf(t, calls, "docker") != "" {
		t.Errorf("with a 0644 token file: exit %d:\n%s", code, out)
	}

	// no user
	private := tokenFile(root, 0o600)
	_, _, out, code = registryLogin(t, "RUNTIME_REGISTRY_TOKEN_FILE="+private)
	if code == 0 || !strings.Contains(out, "RUNTIME_REGISTRY_USER") {
		t.Errorf("without a user: exit %d:\n%s", code, out)
	}

	// the good case
	_, calls, out, code = registryLogin(t, "RUNTIME_REGISTRY_USER=someone", "RUNTIME_REGISTRY_TOKEN_FILE="+private)
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got, want := callsOf(t, calls, "docker"), "login ghcr.io --username someone --password-stdin\n"; got != want {
		t.Errorf("docker calls = %q, want %q", got, want)
	}
	if got := callsOf(t, calls, "stdin"); got != secret {
		t.Errorf("docker login read %q on stdin, want the token without its newline", got)
	}
	if strings.Contains(out, secret) {
		t.Errorf("the token is in the output:\n%s", out)
	}

	// with an image to check, it pulls it after logging in
	_, calls, out, code = registryLogin(t, "RUNTIME_REGISTRY_USER=someone", "RUNTIME_REGISTRY_TOKEN_FILE="+private,
		"RUNTIME_REGISTRY_CHECK=ghcr.io/zachlatta/intelligence-runtime@sha256:"+strings.Repeat("a", 64))
	if code != 0 || !strings.HasSuffix(callsOf(t, calls, "docker"), "pull ghcr.io/zachlatta/intelligence-runtime@sha256:"+strings.Repeat("a", 64)+"\n") {
		t.Errorf("with a check image: exit %d, docker %q:\n%s", code, callsOf(t, calls, "docker"), out)
	}
}
