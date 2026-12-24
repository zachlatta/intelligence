package dbtest

import (
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// fakeDocker is a stand-in for the docker command, its state in $FAKE_DOCKER: containers/<name>
// holds a running container's address. Like Docker's, a fixed address is refused while another
// container has it (and the failed container's name stays taken), and a container without one gets
// a new address each time.
const fakeDocker = `#!/bin/sh
set -eu
cd "$FAKE_DOCKER"
echo "$*" >> log
cmd=$1; shift
case $cmd in
network)
    case $1 in
    inspect) test -e "network-$2" ;;
    create) test ! -e no-networks; for net in "$@"; do :; done; : > "network-$net" ;;
    esac ;;
run)
    name= net= ip=
    while [ $# -gt 0 ]; do
        case $1 in
        --name) name=$2; shift ;;
        --network) net=$2; shift ;;
        --ip) ip=$2; shift ;;
        esac
        shift
    done
    test ! -e "containers/$name"
    if [ -n "$net" ]; then
        test -e "network-$net" || exit 125
        if grep -qx "$ip" containers/*; then : > "containers/$name"; exit 125; fi
    else
        echo x >> picked
        ip=$FAKE_SUBNET.$((240 + $(grep -c x picked)))
    fi
    echo "$ip" > "containers/$name" ;;
inspect)
    for name in "$@"; do :; done
    test -e "containers/$name" || exit 1
    case "$*" in *State.Running*) echo true ;; *) cat "containers/$name" ;; esac ;;
port) echo "127.0.0.1:$FAKE_PORT" ;;
stop|rm)
    for name in "$@"; do :; done
    rm -f "containers/$name" ;;
esac
`

// newFakeDocker is the environment that runs scripts/with-test-postgres on a fakeDocker, whose
// containers' addresses are in a loopback /24 of the test's own, and its state directory. Something
// listens on the ones the tests reach, since the script looks whether Postgres answers there.
func newFakeDocker(t *testing.T) (env []string, state, subnet string) {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755); err != nil { //nolint:gosec // a command must be executable
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(state, "containers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "containers", "none"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	listen := func(addr string) (net.Listener, error) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			t.Cleanup(func() { _ = ln.Close() })
		}
		return ln, err
	}
	published, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(published.Addr().String())
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	for try := 0; subnet == ""; try++ {
		candidate := fmt.Sprintf("127.%d.%d", 1+rand.IntN(250), rand.IntN(250))
		if _, err := listen(candidate + ".10:5432"); err == nil {
			subnet = candidate
		} else if try == 20 {
			t.Skipf("no loopback addresses but 127.0.0.1 here: %v", err)
		}
	}
	for _, host := range []int{n%200 + 20, 241} {
		if _, err := listen(fmt.Sprintf("%s.%d:5432", subnet, host)); err != nil {
			t.Fatal(err)
		}
	}
	return append(os.Environ(), "PATH="+bin+string(filepath.ListSeparator)+os.Getenv("PATH"),
		"FAKE_DOCKER="+state, "FAKE_SUBNET="+subnet, "FAKE_PORT="+port, "XDG_RUNTIME_DIR="+t.TempDir(),
		"INTELLIGENCE_TEST_PG_NETWORK=fake", "INTELLIGENCE_TEST_PG_SUBNET="+subnet, "INTELLIGENCE_TEST_PG_PORT="+port,
		"INTELLIGENCE_TEST_CAPACITY_HELD=1", "INTELLIGENCE_TEST_PG_LOCAL=", "INTELLIGENCE_TEST_PG_VIA_PORT=",
		"INTELLIGENCE_TEST_PG_NAME=fake-warm", "INTELLIGENCE_TEST_PG_EPHEMERAL=", "INTELLIGENCE_TEST_PG_RESET=",
		"INTELLIGENCE_TEST_PG_CLEANUP="), state, subnet // set by a package limit; it stops containers after the script ends
}

// testDatabaseHosts runs script under scripts/with-test-postgres and returns the host:port of each
// TEST_DATABASE_URL it printed on a line of its own.
func testDatabaseHosts(t *testing.T, env []string, script string) []string {
	t.Helper()
	cmd := exec.Command("scripts/with-test-postgres", "sh", "-c", script)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("with-test-postgres: %v\n%s", err, out)
	}
	var hosts []string
	for _, m := range regexp.MustCompile(`(?m)^postgres://postgres:test@([^/]+)/postgres\?sslmode=disable$`).FindAllSubmatch(out, -1) {
		hosts = append(hosts, string(m[1]))
	}
	return hosts
}

const printURL = `echo "$TEST_DATABASE_URL"`

// Go's test cache keys a database package's result on TEST_DATABASE_URL, so each one-shot container
// has the address of the one before. Two at once each have their own, and share no database.
func TestWithTestPostgresOneShotContainersKeepTheirAddress(t *testing.T) {
	t.Parallel()
	env, state, subnet := newFakeDocker(t)
	env = append(env, "INTELLIGENCE_TEST_PG_EPHEMERAL=1")
	fixed := []string{subnet + ".10:5432"}
	for range 2 {
		if got := testDatabaseHosts(t, env, printURL); !slices.Equal(got, fixed) {
			t.Errorf("a one-shot container alone is at %v, want %v", got, fixed)
		}
	}
	both := testDatabaseHosts(t, env, printURL+` && scripts/with-test-postgres sh -c '`+printURL+`'`)
	if want := []string{fixed[0], subnet + ".241:5432"}; !slices.Equal(both, want) {
		t.Errorf("two one-shot containers at once are at %v, want %v", both, want)
	}
	if got := testDatabaseHosts(t, env, printURL); !slices.Equal(got, fixed) {
		t.Errorf("after two at once, a one-shot container is at %v, want %v", got, fixed)
	}
	left, err := os.ReadDir(filepath.Join(state, "containers"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 { // the "none" placeholder
		t.Errorf("one-shot containers left behind: %v", left)
	}
}

// Recreating the warm container keeps its address too.
func TestWithTestPostgresWarmContainerKeepsItsAddress(t *testing.T) {
	t.Parallel()
	env, state, subnet := newFakeDocker(t)
	first := testDatabaseHosts(t, env, printURL)
	if len(first) != 1 || !strings.HasPrefix(first[0], subnet+".") || first[0] == subnet+".241:5432" {
		t.Fatalf("the warm container is at %v, want a fixed address in %s.0/24", first, subnet)
	}
	if got := testDatabaseHosts(t, append(env, "INTELLIGENCE_TEST_PG_RESET=1"), printURL); !slices.Equal(got, first) {
		t.Errorf("the recreated warm container is at %v, was at %v", got, first)
	}
	log, err := os.ReadFile(filepath.Join(state, "log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "\nrun ") != 2 {
		t.Errorf("the warm container was not recreated:\n%s", log)
	}
}

// Where the containers' network cannot be made, they still start, on Docker's default one; and
// INTELLIGENCE_TEST_PG_VIA_PORT=1 still uses the published loopback port.
func TestWithTestPostgresWithoutItsOwnNetwork(t *testing.T) {
	t.Parallel()
	env, state, subnet := newFakeDocker(t)
	if err := os.WriteFile(filepath.Join(state, "no-networks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env = append(env, "INTELLIGENCE_TEST_PG_EPHEMERAL=1")
	if got, want := testDatabaseHosts(t, env, printURL), []string{subnet + ".241:5432"}; !slices.Equal(got, want) {
		t.Errorf("without a network of its own, the container is at %v, want %v", got, want)
	}
	got := testDatabaseHosts(t, append(env, "INTELLIGENCE_TEST_PG_VIA_PORT=1"), printURL)
	if len(got) != 1 || !strings.HasPrefix(got[0], "127.0.0.1:") {
		t.Errorf("with INTELLIGENCE_TEST_PG_VIA_PORT=1 the container is at %v, want its published port", got)
	}
}
