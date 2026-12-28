package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gateway"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/testcapacity"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The merge queue's releases (README, Merge queue), from the environment of the server (RELEASE_), and of
// each host that makes releases or only says how its runs' checkouts stand (HOST_RELEASE_). Without them
// nothing is set up. Some of them, or a wrong one, sets nothing up either: the server says which on
// /queue, the host in its log, and both go on with all else.

// releaseAuthority is the part of a release's target that names this protocol. The server and each host
// have it built in, so neither can take the other for a different version of it.
const releaseAuthority = "release-1"

// releaseSigningKey reads RELEASE_SIGNING_KEY, the server's one secret for releases.
func releaseSigningKey(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(key) != 32 {
		return nil, errors.New("RELEASE_SIGNING_KEY must be 32 random bytes in base64 (openssl rand -base64 32)")
	}
	return key, nil
}

// releaseKey is host's own signing key, derived from the server's: role is "host" for one that makes
// releases, and "member" for one that says how its runs' checkouts stand.
func releaseKey(secret []byte, role, host string) (ed25519.PrivateKey, error) {
	seed, err := hkdf.Key(sha256.New, secret, nil, "intelligence release "+role+" "+host, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func releasePublic(secret []byte, role, host string) (string, error) {
	key, err := releaseKey(secret, role, host)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key[ed25519.PrivateKeySize-ed25519.PublicKeySize:]), nil
}

var releaseRepoRe = regexp.MustCompile(`^github\.com/[a-z0-9][a-z0-9-]{0,38}/[a-z0-9_][a-z0-9_.-]{0,99}$`)

// serverRelease is RELEASE_*, less what only the database knows.
type serverRelease struct {
	settings *workflow.ReleaseSettings // nil: not all there
	proxies  *gateway.Forwarders
	missing  []string // names of the settings that are not there, or not right; none when none is set
	secret   []byte
}

func serverReleaseConfig(getenv func(string) string, version string) serverRelease {
	var c serverRelease
	set := false
	get := func(name string) string {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			c.missing = append(c.missing, name)
		}
		set = set || v != ""
		return v
	}
	wrong := func(name string) { c.missing = append(c.missing, name+" (not valid)") }
	number := func(name, v string) int64 {
		n, err := strconv.ParseInt(v, 10, 64)
		if v != "" && (err != nil || n <= 0) {
			wrong(name)
		}
		return n
	}
	repo, repoID, branch, account := get("RELEASE_REPO"), get("RELEASE_REPO_ID"), get("RELEASE_BRANCH"), get("RELEASE_ACCOUNT")
	app, names, signing, rawRules := get("RELEASE_APP_ID"), get("RELEASE_HOSTS"), get("RELEASE_SIGNING_KEY"), get("RELEASE_RULES")
	proxies := strings.TrimSpace(getenv("RELEASE_TRUSTED_PROXIES"))
	if !set && proxies == "" {
		return serverRelease{}
	}
	if repo != "" && !releaseRepoRe.MatchString(repo) {
		wrong("RELEASE_REPO")
	}
	number("RELEASE_APP_ID", app)
	target := runner.TrainTarget{Account: number("RELEASE_ACCOUNT", account), GitHubRepoID: number("RELEASE_REPO_ID", repoID), Repo: repo, Branch: branch,
		Version: version, Authority: releaseAuthority}
	s := workflow.ReleaseSettings{Account: target.Account, Repo: repo, Branch: branch, AppID: app, Members: map[string]*fleet.TrainSigner{}}
	var err error
	if rawRules != "" {
		if s.Rules, err = runner.ParseReleaseRules([]byte(rawRules)); err != nil {
			wrong("RELEASE_RULES")
		} else if branch != "" && s.Rules.Branch != branch {
			c.missing = append(c.missing, "RELEASE_BRANCH (not the branch of RELEASE_RULES)")
		}
	}
	target.Lane, target.PolicyDigest = s.Rules.Lane, runner.TrainDigest(s.Rules)
	if signing != "" {
		if c.secret, err = releaseSigningKey(signing); err != nil {
			wrong("RELEASE_SIGNING_KEY")
		}
	}
	hosts := parseHostOrder(names)
	if names != "" && (len(hosts) == 0 || slices.ContainsFunc(hosts, func(h string) bool { return !hostclient.ValidName(h) })) {
		wrong("RELEASE_HOSTS")
	}
	if c.proxies, err = gateway.ParseForwarders(proxies); err != nil {
		wrong("RELEASE_TRUSTED_PROXIES")
	}
	if len(c.missing) > 0 {
		return c
	}
	for _, name := range hosts {
		signer, err := releaseSigner(c.secret, "host", name, target)
		if err != nil {
			wrong("RELEASE_SIGNING_KEY")
			return c
		}
		s.Hosts = append(s.Hosts, workflow.ReleaseHost{Name: name, Signer: signer})
	}
	c.settings = &s
	return c
}

func releaseSigner(secret []byte, role, host string, target runner.TrainTarget) (*fleet.TrainSigner, error) {
	key, err := releaseKey(secret, role, host)
	if err != nil {
		return nil, err
	}
	target.Host = host
	return &fleet.TrainSigner{Target: target, Key: key, Member: role == "member"}, nil
}

// addMembers gives each of the account's hosts its member signer. A host joined after this start has none
// until the next one: its runs land the ordinary way meanwhile.
func (c *serverRelease) addMembers(ctx context.Context, db *pgxpool.Pool) error {
	if c.settings == nil {
		return nil
	}
	rows, err := db.Query(ctx, "SELECT DISTINCT host FROM host_keys WHERE account_id = $1", c.settings.Account)
	if err != nil {
		return err
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, host := range hosts {
		if c.settings.Members[host], err = releaseSigner(c.secret, "member", host, c.settings.Hosts[0].Signer.Target); err != nil {
			return err
		}
	}
	return nil
}

func (c *serverRelease) config(brokerSocket string) web.ReleaseConfig {
	out := web.ReleaseConfig{Settings: c.settings, Missing: c.missing, Proxies: c.proxies}
	if brokerSocket != "" {
		out.Broker = secretbroker.NewClient(brokerSocket)
	}
	return out
}

// runReleaseKeys is `intelligence release-keys [host...]`: the public half of each key derived from
// RELEASE_SIGNING_KEY, as the broker's and the hosts' settings take it. It never prints the secret one.
func runReleaseKeys(args []string, getenv func(string) string, out io.Writer) error {
	secret, err := releaseSigningKey(getenv("RELEASE_SIGNING_KEY"))
	if err != nil {
		return err
	}
	hosts := parseHostOrder(getenv("RELEASE_HOSTS"))
	if len(hosts) == 0 {
		return errors.New("RELEASE_HOSTS is not set: the release hosts' names, by comma")
	}
	members := parseHostOrder(strings.Join(append(slices.Clone(hosts), args...), ","))
	for _, h := range members {
		if !hostclient.ValidName(h) {
			return fmt.Errorf("%q is not a host's name", h)
		}
	}
	var text bytes.Buffer
	var broker []string
	for _, h := range hosts {
		key, err := releasePublic(secret, "host", h)
		if err != nil {
			return err
		}
		broker = append(broker, h+"="+key)
		fmt.Fprintf(&text, "# on %s, which makes releases\nHOST_RELEASE_SERVER_KEY=%s\n", h, key)
	}
	for _, h := range members {
		key, err := releasePublic(secret, "member", h)
		if err != nil {
			return err
		}
		fmt.Fprintf(&text, "# on %s, for its own runs\nHOST_RELEASE_MEMBER_KEY=%s\n", h, key)
	}
	fmt.Fprintf(&text, "# on the secret broker\nBROKER_RELEASE_HOST_KEYS=%s\n", strings.Join(broker, ","))
	_, err = out.Write(text.Bytes())
	return err
}

type hostRelease struct {
	Target               runner.TrainTarget // Host and Version filled in as the host starts
	Rules                runner.ReleaseRules
	ServerKey, MemberKey ed25519.PublicKey // nil: this host makes no releases, or answers for no runs
	Dir                  string
	UID                  *int              // HOST_RELEASE_UID: the Unix user that this host's runs have
	Health, Post         map[string]string // URLs and commands by the names that the rules give them
}

// hostReleaseConfig reads them: nil when none is set. HOST_RELEASE_REPO, _REPO_ID, _ACCOUNT and _RULES are
// needed with either key; HOST_RELEASE_DIR and HOST_RELEASE_UID only to make releases.
func hostReleaseConfig(getenv func(string) string, server string) (*hostRelease, error) {
	names := []string{"HOST_RELEASE_SERVER_KEY", "HOST_RELEASE_MEMBER_KEY", "HOST_RELEASE_DIR", "HOST_RELEASE_RULES", "HOST_RELEASE_REPO", "HOST_RELEASE_REPO_ID",
		"HOST_RELEASE_ACCOUNT", "HOST_RELEASE_UID", "HOST_RELEASE_HEALTH", "HOST_RELEASE_POST"}
	v := map[string]string{}
	for _, name := range names {
		if s := strings.TrimSpace(getenv(name)); s != "" {
			v[name] = s
		}
	}
	if len(v) == 0 {
		return nil, nil
	}
	needed := []string{"HOST_RELEASE_RULES", "HOST_RELEASE_REPO", "HOST_RELEASE_REPO_ID", "HOST_RELEASE_ACCOUNT"}
	if v["HOST_RELEASE_SERVER_KEY"] != "" {
		needed = append(needed, "HOST_RELEASE_DIR", "HOST_RELEASE_UID")
	} else if v["HOST_RELEASE_MEMBER_KEY"] == "" {
		return nil, errors.New("HOST_RELEASE_SERVER_KEY or HOST_RELEASE_MEMBER_KEY is needed")
	}
	for _, name := range needed {
		if v[name] == "" {
			return nil, fmt.Errorf("%s is not set", name)
		}
	}
	// The names of this repository's own checks; the settings can say more, or other ones.
	c := &hostRelease{Dir: v["HOST_RELEASE_DIR"], Health: map[string]string{"intelligence:healthz": strings.TrimRight(server, "/") + "/healthz"},
		Post: map[string]string{"intelligence:version": `curl -fsS --max-time 20 "$INTELLIGENCE_DEPLOY_URL" | grep -F "\"version\":\"$INTELLIGENCE_DEPLOY_SHA\""`}}
	var err error
	if c.Rules, err = runner.ParseReleaseRules([]byte(v["HOST_RELEASE_RULES"])); err != nil {
		return nil, fmt.Errorf("HOST_RELEASE_RULES: %w", err)
	}
	c.Target = runner.TrainTarget{Repo: v["HOST_RELEASE_REPO"], Branch: c.Rules.Branch, Lane: c.Rules.Lane, Authority: releaseAuthority, PolicyDigest: runner.TrainDigest(c.Rules)}
	for name, to := range map[string]*int64{"HOST_RELEASE_REPO_ID": &c.Target.GitHubRepoID, "HOST_RELEASE_ACCOUNT": &c.Target.Account} {
		if *to, err = strconv.ParseInt(v[name], 10, 64); err != nil || *to <= 0 {
			return nil, fmt.Errorf("%s must be a positive number", name)
		}
	}
	for name, to := range map[string]*ed25519.PublicKey{"HOST_RELEASE_SERVER_KEY": &c.ServerKey, "HOST_RELEASE_MEMBER_KEY": &c.MemberKey} {
		if v[name] == "" {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(v[name])
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("%s must be a public key that intelligence release-keys printed", name)
		}
		*to = key
	}
	if bytes.Equal(c.ServerKey, c.MemberKey) {
		return nil, errors.New("HOST_RELEASE_SERVER_KEY and HOST_RELEASE_MEMBER_KEY are the same key: each has its own")
	}
	for name, to := range map[string]map[string]string{"HOST_RELEASE_HEALTH": c.Health, "HOST_RELEASE_POST": c.Post} {
		if v[name] != "" && json.Unmarshal([]byte(v[name]), &to) != nil {
			return nil, fmt.Errorf("%s must be a JSON object of names and texts", name)
		}
	}
	if c.ServerKey == nil {
		return c, nil
	}
	if !filepath.IsAbs(c.Dir) {
		return nil, errors.New("HOST_RELEASE_DIR must be an absolute path")
	}
	uid, err := strconv.Atoi(v["HOST_RELEASE_UID"])
	if err != nil || uid < 0 {
		return nil, errors.New("HOST_RELEASE_UID must be the number of the Unix user that this host's runs have")
	}
	c.UID = &uid
	return c, nil
}

// endpoint is what the host's stream gives release commands to. members finds the checkouts of its runs.
func (c *hostRelease) endpoint(ctx context.Context, name, version, server string, key func(context.Context) (string, error), members hostclient.ReleaseMemberOptions,
	getenv func(string) string) (*hostclient.TrainEndpoint, error) {
	target := c.Target
	target.Host, target.Version = name, version
	if !target.Valid() {
		return nil, errors.New("HOST_RELEASE_REPO, the rules' branch and lane and the host's name do not make a release target")
	}
	service := &hostclient.TrainService{ServerKey: c.ServerKey, Server: server, Key: key}
	out := &hostclient.TrainEndpoint{Target: target, ServerKey: c.ServerKey, MemberKey: c.MemberKey, Executor: service}
	if c.MemberKey != nil {
		members.Repo = target.Repo
		service.Member = hostclient.ReleaseMember(members)
	}
	if c.ServerKey == nil {
		out.ServerKey, out.MemberKey, out.Member = c.MemberKey, nil, true
		return out, nil
	}
	if !strings.HasPrefix(server, "https://") {
		return nil, errors.New("HOST_SERVER must be https to make releases")
	}
	if err := mkdirPrivate(c.Dir); err != nil {
		return nil, fmt.Errorf("HOST_RELEASE_DIR: %w", err)
	}
	env := releaseCheckEnv(getenv)
	git := &runner.GitHubTrain{Target: target, Dir: c.Dir, Rules: c.Rules,
		Isolation: runner.PlainTrainChecks{ExpectedUID: c.UID, Env: env, Lock: releaseTestLine(getenv)}}
	service.Git = git
	service.Check = hostclient.ReleaseChecks(hostclient.ReleaseCheckOptions{Repo: target.Repo, Lifetime: ctx, Health: c.Health, Commands: c.Post, Env: env,
		Checkout: func(ctx context.Context, head string) (string, func(), error) {
			if os.Getuid() != *c.UID {
				return "", nil, errors.New("release checks require the same Unix user that runs use on this host")
			}
			return git.WatchCheckout(ctx, head)
		}})
	return out, nil
}

// releaseCheckEnv is all of the host's environment that a release's checks get: where the tools and their
// caches are, and the test suite's own settings. A relative folder in PATH is left out.
func releaseCheckEnv(getenv func(string) string) []string {
	var dirs []string
	for _, dir := range filepath.SplitList(getenv("PATH")) {
		if filepath.IsAbs(dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		dirs = []string{"/usr/local/bin", "/usr/bin", "/bin"}
	}
	env := []string{"PATH=" + strings.Join(dirs, string(filepath.ListSeparator))}
	for _, name := range []string{"HOME", "USER", "LANG", "TZ", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME", "DBUS_SESSION_BUS_ADDRESS", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG",
		"GOPATH", "GOCACHE", "GOMODCACHE", "GOTOOLCHAIN", "GOLANGCI_LINT_CACHE", "GOMAXPROCS",
		"INTELLIGENCE_TEST_CAPACITY_DIR", "INTELLIGENCE_TEST_LEGACY_LOCK", "INTELLIGENCE_TEST_PG_EPHEMERAL", "INTELLIGENCE_TEST_PG_MEMORY", "INTELLIGENCE_TEST_PG_MEMORY_SWAP",
		"INTELLIGENCE_NETFW_NFT"} {
		if v := getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// releaseTestLine takes the host's full-suite test line, as scripts/with-test-capacity does. The check
// inherits the lease's files, so the line stays taken while it lives, even if this process does not.
func releaseTestLine(getenv func(string) string) func(ctx context.Context, dir, command string) (func(), []*os.File, error) {
	return func(ctx context.Context, dir, command string) (func(), []*os.File, error) {
		slots, err := testcapacity.Slots(getenv)
		if err != nil {
			return nil, nil, err
		}
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			dir = real
		}
		if r := []rune(command); len(r) > 80 {
			command = string(r[:77]) + "..."
		}
		hostname, _ := os.Hostname()
		lease, err := testcapacity.Acquire(ctx, testcapacity.Request{Dir: testcapacity.Dir(getenv), Slots: slots, Legacy: testcapacity.LegacyLock(getenv, hostname),
			WorkDir: dir, Command: command})
		if err != nil {
			return nil, nil, err
		}
		return lease.Close, lease.Files, nil
	}
}
