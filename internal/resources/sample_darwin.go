package resources

import (
	"context"
	"time"
)

// Sample reads the host now with macOS's tools. It has no pressure, cgroups or OOM counter.
func (r *Reader) Sample(now time.Time) Sample {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return r.sampleDarwin(now, func(name string, args ...string) string { return runTool(ctx, name, args...) })
}
