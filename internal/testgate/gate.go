// Package testgate runs the repository's host and full-suite checks.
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
	pkg       string // internal package whose driver results must appear in the JSON stream
}

// TestHostSelectorsMatchDrivers checks these lists against the test sources.
var webTests = []string{
	"TestBotChatApprovalCardsBrowser", "TestBotChatMCPAppApprovalBrowser",
	"TestBotChatSecretSignoffBrowser", "TestBotChatWaitingCardsBrowser",
	"TestBrowserNetworkChanged", "TestBulkReplyBrowser", "TestCaptureAdmissionOverridesDemo",
	"TestCaptureLowDiskQueueDemo", "TestCredentialsPageBrowser", "TestMCPAgentTokenBrowser",
	"TestMCPAppBrowser", "TestMCPEmbedApprovalBrowser", "TestMCPScheduleApprovalBrowser",
	"TestMCPSignoffBrowser", "TestV2SignoffBrowser", "TestWaitingQueueDemoScreenshot",
	"TestWhatsNewShot", "TestWorkflowPrefillBrowser",
}

var dockerTests = []string{
	"TestDockerServiceIsConfined", "TestDockerOutputIsBounded", "TestDockerRemovesOnlyAnUnusedImage",
	"TestDockerPostgresNeedsEachCapability", "TestEnvironmentOnDocker", "TestTryOnDocker", "TestSavedSetupOnDocker",
	"TestOwnChecksOnDocker",
}

// Run from the checkout root with the Go flags shared by the Makefile's test targets.
func Run(mode string, flags []string) error {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stdout, run: execute,
		docker: func() bool { return exec.Command("docker", "info").Run() == nil }}
	return g.check(mode, flags)
}

func (g gate) check(mode string, flags []string) error {
	// runnerEnv sets both mount points on every V2 run. V1 checks also
	// have a gate SHA, and a run ID alone does not imply a container.
	v2 := g.getenv("INTELLIGENCE_RUNNER_IO") == "/run/intelligence/sock" &&
		g.getenv("INTELLIGENCE_RUNNER_WORK") == "/work" && g.getenv("INTELLIGENCE_RUN_ID") != ""
	suite := mode == "suite"
	localPG := v2 && !g.docker()
	if suite && !localPG {
		return g.run(command{args: []string{"make", "test-docker"}})
	}

	browser, runner, diffErr := g.hostTests()
	if runner && (localPG || (!v2 && !g.docker())) {
		why := "internal/runner changed"
		if diffErr != nil {
			why = diffErr.Error() + ". Cannot rule out internal/runner changes"
		}
		if v2 {
			return fmt.Errorf("%s. Real Docker tests cannot run in this V2 container without Docker. Please land this change with a V1 run", why)
		}
		return fmt.Errorf("%s. Real Docker tests require a working Docker daemon (docker info failed)", why)
	}
	if suite {
		fmt.Fprintln(g.out, "There is no Docker daemon available in this V2 container and no Docker build is running. Running the full Go suite with local Postgres 18.")
	} else if diffErr != nil {
		fmt.Fprintf(g.out, "%v. Running both browser and Docker tests.\n", diffErr)
	} else if !browser && !runner {
		fmt.Fprintln(g.out, "No host-only browser or Docker tests needed for these changes. Every package runs in suite.")
		return nil
	}
	if suite || browser {
		if err := g.run(command{args: []string{"make", "node_modules/.installed"}}); err != nil {
			return err
		}
	}

	if suite {
		return g.goTest(flags, "", nil, "INTELLIGENCE_TEST_PG_LOCAL=1")
	}

	var err error
	if browser {
		env := []string{"BOT_CHAT_MCP_APP_BROWSER=1", "INTELLIGENCE_WEB_GROUPS=1"}
		if localPG {
			env = append(env, "INTELLIGENCE_TEST_PG_LOCAL=1")
		}
		err = errors.Join(
			g.goTest(flags, "web", webTests, env...),
			g.goTest(flags, "web/browsertest", nil, env...),
		)
	}
	if runner {
		err = errors.Join(err, g.goTest(flags, "runner", dockerTests, "INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS=1"))
	}
	return err
}

// Each package needs its own selector and evidence. Only the V2 suite
// takes full capacity and runs every package against local Postgres.
func (g gate) goTest(flags []string, pkg string, tests []string, env ...string) error {
	c := command{args: []string{"scripts/with-test-postgres"}, env: env, pkg: pkg}
	if pkg != "" {
		if g.getenv("TEST_DATABASE_URL") != "" {
			c.args[0] = "scripts/with-test-capacity"
		}
		c.args = append(c.args, "--package")
	}
	c.args = append(c.args, "go", "test")
	c.args = append(c.args, flags...)
	// Override inherited selectors even for unrestricted runs.
	run := ""
	if len(tests) > 0 {
		run = "^(" + strings.Join(tests, "|") + ")$"
	}
	c.args = append(c.args, "-run="+run, "-skip=", "-list=", "-count=1")
	if pkg == "" {
		c.args = append(c.args, "./...")
	} else {
		c.args = append(c.args, "-json", "./internal/"+pkg)
	}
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
