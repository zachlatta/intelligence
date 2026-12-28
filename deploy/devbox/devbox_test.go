// Package devbox holds tests for the devbox image pipeline, Rescue installer, wipe and upload
// scripts in this directory. They run the scripts against files and local fake servers, never
// against real disks or services. The VM dry run (vm/dryrun) covers what needs a real kernel.
package devbox

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func need(t *testing.T, cmds ...string) {
	t.Helper()
	for _, c := range cmds {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("no %s", c)
		}
	}
}

// run runs a script with env added to the environment; it returns stdout, stderr and the exit code.
func run(t *testing.T, env []string, stdin string, name string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s: %v", name, err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

func TestShellScriptsPassShellcheck(t *testing.T) {
	t.Parallel()
	need(t, "shellcheck")
	scripts := []string{"image/build", "image/check-ocr-heic", "rebuild", "install/devbox-install", "install/devbox-unlock", "wipe/devbox-wipe", "diagnose/devbox-diagnose", "upload", "bucket", "vm/dryrun",
		"vm/inside", "vm/scenario", "image/rootfs/usr/local/sbin/devbox-firstboot"}
	args := []string{"-x"}
	for _, s := range scripts {
		args = append(args, filepath.Join("deploy/devbox", s))
	}
	// shellcheck -x resolves "source=deploy/devbox/..." from the repository root
	cmd := exec.Command("shellcheck", args...)
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellcheck: %v\n%s", err, out)
	}
}

type wipeResult struct {
	OK         bool   `json:"ok"`
	Action     string `json:"action"`
	WipeMethod string `json:"wipe_method"`
	Disks      []struct {
		Device   string `json:"device"`
		Verified bool   `json:"verified"`
		Checks   struct {
			NotLUKS    bool `json:"not_luks"`
			BlkidEmpty bool `json:"blkid_empty"`
			ZeroReads  bool `json:"zero_reads"`
		} `json:"checks"`
		Samples        int      `json:"samples"`
		NonzeroOffsets []int64  `json:"nonzero_offsets"`
		Errors         []string `json:"errors"`
	} `json:"disks"`
}

// disk makes a sparse all-zero file of size MiB.
func disk(t *testing.T, mib int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(mib << 20); err != nil {
		t.Fatal(err)
	}
	return p
}

func verify(t *testing.T, paths ...string) (wipeResult, int) {
	t.Helper()
	// 8 MiB edges instead of 64 keep the test quick; the sampling is the same
	out, errOut, code := run(t, []string{"DEVBOX_WIPE_EDGE_MIB=8", "DEVBOX_WIPE_SAMPLES=256"}, "", "wipe/devbox-wipe",
		append([]string{"verify"}, paths...)...)
	var r wipeResult
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("verify output is not JSON: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	return r, code
}

func TestVerifyPassesOnZeroDisk(t *testing.T) {
	t.Parallel()
	need(t, "bash", "dd", "blkid", "cryptsetup")
	r, code := verify(t, disk(t, 512))
	if code != 0 || !r.OK || r.Action != "verify" || len(r.Disks) != 1 || !r.Disks[0].Verified {
		t.Fatalf("zero disk: exit %d, %+v", code, r)
	}
	if c := r.Disks[0].Checks; !c.NotLUKS || !c.BlkidEmpty || !c.ZeroReads {
		t.Fatalf("zero disk checks: %+v", c)
	}
	// both 8 MiB edges plus a 1 MiB sample every 2 MiB (1/256th) in between: offsets 8 to 502 MiB
	if r.Disks[0].Samples != 2+248 {
		t.Fatalf("samples = %d", r.Disks[0].Samples)
	}
}

func TestVerifyFailsOnNonzeroData(t *testing.T) {
	t.Parallel()
	need(t, "bash", "dd", "blkid", "cryptsetup")
	p := disk(t, 512)
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// one byte in the middle, away from where any signature lives
	if _, err := f.WriteAt([]byte{0x5a}, 256<<20+17); err != nil {
		t.Fatal(err)
	}
	f.Close()
	r, code := verify(t, p)
	if code != 1 || r.OK || r.Disks[0].Verified {
		t.Fatalf("non-zero disk passed: exit %d, %+v", code, r)
	}
	c := r.Disks[0].Checks
	if !c.NotLUKS || !c.BlkidEmpty || c.ZeroReads {
		t.Fatalf("want only zero_reads to fail: %+v", c)
	}
	if len(r.Disks[0].NonzeroOffsets) != 1 || r.Disks[0].NonzeroOffsets[0] != 256<<20 {
		t.Fatalf("nonzero offsets = %v", r.Disks[0].NonzeroOffsets)
	}
}

func TestVerifyFailsOnLUKSDisk(t *testing.T) {
	t.Parallel()
	need(t, "bash", "dd", "blkid", "cryptsetup")
	p := disk(t, 64)
	cmd := exec.Command("cryptsetup", "luksFormat", "-q", "--type", "luks2", "--pbkdf", "pbkdf2",
		"--pbkdf-force-iterations", "1000", "--key-file", "-", p)
	cmd.Stdin = strings.NewReader("throwaway-test-passphrase-0123456789")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot luksFormat a file here: %v %s", err, out)
	}
	r, code := verify(t, p)
	if code != 1 || r.OK {
		t.Fatalf("LUKS disk passed: exit %d, %+v", code, r)
	}
	if c := r.Disks[0].Checks; c.NotLUKS || c.BlkidEmpty {
		t.Fatalf("want not_luks and blkid_empty false: %+v", c)
	}
}

func TestVerifyFailsOnPartitionTable(t *testing.T) {
	t.Parallel()
	need(t, "bash", "dd", "blkid", "cryptsetup", "sgdisk")
	p := disk(t, 64)
	if out, err := exec.Command("sgdisk", "-n", "1:0:+8M", p).CombinedOutput(); err != nil {
		t.Fatalf("sgdisk: %v %s", err, out)
	}
	r, code := verify(t, p)
	if code != 1 || r.OK || r.Disks[0].Checks.BlkidEmpty {
		t.Fatalf("GPT disk passed: exit %d, %+v", code, r)
	}
}

func TestVerifyReportsEveryDisk(t *testing.T) {
	t.Parallel()
	need(t, "bash", "dd", "blkid", "cryptsetup")
	good, bad := disk(t, 16), disk(t, 16)
	if err := os.WriteFile(bad, bytes.Repeat([]byte{1}, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	r, code := verify(t, good, bad)
	if code != 1 || r.OK || len(r.Disks) != 2 || !r.Disks[0].Verified || r.Disks[1].Verified {
		t.Fatalf("exit %d, %+v", code, r)
	}
}

func TestWipeAndHeaderNeedRootAndArguments(t *testing.T) {
	t.Parallel()
	need(t, "bash")
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	for _, args := range [][]string{{"wipe", "/nonexistent"}, {"header", "--live"}, {"wipe"}, {}, {"bogus"}} {
		if _, _, code := run(t, nil, "", "wipe/devbox-wipe", args...); code != 2 {
			t.Errorf("devbox-wipe %v: exit %d, want 2", args, code)
		}
	}
}

// tarEntry is one entry of a test tarball.
type tarEntry struct {
	name, body, link string
	typ              byte
	mtime            int64
	uname            string
}

func writeTar(t *testing.T, path string, entries []tarEntry) {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o644, Linkname: e.link, Uname: e.uname,
			ModTime: time.Unix(e.mtime, 0), Format: tar.FormatPAX}
		if typ == tar.TypeDir {
			h.Mode = 0o755
		}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scan(t *testing.T, entries []tarEntry) (string, int) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rootfs.tar")
	writeTar(t, p, entries)
	out, errOut, code := run(t, nil, "", "python3", "image/scan-secrets", p)
	return out + errOut, code
}

// home is the image user's home in a rootfs tarball (DEVBOX_USER, zrl by default)
var home = filepath.Join("home", "zrl")

func TestScanSecrets(t *testing.T) {
	t.Parallel()
	need(t, "python3")
	clean := []tarEntry{
		{name: "etc/", typ: tar.TypeDir},
		{name: "etc/machine-id", body: ""},
		{name: "etc/ssh/ssh_host_ed25519_key.pub", body: "ssh-ed25519 AAAA test"},
		{name: "etc/ssl/certs/ca.pem", body: "-----BEGIN CERTIFICATE-----\n"},
		// Go's sources carry test keys: outside the scanned configuration and home trees
		{name: "usr/local/go/src/crypto/tls/testdata/key.pem", body: "-----BEGIN RSA " + "PRIVATE KEY-----\n"},
	}
	if out, code := scan(t, clean); code != 0 {
		t.Fatalf("clean rootfs flagged (exit %d):\n%s", code, out)
	}
	key := "-----BEGIN OPENSSH " + "PRIVATE KEY-----\n"
	cases := map[string][]tarEntry{
		"etc/ssh/ssh_host_ed25519_key":                     {{name: "etc/ssh/ssh_host_ed25519_key", body: key}},
		"etc/dropbear/initramfs/dropbear_ed25519_host_key": {{name: "etc/dropbear/initramfs/dropbear_ed25519_host_key", body: "x"}},
		"etc/ssl/private/ssl-cert-snakeoil.key":            {{name: "etc/ssl/private/ssl-cert-snakeoil.key", body: "x"}},
		home + "/.claude/.credentials.json":                {{name: home + "/.claude/.credentials.json", body: "{}"}},
		home + "/.codex/auth.json":                         {{name: home + "/.codex/auth.json", body: "{}"}},
		home + "/.config/intelligence/host.key":            {{name: home + "/.config/intelligence/host.key", body: "k"}},
		home + "/.ssh/id_ed25519":                          {{name: home + "/.ssh/id_ed25519", body: "k"}},
		"var/lib/tailscale/tailscaled.state":               {{name: "var/lib/tailscale/tailscaled.state", body: "{}"}},
		"etc/app.conf: private-key":                        {{name: "etc/app.conf", body: "x\n" + key}},
		"root/.bashrc: token":                              {{name: "root/.bashrc", body: "export T=ghp_" + strings.Repeat("a", 36)}},
		"etc/machine-id: not empty":                        {{name: "etc/machine-id", body: "0123456789abcdef0123456789abcdef\n"}},
	}
	for want, extra := range cases {
		entries := append([]tarEntry{}, clean...)
		if strings.HasPrefix(want, "etc/machine-id") {
			entries = entries[:1]
		}
		entries = append(entries, extra...)
		out, code := scan(t, entries)
		if code != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d, output:\n%s", want, code, out)
		}
	}
	// the CLI logins are symlinks into the RAM-only /run/devbox-secrets, made in the image on purpose
	ramLinks := []tarEntry{
		{name: home + "/.claude/.credentials.json", typ: tar.TypeSymlink, link: "/run/devbox-secrets/claude-credentials.json"},
		{name: home + "/.codex/auth.json", typ: tar.TypeSymlink, link: "/run/devbox-secrets/codex-auth.json"},
		{name: home + "/.gemini/antigravity-cli/antigravity-oauth-token", typ: tar.TypeSymlink, link: "/run/devbox-secrets/agy-oauth-token"},
	}
	if out, code := scan(t, append(append([]tarEntry{}, clean...), ramLinks...)); code != 0 {
		t.Errorf("RAM-only credential symlinks flagged (exit %d):\n%s", code, out)
	}
	for want, extra := range map[string]tarEntry{
		// a login symlink pointing anywhere else is a secret on disk
		home + "/.claude/.credentials.json": {name: home + "/.claude/.credentials.json", typ: tar.TypeSymlink, link: "/srv/creds.json"},
		// the right target at another secret path is not one of the three
		home + "/.ssh/id_ed25519": {name: home + "/.ssh/id_ed25519", typ: tar.TypeSymlink, link: "/run/devbox-secrets/claude-credentials.json"},
		// another user's home is not the devbox user's
		"root/.codex/auth.json": {name: "root/.codex/auth.json", typ: tar.TypeSymlink, link: "/run/devbox-secrets/codex-auth.json"},
	} {
		out, code := scan(t, append(append([]tarEntry{}, clean...), extra))
		if code != 1 || !strings.Contains(out, want) {
			t.Errorf("%s -> %s: exit %d:\n%s", want, extra.link, code, out)
		}
	}
	if out, code := scan(t, clean[:1]); code != 1 || !strings.Contains(out, "etc/machine-id: missing") {
		t.Errorf("missing machine-id: exit %d:\n%s", code, out)
	}
}

// TestScanSecretsPlaceholders: the runtime image (deploy/runtime) carries placeholder CLI logins
// in its run user's home. With SCAN_ALLOW_PLACEHOLDERS=1 a secret-only path may hold one: a small
// file naming the placeholder with no token-like string besides it. Without it, or with anything
// that looks like a credential, it is still a finding.
func TestScanSecretsPlaceholders(t *testing.T) {
	t.Parallel()
	need(t, "python3")
	agy := "home/runner/.gemini/antigravity-cli/antigravity-oauth-token"
	placeholder := `{"token":{"access_token":"intelligence-runtime-placeholder","token_type":"Bearer","refresh_token":"intelligence-runtime-placeholder","expiry":"1970-01-01T00:00:00Z","expires_in":0},"auth_method":"consumer","id_token_email":"someone@example.com"}`
	scanWith := func(env []string, body string) (string, int) {
		p := filepath.Join(t.TempDir(), "rootfs.tar")
		writeTar(t, p, []tarEntry{{name: "etc/machine-id", body: ""}, {name: agy, body: body}})
		out, errOut, code := run(t, env, "", "python3", "image/scan-secrets", p)
		return out + errOut, code
	}
	allow := []string{"SCAN_ALLOW_PLACEHOLDERS=1"}
	if out, code := scanWith(allow, placeholder); code != 0 {
		t.Fatalf("placeholder login flagged (exit %d):\n%s", code, out)
	}
	if out, code := scanWith(nil, placeholder); code != 1 || !strings.Contains(out, agy) {
		t.Errorf("placeholder login without SCAN_ALLOW_PLACEHOLDERS: exit %d:\n%s", code, out)
	}
	real := strings.Replace(placeholder, `"refresh_token":"intelligence-runtime-placeholder"`, `"refresh_token":"1//0`+strings.Repeat("Ab3", 20)+`"`, 1)
	if out, code := scanWith(allow, real); code != 1 || !strings.Contains(out, agy) {
		t.Errorf("a real-looking refresh token beside the placeholder: exit %d:\n%s", code, out)
	}
	if out, code := scanWith(allow, `{"access_token":"ya29.`+strings.Repeat("a", 30)+`"}`); code != 1 {
		t.Errorf("a token without the placeholder: exit %d:\n%s", code, out)
	}
}

// The image carries this repository as a checkout in the devbox user's home (image/build's
// mirror), so scan-secrets reads every file of it. A test fixture shaped like a real token (a
// tskey-auth-... or ghp_... literal) fails the image build long after the commit lands; this finds
// it in make test instead. Split such fixtures ("tskey-" + "auth-..."), as TestScanSecrets does.
func TestRepositoryPassesImageSecretScan(t *testing.T) {
	t.Parallel()
	need(t, "python3")
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// the files a mirror holds: the tracked ones when git can list them, else the tree as the
	// Dockerfile's test stage copies it (no .git there; .dockerignore drops the rest)
	var files []string
	if out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output(); err == nil {
		for _, f := range strings.Split(string(out), "\x00") {
			if f != "" {
				files = append(files, f)
			}
		}
	} else {
		skip := map[string]bool{".git": true, ".factory-scratch": true, "work": true, "node_modules": true}
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if d.IsDir() && skip[rel] {
				return filepath.SkipDir
			}
			if d.Type().IsRegular() {
				files = append(files, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) == 0 {
		t.Fatal("no repository files found")
	}
	p := filepath.Join(t.TempDir(), "repo.tar")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add("etc/machine-id", nil)
	mirror := filepath.Join(home, "dev", "zachlatta", "intelligence")
	for _, rel := range files {
		fi, err := os.Lstat(filepath.Join(root, rel))
		if err != nil || !fi.Mode().IsRegular() {
			continue // a deleted, unstaged file or a symlink
		}
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		add(filepath.ToSlash(filepath.Join(mirror, rel)), body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := run(t, nil, "", "python3", "image/scan-secrets", p)
	if code != 0 {
		t.Fatalf("scan-secrets flags this repository's own files (exit %d); the devbox image build would fail:\n%s%s",
			code, out, errOut)
	}
}

func readTar(t *testing.T, data []byte) []*tar.Header {
	t.Helper()
	var hs []*tar.Header
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return hs
		}
		if err != nil {
			t.Fatal(err)
		}
		hs = append(hs, h)
	}
}

func TestRepackIsDeterministic(t *testing.T) {
	t.Parallel()
	need(t, "python3")
	dir := t.TempDir()
	src := filepath.Join(dir, "export.tar")
	future := int64(4102444800) // 2100
	writeTar(t, src, []tarEntry{
		{name: "usr/", typ: tar.TypeDir, mtime: future},
		{name: "usr/bin/", typ: tar.TypeDir},
		// a hard link whose sorted name comes before its target's
		{name: "usr/bin/zz-real", body: "binary", mtime: future, uname: "builder"},
		{name: "usr/bin/aa-link", typ: tar.TypeLink, link: "usr/bin/zz-real"},
		{name: ".dockerenv", body: ""},
		{name: "etc/", typ: tar.TypeDir},
		{name: "etc/hostname", body: "0123abcd\n"},
		{name: "etc/resolv.conf", body: ""},
		{name: "etc/hosts", body: "container-address 0123abcd\n"},
	})
	repack := func() []byte {
		cmd := exec.Command("python3", "image/repack.py", src, filepath.Join(dir, "stats.json"))
		cmd.Env = append(os.Environ(), "SOURCE_DATE_EPOCH=1795982957")
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			t.Fatalf("repack: %v\n%s", err, errb.String())
		}
		return out.Bytes()
	}
	a, b := repack(), repack()
	if !bytes.Equal(a, b) {
		t.Fatal("two repacks of the same input differ")
	}
	hs := readTar(t, a)
	var names []string
	byName := map[string]*tar.Header{}
	for _, h := range hs {
		names = append(names, h.Name)
		byName[h.Name] = h
		if h.Uname != "" || h.Gname != "" {
			t.Errorf("%s has owner names %q:%q", h.Name, h.Uname, h.Gname)
		}
		if h.ModTime.Unix() > 1795982957 {
			t.Errorf("%s mtime %d not clamped", h.Name, h.ModTime.Unix())
		}
	}
	// directories carry the usual trailing slash
	want := []string{"etc/", "etc/hostname", "etc/hosts", "etc/resolv.conf", "usr/", "usr/bin/", "usr/bin/aa-link", "usr/bin/zz-real"}
	if strings.Join(names, " ") != strings.Join(want, " ") {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	if h := byName["usr/bin/aa-link"]; h.Typeflag != tar.TypeReg || h.Size != int64(len("binary")) {
		t.Errorf("first name of the link group should hold the data: %+v", h)
	}
	if h := byName["usr/bin/zz-real"]; h.Typeflag != tar.TypeLink || h.Linkname != "usr/bin/aa-link" {
		t.Errorf("later name should link to the first: %+v", h)
	}
	if h := byName["etc/resolv.conf"]; h.Typeflag != tar.TypeSymlink || !strings.Contains(h.Linkname, "systemd/resolve") {
		t.Errorf("resolv.conf: %+v", h)
	}
	var stats struct{ Entries, Bytes int }
	data, _ := os.ReadFile(filepath.Join(dir, "stats.json"))
	if err := json.Unmarshal(data, &stats); err != nil || stats.Entries != len(want) {
		t.Errorf("stats %s: %v", data, err)
	}
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestInstallFetchChecksSHA256(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl", "sha256sum")
	body := []byte("pretend this is a rootfs tarball")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	dir := t.TempDir()

	dest := filepath.Join(dir, "good.tar.zst")
	if _, errOut, code := run(t, nil, "", "install/devbox-install", "fetch", srv.URL+"/img?X-Amz-Signature=abc&x=1", sha(body), dest); code != 0 {
		t.Fatalf("good sha: exit %d: %s", code, errOut)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, body) {
		t.Fatalf("downloaded %q", got)
	}

	dest = filepath.Join(dir, "bad.tar.zst")
	_, errOut, code := run(t, nil, "", "install/devbox-install", "fetch", srv.URL+"/img", strings.Repeat("0", 64), dest)
	if code == 0 || !strings.Contains(errOut, "sha256 mismatch") {
		t.Fatalf("bad sha: exit %d: %s", code, errOut)
	}
	for _, p := range []string{dest, dest + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind after a mismatch", p)
		}
	}
}

// cutOff answers the first n requests with a partial body and drops the connection, as the object
// store did on 2026-12-03 (curl: (92) HTTP/2 stream 1 was not closed cleanly: CANCEL); curl's
// plain --retry treats that as fatal. Later requests get the whole body.
func cutOff(t *testing.T, body []byte, n int) (*httptest.Server, *atomic.Int32) {
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if int(reqs.Add(1)) <= n {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body[:len(body)/2])
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

func TestInstallFetchRetriesADroppedDownload(t *testing.T) {
	t.Parallel()
	need(t, "bash", "curl", "sha256sum")
	body := bytes.Repeat([]byte("pretend this is a rootfs tarball\n"), 4096)
	env := []string{"DEVBOX_INSTALL_RETRY_DELAY=0"}

	srv, reqs := cutOff(t, body, 2)
	dest := filepath.Join(t.TempDir(), "image.tar.zst")
	if _, errOut, code := run(t, env, "", "install/devbox-install", "fetch", srv.URL+"/img", sha(body), dest); code != 0 {
		t.Fatalf("exit %d after %d requests: %s", code, reqs.Load(), errOut)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, body) {
		t.Fatalf("downloaded %d bytes, want %d: the cut-off attempts' bytes must not stay", len(got), len(body))
	}
	if n := reqs.Load(); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}

	// A download that never completes still fails, after a bounded number of tries, leaving nothing.
	srv, reqs = cutOff(t, body, 1000)
	dest = filepath.Join(t.TempDir(), "image.tar.zst")
	_, errOut, code := run(t, env, "", "install/devbox-install", "fetch", srv.URL+"/img", sha(body), dest)
	if code == 0 || !strings.Contains(errOut, "download failed") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if n := reqs.Load(); n < 3 || n > 10 {
		t.Errorf("%d requests, want a few bounded tries", n)
	}
	for _, p := range []string{dest, dest + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind after a failed download", p)
		}
	}
}

func TestInstallValidatesArgumentsBeforeTouchingDisks(t *testing.T) {
	t.Parallel()
	need(t, "bash")
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample unlock"
	good := []string{"--yes", "--image-url", "https://objects.example.com/devbox.tar.zst", "--image-sha256",
		strings.Repeat("a", 64), "--unlock-key", key, "--disk", "/nonexistent"}
	cases := map[string][]string{
		"pass --yes":                good[1:],
		"--image-sha256 must be 64": replace(good, strings.Repeat("a", 64), "abc"),
		"--unlock-key must be one":  replace(good, key, "not a key"),
		"--hostname must be a DNS":  append(append([]string{}, good...), "--hostname", "Bad_Name"),
		"--image-url is required":   append([]string{"--yes"}, good[3:]...),
		"unknown argument: --bogus": append(append([]string{}, good...), "--bogus"),
		"--unlock-script /nonexistent/devbox-unlock is not a file": append(append([]string{}, good...),
			"--unlock-script", "/nonexistent/devbox-unlock"),
	}
	for want, args := range cases {
		_, errOut, code := run(t, nil, "", "install/devbox-install", args...)
		if code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("%s: exit %d: %s", want, code, errOut)
		}
	}
}

// fakeLsinitramfs puts an lsinitramfs on PATH that behaves like Debian's (Hetzner Rescue's): it
// lists the entries in $FAKE_ENTRIES first, then thousands more, and when the reader goes away
// before the end its cpio dies of SIGPIPE and it fails with "cpio failed". $FAKE_FAIL=1 makes it
// fail with no listing at all.
func fakeLsinitramfs(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	// 20,000 padding lines (about 1.3 MB) are far more than a pipe holds (64 KiB), so a grep -q
	// that stops at its first match still kills the lister; 200,000 took 20 s under BusyBox's sed.
	script := `#!/bin/sh
[ "${FAKE_FAIL:-}" = 1 ] && { echo 'unmkinitramfs: cpio failed' >&2; exit 1; }
for e in $FAKE_ENTRIES; do printf '%s\n' "$e"; done
seq 1 20000 | sed 's|^|usr/lib/modules/7.0.0-44-generic/kernel/drivers/padding-|' ||
  { echo 'unmkinitramfs: cpio failed' >&2; exit 1; }
`
	if err := os.WriteFile(filepath.Join(bin, "lsinitramfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")
}

// The 2026-12-02 Auction install died at "initramfs 7.0.0-44-generic has no cryptroot-unlock"
// although the initramfs had it: lsinitramfs piped into grep -q under pipefail fails whenever grep
// stops reading at its first match. The check reads the whole listing before it searches it.
func TestInstallInitramfsCheckReadsTheWholeListing(t *testing.T) {
	t.Parallel()
	need(t, "bash", "seq", "sed", "grep")
	path := fakeLsinitramfs(t)
	all := "FAKE_ENTRIES=usr/bin/cryptroot-unlock usr/bin/devbox-unlock etc/dropbear/dropbear_ed25519_host_key"
	for i := 0; i < 5; i++ {
		if _, errOut, code := run(t, []string{path, all}, "", "install/devbox-install", "check-initramfs", "7.0.0-44-generic", "/boot/initrd.img"); code != 0 {
			t.Fatalf("an initramfs with every file: exit %d: %s", code, errOut)
		}
	}
	cases := map[string][]string{
		"initramfs 7.0.0-44-generic has no cryptroot-unlock":  {path, "FAKE_ENTRIES=usr/bin/devbox-unlock etc/dropbear/dropbear_ed25519_host_key"},
		"initramfs 7.0.0-44-generic has no devbox-unlock":     {path, "FAKE_ENTRIES=usr/bin/cryptroot-unlock etc/dropbear/dropbear_ed25519_host_key"},
		"initramfs 7.0.0-44-generic has no dropbear host key": {path, "FAKE_ENTRIES=usr/bin/cryptroot-unlock usr/bin/devbox-unlock"},
		"cannot list initramfs 7.0.0-44-generic":              {path, all, "FAKE_FAIL=1"},
	}
	for want, env := range cases {
		_, errOut, code := run(t, env, "", "install/devbox-install", "check-initramfs", "7.0.0-44-generic", "/boot/initrd.img")
		if code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("%s: exit %d: %s", want, code, errOut)
		}
	}
}

// A producer piped into grep -q under pipefail fails whenever grep exits before the producer is
// done: the producer dies of SIGPIPE and the pipeline reads as false. The devbox scripts read the
// whole output first. Any quiet grep counts: -q, -Eiq, -q -x, --quiet, --silent.
func TestScriptsNeverPipeIntoGrepQ(t *testing.T) {
	t.Parallel()
	quiet := regexp.MustCompile(`\|\s*grep(\s+-[^\s-]*)*\s+(-[^\s-]*q|--quiet\b|--silent\b)`)
	for _, bad := range []string{"a | grep -q x", "a|grep -Eiq x", "a | grep -E -q x", "a |\tgrep --quiet x", "a | grep -qx y"} {
		if !quiet.MatchString(bad) {
			t.Fatalf("the check misses %q", bad)
		}
	}
	for _, ok := range []string{"a | grep -c x", "grep -q x <<<\"$a\"", "a | grep -E 'q'"} {
		if quiet.MatchString(ok) {
			t.Fatalf("the check flags %q", ok)
		}
	}
	for _, s := range []string{"install/devbox-install", "install/devbox-unlock", "wipe/devbox-wipe", "diagnose/devbox-diagnose", "image/build", "image/check-ocr-heic", "rebuild", "upload", "bucket",
		"vm/dryrun", "vm/inside", "vm/scenario", "image/rootfs/usr/local/sbin/devbox-firstboot"} {
		for i, line := range strings.Split(readFile(t, s), "\n") {
			if l := strings.TrimSpace(line); !strings.HasPrefix(l, "#") && quiet.MatchString(l) {
				t.Errorf("%s:%d pipes into grep -q: %s", s, i+1, l)
			}
		}
	}
}

func replace(args []string, old, new string) []string {
	out := append([]string{}, args...)
	for i, a := range out {
		if a == old {
			out[i] = new
		}
	}
	return out
}

// artifact writes a fake build output: name.tar.zst, its .sha256 and its manifest.
func artifact(t *testing.T) (dir, name string, body []byte) {
	t.Helper()
	dir = t.TempDir()
	name = "devbox-ubuntu-26.04-20261128-abcdef123456"
	body = []byte("compressed rootfs bytes")
	files := map[string][]byte{
		name + ".tar.zst":        body,
		name + ".tar.zst.sha256": []byte(sha(body) + "  " + name + ".tar.zst\n"),
		name + ".manifest.json":  []byte(`{"sha256":"` + sha(body) + `"}` + "\n"),
	}
	for n, b := range files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, name, body
}

type s3Request struct {
	method, path, auth, contentSHA string
	body                           []byte
}

func fakeS3(t *testing.T, existing bool) (*httptest.Server, func() []s3Request) {
	var mu sync.Mutex
	var reqs []s3Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, s3Request{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Amz-Content-Sha256"), b})
		mu.Unlock()
		if r.Method == http.MethodHead && !existing {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []s3Request { mu.Lock(); defer mu.Unlock(); return append([]s3Request{}, reqs...) }
}

func curlHasSigV4(t *testing.T) {
	need(t, "bash", "curl", "sha256sum")
	out, _ := exec.Command("curl", "--help", "all").CombinedOutput()
	if !strings.Contains(string(out), "--aws-sigv4") {
		t.Skip("curl has no --aws-sigv4")
	}
}

func s3Env(url string) []string {
	return []string{"S3_ENDPOINT=" + url, "S3_BUCKET=devboxes-test", "S3_REGION=fsn1",
		"AWS_ACCESS_KEY_ID=testkeyid", "AWS_SECRET_ACCESS_KEY=test-secret-not-real", "S3_PREFIX=", "FORCE=", "DRY_RUN="}
}

func TestUploadPutsArtifactManifestThenSHA(t *testing.T) {
	t.Parallel()
	curlHasSigV4(t)
	dir, name, body := artifact(t)
	srv, reqs := fakeS3(t, false)
	env := append(s3Env(srv.URL), "S3_PREFIX=devbox/")
	out, errOut, code := run(t, env, "", "./upload", filepath.Join(dir, name+".tar.zst"))
	if code != 0 {
		t.Fatalf("upload: exit %d\n%s%s", code, out, errOut)
	}
	got := reqs()
	want := []string{
		"HEAD /devboxes-test/devbox/" + name + ".tar.zst.sha256",
		"PUT /devboxes-test/devbox/" + name + ".tar.zst",
		"PUT /devboxes-test/devbox/" + name + ".manifest.json",
		"PUT /devboxes-test/devbox/" + name + ".tar.zst.sha256",
	}
	if len(got) != len(want) {
		t.Fatalf("requests: %+v", got)
	}
	for i, r := range got {
		if r.method+" "+r.path != want[i] {
			t.Errorf("request %d = %s %s, want %s", i, r.method, r.path, want[i])
		}
		if !strings.HasPrefix(r.auth, "AWS4-HMAC-SHA256 Credential=testkeyid/") || !strings.Contains(r.auth, "/fsn1/s3/aws4_request") {
			t.Errorf("request %d not SigV4-signed for fsn1: %q", i, r.auth)
		}
		if strings.Contains(r.auth, "test-secret-not-real") {
			t.Errorf("secret sent in the clear")
		}
	}
	if !bytes.Equal(got[1].body, body) {
		t.Errorf("artifact body = %q", got[1].body)
	}
	if !strings.Contains(string(got[3].body), sha(body)) {
		t.Errorf("sha256 object = %q", got[3].body)
	}
}

func TestUploadRefusesExistingVersionBadSHAAndMissingCredentials(t *testing.T) {
	t.Parallel()
	curlHasSigV4(t)
	dir, name, _ := artifact(t)
	path := filepath.Join(dir, name+".tar.zst")

	srv, reqs := fakeS3(t, true)
	_, errOut, code := run(t, s3Env(srv.URL), "", "./upload", path)
	if code == 0 || !strings.Contains(errOut, "exists") {
		t.Errorf("existing version: exit %d: %s", code, errOut)
	}
	for _, r := range reqs() {
		if r.method == http.MethodPut {
			t.Errorf("PUT after finding the version exists: %s", r.path)
		}
	}

	env := s3Env(srv.URL)
	for i, e := range env {
		if strings.HasPrefix(e, "AWS_SECRET_ACCESS_KEY=") {
			env[i] = "AWS_SECRET_ACCESS_KEY="
		}
	}
	if _, errOut, code := run(t, env, "", "./upload", path); code == 0 || !strings.Contains(errOut, "AWS_SECRET_ACCESS_KEY") {
		t.Errorf("no secret: exit %d: %s", code, errOut)
	}

	if err := os.WriteFile(path, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := run(t, s3Env(srv.URL), "", "./upload", path); code == 0 || !strings.Contains(errOut, "does not match") {
		t.Errorf("tampered artifact: exit %d: %s", code, errOut)
	}
}

func TestUploadDryRunAndEndpointRules(t *testing.T) {
	t.Parallel()
	need(t, "bash", "sha256sum")
	dir, name, _ := artifact(t)
	path := filepath.Join(dir, name+".tar.zst")
	env := []string{"S3_ENDPOINT=https://fsn1.your-objectstorage.com", "S3_BUCKET=devboxes-test", "DRY_RUN=1",
		"AWS_ACCESS_KEY_ID=", "AWS_SECRET_ACCESS_KEY=", "S3_PREFIX=devbox/"}
	out, errOut, code := run(t, env, "", "./upload", path)
	if code != 0 || !strings.Contains(out, "would PUT https://fsn1.your-objectstorage.com/devboxes-test/devbox/"+name+".tar.zst") {
		t.Fatalf("dry run: exit %d\n%s%s", code, out, errOut)
	}
	env[0] = "S3_ENDPOINT=http://objects.example.com"
	if _, errOut, code := run(t, env, "", "./upload", path); code == 0 || !strings.Contains(errOut, "must be https") {
		t.Errorf("plain http endpoint: exit %d: %s", code, errOut)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSecretsMountUploaderAndDockerUserRules(t *testing.T) {
	t.Parallel()
	mount := readFile(t, `image/rootfs/etc/systemd/system/run-devbox\x2dsecrets.mount`)
	for _, want := range []string{"Where=/run/devbox-secrets", "Type=tmpfs",
		"Options=mode=0700,uid=1000,gid=1000,size=16m,nosuid,nodev,noexec", "WantedBy=local-fs.target"} {
		if !strings.Contains(mount, want) {
			t.Errorf("secrets mount unit lacks %q", want)
		}
	}
	up := readFile(t, "image/rootfs/usr/lib/systemd/user/personal-data-warehouse-agent-sessions-upload.service")
	for _, want := range []string{"ConditionPathExists=/run/devbox-secrets/pdw-ingest.env",
		"EnvironmentFile=/run/devbox-secrets/pdw-ingest.env", "pdw ingest agent-sessions --watch 300s"} {
		if !strings.Contains(up, want) {
			t.Errorf("uploader unit lacks %q", want)
		}
	}
	if p := readFile(t, "image/rootfs/usr/lib/systemd/user/personal-data-warehouse-agent-sessions-upload.path"); !strings.Contains(p, "PathExists=/run/devbox-secrets/pdw-ingest.env") {
		t.Error("uploader path unit does not watch the env file")
	}
	df := readFile(t, "image/Dockerfile")
	for _, want := range []string{`'run-devbox\x2dsecrets.mount'`, "personal-data-warehouse-agent-sessions-upload.service personal-data-warehouse-agent-sessions-upload.path",
		"ufw-after.rules >> /etc/ufw/after.rules", "ufw-after6.rules >> /etc/ufw/after6.rules",
		// what the test suites of repositories on boxes need: a JDK, the host from a container, and a
		// full browser (Chrome, also as chromium), checked against its pin, its own update source off
		"openjdk-21-jdk-headless", "ufw allow in on docker0 ",
		// OCR, and HEIC pictures with their HEVC decoder
		" tesseract-ocr ", " libheif-examples ", " libheif-plugin-libde265 ",
		"google-chrome-stable_${CHROME_VERSION}_amd64.deb", `echo "$CHROME_SHA256  /tmp/chrome.deb" | sha256sum -c -`,
		`repo_add_once="false"`, "ln -s google-chrome-stable /usr/bin/chromium"} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	// the build hands the Dockerfile every pin it declares, or the download has no version
	build := readFile(t, "image/build")
	for _, m := range regexp.MustCompile(`(?m)^ARG ([A-Z_]+_(?:VERSION|SHA256))$`).FindAllStringSubmatch(df, -1) {
		if !regexp.MustCompile(`\b` + m[1] + `\b`).MatchString(build) {
			t.Errorf("image/build does not pass %s", m[1])
		}
	}
	if !strings.Contains(readFile(t, "rebuild"), "smoke chromium --version") {
		t.Error("rebuild does not smoke-test chromium")
	}
	if !strings.Contains(readFile(t, "rebuild"), `<"$here/image/check-ocr-heic"`) {
		t.Error("rebuild does not run image/check-ocr-heic in the built image")
	}
	if !strings.Contains(readFile(t, "README.md"), "`chromium`") {
		t.Error("README.md does not name the browser")
	}
	for _, f := range []string{"image/rootfs/usr/share/devbox/ufw-after.rules", "image/rootfs/usr/share/devbox/ufw-after6.rules"} {
		rules := readFile(t, f)
		var lines []string
		for _, l := range strings.Split(rules, "\n") {
			if strings.HasPrefix(l, "-A DOCKER-USER") {
				lines = append(lines, l)
			}
		}
		// replies first, then the admitted interfaces, then drop: the order is the policy
		want := []string{
			"-A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
			"-A DOCKER-USER -i tailscale0 -j RETURN",
			"-A DOCKER-USER -i docker0 -j RETURN",
			"-A DOCKER-USER -i br-+ -j RETURN",
			"-A DOCKER-USER -j DROP",
		}
		if strings.Join(lines, "\n") != strings.Join(want, "\n") || !strings.Contains(rules, "*filter") || !strings.Contains(rules, "COMMIT") {
			t.Errorf("%s DOCKER-USER rules = %q", f, lines)
		}
	}
}

// image/check-ocr-heic, run on stdin as both image builds run it, passes only when tesseract runs and
// has English and heif-convert decodes its HEIC picture, and leaves no files behind. Not parallel:
// a fork while a stub is still open for writing would make running it fail ("text file busy").
func TestCheckOCRHEIC(t *testing.T) {
	const (
		tesseract = `[ "$1" != --list-langs ] || printf 'List of available languages (2):\neng\nosd\n'`
		// as the real one: it reads a HEIC file and writes the picture where it is told
		convert = `[ "$(head -c 12 "$1" | tail -c 8)" = ftypheic ] && echo picture > "$2"`
	)
	for name, tc := range map[string]struct {
		tesseract, convert string
		wantErr            string
	}{
		"all there":        {tesseract, convert, ""},
		"no tesseract":     {"exit 127", convert, "tesseract does not run"},
		"no English":       {"echo osd", convert, "no English"},
		"no HEVC decoder":  {tesseract, "echo 'No decoding plugin installed' >&2; exit 1", "does not decode"},
		"no picture comes": {tesseract, "exit 0", "does not decode"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, tmp := t.TempDir(), t.TempDir()
			for cmd, body := range map[string]string{"tesseract": tc.tesseract, "heif-convert": tc.convert} {
				if err := os.WriteFile(filepath.Join(bin, cmd), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "TMPDIR=" + tmp}
			out, errOut, code := run(t, env, readFile(t, "image/check-ocr-heic"), "/bin/sh", "-s")
			if (code == 0) != (tc.wantErr == "") || !strings.Contains(errOut, tc.wantErr) {
				t.Errorf("exit %d, want error %q\n%s%s", code, tc.wantErr, out, errOut)
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v %v", left, err)
			}
		})
	}
}

// The VM dry run's judge takes the firewall the image is built with, and no wider one.
func TestTheDryRunJudgeKnowsTheImagesFirewall(t *testing.T) {
	t.Parallel()
	need(t, "python3")
	var rules []string
	for _, m := range regexp.MustCompile(`ufw allow in on (\S+) `).FindAllStringSubmatch(readFile(t, "image/Dockerfile"), -1) {
		rules = append(rules, "Anywhere on "+m[1]+"  ALLOW IN  Anywhere", "Anywhere (v6) on "+m[1]+"  ALLOW IN  Anywhere (v6)")
	}
	for name, tc := range map[string]struct {
		extra string
		pass  bool
	}{"the image's": {"", true}, "one more rule": {"22/tcp  ALLOW IN  Anywhere", false}} {
		work := t.TempDir()
		report, err := json.Marshal(map[string]string{"ufw": "Status: active\nDefault: deny (incoming), allow (outgoing), deny (routed)\n" + strings.Join(rules, "\n") + "\n" + tc.extra})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "boot.serial.log"), []byte("DEVBOX-DRYRUN-REPORT "+string(report)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// it fails as a whole, with nothing else to judge: only the firewall's line matters here
		out, errOut, _ := run(t, nil, "", "python3", "vm/judge", work)
		line := regexp.MustCompile(`(?m)^.*UFW active.*$`).FindString(out)
		if line == "" || strings.Contains(line, "PASS") != tc.pass {
			t.Errorf("%s: %q, want pass %v\n%s", name, line, tc.pass, errOut)
		}
	}
}

// fakeBucketS3 is an S3 endpoint with one bucket (devboxes-test): exists says whether it is
// there; public whether an unsigned listing is allowed; foreign whether it belongs to someone else.
func fakeBucketS3(t *testing.T, exists, public, foreign bool) (*httptest.Server, func() []s3Request) {
	var mu sync.Mutex
	var reqs []s3Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, s3Request{r.Method, r.URL.Path + "?" + r.URL.RawQuery + " acl=" + r.Header.Get("X-Amz-Acl"),
			r.Header.Get("Authorization"), r.Header.Get("X-Amz-Content-Sha256"), b})
		signed := strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
		switch {
		case r.URL.Path != "/devboxes-test":
			w.WriteHeader(http.StatusNotFound)
		case foreign:
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPut && signed:
			exists = true
		case !exists:
			w.WriteHeader(http.StatusNotFound)
		case !signed && !public:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []s3Request { mu.Lock(); defer mu.Unlock(); return append([]s3Request{}, reqs...) }
}

func TestBucketCreatesAPrivateBucketAndChecksItIsNotPublic(t *testing.T) {
	t.Parallel()
	curlHasSigV4(t)
	srv, reqs := fakeBucketS3(t, false, false, false)
	out, errOut, code := run(t, s3Env(srv.URL), "", "./bucket", "create")
	if code != 0 {
		t.Fatalf("bucket create: exit %d\n%s%s", code, out, errOut)
	}
	got := reqs()
	want := []string{
		"HEAD /devboxes-test? acl=",
		"PUT /devboxes-test? acl=private",
		"HEAD /devboxes-test? acl=",
		"GET /devboxes-test?list-type=2&max-keys=1 acl=",
	}
	if len(got) != len(want) {
		t.Fatalf("requests: %+v", got)
	}
	for i, r := range got {
		if r.method+" "+r.path != want[i] {
			t.Errorf("request %d = %s %s, want %s", i, r.method, r.path, want[i])
		}
		signed := strings.HasPrefix(r.auth, "AWS4-HMAC-SHA256 Credential=testkeyid/")
		if anonymous := i == 3; signed == anonymous {
			t.Errorf("request %d signed = %v", i, signed)
		}
		if strings.Contains(r.auth, "test-secret-not-real") {
			t.Error("secret sent in the clear")
		}
	}
	if !strings.Contains(out, "private") {
		t.Errorf("output: %s", out)
	}

	// Already there: no PUT, still checked.
	srv2, reqs2 := fakeBucketS3(t, true, false, false)
	if _, errOut, code := run(t, s3Env(srv2.URL), "", "./bucket", "create"); code != 0 {
		t.Fatalf("existing bucket: exit %d: %s", code, errOut)
	}
	for _, r := range reqs2() {
		if r.method == http.MethodPut {
			t.Error("PUT on an existing bucket")
		}
	}
}

func TestBucketRefusesPublicForeignAndUnconfigured(t *testing.T) {
	t.Parallel()
	curlHasSigV4(t)
	srv, _ := fakeBucketS3(t, true, true, false)
	if _, errOut, code := run(t, s3Env(srv.URL), "", "./bucket", "check"); code == 0 || !strings.Contains(errOut, "public") {
		t.Errorf("public bucket: exit %d: %s", code, errOut)
	}
	srv2, _ := fakeBucketS3(t, true, false, true)
	if _, errOut, code := run(t, s3Env(srv2.URL), "", "./bucket", "create"); code == 0 || !strings.Contains(errOut, "403") {
		t.Errorf("foreign bucket: exit %d: %s", code, errOut)
	}
	srv3, reqs3 := fakeBucketS3(t, false, false, false)
	if _, errOut, code := run(t, s3Env(srv3.URL), "", "./bucket", "check"); code == 0 || !strings.Contains(errOut, "does not exist") {
		t.Errorf("check on a missing bucket: exit %d: %s", code, errOut)
	}
	for _, r := range reqs3() {
		if r.method == http.MethodPut {
			t.Error("check created the bucket")
		}
	}

	env := replace(s3Env(srv.URL), "AWS_SECRET_ACCESS_KEY=test-secret-not-real", "AWS_SECRET_ACCESS_KEY=")
	if _, errOut, code := run(t, env, "", "./bucket", "create"); code == 0 || !strings.Contains(errOut, "AWS_SECRET_ACCESS_KEY") {
		t.Errorf("no secret: exit %d: %s", code, errOut)
	}
	env = replace(s3Env(srv.URL), "S3_ENDPOINT="+srv.URL, "S3_ENDPOINT=http://objects.example.com")
	if _, errOut, code := run(t, env, "", "./bucket", "create"); code == 0 || !strings.Contains(errOut, "must be https") {
		t.Errorf("plain http: exit %d: %s", code, errOut)
	}
	env = replace(s3Env(srv.URL), "S3_BUCKET=devboxes-test", "S3_BUCKET=Bad_Bucket")
	if _, errOut, code := run(t, env, "", "./bucket", "create"); code == 0 || !strings.Contains(errOut, "bucket name") {
		t.Errorf("bad bucket: exit %d: %s", code, errOut)
	}
	if _, _, code := run(t, s3Env(srv.URL), "", "./bucket", "delete"); code != 2 {
		t.Errorf("unknown action: exit %d", code)
	}
	dry := append(replace(s3Env(srv.URL), "DRY_RUN=", "DRY_RUN=1"), "AWS_ACCESS_KEY_ID=", "AWS_SECRET_ACCESS_KEY=")
	out, errOut, code := run(t, dry, "", "./bucket", "create")
	if code != 0 || !strings.Contains(out, "would create") {
		t.Errorf("dry run: exit %d: %s%s", code, out, errOut)
	}
}

// The rebuild units run deploy/devbox/rebuild from their own clone, moved to origin/main before
// each run, every two or three days, and catch up on a run missed while the host was off.
func TestRebuildUnitsRunTheRebuildScript(t *testing.T) {
	t.Parallel()
	svc := readFile(t, "systemd/devbox-image-rebuild.service")
	timer := readFile(t, "systemd/devbox-image-rebuild.timer")
	for _, want := range []string{
		"ExecStartPre=/usr/bin/git -C %h/.local/share/intelligence-devbox-image fetch --quiet origin main",
		"ExecStartPre=/usr/bin/git -C %h/.local/share/intelligence-devbox-image checkout --quiet --force --detach origin/main",
		"ExecStart=%h/.local/share/intelligence-devbox-image/deploy/devbox/rebuild",
		"Type=oneshot",
	} {
		if !strings.Contains(svc, want) {
			t.Errorf("service lacks %q", want)
		}
	}
	for _, want := range []string{"OnCalendar=Mon,Wed,Fri ", "Persistent=true", "WantedBy=timers.target"} {
		if !strings.Contains(timer, want) {
			t.Errorf("timer lacks %q", want)
		}
	}
	st, err := os.Stat("rebuild")
	if err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("rebuild is not an executable file: %v", err)
	}
	// the smoke test's minimum is the one the readiness gate enforces
	if !strings.Contains(readFile(t, "rebuild"), "MinDevboxPaseoVersion") {
		t.Error("rebuild does not check MinDevboxPaseoVersion")
	}
}

func TestInstallConfigureRunnerAndUnit(t *testing.T) {
	t.Parallel()
	need(t, "bash")
	svc := readFile(t, "image/rootfs/usr/lib/systemd/user/intelligence-host.service")
	if !strings.Contains(svc, "EnvironmentFile=-/etc/intelligence/runner.env") {
		t.Errorf("intelligence-host.service missing optional runner.env:\n%s", svc)
	}

	root := t.TempDir()
	// Paseo runtime does not write runner.env.
	if _, errOut, code := run(t, nil, "", "install/devbox-install", "configure-runner", "paseo", "default", root); code != 0 {
		t.Fatalf("configure-runner paseo: exit %d: %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/intelligence/runner.env")); !os.IsNotExist(err) {
		t.Fatalf("paseo runtime should not create runner.env: err=%v", err)
	}

	// Container runtime writes HOST_RUNNER=on, HOST_POOL and HOST_RUNNER_NFT.
	if _, errOut, code := run(t, nil, "", "install/devbox-install", "configure-runner", "container", "workers", root); code != 0 {
		t.Fatalf("configure-runner container: exit %d: %s", code, errOut)
	}
	got := readFile(t, filepath.Join(root, "etc/intelligence/runner.env"))
	for _, want := range []string{"HOST_RUNNER=on\n", "HOST_POOL=workers\n", "HOST_RUNNER_NFT=sudo -n nft\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("runner.env missing %q:\n%s", want, got)
		}
	}

	// Invalid runtime and pool flags are rejected with exit 2.
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample unlock"
	base := []string{"--yes", "--image-url", "https://objects.example.com/devbox.tar.zst", "--image-sha256",
		strings.Repeat("a", 64), "--unlock-key", key, "--disk", "/nonexistent"}
	for want, extra := range map[string][]string{
		"--runtime must be paseo, container or both": {"--runtime", "invalid"},
		"--pool must be": {"--pool", "Bad Pool"},
	} {
		args := append(append([]string{}, base...), extra...)
		_, errOut, code := run(t, nil, "", "install/devbox-install", args...)
		if code != 2 || !strings.Contains(errOut, want) {
			t.Errorf("%s: exit %d: %s", want, code, errOut)
		}
	}
}
