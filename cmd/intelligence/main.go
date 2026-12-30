// Command intelligence is the Intelligence server and its host client.
//
//	intelligence [server]   serve the web app (the container's default)
//	intelligence host       run on a host: stream its Paseo daemon and its plans' usage to the server, run the server's commands, and stay on its version
//	intelligence probe      run as root on a Linux host: the eBPF probe that charges each agent's CPU and OOM kills
//	intelligence workflow   move a workflow run, from its agents on a host (intelligence workflow -h)
//	intelligence sql        read any Intelligence state with read-only SQL, with this host's key (intelligence sql -h)
//	intelligence schema     list the tables and views to query; intelligence describe <name>: one's columns
//	intelligence readme     print the SQL guide: where things live and example queries
//	intelligence broker     enroll a subscription login for devboxes to lease, or wipe a devbox's leased credentials
//	intelligence runtime-image build, check and publish the V2 run container image (deploy/runtime)
//	intelligence clean-transcripts find, and with --apply hide, the secrets in transcript entries stored before new ones were hidden
//	intelligence vapid-keys generate a VAPID key pair and print VAPID_PUBLIC_KEY, VAPID_PRIVATE_KEY and VAPID_SUBJECT
//	intelligence release-keys print the public keys that the merge queue's release settings take, derived from RELEASE_SIGNING_KEY
//	intelligence version    print this binary's version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agylease"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/capacity"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/clientgw"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/email"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gateway"
	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/lead"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/probe"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/sandbox"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/sshaccess"
	"github.com/zachlatta/intelligence/internal/streams"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/testcapacity"
	"github.com/zachlatta/intelligence/internal/timing"
	"github.com/zachlatta/intelligence/internal/usage"
	"github.com/zachlatta/intelligence/internal/voicememo"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/whatsnew"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// buildCommit is the commit this binary was built from, stamped with -ldflags "-X main.buildCommit=<sha>".
var buildCommit string

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A test inherits exactly the agent's Git restrictions.
	if len(os.Args) >= 4 && os.Args[1] == "runner" && os.Args[2] == "review-go" && os.Args[3] == "test" {
		os.Exit(runner.ReviewGo(ctx, os.Args[3:]))
	}
	if !startsAgent(os.Args) {
		hostclient.AllowPush()
	}
	cmd := command(os.Args)
	var err error
	switch cmd {
	case "server":
		err = serve(ctx)
	case "host":
		err = runHost(ctx)
	case "probe":
		if len(os.Args) > 2 && os.Args[2] == "version" {
			// a binary that can run the probe says so: the probe updates only to such a binary
			fmt.Println(version(os.Getenv))
			return
		}
		err = runProbe(ctx)
	case "gateway":
		err = gateway.Run(ctx, os.Args[2:], os.Getenv, os.Stderr, version(os.Getenv))
	case "secret-broker":
		err = secretbroker.Run(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stderr, version(os.Getenv))
	case "git-credential":
		// git's credential helper inside a V2 run's container: read tokens from agent.sock
		os.Exit(gitcredential.Run(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, time.Now))
	case "ssh":
		// one SSH session to a granted target, through the gateway, inside a V2 run's container
		os.Exit(sshaccess.CLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr))
	case "runner":
		// a V2 run container's command: prepare the checkout, run its Paseo daemon, checkpoint
		os.Exit(runner.Main(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	case "workflow":
		os.Exit(cli.CLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
	case "sql", "schema", "describe":
		os.Exit(cli.SQLCLI(ctx, cmd, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
	case "readme":
		server, _, _ := cli.HostConfig(os.Getenv) // only for links: the guide reads without a key
		fmt.Print(web.CLIReadme(server))
	case "bot", "bots":
		// bots: read with this host's key, changed with an agent approval token, and a turn's moves
		os.Exit(cli.BotCLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
	case "bot-guard":
		// asked before each shell command of a bot's own turn, and the review of the rule over past ones
		os.Exit(cli.BotGuardCLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
	case "schedule", "schedules":
		os.Exit(cli.ScheduleCLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
	case "hosts":
		os.Exit(cli.HostsCLI(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr, http.DefaultClient))
	case "devbox-image":
		// uploads take minutes: no client timeout, the context bounds them
		os.Exit(cli.DevboxImageCLI(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr, http.DefaultClient))
	case "runtime-image":
		os.Exit(cli.RuntimeImageCLI(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr, http.DefaultClient))
	case "sandbox":
		os.Exit(sandbox.CLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, clientgw.AgentRoute(clientgw.Probe, time.Now), agylease.Run))
	case "client":
		// an interactive Claude Code or Codex through the gateway with a client gateway token
		os.Exit(clientgw.CLI(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr, clientgw.Probe))
	case "agent-token", "agent-tokens":
		// an agent's temporary approval token: ask Zach for one, claim it, act on runs with it
		os.Exit(cli.AgentTokenCLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient, time.Sleep))
	case "secret":
		os.Exit(cli.SecretCLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient, cli.StdoutIsTerminal))
	case "broker":
		// nil client: one that never follows a redirect, so a credential goes only to the server named
		os.Exit(subbroker.CLI(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, nil, nil))
	case "paseo":
		// the local Paseo daemon's workspace registries, and the Paseo version new images take
		os.Exit(runPaseo(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr, http.DefaultClient))
	case "commit-check":
		os.Exit(runCommitCheck(ctx, os.Args[2:], os.Getenv, os.Hostname, os.Stderr))
	case "environment":
		// checks a repository's .intelligence/environment.yaml offline, or tries it beside a V2 run
		os.Exit(runEnvironment(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	case "clean-transcripts":
		os.Exit(fleet.CleanCLI(ctx, os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	case "vapid-keys":
		err = runVAPIDKeys(os.Args[2:], os.Stdout)
	case "release-keys":
		err = runReleaseKeys(os.Args[2:], os.Getenv, os.Stdout)
	case "version":
		fmt.Println(version(os.Getenv))
	default:
		err = fmt.Errorf("unknown command %q: want server, host, probe, gateway, secret-broker, git-credential, ssh, runner, workflow, agent-token, bot, bot-guard, sql, schema, describe, readme, hosts, sandbox, client, secret, broker, paseo, commit-check, environment, clean-transcripts, vapid-keys, release-keys or version", cmd)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// startsAgent says whether args are the wrapper that Paseo starts an agent program through, or the client gateway's. It does no
// work of its own: the agent it becomes is the bot's turn's, and keeps the refusal to push.
func startsAgent(args []string) bool {
	return len(args) > 2 && args[2] == "exec" && (args[1] == "sandbox" || args[1] == "client")
}

// command is the command os.Args names: server when none. devbox is host, its name before dev
// boxes were called hosts, which a host installed before then runs from its old unit.
func command(args []string) string {
	switch {
	case len(args) < 2 || args[1] == "":
		return "server"
	case args[1] == "devbox":
		return "host"
	}
	return args[1]
}

// withDevboxNames reads a HOST_ variable, or else its DEVBOX_ name from before dev boxes were
// called hosts: a host installed then keeps its env file, and a server its settings.
func withDevboxNames(getenv func(string) string) func(string) string {
	return func(k string) string {
		if v := getenv(k); v != "" || !strings.HasPrefix(k, "HOST_") {
			return v
		}
		return getenv("DEVBOX_" + strings.TrimPrefix(k, "HOST_"))
	}
}

// serverSettings configure `intelligence server`, from the environment.
type serverSettings struct {
	DatabaseURL      string // DATABASE_URL: the app's database, as a role that owns its tables and can create roles
	ReadonlyURL      string // READONLY_DATABASE_URL: the same database as the read-only role the SQL API uses
	ReadonlyRole     string // the user in ReadonlyURL; the server creates or updates it
	ReadonlyPassword string
	// SECRET_BROKER_DATABASE_URL (optional, V2): the secret broker's own database role. The server
	// creates or updates it (db.EnsureSecretBrokerRole); `intelligence secret-broker` connects with
	// the same URL as BROKER_DATABASE_URL. Unset: no broker role.
	SecretBrokerRole     string
	SecretBrokerPassword string
	BinDir               string   // HOST_BINARIES: host binaries to serve; default /usr/local/share/intelligence/host
	OutlinerURL          string   // OUTLINER_URL: the Outliner's origin, whose proposal cards a bot's chat frames; unset: none
	AssemblyAIKey        string   // ASSEMBLYAI_API_KEY: for the chat box's dictation; unset turns it off
	DictationKeyterms    []string // DICTATION_KEYTERMS: extra comma-separated keyterms appended to defaults
	// WORKFLOW_CONTAINER_RUNTIME=on lets a workflow with runtime v2 start runs, each in its own run
	// container placed by the pool scheduler; unset or off, such a run is refused (V1 is untouched).
	WorkflowContainerRuntime bool
	// WORKFLOW_FIXED_ACTIONS (default on; "off"): whether a bot may have one CI retry or one skill edit made by a
	// run with no agent. Off, none starts and none acts that has not yet; what was sent is still followed.
	FixedActionsOff bool
	// BOT_REPLY_LENGTH_CHECK=off posts every reply of a bot at once; unset or on, one to the owner that is
	// too long is sent back to the bot once.
	BotReplyWords int
	// BOT_ASK_CHECK=off lets every question of a bot to its owner through as it is; unset or on, one needs a live
	// check of what it is about, made in the same turn.
	BotAskChecks        bool
	HostMonitoringOrder []string // HOST_MONITORING_ORDER: comma-separated hosts to list first on /resources
	// PDW_URL (an HTTPS origin), PDW_API_KEY (a feed:voice-memos key) and PDW_INTELLIGENCE_ACCOUNT
	// (the username whose workflows its voice memos start) turn voice memo triggers on; unset, they are off.
	PDWURL, PDWKey, PDWAccount string
	PDWReviewOrigin            string // PDW_REVIEW_ORIGIN: PDW's origin, whose review app a bot's chat shows; unset: off
	// PDW_NOTIFY_KEY (a PDW agent token, which reaches its notify tool) sends a phone notification
	// through PDW when a host of PDW_INTELLIGENCE_ACCOUNT's stops reporting, and when it reports
	// again; unset, the alert goes only to the notification feed, Web Push and the banner.
	// NOTIFY_TIME_ZONE is the zone its times are given in, and the home zone in bots' prompts; default America/New_York.
	PDWNotifyKey      string
	NotifyLocation    *time.Location
	VoiceMemoInterval time.Duration // VOICE_MEMO_POLL_INTERVAL, default 1s
	// GOOGLE_OAUTH_CLIENT_JSON (a Google OAuth client, raw or base64) and CONNECTIONS_KEY (32
	// random bytes, base64: seals each mailbox's token) turn email triggers on; unset, they are off.
	EmailInterval time.Duration // EMAIL_POLL_INTERVAL, default 1s
	Google        *email.Google
	EmailKey      *email.Keyring
	// EMBED_SIGNING_KEY (optional) signs the links that review cards frame; at least 32 characters. Unset:
	// a key derived from the read-only role's password. A new value ends every link handed out before.
	EmbedSigningKey string
	PublicURL       string // PUBLIC_URL: the server's origin, for Google's redirect; default each request's
	// WORKFLOW_QUEUE_CPU_PCT, WORKFLOW_QUEUE_MEM_PCT, WORKFLOW_QUEUE_MEM_PEAK_PCT and
	// WORKFLOW_QUEUE_LOAD_PER_CPU: when a host is near capacity, so a new workflow run queues; each
	// defaults to workflow.DefaultLimits (85, 80, 95 and 1.5), and 0 or "off" turns it off.
	// WORKFLOW_QUEUE_MEM_PEAKS (default 1): how many peaks of the runs going the host keeps room
	// for beside a new run's own. WORKFLOW_QUEUE_MIN_DISK_FREE (default 10GiB; 0 or "off" turns it
	// off): minimum free disk space required on a host. WORKFLOW_QUEUE_REPLACE_AFTER (default 30m;
	// 0 or "off" turns it off): how long a run waits queued on a named host before the queue re-places it, once, on
	// another eligible host with room. WORKFLOW_QUEUE_HEAVY_START_CHECKS ("on" or 1; default off):
	// whether heavy runs that come together are held to the checks of internal/workflow/burst.go.
	// WORKFLOW_QUEUE_REPOSITORY_LIMIT ("on" or 1; default off): whether new runs that agents launch
	// wait while their repository has as many open runs as it lands in a day, or are only recorded.
	// WORKFLOW_QUEUE_DYNAMIC_ADMISSION ("on" or 1; default off): whether the dynamic check
	// (internal/workflow/dynamic.go) decides if a host has room, or is only recorded.
	QueueLimits workflow.Limits
	// VAPID_PUBLIC_KEY, VAPID_PRIVATE_KEY and VAPID_SUBJECT enable Web Push notifications for the PWA;
	// unset turns Web Push off gracefully.
	VAPID *webpush.VAPID
	// INTELLIGENCE_SECRETS_KEY seals the temporary secrets Zach gives workflow runs on their asks;
	// unset, asks cannot take secrets (the page says so and storing returns 503).
	SecretBox *secretbox.Box
	// DEVBOXES_ROBOT_USER (plus Robot/S3 image settings in devbox.RobotProviderFromEnv) turns on
	// on-demand burst devbox proposals, approvals, lifecycle reconciliation and orphan sweeps;
	// unset turns burst devboxes off cleanly.
	DevboxReconciler    *devbox.Reconciler
	DevboxDetector      *devbox.Detector
	DevboxGitToken      string
	DevboxGitUserName   string
	DevboxGitUserEmail  string
	DevboxTailnetDomain string
	// DEVBOXES_PDW_ISSUER_TOKEN (with PDW_URL or DEVBOXES_PDW_URL, and INTELLIGENCE_SECRETS_KEY)
	// gives each host the broker leases to with PDW access read-only PDW (pdwtokens).
	DevboxPDW *pdwtokens.Config
	// DEVBOXES_PDW_INGEST_SECRET and DEVBOXES_PDW_INGEST_ACCOUNT (with PDW_URL or DEVBOXES_PDW_URL)
	// let each burst devbox upload its agent sessions to PDW, and nothing else (pdwtokens.ParseIngest).
	DevboxPDWIngest *devboxsecrets.PDWIngest
	// INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS (V2): a gateway token's token cap when none is asked
	// for and its workflow has no baseline yet; unset: runcreds.DefaultCapTokens.
	GatewayDefaultCapTokens int64
	// RUNTIME_IMAGE_PUBLISHERS (V2): comma-separated permanent hosts that may publish runtime images
	// (intelligence runtime-image publish); unset: none may.
	RuntimeImagePublishers []string
	// RUN_CHECKPOINTS_S3_ENDPOINT, _BUCKET, _REGION, _ACCESS_KEY_ID, _SECRET_ACCESS_KEY (V2): the
	// object storage run checkpoints are uploaded to with presigned URLs; unset: none.
	RunCheckpoints *devbox.ObjectStore
	// BROKER_SOCKET (V2): the secret broker's Unix socket, for run containers' git read tokens.
	BrokerSocket string
}

var originRe = regexp.MustCompile(`^(?:https://[a-z0-9-]+(?:\.[a-z0-9-]+)*|http://(?:localhost|127\.0\.0\.1))(?::[1-9][0-9]{0,4})?$`)

// webOrigin is raw as a browser writes an origin: in lower case, with no trailing slash or default
// port. "" when it is not https://host[:port], or http on this machine for development.
func webOrigin(raw string) string {
	o := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "/")
	if !originRe.MatchString(o) {
		return ""
	}
	u, err := url.Parse(o)
	if err != nil {
		return ""
	}
	if port, _ := strconv.Atoi(u.Port()); port > 65535 {
		return ""
	}
	if u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		return u.Scheme + "://" + u.Hostname()
	}
	return o
}

// outlinerOrigin is OUTLINER_URL: one exact origin, whose proposal cards a bot's chat frames, or ""
// for none. Never Intelligence's own: the frame has allow-same-origin.
func outlinerOrigin(raw, publicURL string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	o := webOrigin(raw)
	if o == "" {
		return "", fmt.Errorf("OUTLINER_URL %q: want only the Outliner's origin, such as https://outliner.example.com:8443", raw)
	}
	if o == webOrigin(publicURL) {
		return "", errors.New("OUTLINER_URL is PUBLIC_URL: the Outliner needs an origin of its own")
	}
	return o, nil
}

// pdwReviewOrigin is PDW_REVIEW_ORIGIN: PDW's exact https origin, or "" for off. Never Intelligence's own.
func pdwReviewOrigin(raw, publicURL string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	o := webOrigin(raw)
	if !strings.HasPrefix(o, "https://") {
		return "", fmt.Errorf("PDW_REVIEW_ORIGIN %q: want only PDW's https origin, such as https://pdw.example.com", raw)
	}
	if o == webOrigin(publicURL) {
		return "", errors.New("PDW_REVIEW_ORIGIN is PUBLIC_URL: PDW needs an origin of its own")
	}
	return o, nil
}

func serverConfig(getenv func(string) string) (serverSettings, error) {
	getenv = withDevboxNames(getenv)
	c := serverSettings{DatabaseURL: getenv("DATABASE_URL"), ReadonlyURL: getenv("READONLY_DATABASE_URL"), BinDir: getenv("HOST_BINARIES"),
		AssemblyAIKey: getenv("ASSEMBLYAI_API_KEY"), DictationKeyterms: parseHostOrder(getenv("DICTATION_KEYTERMS")),
		HostMonitoringOrder:    parseHostOrder(getenv("HOST_MONITORING_ORDER")),
		RuntimeImagePublishers: parseHostOrder(getenv("RUNTIME_IMAGE_PUBLISHERS"))}
	if c.BinDir == "" {
		c.BinDir = "/usr/local/share/intelligence/host"
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_CONTAINER_RUNTIME")); v {
	case "", "off":
	case "on":
		c.WorkflowContainerRuntime = true
	default:
		return c, fmt.Errorf("WORKFLOW_CONTAINER_RUNTIME=%q: want on or off", v)
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_FIXED_ACTIONS")); v {
	case "", "on":
	case "off":
		c.FixedActionsOff = true
	default:
		return c, fmt.Errorf("WORKFLOW_FIXED_ACTIONS=%q: want on or off", v)
	}
	switch v := strings.TrimSpace(getenv("BOT_REPLY_LENGTH_CHECK")); v {
	case "", "on":
		c.BotReplyWords = bot.ReplyWords
	case "off":
	default:
		return c, fmt.Errorf("BOT_REPLY_LENGTH_CHECK=%q: want on or off", v)
	}
	switch v := strings.TrimSpace(getenv("BOT_ASK_CHECK")); v {
	case "", "on":
		c.BotAskChecks = true
	case "off":
	default:
		return c, fmt.Errorf("BOT_ASK_CHECK=%q: want on or off", v)
	}
	var err error
	if c.RunCheckpoints, err = runCheckpointsConfig(getenv); err != nil {
		return c, err
	}
	if c.BrokerSocket = strings.TrimSpace(getenv("BROKER_SOCKET")); c.BrokerSocket != "" && !filepath.IsAbs(c.BrokerSocket) {
		return c, errors.New("BROKER_SOCKET must be an absolute path: the secret broker's Unix socket")
	}
	switch {
	case c.DatabaseURL == "":
		return c, errors.New("DATABASE_URL is not set")
	case c.ReadonlyURL == "":
		return c, errors.New("READONLY_DATABASE_URL is not set: the SQL API's read-only role")
	}
	u, err := url.Parse(c.ReadonlyURL)
	if err != nil {
		return c, fmt.Errorf("READONLY_DATABASE_URL: %w", err)
	}
	c.ReadonlyRole = u.User.Username()
	c.ReadonlyPassword, _ = u.User.Password()
	if c.ReadonlyRole == "" || c.ReadonlyPassword == "" {
		return c, errors.New("READONLY_DATABASE_URL needs a user and a password")
	}
	if raw := getenv("SECRET_BROKER_DATABASE_URL"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return c, errors.New("SECRET_BROKER_DATABASE_URL: cannot parse it")
		}
		c.SecretBrokerRole = u.User.Username()
		c.SecretBrokerPassword, _ = u.User.Password()
		owner, _ := url.Parse(c.DatabaseURL)
		switch {
		case c.SecretBrokerRole == "" || c.SecretBrokerPassword == "":
			return c, errors.New("SECRET_BROKER_DATABASE_URL needs a user and a password")
		case c.SecretBrokerRole == c.ReadonlyRole || owner != nil && c.SecretBrokerRole == owner.User.Username():
			return c, errors.New("SECRET_BROKER_DATABASE_URL needs its own role, not the owner's or the read-only one")
		}
	}
	c.EmailInterval = email.Interval
	if raw := getenv("EMAIL_POLL_INTERVAL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second {
			return c, fmt.Errorf("EMAIL_POLL_INTERVAL %q: want a duration of at least 1s", raw)
		}
		c.EmailInterval = d
	}
	c.VoiceMemoInterval = voicememo.Interval
	if raw := getenv("VOICE_MEMO_POLL_INTERVAL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second {
			return c, fmt.Errorf("VOICE_MEMO_POLL_INTERVAL %q: want a duration of at least 1s", raw)
		}
		c.VoiceMemoInterval = d
	}
	c.PublicURL = getenv("PUBLIC_URL")
	if c.EmbedSigningKey = strings.TrimSpace(getenv("EMBED_SIGNING_KEY")); c.EmbedSigningKey != "" && len(c.EmbedSigningKey) < 32 {
		return c, errors.New("EMBED_SIGNING_KEY is too short: want at least 32 random characters")
	}
	if c.OutlinerURL, err = outlinerOrigin(getenv("OUTLINER_URL"), c.PublicURL); err != nil {
		return c, err
	}
	c.PDWURL, c.PDWKey, c.PDWAccount = getenv("PDW_URL"), getenv("PDW_API_KEY"), getenv("PDW_INTELLIGENCE_ACCOUNT")
	if c.PDWURL != "" || c.PDWKey != "" || c.PDWAccount != "" {
		u, e := url.Parse(c.PDWURL)
		if e != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.PDWKey == "" || c.PDWAccount == "" {
			return c, errors.New("voice memo triggers need PDW_URL (HTTPS origin), PDW_API_KEY and PDW_INTELLIGENCE_ACCOUNT")
		}
	}
	if c.PDWReviewOrigin, err = pdwReviewOrigin(getenv("PDW_REVIEW_ORIGIN"), c.PublicURL); err != nil {
		return c, err
	}
	if c.PDWReviewOrigin != "" && c.PDWAccount == "" {
		return c, errors.New("PDW_REVIEW_ORIGIN needs PDW_INTELLIGENCE_ACCOUNT (who reviews PDW's requests here)")
	}
	c.PDWNotifyKey = getenv("PDW_NOTIFY_KEY")
	if c.PDWNotifyKey != "" && (c.PDWURL == "" || c.PDWAccount == "") {
		return c, errors.New("PDW_NOTIFY_KEY needs PDW_URL and PDW_INTELLIGENCE_ACCOUNT (whose hosts it alerts about)")
	}
	zone := getenv("NOTIFY_TIME_ZONE")
	if zone == "" {
		zone = "America/New_York"
	}
	if c.NotifyLocation, err = time.LoadLocation(zone); err != nil {
		return c, fmt.Errorf("NOTIFY_TIME_ZONE %q: %w", zone, err)
	}
	if c.QueueLimits, err = queueLimits(getenv); err != nil {
		return c, err
	}
	if raw := getenv("GOOGLE_OAUTH_CLIENT_JSON"); raw != "" {
		if c.Google, err = email.ParseClient(raw); err != nil {
			return c, err
		}
		if c.EmailKey, err = email.NewKeyring(getenv("CONNECTIONS_KEY")); err != nil {
			return c, err
		}
	}
	vPub, vPriv, vSub := getenv("VAPID_PUBLIC_KEY"), getenv("VAPID_PRIVATE_KEY"), getenv("VAPID_SUBJECT")
	if vPub != "" || vPriv != "" || vSub != "" {
		if vPub == "" || vPriv == "" || vSub == "" {
			return c, errors.New("Web Push notifications need VAPID_PUBLIC_KEY, VAPID_PRIVATE_KEY and VAPID_SUBJECT") //nolint:staticcheck // ST1005: Web Push is a name
		}
		if c.VAPID, err = webpush.ParseVAPID(vPub, vPriv, vSub); err != nil {
			return c, err
		}
	}
	if k := getenv("INTELLIGENCE_SECRETS_KEY"); strings.TrimSpace(k) != "" {
		if c.SecretBox, err = secretbox.New(k); err != nil {
			return c, err
		}
	}
	if v := strings.TrimSpace(getenv("INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS")); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || n <= 0 {
			return c, fmt.Errorf("INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS %q: want a positive number of tokens", v)
		}
		c.GatewayDefaultCapTokens = n
	}
	if c.DevboxReconciler, c.DevboxDetector, err = devboxConfig(getenv); err != nil {
		return c, err
	}
	if c.DevboxDetector != nil {
		c.DevboxDetector.RepositoryLimit = c.QueueLimits.RepositoryLimit
		limits := c.QueueLimits
		c.DevboxDetector.QueueLimits = &limits
	}
	if c.DevboxPDW, err = pdwtokens.ParseConfig(getenv); err != nil {
		return c, err
	}
	if c.DevboxPDW != nil && c.SecretBox == nil {
		return c, errors.New("DEVBOXES_PDW_ISSUER_TOKEN needs INTELLIGENCE_SECRETS_KEY to seal the tokens it mints")
	}
	if c.DevboxPDWIngest, err = pdwtokens.ParseIngest(getenv); err != nil {
		return c, err
	}
	if c.DevboxReconciler != nil {
		c.DevboxReconciler.SessionUploads = c.DevboxPDWIngest != nil
	}
	c.DevboxGitToken = strings.TrimSpace(getenv("DEVBOXES_GITHUB_TOKEN"))
	c.DevboxGitUserName = strings.TrimSpace(getenv("DEVBOXES_GIT_USER_NAME"))
	c.DevboxGitUserEmail = strings.TrimSpace(getenv("DEVBOXES_GIT_USER_EMAIL"))
	c.DevboxTailnetDomain = strings.TrimSpace(getenv("DEVBOXES_TAILNET_DOMAIN"))
	if c.DevboxTailnetDomain == "" {
		serverOrigin := strings.TrimSpace(getenv("DEVBOXES_SERVER_URL"))
		if serverOrigin == "" {
			serverOrigin = c.PublicURL
		}
		if u, perr := url.Parse(serverOrigin); perr == nil {
			if _, dom, ok := strings.Cut(u.Hostname(), "."); ok && dom != "" {
				c.DevboxTailnetDomain = strings.ToLower(dom)
			}
		}
	}
	return c, nil
}

func devboxConfig(getenv func(string) string) (*devbox.Reconciler, *devbox.Detector, error) {
	if strings.TrimSpace(getenv("DEVBOXES_ROBOT_USER")) == "" && strings.TrimSpace(getenv("DEVBOXES_ROBOT_PASSWORD")) == "" {
		return nil, nil, nil
	}
	prov, err := devbox.RobotProviderFromEnv(getenv, devbox.SSHExecutor{})
	if err != nil {
		return nil, nil, err
	}
	posInt := func(name string, def int) (int, error) {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("%s %q: want a positive whole number", name, v)
		}
		return n, nil
	}
	posDur := func(name string, def time.Duration) (time.Duration, error) {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return def, nil
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("%s %q: want a positive duration such as 5m or 1h", name, v)
		}
		return d, nil
	}
	posFloat := func(name string, def float64) (float64, error) {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return def, nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			return 0, fmt.Errorf("%s %q: want a positive number", name, v)
		}
		return f, nil
	}

	maxBoxes, err := posInt("DEVBOXES_MAX_ACTIVE_BOXES", devbox.DefaultMaxActiveBoxes)
	if err != nil {
		return nil, nil, err
	}
	minRuns, err := posInt("DEVBOXES_QUEUE_MIN_RUNS", devbox.DefaultQueueMinRuns)
	if err != nil {
		return nil, nil, err
	}
	shortWait, err := posDur("DEVBOXES_QUEUE_SHORT_WAIT", devbox.DefaultQueueShortWait)
	if err != nil {
		return nil, nil, err
	}
	longWait, err := posDur("DEVBOXES_QUEUE_LONG_WAIT", devbox.DefaultQueueLongWait)
	if err != nil {
		return nil, nil, err
	}
	denyCooldown, err := posDur("DEVBOXES_DENY_COOLDOWN", devbox.DefaultDenyCooldown)
	if err != nil {
		return nil, nil, err
	}
	idleTimeout, err := posDur("DEVBOXES_IDLE_TIMEOUT", devbox.DefaultIdleTimeout)
	if err != nil {
		return nil, nil, err
	}
	hardLifetime, err := posDur("DEVBOXES_HARD_LIFETIME", devbox.DefaultHardLifetime)
	if err != nil {
		return nil, nil, err
	}
	boxCap, err := posFloat("DEVBOXES_BOX_SPEND_CAP_USD", devbox.DefaultBoxSpendCapUSD)
	if err != nil {
		return nil, nil, err
	}
	monthlyBudget, err := posFloat("DEVBOXES_MONTHLY_BUDGET_USD", devbox.DefaultMonthlyBudgetUSD)
	if err != nil {
		return nil, nil, err
	}

	var sshKeys []string
	if raw := strings.TrimSpace(getenv("DEVBOXES_SSH_AUTHORIZED_KEYS")); raw != "" {
		sshKeys, err = devbox.ParseAuthorizedKeys(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("DEVBOXES_SSH_AUTHORIZED_KEYS: %w", err)
		}
	}

	imageKeep, err := posInt("DEVBOXES_IMAGE_KEEP", devbox.DefaultImageKeep)
	if err != nil {
		return nil, nil, err
	}
	// The image catalog (devbox_images): the image builder publishes through it with presigned
	// URLs, and new boxes install its active image (the env image while none is active).
	images := &devbox.Images{
		Store:      prov.Image.Store,
		Keep:       imageKeep,
		Publishers: parseHostOrder(getenv("DEVBOXES_IMAGE_PUBLISHERS")),
	}
	prov.ActiveImage = images.Active

	rec := &devbox.Reconciler{
		Images:            images,
		Providers:         map[string]devbox.Provider{prov.Name(): prov},
		MonthlyBudgetUSD:  monthlyBudget,
		BoxSpendCapUSD:    boxCap,
		MaxActiveBoxes:    maxBoxes,
		IdleTimeout:       idleTimeout,
		HardLifetime:      hardLifetime,
		SSHAuthorizedKeys: sshKeys,
	}
	// at teardown, the box's own host client destroys its LUKS header before the Rescue wipe
	prov.LiveHeaderWipe = rec.HostHeaderWipe(prov.Name())
	// and one that never joined has its last log lines read, scrubbed, before that wipe
	prov.Diagnostics = rec.RecordDiagnostics(prov.Name())
	det := &devbox.Detector{
		Reconciler:     rec,
		ProviderName:   prov.Name(),
		QueueMinRuns:   minRuns,
		QueueShortWait: shortWait,
		QueueLongWait:  longWait,
		DenyCooldown:   denyCooldown,
		PrimaryHosts:   parseHostOrder(getenv("DEVBOXES_PRIMARY_HOSTS")),
		HostNamePrefix: prov.HostNamePrefix,
	}
	return rec, det, nil
}

// parseHostOrder splits a comma-separated host list, trimming whitespace, skipping empty entries,
// and keeping only the first occurrence of any duplicate name.
func parseHostOrder(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// hostAlerts is the phone channel for silent-host alerts: PDW's notify tool, when configured.
func hostAlerts(c serverSettings) hostwatch.Notifier {
	if c.PDWNotifyKey == "" {
		return nil
	}
	return &hostwatch.PDW{URL: c.PDWURL, Key: c.PDWNotifyKey}
}

func queueLimits(getenv func(string) string) (workflow.Limits, error) {
	l := workflow.DefaultLimits()
	for _, f := range []struct {
		name string
		to   *float64
	}{{"WORKFLOW_QUEUE_CPU_PCT", &l.CPUPct}, {"WORKFLOW_QUEUE_MEM_PCT", &l.MemPct}, {"WORKFLOW_QUEUE_MEM_PEAK_PCT", &l.MemPeakPct},
		{"WORKFLOW_QUEUE_LOAD_PER_CPU", &l.LoadPerCPU}} {
		switch v := strings.TrimSpace(getenv(f.name)); v {
		case "":
		case "off":
			*f.to = 0
		default:
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n < 0 {
				return l, fmt.Errorf("%s %q: want a number, 0 or off", f.name, v)
			}
			*f.to = n
		}
	}
	if v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_MEM_PEAKS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return l, fmt.Errorf("WORKFLOW_QUEUE_MEM_PEAKS %q: want a whole number of runs, 0 or more", v)
		}
		l.MemPeaks = n
	}
	if v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_MIN_DISK_FREE")); v != "" {
		b, err := parseDiskSize(v)
		if err != nil {
			return l, fmt.Errorf("WORKFLOW_QUEUE_MIN_DISK_FREE %q: %w", v, err)
		}
		l.MinDiskFreeBytes = b
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_REPLACE_AFTER")); v {
	case "":
	case "off", "0":
		l.ReplaceAfter = 0
	default:
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return l, fmt.Errorf("WORKFLOW_QUEUE_REPLACE_AFTER %q: want a duration such as 30m, 0 or off", v)
		}
		l.ReplaceAfter = d
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_HEAVY_START_CHECKS")); v {
	case "", "off", "0":
	case "on", "1":
		l.HeavyStartChecks = true
	default:
		return l, fmt.Errorf("WORKFLOW_QUEUE_HEAVY_START_CHECKS %q: want on or off", v)
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_REPOSITORY_LIMIT")); v {
	case "", "off", "0":
	case "on", "1":
		l.RepositoryLimit = true
	default:
		return l, fmt.Errorf("WORKFLOW_QUEUE_REPOSITORY_LIMIT %q: want on or off", v)
	}
	switch v := strings.TrimSpace(getenv("WORKFLOW_QUEUE_DYNAMIC_ADMISSION")); v {
	case "", "off", "0":
	case "on", "1":
		l.DynamicAdmission = true
	default:
		return l, fmt.Errorf("WORKFLOW_QUEUE_DYNAMIC_ADMISSION %q: want on or off", v)
	}
	return l, nil
}

func parseDiskSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	if lower == "off" || lower == "0" {
		return 0, nil
	}
	units := []struct {
		suffix string
		mult   float64
	}{
		{"tib", 1 << 40}, {"tb", 1 << 40}, {"t", 1 << 40},
		{"gib", 1 << 30}, {"gb", 1 << 30}, {"g", 1 << 30},
		{"mib", 1 << 20}, {"mb", 1 << 20}, {"m", 1 << 20},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"k", 1 << 10},
		{"b", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(lower, u.suffix) {
			num := strings.TrimSpace(s[:len(s)-len(u.suffix)])
			n, err := strconv.ParseFloat(num, 64)
			if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
				return 0, errors.New("want a size such as 10GiB, 0 or off")
			}
			return int64(math.Round(n * u.mult)), nil
		}
	}
	return 0, errors.New("want a size such as 10GiB, 0 or off")
}

func serve(ctx context.Context) error {
	c, err := serverConfig(os.Getenv)
	if err != nil {
		return err
	}
	v := version(os.Getenv)
	owner, err := db.OpenPool(ctx, c.DatabaseURL, &workflow.QueueLockWatch{})
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	defer owner.Close()
	leads := lead.New(owner)
	defer leads.Close()
	if err := migrate(ctx, owner, leads, v); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := db.EnsureReadonlyRole(ctx, owner, c.ReadonlyRole, c.ReadonlyPassword); err != nil {
		return err
	}
	if c.SecretBrokerRole != "" {
		if err := db.EnsureSecretBrokerRole(ctx, owner, c.SecretBrokerRole, c.SecretBrokerPassword); err != nil {
			return err
		}
	}
	// the release notes this build ships, into whats_new for the What's New tab
	entries, err := whatsnew.Entries()
	if err != nil {
		return err
	}
	if err := whatsnew.Sync(ctx, owner, entries); err != nil {
		return fmt.Errorf("what's new: %w", err)
	}
	ro, err := db.OpenPool(ctx, c.ReadonlyURL)
	if err != nil {
		return fmt.Errorf("READONLY_DATABASE_URL: %w", err)
	}
	defer ro.Close()
	// the read-only SQL contract: a server whose state is not all readable does not start, so its
	// health check fails and the deploy fails
	if err := db.CheckContract(ctx, owner, ro); err != nil {
		return err
	}
	for _, gone := range []string{"DEVBOX_TOKEN", "OPERATOR_TOKEN"} {
		if os.Getenv(gone) != "" {
			log.Printf("%s is set but no longer used: accounts sign in with passwords, and each host has its own key", gone)
		}
	}
	// request timing (http_requests) runs until the server has drained, then writes what is left
	timed := timing.New(owner, timing.QueueSize)
	// SIGTERM ends the background work at once, but requests go on until the next server has them
	answering, stopAnswering := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAnswering()
	timingCtx, stopTiming := context.WithCancel(context.WithoutCancel(ctx))
	timingDone := make(chan struct{})
	go func() { timed.Run(timingCtx, timing.FlushEvery); close(timingDone) }()
	defer func() { stopTiming(); <-timingDone }()
	releases := serverReleaseConfig(os.Getenv, v)
	if len(releases.missing) > 0 {
		log.Printf("merge queue releases are not set up: %s", strings.Join(releases.missing, ", "))
	}
	if err := releases.addMembers(ctx, owner); err != nil {
		return fmt.Errorf("release hosts: %w", err)
	}
	releaseConfig := releases.config(c.BrokerSocket)
	releaseConfig.Lifetime = ctx // the next server goes on with each release, as with the rest of the background work
	handler, waitReleases := web.NewServer(web.Config{Context: answering, Lead: leads, Version: v, DB: owner, Readonly: ro, BinDir: c.BinDir,
		AssemblyAIKey: c.AssemblyAIKey, DictationKeyterms: c.DictationKeyterms, Google: c.Google, EmailKey: c.EmailKey, PublicURL: c.PublicURL, EmbedSigningKey: []byte(c.EmbedSigningKey), EmailInterval: c.EmailInterval, QueueLimits: &c.QueueLimits,
		OutlinerURL: c.OutlinerURL, PDWReviewOrigin: c.PDWReviewOrigin, PDWURL: c.PDWURL, PDWKey: c.PDWKey, PDWAccount: c.PDWAccount, VoiceMemoInterval: c.VoiceMemoInterval,
		HostAlerts: hostAlerts(c), NotifyLocation: c.NotifyLocation, VAPID: c.VAPID, SecretBox: c.SecretBox, Timing: timed,
		BrokerEndpoints:          subbroker.DefaultEndpoints(os.Getenv),
		WorkflowContainerRuntime: c.WorkflowContainerRuntime, FixedActionsOff: c.FixedActionsOff, BotReplyWords: c.BotReplyWords, BotAskChecks: c.BotAskChecks, HostMonitoringOrder: c.HostMonitoringOrder,
		DevboxReconciler: c.DevboxReconciler, DevboxDetector: c.DevboxDetector,
		DevboxGitToken: c.DevboxGitToken, DevboxGitUserName: c.DevboxGitUserName,
		DevboxGitUserEmail: c.DevboxGitUserEmail, DevboxTailnetDomain: c.DevboxTailnetDomain, DevboxPDW: c.DevboxPDW, DevboxPDWIngest: c.DevboxPDWIngest,
		GatewayDefaultCapTokens: c.GatewayDefaultCapTokens, RuntimeImagePublishers: c.RuntimeImagePublishers,
		RunCheckpoints: c.RunCheckpoints, GitCredentials: gitCredentials(c.BrokerSocket),
		SecretRequests: secretRequests(c.BrokerSocket), GitHubAccess: githubAccess(c.BrokerSocket), SeedWorkflows: true,
		Releases: releaseConfig,
		Work:     []func(context.Context){func(ctx context.Context) { pruneHosts(ctx, fleet.New(owner)) }}})
	srv := &http.Server{
		Addr:              addr(os.Getenv),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	log.Printf("intelligence %s listening on %s; read-only SQL contract holds", v, srv.Addr)
	go leads.Run(ctx)
	return endReleases(serveUntil(ctx, srv, ln, drainAlone, leads), 5*time.Second, waitReleases)
}

// migrate brings the database up to date. While another server answers on it, each migration may
// hold its locks only briefly (db.MigrateBeside); one marked `-- deploy: restart` has that server
// step aside first, and nothing answers until this one does. That server does so once for each new one:
// when the migration fails, a container's restart policy starts it again at once, and must not take
// the running server down each time.
func migrate(ctx context.Context, owner *pgxpool.Pool, leads *lead.Lead, v string) error {
	restart, err := db.PendingRestart(ctx, owner)
	if err != nil {
		return err
	}
	if len(restart) > 0 {
		server, err := os.Hostname()
		if err != nil {
			return err
		}
		tried, err := db.RestartTried(ctx, owner, server, v)
		if err != nil {
			return err
		}
		if tried {
			answers, err := leaderReturns(ctx, owner)
			if err != nil {
				return err
			}
			if answers {
				return fmt.Errorf("this server has failed at %s before, so the one that answers is left to go on: deploy again to try again", strings.Join(restart, ", "))
			}
		}
		if err := db.RecordRestart(ctx, owner, server, v, restart); err != nil {
			return err
		}
		log.Printf("migrate: the server that answers steps aside for %s", strings.Join(restart, ", "))
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := leads.TakeOver(bounded); err != nil {
			return err
		}
		return db.Migrate(ctx, owner)
	}
	beside, err := lead.Other(ctx, owner)
	if err != nil {
		return err
	}
	if beside {
		return db.MigrateBeside(ctx, owner)
	}
	return db.Migrate(ctx, owner)
}

// leaderReturns waits a while for a server to lead: one that stepped aside takes a moment to go on
// after the one it did so for has failed.
func leaderReturns(ctx context.Context, owner *pgxpool.Pool) (bool, error) {
	for try := 0; ; try++ {
		leads, err := lead.Other(ctx, owner)
		if err != nil || leads || try == 40 {
			return leads, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

const (
	// drainAlone is how long a server that stops waits for requests under way when no other took
	// over: callers wait for the next one to start.
	drainAlone = 10 * time.Second
	// drainHandedOver is that when another server answers already, so nobody waits. The container's
	// stop grace period must cover it and the handover (deploy/proxy/README.md).
	drainHandedOver = 30 * time.Second
)

// errStillServing: the server stopped, and some requests or streams had not ended by its timeout.
var errStillServing = errors.New("some requests or streams did not end in time")

// endReleases waits for the work of releases, at most limit, after the server ended as served says. A
// host's stream or a request that is still open can start more of that work at any time, so then there is
// nothing to wait for: the process ends, and the next server goes on with each release from its row.
func endReleases(served error, limit time.Duration, wait func(context.Context) error) error {
	if errors.Is(served, errStillServing) {
		log.Printf("shutdown: %v; not waiting for work on releases", served)
		return nil
	}
	if served != nil {
		return served
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if wait(ctx) != nil {
		log.Print("merge queue: some work on a release did not end in time; the next server goes on with it")
	}
	return nil
}

// serveUntil serves srv on ln until ctx ends (SIGTERM). It goes on answering until the next server
// leads and the proxy in front sends requests there (leads.Handover), if there is one, and only then
// closes the listener. The long-lived streams (browsers' event streams, hosts' WebSocket streams) end
// as that shutdown starts, so they reconnect to the next server, and it waits only for ordinary
// requests in flight: for at most alone, or drainHandedOver when the next server answers. It returns
// nil only when every request and stream has ended, and else errStillServing. leads is nil for a server
// that is always alone.
func serveUntil(ctx context.Context, srv *http.Server, ln net.Listener, alone time.Duration, leads *lead.Lead) error {
	var open streams.Tracker
	srv.Handler = open.Wrap(srv.Handler)
	srv.RegisterOnShutdown(open.End)
	if leads != nil {
		leads.OnAside(func(aside bool) {
			if !aside {
				open.Resume()
				return
			}
			bounded, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := open.Refuse(bounded); err != nil {
				log.Printf("a stream had not ended as this server stepped aside: %v", err)
			}
		})
	}
	drained := make(chan error, 1)
	go func() {
		<-ctx.Done()
		timeout := alone
		if leads != nil && leads.Handover() {
			timeout = drainHandedOver
		}
		shutdown, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		err := srv.Shutdown(shutdown)
		// Shutdown never waits for a hijacked connection: wait for the host streams to detach
		drained <- errors.Join(err, open.Wait(shutdown))
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Serve returns as Shutdown starts; wait for open requests, so their timing is written
	if err := <-drained; err != nil {
		return errors.Join(errStillServing, err)
	}
	return nil
}

// hostSettings configure `intelligence host`, from the environment. Each HOST_ variable may also
// be set by its DEVBOX_ name (withDevboxNames).
type hostSettings struct {
	Server string // HOST_SERVER: the server's base URL
	// HOST_KEY_FILE: where the host keeps its key; default ~/.config/intelligence/host.key, or devbox.key
	// if only it exists
	KeyFile    string
	Name       string        // HOST_NAME: this host's name; default the lowercased hostname
	Interval   time.Duration // HOST_INTERVAL: how often to re-read the daemon's status; default 15s
	PaseoHome  string        // HOST_PASEO_HOME: the Paseo daemon's home; default ~/.paseo
	AutoUpdate bool          // HOST_AUTOUPDATE: "off" keeps this binary; default on
	// HOST_PRODUCTION_TOOLS: the directory of the owner's coolify-sql and coolify-tinker scripts, for production
	// rebuilds as fixed actions; default none, and this host rebuilds nothing
	ProductionTools string
	// HOST_PROBE_SOCKET: the eBPF probe's socket; default /run/intelligence/probe.sock ("off": none)
	ProbeSocket string
	// HOST_BROKER_SECRETS_DIR: the RAM-only directory for credentials leased from the
	// subscription broker ("off": none). Default: /run/devbox-secrets on a devbox, else
	// $XDG_RUNTIME_DIR/intelligence-creds on Linux, else none (macOS keeps one login per provider).
	BrokerDir string
	// brokerDirNamed: HOST_BROKER_SECRETS_DIR named a directory (made if missing)
	brokerDirNamed bool
	// HOST_DEVBOX_WIPE: "on" lets the server's devbox_header_wipe destroy this host's LUKS header at
	// teardown (devbox-wipe header --live). Only devbox provisioning writes it; default off.
	DevboxWipe bool
	// SyncKnownHosts syncs active burst devbox SSH host keys into ~/.ssh/known_hosts (default on;
	// set HOST_SYNC_KNOWN_HOSTS=off to disable).
	SyncKnownHosts bool
	// AgentEnv is added to every agent the host starts: on a devbox, the US agent proxy's env
	// (hostclient.AgentProxyEnv) from HOST_AGENT_PROXY (http://<host>:<port>, a CONNECT proxy on the
	// tailnet) and HOST_AGENT_NO_PROXY (extra hosts its agents reach directly, comma-separated).
	// Only devbox provisioning writes them; default none.
	AgentEnv map[string]string
	// MeterEnv is the proxy part of AgentEnv, for the usage meters (never a provider credential).
	MeterEnv map[string]string
	// Gateway (HOST_GATEWAY_URL and the other HOST_GATEWAY_ variables): gateway mode, nil off.
	Gateway *hostGateway
	// Capacity (HOST_POOL, HOST_LABELS, HOST_RUN_SLOTS): how the host's capacity frame places it.
	Capacity capacity.Settings
	// Runner (HOST_RUNNER=on and the HOST_RUNNER_ variables): V2 run containers; nil off.
	Runner *hostRunner
}

// hostGateway is gateway mode, the V2 canary on a V1 host (hostclient.GatewayRelay): the host
// keeps a host-scoped gateway token in memory and serves a loopback relay that adds it.
type hostGateway struct {
	URL   *url.URL // HOST_GATEWAY_URL: the gateway's HTTP port, https://<gateway>:<port>
	Proxy string   // HOST_GATEWAY_PROXY: its CONNECT port, host:port; default the URL's host, 3128
	Relay string   // HOST_GATEWAY_RELAY: the relay's loopback address; default 127.0.0.1:13128
	// HOST_GATEWAY_PROVIDERS (default claude), HOST_GATEWAY_BUDGET_USD and HOST_GATEWAY_CAP_TOKENS
	// (default the server's): what each host token may do and spend
	Spec hostclient.GatewayTokenSpec
	// HOST_GATEWAY_BOT_PDW (default off): the Paseo bots whose PDW calls carry their own identity,
	// "on" for all of them or bot ids separated by commas (hostclient.BotPDW). Nil: none.
	BotPDW func(botID string) bool
	// HOST_GATEWAY_AGENTS (default on): new agents are pointed at the relay. Off, they start as
	// without gateway mode, while the relay keeps serving the agents already pointed at it.
	Agents bool
}

// defaultGatewayRelay is the relay's address unless HOST_GATEWAY_RELAY names another. It is kept
// in agents' env, so it stays the same across restarts.
const defaultGatewayRelay = "127.0.0.1:13128"

// gatewayConfig reads gateway mode's variables: nil when HOST_GATEWAY_URL is unset (and no other
// HOST_GATEWAY_ variable is set).
func gatewayConfig(getenv func(string) string) (*hostGateway, error) {
	raw := strings.TrimSpace(getenv("HOST_GATEWAY_URL"))
	if raw == "" {
		for _, k := range []string{"HOST_GATEWAY_PROXY", "HOST_GATEWAY_RELAY", "HOST_GATEWAY_PROVIDERS", "HOST_GATEWAY_BUDGET_USD",
			"HOST_GATEWAY_CAP_TOKENS", "HOST_GATEWAY_AGENTS", "HOST_GATEWAY_BOT_PDW"} {
			if getenv(k) != "" {
				return nil, fmt.Errorf("%s is set but HOST_GATEWAY_URL is not", k)
			}
		}
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("HOST_GATEWAY_URL %q: want https://<gateway>:<port>, with no credentials or path", raw)
	}
	u.Path = ""
	g := &hostGateway{URL: u, Proxy: net.JoinHostPort(u.Hostname(), "3128"), Relay: defaultGatewayRelay, Agents: true,
		Spec: hostclient.GatewayTokenSpec{Providers: []string{"claude"}}}
	if v := strings.TrimSpace(getenv("HOST_GATEWAY_PROXY")); v != "" {
		host, port, err := net.SplitHostPort(v)
		if n, perr := strconv.Atoi(port); err != nil || perr != nil || host == "" || n < 1 || n > 65535 {
			return nil, fmt.Errorf("HOST_GATEWAY_PROXY %q: want <host>:<port>", v)
		}
		g.Proxy = v
	}
	if v := strings.TrimSpace(getenv("HOST_GATEWAY_RELAY")); v != "" {
		if g.Relay, err = hostclient.ParseGatewayRelayAddr(v); err != nil {
			return nil, fmt.Errorf("HOST_GATEWAY_RELAY: %w", err)
		}
	}
	if v := strings.TrimSpace(getenv("HOST_GATEWAY_PROVIDERS")); v != "" {
		g.Spec.Providers = nil
		for _, p := range strings.Split(v, ",") {
			switch p = strings.TrimSpace(p); p {
			case "":
			case "claude", "codex", "antigravity":
				g.Spec.Providers = append(g.Spec.Providers, p)
			default:
				return nil, fmt.Errorf("HOST_GATEWAY_PROVIDERS: %q: want claude, codex or antigravity", p)
			}
		}
	}
	if v := strings.TrimSpace(getenv("HOST_GATEWAY_BUDGET_USD")); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("HOST_GATEWAY_BUDGET_USD %q: want a positive amount", v)
		}
		g.Spec.BudgetUSD = &f
	}
	if v := strings.TrimSpace(getenv("HOST_GATEWAY_CAP_TOKENS")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("HOST_GATEWAY_CAP_TOKENS %q: want a positive number of tokens", v)
		}
		g.Spec.CapTokens = n
	}
	switch v := getenv("HOST_GATEWAY_AGENTS"); v {
	case "", "on":
	case "off":
		g.Agents = false
	default:
		return nil, fmt.Errorf("HOST_GATEWAY_AGENTS %q: want on or off", v)
	}
	if g.BotPDW, err = hostclient.ParseBotPDW(getenv("HOST_GATEWAY_BOT_PDW"), runtime.GOOS); err != nil {
		return nil, err
	}
	return g, nil
}

func hostConfig(getenv func(string) string, hostname func() (string, error)) (hostSettings, error) {
	getenv = withDevboxNames(getenv)
	c := hostSettings{Server: getenv("HOST_SERVER"), KeyFile: getenv("HOST_KEY_FILE"), Name: getenv("HOST_NAME"),
		Interval: 15 * time.Second, PaseoHome: getenv("HOST_PASEO_HOME"), AutoUpdate: getenv("HOST_AUTOUPDATE") != "off",
		ProbeSocket: getenv("HOST_PROBE_SOCKET"), BrokerDir: getenv("HOST_BROKER_SECRETS_DIR"),
		SyncKnownHosts: getenv("HOST_SYNC_KNOWN_HOSTS") != "off"}
	if c.ProductionTools = getenv("HOST_PRODUCTION_TOOLS"); c.ProductionTools != "" && !filepath.IsAbs(c.ProductionTools) {
		return c, fmt.Errorf("HOST_PRODUCTION_TOOLS %q: want an absolute directory", c.ProductionTools)
	}
	switch v := getenv("HOST_DEVBOX_WIPE"); v {
	case "", "off":
	case "on":
		c.DevboxWipe = true
	default:
		return c, fmt.Errorf("HOST_DEVBOX_WIPE %q: want on or off", v)
	}
	noProxy, err := hostclient.ParseNoProxy(getenv("HOST_AGENT_NO_PROXY"))
	if err != nil {
		return c, fmt.Errorf("HOST_AGENT_NO_PROXY: %w", err)
	}
	if c.AgentEnv, err = hostclient.AgentProxyEnv(getenv("HOST_AGENT_PROXY"), c.Server, noProxy); err != nil {
		return c, fmt.Errorf("HOST_AGENT_PROXY: %w", err)
	}
	if c.Capacity, err = capacity.SettingsFromEnv(getenv); err != nil {
		return c, err
	}
	if c.Runner, err = hostRunnerConfig(getenv, os.Executable); err != nil {
		return c, err
	}
	if c.Gateway, err = gatewayConfig(getenv); err != nil {
		return c, err
	}
	if c.Gateway != nil && c.Gateway.Agents {
		if c.AgentEnv, err = hostclient.GatewayAgentEnv(c.Gateway.Relay, c.Server, noProxy); err != nil {
			return c, err
		}
	}
	for k, v := range c.AgentEnv {
		if !strings.HasPrefix(k, "ANTHROPIC_") {
			if c.MeterEnv == nil {
				c.MeterEnv = map[string]string{}
			}
			c.MeterEnv[k] = v
		}
	}
	switch c.ProbeSocket {
	case "":
		c.ProbeSocket = defaultProbeSocket
	case "off":
		c.ProbeSocket = ""
	}
	switch c.BrokerDir {
	case "":
		c.BrokerDir = devboxsecrets.DefaultDir
	case "off":
		c.BrokerDir = ""
	default:
		if !filepath.IsAbs(c.BrokerDir) {
			return c, fmt.Errorf("HOST_BROKER_SECRETS_DIR %q: want an absolute path or off", c.BrokerDir)
		}
		c.brokerDirNamed = true
	}
	if c.PaseoHome == "" {
		c.PaseoHome = filepath.Join(getenv("HOME"), ".paseo")
	}
	if c.KeyFile == "" {
		dir := filepath.Join(getenv("HOME"), ".config", "intelligence")
		c.KeyFile = filepath.Join(dir, "host.key")
		// a host that joined before dev boxes were called hosts keeps the key it has
		if _, err := os.Stat(c.KeyFile); errors.Is(err, fs.ErrNotExist) {
			if _, err := os.Stat(filepath.Join(dir, "devbox.key")); err == nil {
				c.KeyFile = filepath.Join(dir, "devbox.key")
			}
		}
	}
	if c.Server == "" {
		return c, errors.New("HOST_SERVER is not set: the server's base URL")
	}
	if v := getenv("HOST_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			return c, fmt.Errorf("HOST_INTERVAL %q: want a duration of at least 1s", v)
		}
		c.Interval = d
	}
	if c.Name == "" {
		h, err := hostname()
		if err != nil {
			return c, fmt.Errorf("no HOST_NAME and no hostname: %w", err)
		}
		c.Name = strings.ToLower(h)
	}
	if !hostclient.ValidName(c.Name) {
		return c, fmt.Errorf("host name %q: use lowercase letters, digits, '.', '_' and '-'", c.Name)
	}
	return c, nil
}

// runHost runs the host client (hostclient.Client): it follows the host's Paseo daemon and holds one
// stream to the server, for reports, transcripts, plan usage and the server's commands, and stays
// on the server's version.
func runHost(ctx context.Context) error {
	c, err := hostConfig(os.Getenv, os.Hostname)
	if err != nil {
		return err
	}
	v := version(os.Getenv)
	home, _ := os.UserHomeDir()
	b := &hostclient.Client{Name: c.Name, Version: v, StatusEvery: c.Interval, DirExists: hostclient.DirExists,
		Identity: func() hostclient.HostIdentity { return hostclient.ReadHostIdentity(home) },
		Watcher: &hostclient.Watcher{Dial: func(ctx context.Context) (*paseo.Client, error) {
			// re-read each time: the daemon's listen address and credential change when it restarts
			t, err := paseo.LocalTarget(c.PaseoHome, "intelligence-host")
			if err != nil {
				return nil, err
			}
			return paseo.Dial(ctx, t)
		}, Tags: hostclient.PaseoHomeTags(c.PaseoHome)},
		// with no key yet, the host joins an account: it logs a code to enter on the server's account page
		Link: &hostclient.Link{Server: c.Server, Host: c.Name, Keys: &hostclient.Keys{File: c.KeyFile, Server: c.Server, Host: c.Name},
			// the account's host names, for preflight (cmd/preflight reads the same file)
			FleetHostsFile: filepath.Join(home, ".config", "intelligence", hostclient.FleetHostsFileName),
			// the account's private repositories, recent ids and secret names, for the commit hooks below
			PrivateReposFile:     filepath.Join(home, ".config", "intelligence", hostclient.PrivateReposFileName),
			RecentIDsFile:        filepath.Join(home, ".config", "intelligence", hostclient.RecentIDsFileName),
			SecretNamesFile:      filepath.Join(home, ".config", "intelligence", hostclient.SecretNamesFileName),
			DevboxKnownHostsFile: filepath.Join(home, ".config", "intelligence", hostclient.DevboxKnownHostsFileName)}}
	// a public repository's workflow worktrees get commit hooks that run `intelligence commit-check`
	b.Watcher.Visibility = hostclient.GitHubVisibility(&http.Client{Timeout: 15 * time.Second}, "https://github.com")
	if exe, err := os.Executable(); err == nil {
		b.Watcher.BotGuard = exe
	}
	if exe, err := os.Executable(); err == nil && home != "" {
		b.Watcher.HostHooks = &hostclient.HostHooks{Dir: filepath.Join(home, ".config", "intelligence", "commit-hooks"),
			Command: shellQuote(exe) + " commit-check"}
	}
	if c.SyncKnownHosts && home != "" {
		b.Link.SSHKnownHostsFile = filepath.Join(home, ".ssh", "known_hosts")
	}
	if c.DevboxWipe {
		b.Watcher.HeaderWipe = hostclient.LiveHeaderWipe
		b.Watcher.DevboxOps = &hostclient.DevboxOps{Home: home}
	}
	if home != "" {
		b.Watcher.FreshAgentsFile = filepath.Join(home, ".local", "state", "intelligence-host", "fresh-agents.json")
	}
	b.Watcher.BotStartMarks = botStartMarks(home)
	if c.AgentEnv != nil {
		b.Watcher.AgentEnv = c.AgentEnv
		log.Printf("agents reach their providers through %s", c.AgentEnv["HTTPS_PROXY"])
	}
	if c.Gateway != nil {
		botTokens := &hostclient.BotGatewayTokens{
			Spec:    c.Gateway.Spec.ForBots(),
			Mint:    hostclient.MintBotTurnGatewayToken(nil, c.Server, b.Link.Keys),
			BotsDir: filepath.Join(home, ".local", "share", "intelligence", "bots"),
		}
		if home == "" {
			botTokens.BotsDir = ""
		}
		b.Watcher.BotGateway = botTokens
		if c.Gateway.Agents {
			b.Watcher.GatewayRelayAddr = c.Gateway.Relay
		}
		// served even with no bot turned on: an agent started while its bot was keeps the path
		peers := &hostclient.PeerAgent{Daemon: func() (int, error) { return paseo.DaemonPID(c.PaseoHome) }}
		b.Watcher.BotPDW = &hostclient.BotPDW{Gateway: c.Gateway.URL, Enabled: c.Gateway.BotPDW, Agent: peers.Agent,
			Mint: hostclient.MintBotTurnPDWToken(nil, c.Server, b.Link.Keys), Login: hostclient.HostPDWLogin(home), BotsDir: botTokens.BotsDir}
		stop, err := serveGatewayRelay(ctx, c, b.Link.Keys, botTokens, b.Watcher.BotPDW)
		if err != nil {
			return err
		}
		defer stop()
	}
	// the provider wrapper's note (`intelligence sandbox exec`): in gateway mode, every agent in a
	// workflow run's or bot's workspace, the sub-agents an orchestrator starts with `paseo run`
	// included, is pointed at the relay; off, the note routes nothing
	if home != "" {
		notes := runAgentsSync(c, home, b.Watcher.RunWorkspaces, b.Watcher.BotWorkspaces)
		go notes.Run(ctx)
	}
	if c.AutoUpdate {
		if up, err := newUpdater(c, v); err != nil {
			log.Printf("self-update off: %v", err)
		} else {
			b.Update = up.Maybe
		}
	}
	// every 5 minutes: each plan's usage, per login, from each provider's own meter
	meters := &usage.Reader{Home: home}
	meters.ProxyEnv = c.MeterEnv // on a devbox the meters reach the providers through the agent proxy too
	// the providers whose CLIs and Paseo agents run through the client gateway here: the host's own
	// sign-ins for them are not what its agents use, so they are not read (or alerted on)
	meters.GatewayProviders = func() []string { return clientgw.RoutedProviders(home) }
	b.Usage = &hostclient.UsageSync{Read: meters.Read}
	// on the server's switch_login: the Claude login every Claude agent on this host uses
	b.SwitchLogin = func(ctx context.Context, provider, login string) (int, error) {
		if provider != usage.Claude {
			return 0, fmt.Errorf("cannot switch %s logins", provider)
		}
		return meters.SwitchClaude(ctx, login)
	}
	// credentials leased from the server's subscription broker, every minute, into RAM (a devbox's
	// /run/devbox-secrets, any other Linux host's $XDG_RUNTIME_DIR/intelligence-creds): one
	// directory per login, each agent started on its own; its logins read as auth_source 'broker'
	if path, err := leaseDir(c, runtime.GOOS, os.Getenv); err != nil {
		log.Printf("credential leases off: %v", err)
	} else if path != "" {
		dir := devboxsecrets.Dir{Path: path, RequireRAM: runtime.GOOS == "linux", Home: home}
		meters.BrokerDir = dir.Path
		b.SwitchLogin = hostclient.SwitchWithLeases(dir, b.SwitchLogin)
		if c.DevboxWipe { // the devbox image's PDW agent-sessions uploader (sessionupload.go)
			relay := &hostclient.SessionRelay{Home: home, Link: &hostclient.HandoverLink{Server: c.Server, Key: b.Link.Keys.Key}}
			b.Watcher.SessionUploader = &hostclient.SessionUploader{Home: home, EnvFile: dir.PDWIngestPath(), Relay: relay}
			go relay.Run(ctx) // without a PDW key, its session files go to a permanent host through the server
		}
		b.Leases = &hostclient.LeaseSync{
			Dir:         dir,
			FetchBundle: hostclient.FetchLeaseBundle(nil, c.Server, b.Link.Keys, b.Watcher.SessionUploader.Status, b.Watcher.SessionUploader.SessionFiles),
			GitHome:     home,
			PDWHome:     home, // a key to read-only PDW signs in ~/.config/pdw (pdwtokens)
		}
		b.Watcher.Credentials = &dir
		log.Printf("credential leases: syncing into %s", dir.Path)
	}
	// every minute: the host, each agent's processes, and the eBPF probe's CPU and OOM kills
	probeSocket := c.ProbeSocket
	probeUnsupported := runtime.GOOS != "linux"
	if probeUnsupported {
		probeSocket = ""
	}
	b.Resources = &resources.Collector{
		Reader:           &resources.Reader{Home: home},
		Walker:           &resources.AgentWalker{TestLine: func() map[int]bool { return testcapacity.WaitingForSuite(testcapacity.Dir(os.Getenv)) }},
		ProbeSocket:      probeSocket,
		ProbeUnsupported: probeUnsupported,
	}
	// on each stream and when it changes: CPUs, memory, disk, GPUs (nvidia-smi), the Docker engine,
	// pool, labels and run slots, for V2's scheduler (V1's queue does not read it)
	capReader := &resources.Reader{Home: home}
	runnerOn := c.Runner != nil
	discover := capacity.Discoverer{Home: home, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Settings: c.Capacity,
		Runner: &runnerOn, MemTotal: func() uint64 { return capReader.Sample(time.Now()).MemTotal }}
	b.Capacity = &capacity.Loop{Discover: discover.Discover}
	// the retired per-session Docker sandboxes: remove what old sessions left here, once a start
	go func() {
		if n, err := sandbox.Cleanup(ctx, sandbox.OSRun, home); err != nil {
			log.Printf("sandbox cleanup: %v", err)
		} else if n > 0 {
			log.Printf("sandbox cleanup: removed %d old sandbox container(s)", n)
		}
	}()
	if home != "" { // merge_queue_plan: signed changes put together in trains, in copies of its own
		b.Watcher.QueuePlanner = &hostclient.QueuePlanner{Dir: filepath.Join(home, ".local", "state", "intelligence-merge-queue"),
			BundleURL: hostclient.PlanBundleURL(nil, c.Server, b.Link.Keys.Key)}
	}
	// fixed_action: one retry or skill edit of a workflow run, with this user's own gh and pdw
	b.Watcher.FixedActions = &hostclient.FixedActions{Exec: hostclient.ProviderExec,
		Health: hostclient.ReadHealth, ProductionTools: c.ProductionTools,
		Grant: hostclient.FixedActionGrant(nil, c.Server, b.Link.Keys.Key)}
	members := hostclient.ReleaseMemberOptions{Dir: b.Watcher.WorkspaceDir}
	// HOST_RUNNER=on: this host runs V2 run containers (run_container_* commands)
	if c.Runner != nil {
		cfg := c.Runner.managerConfig()
		keys := b.Link.Keys
		cfg.Server, cfg.Key, cfg.Logf = c.Server, func() (string, error) { return keys.Key(ctx) }, log.Printf
		cfg.BeforeRemove = b.Watcher.LastRunTranscripts
		if n, ok := cfg.Network.(*netfw.Manager); ok {
			if _, err := n.Reconcile(ctx); err != nil {
				log.Printf("run networks: %v", err)
			}
		}
		mgr, err := runner.NewManager(cfg)
		if err != nil {
			return fmt.Errorf("HOST_RUNNER: %w", err)
		}
		if err := mgr.Resume(ctx); err != nil {
			log.Printf("run containers: %v", err)
		}
		defer mgr.Close()
		b.Watcher.RunContainers = mgr
		members.Generation, members.Exec = mgr.Generation, mgr.Exec
		if c.Runner.TranscriptDir != "" && !c.DevboxWipe { // burst devboxes' session files land beside the run containers'
			go (&hostclient.SessionCollector{Dir: c.Runner.TranscriptDir, Link: &hostclient.HandoverLink{Server: c.Server, Key: b.Link.Keys.Key}}).Run(ctx)
		}
		log.Printf("run containers: on, state in %s, gateway %s", c.Runner.StateDir, c.Runner.GatewayURL)
	}
	// HOST_RELEASE_*: this host makes the merge queue's releases, or says how its runs' checkouts stand
	getenv := withDevboxNames(os.Getenv)
	if rel, err := hostReleaseConfig(getenv, c.Server); err != nil {
		log.Printf("merge queue releases: off here: %v", err)
	} else if rel != nil {
		if b.Watcher.Train, err = rel.endpoint(ctx, c.Name, v, c.Server, b.Link.Keys.Key, members, getenv); err != nil {
			log.Printf("merge queue releases: off here: %v", err)
		} else {
			log.Printf("merge queue releases: set up for %s (makes releases %v; %s)", rel.Target.Repo, rel.ServerKey != nil, runner.PlainChecksNotice)
		}
	}
	log.Printf("intelligence host %s streaming as %s to %s (self-update %v)", v, c.Name, c.Server, b.Update != nil)
	return b.Run(ctx)
}

// botStartMarks is the store of which bot turns' starts may have reached an agent, in home's state directory. One that
// cannot be opened is still used: it is opened again at each start, which fails without it.
func botStartMarks(home string) *hostclient.BotStartMarks {
	if home == "" {
		return nil
	}
	m := &hostclient.BotStartMarks{Dir: filepath.Join(home, ".local", "state", "intelligence-host", "bot-starts")}
	if err := m.Open(); err != nil {
		log.Printf("the marks of bot starts: %v", err)
	}
	return m
}

// runAgentsSync is the writer of the provider wrapper's note for home's user: the run workspaces,
// and gateway mode's agent env, relay and providers when new agents are pointed at the relay.
func runAgentsSync(c hostSettings, home string, workspaces func() []string, botWorkspaces func() map[string]string) *hostclient.RunAgentsSync {
	s := &hostclient.RunAgentsSync{Path: sandbox.RunAgentsPath(home), Workspaces: workspaces, BotWorkspaces: botWorkspaces}
	if c.Gateway != nil && c.Gateway.Agents {
		s.Env, s.Relay, s.Providers = c.AgentEnv, c.Gateway.Relay, c.Gateway.Spec.Providers
		s.BotProviders = c.Gateway.Spec.ForBots().Providers
	}
	return s
}

// serveGatewayRelay serves gateway mode's loopback relay (hostclient.GatewayRelay) until ctx
// ends, with a host-scoped gateway token minted with keys and kept in memory. A relay that cannot
// listen stops the host client: in gateway mode its agents would have no way to their providers.
func serveGatewayRelay(ctx context.Context, c hostSettings, keys *hostclient.Keys, botTokens *hostclient.BotGatewayTokens, botPDW *hostclient.BotPDW) (stop func(), err error) {
	g := c.Gateway
	tok := &hostclient.GatewayToken{Spec: g.Spec, Mint: hostclient.MintHostGatewayToken(nil, c.Server, keys)}
	relay := &hostclient.GatewayRelay{Gateway: g.URL, Proxy: g.Proxy, Token: tok.Token}
	if botTokens != nil {
		relay.BotToken = botTokens.Token
		relay.OnBotTokenRejected = botTokens.Invalidate
		// minted when a bot's route first needs it
		relay.BotFallback = (&hostclient.GatewayToken{Spec: g.Spec.ForBots(), Mint: tok.Mint}).Token
	}
	if botPDW != nil {
		relay.BotPDW = botPDW.Serve
	}
	ln, err := net.Listen("tcp", g.Relay)
	if err != nil {
		return nil, fmt.Errorf("gateway relay: %w", err)
	}
	srv := &http.Server{Handler: relay, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("gateway relay: %v", err)
		}
	}()
	go func() {
		// mint now, so a refusal shows in the log at start rather than at the first agent's turn
		if _, err := tok.Token(ctx); err != nil && ctx.Err() == nil {
			log.Printf("gateway relay: %v", err)
		}
	}()
	log.Printf("gateway mode: relay on %s to %s and %s (providers %s; new agents pointed at it: %v)", g.Relay, g.URL, g.Proxy,
		strings.Join(g.Spec.Providers, ","), g.Agents)
	return func() {
		// tunnels and streams in flight belong to agents that outlive this process: close at once
		_ = srv.Close()
	}, nil
}

// hostRetention is how long host and agent minutes are kept (OOM kills are kept).
const hostRetention = 90 * 24 * time.Hour

func pruneHosts(ctx context.Context, reg *fleet.Registry) {
	t := time.NewTicker(24 * time.Hour) // each pass that deletes something is a row in the audit log
	defer t.Stop()
	for {
		if err := reg.PruneHosts(ctx, time.Now().Add(-hostRetention)); err != nil && ctx.Err() == nil {
			log.Printf("prune host minutes: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

const defaultProbeSocket = "/run/intelligence/probe.sock"

// probeSettings configure `intelligence probe`, from the environment (/etc/intelligence/probe.env).
type probeSettings struct {
	Server     string // PROBE_SERVER: the server's base URL, to follow its version; "" never updates
	User       string // PROBE_USER: the host user, who may read the socket
	Socket     string // PROBE_SOCKET: default /run/intelligence/probe.sock
	AutoUpdate bool   // PROBE_AUTOUPDATE: "off" keeps this binary; default on
}

func probeConfig(getenv func(string) string) probeSettings {
	c := probeSettings{Server: getenv("PROBE_SERVER"), User: getenv("PROBE_USER"), Socket: getenv("PROBE_SOCKET"),
		AutoUpdate: getenv("PROBE_AUTOUPDATE") != "off"}
	if c.Socket == "" {
		c.Socket = defaultProbeSocket
	}
	return c
}

// runProbe loads the eBPF probe and serves its counters on a socket only the host user (and
// root) can read. Like the host client it follows the server's version: every minute it asks
// the server's version and, when it differs, downloads the server's binary, checks its sha256 and
// that it runs and reports that version, replaces itself and re-executes.
func runProbe(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("the probe loads eBPF programs: run it as root (deploy/install-probe)")
	}
	c := probeConfig(os.Getenv)
	v := version(os.Getenv)
	uid := -1
	if c.User != "" {
		u, err := user.Lookup(c.User)
		if err != nil {
			return fmt.Errorf("PROBE_USER: %w", err)
		}
		if uid, err = strconv.Atoi(u.Uid); err != nil {
			return fmt.Errorf("PROBE_USER %s: uid %q", c.User, u.Uid)
		}
	}
	p, err := probe.Start(ctx, v)
	if err != nil {
		return err
	}
	defer p.Close()
	if err := os.MkdirAll(filepath.Dir(c.Socket), 0o755); err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- probe.Serve(ctx, c.Socket, uid, p, nil) }()
	log.Printf("intelligence probe %s: loaded; serving %s", v, c.Socket)
	var up *hostclient.Updater
	if c.AutoUpdate && c.Server != "" {
		dc := hostSettings{Server: c.Server}
		if up, err = newUpdater(dc, v); err != nil {
			log.Printf("self-update off: %v", err)
		} else {
			// only to a binary that runs the probe: a server rolled back to before the probe keeps
			// the probe on its own version instead of replacing it with one that cannot run
			up.Verify = func(ctx context.Context, path string) (string, error) {
				out, err := exec.CommandContext(ctx, path, "probe", "version").Output()
				return string(out), err
			}
		}
	}
	t := time.NewTicker(hostclient.UpdateEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-served:
			return fmt.Errorf("socket: %w", err)
		case <-t.C:
			if up == nil {
				continue
			}
			if sv, err := serverVersion(ctx, c.Server); err != nil {
				log.Printf("server version: %v", err)
			} else if err := up.Maybe(ctx, sv); err != nil {
				log.Printf("self-update failed: %v", err)
			}
		}
	}
}

// serverVersion asks the server its version: every response names it.
func serverVersion(ctx context.Context, server string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/healthz", nil)
	if err != nil {
		return "", err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	return res.Header.Get(hostclient.VersionHeader), nil
}

func newUpdater(c hostSettings, current string) (*hostclient.Updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return nil, err
	}
	return &hostclient.Updater{
		Server: c.Server, Client: &http.Client{Timeout: 2 * time.Minute}, Current: current, Exe: exe,
		OS: runtime.GOOS, Arch: runtime.GOARCH, Now: time.Now,
		Verify: func(ctx context.Context, path string) (string, error) {
			out, err := exec.CommandContext(ctx, path, "version").Output()
			return string(out), err
		},
		Exec: func(path string) error {
			log.Printf("updated: restarting as %s", path)
			return syscall.Exec(path, os.Args, os.Environ())
		},
	}, nil
}

// addr is the listen address: all interfaces on $PORT, default 8080.
func addr(getenv func(string) string) string {
	port := getenv("PORT")
	if port == "" {
		port = "8080"
	}
	return net.JoinHostPort(getenv("LISTEN_HOST"), port) // LISTEN_HOST: one address; default all
}

// version is the commit this binary was built from (buildCommit), else Coolify's SOURCE_COMMIT, else
// the VCS revision Go stamped, else "dev".
func version(getenv func(string) string) string {
	if buildCommit != "" {
		return buildCommit
	}
	if v := getenv("SOURCE_COMMIT"); v != "" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value
			}
		}
	}
	return "dev"
}

// runVAPIDKeys generates a P-256 VAPID key pair and prints the three server environment
// variables needed to enable Web Push notifications.
func runVAPIDKeys(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("vapid-keys", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	subject := fs.String("subject", "mailto:alerts@example.com", "VAPID subject URI (mailto:... or https://...)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pub, priv, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return err
	}
	if _, err := webpush.ParseVAPID(pub, priv, *subject); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "VAPID_PUBLIC_KEY=%s\nVAPID_PRIVATE_KEY=%s\nVAPID_SUBJECT=%s\n", pub, priv, *subject)
	return err
}

// leaseDir is the RAM directory the host syncs its broker leases into, or "" for none: the one
// HOST_BROKER_SECRETS_DIR names (made 0700 if missing); a devbox's /run/devbox-secrets when it
// exists; on any other Linux host $XDG_RUNTIME_DIR/intelligence-creds (the user's tmpfs, made
// 0700). macOS keeps one login per provider in its Keychain, so it leases nothing by default.
func leaseDir(c hostSettings, goos string, getenv func(string) string) (string, error) {
	if c.BrokerDir == "" {
		return "", nil
	}
	if c.brokerDirNamed {
		return c.BrokerDir, mkdirPrivate(c.BrokerDir)
	}
	if st, err := os.Lstat(c.BrokerDir); err == nil && st.IsDir() {
		return c.BrokerDir, nil
	}
	run := getenv("XDG_RUNTIME_DIR")
	if goos != "linux" || run == "" || !filepath.IsAbs(run) {
		return "", nil
	}
	dir := filepath.Join(run, "intelligence-creds")
	return dir, mkdirPrivate(dir)
}

// mkdirPrivate makes dir 0700 if it is missing, and refuses a symlink or a file in its place.
func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

// shellQuote quotes s for sh, so a binary path with spaces or quotes runs as written.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
