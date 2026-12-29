package devbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The programs a rebuild runs, faked. 0.22.4 is the proven Paseo, or $PROVEN (nothing: none is),
// and $PROVEN_LATER once the image is built. The image's own Paseo is what it was built with, or
// $IMAGE_PASEO.
var fakeRebuildTools = map[string]string{
	"intelligence": `#!/bin/sh
case "$1 $2" in "paseo proven-version")
  proven=${PROVEN-0.22.4}
  [ ! -e "$CALLS/built" ] || proven=${PROVEN_LATER:-$proven}
  [ -n "$proven" ] || { echo "no version is proven" >&2; exit 1; }
  [ "$#" -eq 2 ] || [ "$3 $4" = "--installed $proven" ] || { echo "the image has Paseo $4, not $proven" >&2; exit 1; }
  echo "$proven" ;;
*) echo "$*" >> "$CALLS/published" ;;
esac
`,
	"docker": `#!/bin/sh
case "$*" in
  *paseo*) echo "${IMAGE_PASEO-$(cat "$CALLS/built")}" ;;
  *--version*) echo "1.2.3" ;;
esac
`,
	// go run ./deploy/devbox/refreshversions
	"go": `#!/bin/sh
while [ "$#" -gt 1 ]; do
  case "$1" in -paseo) paseo=$2 ;; -out) out=$2 ;; esac
  shift
done
printf 'PASEO_VERSION=%s\nCODEX_VERSION=1.2.3\nCLAUDE_VERSION=1.2.3\nCHROME_VERSION=1.2.3-1\n' "$paseo" > "$out"
`,
}

const fakeImageBuild = `#!/bin/sh
. "$DEVBOX_VERSIONS"
echo "$PASEO_VERSION" > "$CALLS/built"
echo '{}' > "$DEVBOX_OUT/devbox-test.manifest.json"
echo "build: docker image devbox-rootfs:test"
`

// The scheduled rebuild publishes an image only with the Paseo version the machines have proven.
func TestRebuildTakesOnlyTheProvenPaseo(t *testing.T) {
	t.Parallel()
	need(t, "bash", "git", "flock")
	for name, tc := range map[string]struct {
		env   []string
		built string // the Paseo built with, "" when nothing may be built
		why   string // in the output of a refusal, "" when it publishes
	}{
		"the proven one, not npm's newest":  {[]string{"PROVEN=0.23.1"}, "0.23.1", ""},
		"the committed pin":                 {[]string{"DEVBOX_REBUILD_SKIP_REFRESH=1"}, "0.22.4", ""},
		"the committed pin is older":        {[]string{"DEVBOX_REBUILD_SKIP_REFRESH=1", "PROVEN=0.23.1"}, "", "0.23.1 is the proven version"},
		"none is proven":                    {[]string{"PROVEN="}, "", "no version is proven"},
		"the image has an older one":        {[]string{"IMAGE_PASEO=0.18.2"}, "0.22.4", "said '0.18.2', want 0.22.4"},
		"the image's only contains it":      {[]string{"IMAGE_PASEO=10.22.4"}, "0.22.4", "said '10.22.4', want 0.22.4"},
		"a newer one was proven in between": {[]string{"PROVEN_LATER=0.23.1"}, "0.22.4", "the image has Paseo 0.22.4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			repo, calls, bin := filepath.Join(root, "repo"), filepath.Join(root, "calls"), filepath.Join(root, "bin")
			write := func(path, body string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), mode); err != nil {
					t.Fatal(err)
				}
			}
			for tool, body := range fakeRebuildTools {
				write(filepath.Join(bin, tool), body, 0o755)
			}
			if err := os.MkdirAll(calls, 0o755); err != nil {
				t.Fatal(err)
			}
			devbox := filepath.Join(repo, "deploy", "devbox")
			write(filepath.Join(devbox, "rebuild"), readFile(t, "rebuild"), 0o755)
			write(filepath.Join(devbox, "versions.env"), "PASEO_VERSION=0.22.4\nCODEX_VERSION=1.2.3\nCLAUDE_VERSION=1.2.3\nCHROME_VERSION=1.2.3-1\n", 0o644)
			write(filepath.Join(devbox, "image", "build"), fakeImageBuild, 0o755)
			write(filepath.Join(devbox, "image", "check-ocr-heic"), "", 0o755)
			write(filepath.Join(repo, "internal", "hostclient", "paseoversion.go"), readFile(t, "../../internal/hostclient/paseoversion.go"), 0o644)
			write(filepath.Join(repo, ".gitignore"), ".factory-scratch/\n", 0o644)
			for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
				{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"}} {
				if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			out, errOut, code := run(t, append([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "CALLS=" + calls,
				"DEVBOX_REBUILD_CLI=" + filepath.Join(bin, "intelligence")}, tc.env...), "", filepath.Join(devbox, "rebuild"))
			out += errOut
			contents := func(name string) string {
				b, err := os.ReadFile(filepath.Join(calls, name))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(b))
			}
			published := contents("published")
			if (code == 0) != (tc.why == "") || !strings.Contains(out, tc.why) || strings.HasPrefix(published, "devbox-image publish ") != (tc.why == "") {
				t.Errorf("exit %d, published %q, want %q:\n%s", code, published, tc.why, out)
			}
			if got := contents("built"); got != tc.built {
				t.Errorf("built with Paseo %q, want %q", got, tc.built)
			}
		})
	}
}
