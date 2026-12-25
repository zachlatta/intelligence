//go:build !linux

package testcapacity

import (
	"context"
	"io"
	"os/exec"
)

func limitedPackage(context.Context, *exec.Cmd, int64, io.Writer) (int, bool) {
	return 0, false
}
