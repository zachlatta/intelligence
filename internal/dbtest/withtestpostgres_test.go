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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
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

// fakeDockerEnv is the environment that runs scripts/with-test-postgres on a fakeDocker, whose
// containers' addresses are in subnet and published port is port, and its state directory.
func fakeDockerEnv(t *testing.T, subnet, port string) (env []string, state string) {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755); err != nil { //nolint:gosec // a command must be executable
		t.Fatal(err)
	}
	// Each test has its own runtime directory, so the warm path needs no real lock.
	// macOS has no flock command.
	if err := os.WriteFile(filepath.Join(bin, "flock"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // a command must be executable
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(state, "containers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "containers", "none"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return append(os.Environ(), "PATH="+bin+string(filepath.ListSeparator)+os.Getenv("PATH"),
		"FAKE_DOCKER="+state, "FAKE_SUBNET="+subnet, "FAKE_PORT="+port, "XDG_RUNTIME_DIR="+t.TempDir(),
		"INTELLIGENCE_TEST_PG_NETWORK=fake", "INTELLIGENCE_TEST_PG_SUBNET="+subnet, "INTELLIGENCE_TEST_PG_PORT="+port,
		"INTELLIGENCE_TEST_CAPACITY_HELD=1", "INTELLIGENCE_TEST_PG_LOCAL=", "INTELLIGENCE_TEST_PG_VIA_PORT=",
		"INTELLIGENCE_TEST_PG_NAME=fake-warm", "INTELLIGENCE_TEST_PG_EPHEMERAL=", "INTELLIGENCE_TEST_PG_RESET=",
		"INTELLIGENCE_TEST_PG_MEMORY=", "INTELLIGENCE_TEST_PG_MEMORY_SWAP=", "INTELLIGENCE_TEST_PG_TMPFS_SIZE=", "INTELLIGENCE_TEST_SUITE=",
		"INTELLIGENCE_TEST_PG_CLEANUP="), state // set by a package limit; it stops containers after the script ends
}

// newFakeDocker is a fakeDockerEnv whose subnet is a loopback /24 of the test's own. Something
// listens on the addresses the tests reach, since the script looks whether Postgres answers there.
func newFakeDocker(t *testing.T) (env []string, state, subnet string) {
	t.Helper()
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
	env, state = fakeDockerEnv(t, subnet, port)
	return env, state, subnet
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

// docker rm leaves a container's unnamed volume behind without -v. The script removes a container in
// two places, both reached here: the old warm one, and what a start at the fixed address left when it
// failed.
func TestWithTestPostgresRemovesVolumesWithContainers(t *testing.T) {
	t.Parallel()
	env, state := fakeDockerEnv(t, "127.0.0", "15999")
	if err := os.WriteFile(filepath.Join(state, "no-networks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	testDatabaseHosts(t, append(env, "INTELLIGENCE_TEST_PG_RESET=1", "INTELLIGENCE_TEST_PG_VIA_PORT=1"), "true")
	log, err := os.ReadFile(filepath.Join(state, "log"))
	if err != nil {
		t.Fatal(err)
	}
	var removals []string
	for line := range strings.Lines(string(log)) {
		if strings.HasPrefix(line, "rm ") {
			removals = append(removals, strings.TrimSpace(line))
		}
	}
	if want := []string{"rm -f -v fake-warm", "rm -f -v fake-warm"}; !slices.Equal(removals, want) {
		t.Errorf("containers are removed with %q, want %q", removals, want)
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

// A one-shot container is capped at 6 GB of memory and 10 GB of memory plus swap by default, which
// INTELLIGENCE_TEST_PG_MEMORY and INTELLIGENCE_TEST_PG_MEMORY_SWAP change: at its fixed address, on
// Docker's default network, and started by the separate owner a package limit needs. The shared warm
// container has no cap on either network.
func TestWithTestPostgresCapsOneShotContainerMemory(t *testing.T) {
	t.Parallel()
	const oneShot = "INTELLIGENCE_TEST_PG_EPHEMERAL=1"
	set := []string{"INTELLIGENCE_TEST_PG_MEMORY=3g", "INTELLIGENCE_TEST_PG_MEMORY_SWAP=5g"}
	byDefault, changed := []string{"--memory=6g", "--memory-swap=10g"}, []string{"--memory=3g", "--memory-swap=5g"}
	cases := []struct {
		name      string
		env       []string
		noNetwork bool // the fixed address fails, so a second docker run follows
		owned     bool
		want      []string
	}{
		{name: "one-shot default", env: []string{oneShot}, want: byDefault},
		{name: "one-shot overridden", env: append([]string{oneShot}, set...), want: changed},
		{name: "one-shot without its network", env: []string{oneShot}, noNetwork: true, want: byDefault},
		{name: "one-shot under a package limit", env: []string{oneShot}, owned: true, want: byDefault},
		{name: "one-shot under a package limit without its network", env: []string{oneShot}, noNetwork: true, owned: true, want: byDefault},
		{name: "warm", env: set},
		{name: "warm without its network", env: set, noNetwork: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.owned && runtime.GOOS != "linux" {
				t.Skip("only Linux has package limits")
			}
			// nothing need listen: with the published port, the script reaches for no container address
			env, state := fakeDockerEnv(t, "127.0.0", "15999")
			env = append(append(env, "INTELLIGENCE_TEST_PG_VIA_PORT=1"), c.env...)
			runs := 1
			if c.noNetwork {
				runs = 2
				if err := os.WriteFile(filepath.Join(state, "no-networks"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cleanup := t.TempDir()
			if c.owned {
				env = append(env, "INTELLIGENCE_TEST_PG_CLEANUP="+cleanup)
			}
			testDatabaseHosts(t, env, "true")
			if c.owned {
				if _, err := os.Stat(filepath.Join(cleanup, "cgroup.procs")); err != nil {
					t.Errorf("no separate owner started the container: %v", err)
				}
				waitForNoContainers(t, state)
			}
			log, err := os.ReadFile(filepath.Join(state, "log"))
			if err != nil {
				t.Fatal(err)
			}
			for line := range strings.Lines(string(log)) {
				args := strings.Fields(line)
				if args[0] != "run" {
					continue
				}
				runs--
				var caps []string
				for _, a := range args {
					if strings.HasPrefix(a, "--memory") {
						caps = append(caps, a)
					}
				}
				if !slices.Equal(caps, c.want) {
					t.Errorf("docker run has memory caps %q, want %q: %s", caps, c.want, line)
				}
			}
			if runs != 0 {
				t.Errorf("%d docker runs too few:\n%s", runs, log)
			}
		})
	}
}

// waitForNoContainers waits for the separate owner, which outlives the script, to stop its container.
func waitForNoContainers(t *testing.T, state string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		left, err := os.ReadDir(filepath.Join(state, "containers"))
		if err != nil {
			t.Fatal(err)
		}
		if len(left) == 1 { // the "none" placeholder
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("one-shot containers left behind: %v", left)
		}
	}
}

// Full suites in one-shot containers failed by the hundred on many CPUs, once their databases filled the 4 GB
// that one package's tests fit in. A suite's gets the warm container's size, memory to match and CPU first.
func TestWithTestPostgresGivesASuiteMoreRoom(t *testing.T) {
	t.Parallel()
	env, state, _ := newFakeDocker(t)
	env = append(env, "INTELLIGENCE_TEST_PG_EPHEMERAL=1")
	for _, c := range []struct {
		name string
		env  []string
		want []string
	}{
		{"a package", nil, []string{"size=4g", "--memory=6g --memory-swap=10g"}},
		{"a suite", []string{"INTELLIGENCE_TEST_SUITE=1", "INTELLIGENCE_TEST_PG_TMPFS_SIZE=12g"}, []string{"size=12g", "--cpu-shares=8192", "--memory=18g --memory-swap=24g"}},
		{"a suite with its own limits", []string{"INTELLIGENCE_TEST_SUITE=1", "INTELLIGENCE_TEST_PG_TMPFS_SIZE=900m", "INTELLIGENCE_TEST_PG_MEMORY=3g"}, []string{"size=900m", "--memory=3g --memory-swap=10g"}},
	} {
		if err := os.Remove(filepath.Join(state, "log")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		testDatabaseHosts(t, append(slices.Clone(env), c.env...), "true")
		log, err := os.ReadFile(filepath.Join(state, "log"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range c.want {
			if !strings.Contains(string(log), want) {
				t.Errorf("%s: docker was not given %s:\n%s", c.name, want, log)
			}
		}
		if c.name == "a package" && strings.Contains(string(log), "cpu-shares") {
			t.Errorf("a package's database goes before the rest:\n%s", log)
		}
	}
}
