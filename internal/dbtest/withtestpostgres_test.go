package dbtest

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// pgBinDir is the directory holding the Postgres server's initdb, as scripts/with-test-postgres
// finds it ("" when there is none).
func pgBinDir() string {
	if p, err := exec.LookPath("initdb"); err == nil {
		return filepath.Dir(p)
	}
	dirs, _ := filepath.Glob("/usr/lib/postgresql/*/bin")
	for i := len(dirs) - 1; i >= 0; i-- {
		if _, err := os.Stat(filepath.Join(dirs[i], "initdb")); err == nil {
			return dirs[i]
		}
	}
	return ""
}

// pathWithout is a PATH of one directory linking every command on PATH but the named ones, so a
// script sees a host without them.
func pathWithout(t *testing.T, without ...string) string {
	t.Helper()
	bin := t.TempDir()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if slices.Contains(without, name) {
				continue
			}
			if _, err := os.Lstat(filepath.Join(bin, name)); err == nil {
				continue // the first on PATH wins
			}
			_ = os.Symlink(filepath.Join(dir, name), filepath.Join(bin, name))
		}
	}
	return bin
}

// A V2 run container has no Docker (it is never given the host's socket) and a read-only root.
// There scripts/with-test-postgres runs a private Postgres from the image's server binaries: its
// data in TMPDIR, listening only on the container's loopback with a password over TCP, tuned like
// the Docker one, a second suite beside it on its own port, and gone when the command ends.
func TestWithTestPostgresRunsALocalPostgresWithoutDocker(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("Postgres refuses to run as root")
	}
	bindir := pgBinDir()
	if bindir == "" {
		t.Skip("no Postgres server binaries (initdb)")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("no psql")
	}
	tmp := t.TempDir()
	probe := `psql "$TEST_DATABASE_URL" -XtAc "SELECT current_setting('fsync') || ' ' || current_setting('listen_addresses') || ' ' || current_setting('max_connections') || ' ' || (SELECT string_agg(DISTINCT auth_method, ',') FROM pg_hba_file_rules WHERE type = 'host')"`
	script := probe + ` && echo "outer=$TEST_DATABASE_URL" && scripts/with-test-postgres sh -c 'echo "inner=$TEST_DATABASE_URL"'`
	cmd := exec.Command("scripts/with-test-postgres", "sh", "-c", script)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "PATH="+pathWithout(t, "docker"), "TMPDIR="+tmp,
		"INTELLIGENCE_TEST_CAPACITY_HELD=1", "INTELLIGENCE_TEST_PG_EPHEMERAL=", "INTELLIGENCE_TEST_PG_LOCAL=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("with-test-postgres without Docker: %v\n%s", err, out)
	}
	if !regexp.MustCompile(`(?m)^off 127\.0\.0\.1 2000 scram-sha-256$`).Match(out) {
		t.Errorf("not a loopback-only, password, durability-off Postgres tuned like the Docker one:\n%s", out)
	}
	urls := map[string]*url.URL{}
	for _, m := range regexp.MustCompile(`(?m)^(outer|inner)=(\S+)$`).FindAllStringSubmatch(string(out), -1) {
		u, err := url.Parse(m[2])
		if err != nil {
			t.Fatal(err)
		}
		urls[m[1]] = u
	}
	outer, inner := urls["outer"], urls["inner"]
	if outer == nil || inner == nil {
		t.Fatalf("no TEST_DATABASE_URL:\n%s", out)
	}
	for _, u := range []*url.URL{outer, inner} {
		if pw, _ := u.User.Password(); u.Hostname() != "127.0.0.1" || u.User.Username() != "postgres" || pw != "test" {
			t.Errorf("TEST_DATABASE_URL %s is not the loopback superuser with its password", u.Redacted())
		}
	}
	if outer.Port() == inner.Port() {
		t.Errorf("two suites share port %s", outer.Port())
	}
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Errorf("the Postgres data is left behind in TMPDIR: %v", left)
	}
}
