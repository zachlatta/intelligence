// Package testgate runs the tests that a change needs a browser or a Docker daemon for (make test-host).
package testgate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

type gate struct {
	root   string
	gitEnv []string // nil inherits the developer's Git settings
	getenv func(string) string
	docker func() bool
	run    func(command) error
	out    io.Writer
}

type command struct {
	args, env []string
	pkg       string   // internal package whose driver results must appear in the JSON stream
	docker    []string // or, for real Docker tests, these results
}

// TestHostSelectorsMatchDrivers checks these lists against the test sources.
var webTests = []string{
	"TestBrowserNetworkChanged", "TestBulkReplyBrowser", "TestCaptureAdmissionOverridesDemo",
	"TestCaptureLowDiskQueueDemo", "TestCredentialsPageBrowser", "TestMCPAgentTokenBrowser",
	"TestMCPAppBrowser", "TestMCPCreationCardsBrowser", "TestMCPEmbedApprovalBrowser", "TestMCPScheduleApprovalBrowser",
	"TestMCPSignoffBrowser", "TestOwnerReviewBrowser", "TestStrictPagesBrowser", "TestV2SignoffBrowser",
	"TestWaitingQueueDemoScreenshot", "TestWhatsNewShot", "TestWorkflowPrefillBrowser",
}

var dockerTests = []string{
	"TestDockerServiceIsConfined", "TestDockerOutputIsBounded", "TestDockerRemovesOnlyAnUnusedImage",
	"TestDockerPostgresNeedsEachCapability", "TestEnvironmentOnDocker", "TestEnvironmentRestartBeforeUpdateOnDocker", "TestAReplacedHostClientOnDocker",
	"TestTryOnDocker", "TestSavedSetupOnDocker", "TestOwnChecksOnDocker", "TestStandbyOnDocker",
}

// webDockerTests need internal/web's test server and database beside the Docker daemon.
var webDockerTests = []string{"TestBotGateOnDocker", "TestBotTranscriptOnDocker", "TestRunTranscriptOnDocker"}

// botGateCode is what runs a container bot's gate or saves a container's transcripts outside internal/runner: a change to it needs
// webDockerTests too.
var botGateCode = []string{
	"internal/cli/sqlcli.go", "internal/fleet/bot_transcript.go", "internal/hostclient/bot_containers.go",
	"internal/hostclient/bot_transcript.go", "internal/hostclient/bots.go", "internal/hostclient/container_transcript.go",
	"internal/hostclient/run_transcript.go", "internal/fleet/run_transcript.go", "internal/runcreds/runcreds.go",
	"internal/secretbroker/broker.go", "internal/secretbroker/pdw.go", "internal/web/bot_containers.go",
	"internal/web/bot_gate_docker_test.go", "internal/web/bot_transcript.go", "internal/web/bot_transcript_docker_test.go",
	"internal/web/run_transcript.go", "internal/web/run_transcript_docker_test.go",
	"internal/web/run_credentials.go",
}

// Run from the checkout root with the Go flags shared by the Makefile's test targets.
func Run(flags []string) error {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stdout, run: execute,
		docker: func() bool { return exec.Command("docker", "info").Run() == nil }}
	return g.check(flags)
}

func (g gate) check(flags []string) error {
	// runnerEnv sets both mount points on every V2 run. V1 checks also
	// have a gate SHA, and a run ID alone does not imply a container.
	v2 := g.getenv("INTELLIGENCE_RUNNER_IO") == "/run/intelligence/sock" &&
		g.getenv("INTELLIGENCE_RUNNER_WORK") == "/work" && g.getenv("INTELLIGENCE_RUN_ID") != ""
	localPG := v2 && !g.docker()
	browser, runner, botGate, diffErr := g.hostTests()
	if botGate && (localPG || (!v2 && !g.docker())) {
		why := "internal/runner changed"
		if !runner {
			why = "a container bot's gate code changed"
		}
		if diffErr != nil {
			why = diffErr.Error() + ". Cannot rule out internal/runner changes"
		}
		if v2 {
			return fmt.Errorf("%s. Real Docker tests cannot run in this V2 container without Docker. Please land this change with a V1 run", why)
		}
		return fmt.Errorf("%s. Real Docker tests require a working Docker daemon (docker info failed)", why)
	}
	if diffErr != nil {
		fmt.Fprintf(g.out, "%v. Running both browser and Docker tests.\n", diffErr)
	} else if !browser && !botGate {
		fmt.Fprintln(g.out, "No host-only browser or Docker tests needed for these changes.")
		return nil
	}
	if browser {
		if err := g.run(command{args: []string{"make", "node_modules/.installed"}}); err != nil {
			return err
		}
	}

	var err error
	if browser {
		env := []string{"BOT_CHAT_MCP_APP_BROWSER=1", "INTELLIGENCE_WEB_GROUPS=1"}
		if localPG {
			env = append(env, "INTELLIGENCE_TEST_PG_LOCAL=1")
		}
		err = errors.Join(
			g.goTest(flags, command{pkg: "web", env: env}, webTests),
			g.goTest(flags, command{pkg: "web/browsertest", env: env}, nil),
		)
	}
	docker := []string{"INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS=1"}
	if runner {
		err = errors.Join(err, g.goTest(flags, command{pkg: "runner", env: docker, docker: dockerTests}, dockerTests))
	}
	if botGate {
		err = errors.Join(err, g.goTest(flags, command{pkg: "web", env: docker, docker: webDockerTests}, webDockerTests))
	}
	return err
}

// Each package needs its own selector and evidence.
func (g gate) goTest(flags []string, c command, tests []string) error {
	c.args = []string{"scripts/with-test-postgres", "--package", "go", "test"}
	if g.getenv("TEST_DATABASE_URL") != "" {
		c.args[0] = "scripts/with-test-capacity"
	}
	c.args = append(c.args, flags...)
	// Override inherited selectors even for unrestricted runs.
	run := ""
	if len(tests) > 0 {
		run = "^(" + strings.Join(tests, "|") + ")$"
	}
	c.args = append(c.args, "-run="+run, "-skip=", "-list=", "-count=1", "-json", "./internal/"+c.pkg)
	fmt.Fprintln(g.out, strings.Join(c.args, " "))
	return g.run(c)
}

func execute(c command) error {
	cmd := exec.Command(c.args[0], c.args[1:]...)
	cmd.Env = append(os.Environ(), c.env...)
	cmd.Stderr = os.Stderr
	if c.pkg == "" {
		cmd.Stdout = os.Stdout
		return cmd.Run()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	evidence := c.verify(stdout, os.Stdout)
	return errors.Join(cmd.Wait(), evidence)
}
