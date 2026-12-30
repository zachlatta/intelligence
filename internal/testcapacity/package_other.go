//go:build !linux

package testcapacity

import (
	"context"
	"io"
	"os/exec"
)

func limitedPackage(ctx context.Context, cmd *exec.Cmd, _ int64, stderr io.Writer) int {
	return run(ctx, cmd, stderr, nil)
}

func packageWorker(context.Context, []string, io.Writer) int {
	return 2
}

func suitePriority(context.Context) error { return nil }
