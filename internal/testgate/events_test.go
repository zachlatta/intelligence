package testgate

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func event(pkg, test, action, output string) string {
	return fmt.Sprintf("{\"Package\":\"github.com/zachlatta/intelligence/internal/%s\",\"Test\":%q,\"Action\":%q,\"Output\":%q}\n", pkg, test, action, output)
}

func TestBrowserEvidence(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("internal/web/base.go", "changed")
	tests := f.host(browsers)
	netPass := event("web/browsertest", "TestBrowserNetworkChanged", "pass", "")
	auditPass := event("web/browsertest", "TestAuditBrowser", "pass", "")
	bothPass := netPass + auditPass
	bt := tests[0]
	if err := bt.verify(strings.NewReader(bothPass), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{netPass, auditPass, strings.Replace(bothPass, "pass", "skip", 1)} {
		if err := bt.verify(strings.NewReader(in), &bytes.Buffer{}); err == nil {
			t.Fatal("accepted missing browser driver")
		}
	}
	for _, reason := range []string{"uv not available", "playwright/chromium unavailable", "no Chrome found"} {
		in := bothPass + event("web/browsertest", "TestDemoBrowser", "output", reason) + event("web/browsertest", "TestDemoBrowser", "skip", "")
		if err := bt.verify(strings.NewReader(in), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "TestDemoBrowser") {
			t.Fatalf("accepted browser skip for %q: %v", reason, err)
		}
	}
	for _, reason := range []string{"DEMO_OUT not set", "LOW_DISK_DEMO_OUT or DEMO_CHROME not set"} {
		in := bothPass + event("web/browsertest", "TestCaptureLowDiskQueueDemo", "output", reason) + event("web/browsertest", "TestCaptureLowDiskQueueDemo", "skip", "")
		if err := bt.verify(strings.NewReader(in), &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDockerEvidence(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.docker = true
	f.write("internal/runner/base.go", "changed")
	c := f.host(runner, gates)[0]
	var in string
	for _, name := range []string{"TestDockerServiceIsConfined", "TestDockerOutputIsBounded", "TestDockerPostgresNeedsEachCapability", "TestEnvironmentRestartBeforeUpdateOnDocker", "TestTryOnDocker", "TestSavedSetupOnDocker", "TestOwnChecksOnDocker", "TestAReplacedHostClientOnDocker", "TestBoxDiscardOnDocker"} {
		in += event("runner", name, "pass", "")
	}
	if err := c.verify(strings.NewReader(in), &bytes.Buffer{}); err == nil {
		t.Fatal("accepted missing Docker tests")
	}
	const nft = "this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): nft -c -f -: permission denied"
	const registry = "set INTELLIGENCE_REGISTRY_TEST=1 to pull an image and remove it"
	const offline = "Docker's own bridge cannot reach the internet, so the refusals below would prove nothing"
	for name, why := range map[string]string{"TestDockerRemovesOnlyAnUnusedImage": registry, "TestEnvironmentOnDocker": nft} {
		why = "    environment_docker_test.go:123: " + why + "\n"
		in += event("runner", name, "output", why) + event("runner", name, "skip", "")
	}
	const spare = "TestStandbyOnDocker"
	if err := c.verify(strings.NewReader(in), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), spare) {
		t.Fatalf("missing standby result was not reported: %v", err)
	}
	for why, allowed := range map[string]bool{
		"needs a pinned local runner image": true, nft: true, offline: false, registry: false,
		"no Docker: daemon unavailable": false, "needs a pinned local runner image: malformed": false,
	} {
		skip := event("runner", spare, "output", "    standby_docker_test.go:15: "+why+"\n") + event("runner", spare, "skip", "")
		var log bytes.Buffer
		if err := c.verify(strings.NewReader(in+skip), &log); (err == nil) != allowed || !strings.Contains(log.String(), "SKIP runner/"+spare) {
			t.Errorf("standby skip %q: %v, %s", why, err, log.String())
		}
	}
	in += event("runner", spare, "pass", "")
	var out bytes.Buffer
	if err := c.verify(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SKIP", "INTELLIGENCE_REGISTRY_TEST", "INTELLIGENCE_NETFW_NFT"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in %q", want, out.String())
		}
	}
	for _, tc := range []struct {
		from, to string
		allowed  bool
	}{
		{nft, offline, true},
		{nft, "this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): docker version --format: daemon unavailable", false},
		{nft, registry, false},
		{registry, nft, false},
		{registry, offline, false},
		{registry, "no image to pull and remove: docker: command not found", false},
	} {
		err := c.verify(strings.NewReader(strings.Replace(in, tc.from, tc.to, 1)), &out)
		if (err == nil) != tc.allowed {
			t.Errorf("replacing %q with %q: %v", tc.from, tc.to, err)
		}
	}
	own := "TestOwnChecksOnDocker"
	for why, allowed := range map[string]bool{nft: true, offline: false, "no Docker: daemon unavailable": false} {
		skipped := event("runner", own, "output", "    environment_docker_test.go:123: "+why+"\n") + event("runner", own, "skip", "")
		err := c.verify(strings.NewReader(strings.Replace(in, event("runner", own, "pass", ""), skipped, 1)), &out)
		if (err == nil) != allowed {
			t.Errorf("%s skipped with %q: %v", own, why, err)
		}
	}
	in = strings.Replace(in, "this host cannot fence run networks", "no Docker", 1)
	if err := c.verify(strings.NewReader(in), &out); err == nil {
		t.Fatal("accepted no Docker")
	}
}

func TestBotGateDockerEvidence(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.docker = true
	f.write("internal/runner/bot_gate.go", "changed")
	c := f.host(runner, gates)[1]
	const name = "TestBotGateOnDocker"
	other := event("web", "TestBotTranscriptOnDocker", "pass", "") + event("web", "TestRunTranscriptOnDocker", "pass", "") + event("web", "TestShellOnDocker", "pass", "") + event("web", "TestPersonalBoxOnDocker", "pass", "")
	if err := c.verify(strings.NewReader(other+event("web", name, "pass", "")), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for why, allowed := range map[string]bool{
		"this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): nft -c -f -: permission denied":        true,
		"this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): docker version --format: no daemon":    false,
		"this host may not pull the runtime image (INTELLIGENCE_BOT_GATE_IMAGE): docker pull --quiet: denied": true,
		"no Docker: exit status 1": false,
	} {
		in := other + event("web", name, "output", "    bot_gate_docker_test.go:12: "+why+"\n") + event("web", name, "skip", "")
		var out bytes.Buffer
		if err := c.verify(strings.NewReader(in), &out); (err == nil) != allowed || !strings.Contains(out.String(), "SKIP web/"+name) {
			t.Errorf("skipped with %q: %v, printed %q", why, err, out.String())
		}
	}
}
