package testgate

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// A demo may skip because its DEMO_CHROME setting is unset.
var browserDependency = regexp.MustCompile(`(?i)uv not available|playwright|\bchrom(e|ium)\b`)

// Require an actual browser driver in each package and account for every
// real-Docker test the command names. Package success alone includes skipped tests.
func (c command) verify(in io.Reader, out io.Writer) error {
	required := map[string]bool{}
	switch {
	case len(c.docker) > 0:
		for _, test := range c.docker {
			required[c.pkg+"/"+test] = true
		}
	case c.pkg == "web/browsertest":
		required["web/browsertest/TestAuditBrowser"] = true
		required["web/browsertest/TestBrowserNetworkChanged"] = true
	}
	var problems []error
	var skips []string
	logs := map[string][]string{}
	scan := bufio.NewScanner(in)
	// go test splits large output into events. Allow longer lines from
	// the database wrapper and drain the pipe even on a read error.
	scan.Buffer(nil, 1024*1024)
	for scan.Scan() {
		var e struct{ Package, Test, Action, Output string }
		if json.Unmarshal(scan.Bytes(), &e) != nil {
			fmt.Fprintln(out, scan.Text())
			continue
		}
		if e.Test == "" {
			fmt.Fprint(out, e.Output)
			continue
		}
		pkg := strings.TrimPrefix(e.Package, "github.com/zachlatta/intelligence/internal/")
		key := pkg + "/" + e.Test
		switch e.Action {
		case "output":
			if !strings.HasPrefix(e.Output, "===") && !strings.Contains(e.Output, "--- SKIP:") {
				logs[key] = append(logs[key], e.Output)
			}
		case "pass":
			if required[key] {
				fmt.Fprintln(out, "PASS", key)
			}
			delete(required, key)
			delete(logs, key)
		case "fail":
			fmt.Fprintln(out, "FAIL", key, strings.Join(logs[key], ""))
			delete(logs, key)
		case "skip":
			reason := strings.TrimSpace(strings.Join(logs[key], ""))
			delete(logs, key)
			if len(c.docker) > 0 {
				skips = append(skips, "SKIP "+key+" "+reason)
				if optionalDockerSkip(key, reason) {
					delete(required, key)
				}
			}
			if len(c.docker) == 0 && (pkg == "web" || pkg == "web/browsertest") && browserDependency.MatchString(reason) {
				problems = append(problems, fmt.Errorf("browser test skipped: %s %s", key, reason))
			}
		}
	}
	if err := scan.Err(); err != nil {
		_, _ = io.Copy(io.Discard, in)
		problems = append(problems, err)
	}
	for _, skip := range skips {
		fmt.Fprintln(out, skip)
	}
	for key := range required {
		problems = append(problems, fmt.Errorf("required test did not pass: %s", key))
	}
	return errors.Join(problems...)
}

// Check the final skip diagnostic, not a phrase anywhere in earlier logs.
func optionalDockerSkip(key, log string) bool {
	reason := log
	if i := strings.LastIndex(log, ".go:"); i >= 0 {
		_, reason, _ = strings.Cut(log[i:], ": ")
	}
	const noFence = "this host cannot fence run networks (INTELLIGENCE_NETFW_NFT): nft -c -f -: "
	switch key {
	case "runner/TestBoxDiscardOnDocker":
		return reason == "needs a pinned local runner image"
	case "runner/TestStandbyOnDocker":
		return reason == "needs a pinned local runner image" || strings.HasPrefix(reason, noFence)
	case "web/TestBotGateOnDocker", "web/TestBotTranscriptOnDocker", "web/TestRunTranscriptOnDocker", "web/TestShellOnDocker", "web/TestPersonalBoxOnDocker":
		return strings.HasPrefix(reason, noFence) || strings.HasPrefix(reason, "this host may not pull the runtime image (INTELLIGENCE_BOT_GATE_IMAGE): ")
	case "runner/TestDockerRemovesOnlyAnUnusedImage":
		return reason == "set INTELLIGENCE_REGISTRY_TEST=1 to pull an image and remove it" ||
			reason == "no image to pull and remove: the host has it already" ||
			reason == "no image to pull and remove: the registry is unavailable"
	case "runner/TestEnvironmentOnDocker", "runner/TestEnvironmentRestartBeforeUpdateOnDocker", "runner/TestTryOnDocker", "runner/TestSavedSetupOnDocker", "runner/TestOwnChecksOnDocker", "runner/TestAReplacedHostClientOnDocker":
		return strings.HasPrefix(reason, noFence) ||
			(key == "runner/TestEnvironmentOnDocker" && reason == "Docker's own bridge cannot reach the internet, so the refusals below would prove nothing")
	}
	return false
}
