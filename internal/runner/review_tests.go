package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// TestObservation begins an invocation before starting Go. Finishing it never
// infers the invocation's identity from a time window, agent or test name.
type TestObservation struct {
	Attempt string      `json:"attempt"`
	Exit    string      `json:"exit,omitempty"`
	Report  *TestReport `json:"report,omitempty"`
}

// Only the agent environment in this repository. Mechanical checks, the
// checkout and the system Go installation are unaffected.
func reviewGoPath(c *Config, env []string) ([]string, func()) {
	noop := func() {}
	if !strings.EqualFold(strings.TrimSuffix(strings.TrimSuffix(c.Repo, "/"), ".git"), "https://github.com/zachlatta/intelligence") {
		return env, noop
	}
	dir, err := os.MkdirTemp(c.Work, ".review-go-")
	if err != nil {
		return env, noop
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	const script = `#!/bin/sh
if [ "$1" = test ] && [ -n "$INTELLIGENCE_AGENT_SOCK" ] && [ -n "$INTELLIGENCE_RUNNER_WORK" ]; then
  for arg do
    case "$arg" in
      -c|-c=*|-list*|-bench*|-fuzz*|-args|-json=false|--*) exec /usr/local/go/bin/go "$@" ;;
    esac
  done
  exec /usr/local/bin/intelligence runner review-go "$@"
fi
exec /usr/local/go/bin/go "$@"
`
	if os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0700) != nil {
		cleanup()
		return env, noop
	}
	return withEnv(env, "PATH="+dir+":"+envOf(env, "PATH")), cleanup
}

// ReviewGo is called inside the run only. Remove our PATH entry before
// executing Go so programs invoked by a test do not report nested fixtures.
func ReviewGo(ctx context.Context, args []string) int {
	env := os.Environ()
	paths := strings.Split(os.Getenv("PATH"), ":")
	paths = slices.DeleteFunc(paths, func(p string) bool { return strings.HasPrefix(p, os.Getenv(EnvWork)+"/.review-go-") })
	if os.Setenv("PATH", strings.Join(paths, ":")) != nil {
		return 1
	}
	client := selfClient(env)
	client.Timeout = 2 * time.Second
	return reviewTests(ctx, "", args, os.Environ(), client, "http://agent/api/workflow-runs/"+os.Getenv(EnvRunID)+"/test-attempts", os.Stdout, os.Stderr)
}

func reviewTests(ctx context.Context, dir string, args, env []string, client *http.Client, url string, stdout, stderr io.Writer) int {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	obs := TestObservation{Attempt: fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])}
	send := func() bool {
		b, _ := json.Marshal(obs)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == 200
	}
	raw := slices.Contains(args, "-json") || slices.Contains(args, "-json=true")
	verbose := slices.Contains(args, "-v") || slices.Contains(args, "-v=true")
	enabled := send()
	if enabled && !raw {
		args = slices.Insert(args, 1, "-json")
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stderr = dir, env, os.Stdin, stderr
	var scan goEvidence
	cmd.Stdout = stdout
	var finish func()
	if enabled && raw {
		cmd.Stdout = io.MultiWriter(stdout, &scan)
	} else if enabled {
		reader, writer := io.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); renderGo(reader, stdout, &scan, verbose) }()
		cmd.Stdout = writer
		finish = func() { _ = writer.Close(); <-done }
	}
	err := cmd.Run()
	if finish != nil {
		finish()
	}
	if enabled {
		report := scan.report(MaxReportedTests)
		obs.Report = &report
		obs.Exit = GatePass
		if err != nil {
			obs.Exit = GateFail
		}
		send()
	}
	return goExit(err, stderr)
}

func goExit(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	fmt.Fprintln(stderr, err)
	return 1
}

// Plain Go callers still get package summaries and failure diagnostics, never
// a verbose dump of passing tests. Keep a bounded tail for each active test.
func renderGo(r io.Reader, out io.Writer, scan *goEvidence, verbose bool) {
	type logKey struct{ pkg, test string }
	logs := map[logKey]*tailBuffer{}
	finish := func(key logKey, failed bool) {
		if log := logs[key]; failed && log != nil {
			fmt.Fprint(out, log.String())
		}
		delete(logs, key)
	}
	lines := bufio.NewScanner(r)
	lines.Buffer(nil, maxEvent)
	for lines.Scan() {
		var e goEvent
		if json.Unmarshal(lines.Bytes(), &e) != nil {
			scan.state = "unknown"
			fmt.Fprintln(out, lines.Text())
			continue
		}
		scan.event(e)
		if verbose || e.Action == "build-output" {
			fmt.Fprint(out, e.Output)
			continue
		}
		key := logKey{e.Package, e.Test}
		switch e.Action {
		case "output":
			if e.Test == "" && (strings.HasPrefix(e.Output, "ok  \t"+e.Package+"\t") || strings.HasPrefix(e.Output, "?   \t"+e.Package+"\t")) {
				fmt.Fprint(out, e.Output)
				continue
			}
			if strings.HasPrefix(e.Output, "===") {
				continue
			}
			if logs[key] == nil && len(logs) < 256 {
				logs[key] = &tailBuffer{max: 16 << 10}
			}
			if log := logs[key]; log != nil {
				log.WriteString(e.Output)
			}
		case "fail", "pass", "skip":
			if e.Test == "" {
				// A crash can end the package without ending its tests.
				// Show their tails before the package summary.
				for k := range logs {
					if k.pkg == e.Package && k.test != "" {
						finish(k, e.Action == "fail")
					}
				}
			}
			finish(key, e.Action == "fail")
		}
	}
	// An interrupted stream may have no package result either.
	for key := range logs {
		finish(key, true)
	}
	if lines.Err() != nil {
		scan.state = "truncated"
		_, _ = io.Copy(io.Discard, r)
	}
}
