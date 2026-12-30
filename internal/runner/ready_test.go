package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBotReadinessPoll(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		bot   bool
		phase string
		age   time.Duration
		want  time.Duration
	}{
		{true, PhaseStarting, 3 * time.Second, 25 * time.Millisecond},
		{true, PhaseStarting, 15 * time.Second, 200 * time.Millisecond},
		{true, PhaseCloning, time.Second, 200 * time.Millisecond},
		{false, PhaseStarting, time.Second, 200 * time.Millisecond},
	} {
		if got := readyPoll(tc.bot, tc.phase, tc.age); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

// exitedEngine is a container that exited at once, leaving output.
type exitedEngine struct {
	Engine
	logs string
}

func (exitedEngine) Running(context.Context, string) (bool, error) { return false, nil }

func (e exitedEngine) Logs(ctx context.Context, _ string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		return "", errors.New("docker logs with no deadline")
	}
	return e.logs, nil
}

// The container's output becomes the run's error, readable with SQL: a token in it is redacted,
// and reading it is bounded in time even when the caller's context is not.
func TestWaitReadyRedactsTheContainersOutput(t *testing.T) {
	tok := "igt_" + strings.Repeat("a", 43)
	m := &Manager{cfg: HostConfig{Engine: exitedEngine{logs: "proxy http://run:" + tok + "@gw refused\n"}, ReadyTimeout: time.Minute}}
	r := &run{dir: t.TempDir(), st: state{RunID: "run", Container: "ir-x"}}
	_, err := m.waitReady(t.Context(), r)
	if err == nil || !strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "aaaaa") {
		t.Fatalf("err = %v", err)
	}
}

// A container that exits before its runner reports says why: the last of its output, so the run's error names the cause rather than only that it exited.
func TestWaitReadyNamesWhyTheContainerExited(t *testing.T) {
	m := &Manager{cfg: HostConfig{Engine: exitedEngine{logs: "starting\nintelligence-runtime-env: INTELLIGENCE_GATEWAY_URL is set without INTELLIGENCE_RUN_TOKEN\n"},
		ReadyTimeout: time.Minute}}
	r := &run{dir: t.TempDir(), st: state{RunID: "run", Container: "ir-x"}}
	_, err := m.waitReady(t.Context(), r)
	if err == nil || !strings.Contains(err.Error(), "the run container exited before it was ready") ||
		!strings.Contains(err.Error(), "INTELLIGENCE_GATEWAY_URL is set without INTELLIGENCE_RUN_TOKEN") {
		t.Fatalf("err = %v", err)
	}
}

func TestExitTail(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"\n\n":                   "",
		"one\n":                  "one",
		"a\nb\nc\nd\ne\nf\n":     "c / d / e / f",
		"x\r\n  y  \r\n\n":       "x / y",
		strings.Repeat("z", 900): strings.Repeat("z", 500),
	} {
		if got := exitTail(in, 4, 500); got != want {
			t.Errorf("exitTail(%q) = %q, want %q", in, got, want)
		}
	}
}
