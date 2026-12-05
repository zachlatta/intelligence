package runner

import (
	"context"
	"strings"
	"testing"
	"time"
)

// exitedEngine is a container that exited at once, leaving output.
type exitedEngine struct {
	Engine
	logs string
}

func (exitedEngine) Running(context.Context, string) (bool, error) { return false, nil }

func (e exitedEngine) Logs(context.Context, string) (string, error) { return e.logs, nil }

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
