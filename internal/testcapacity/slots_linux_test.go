//go:build linux

package testcapacity

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCgroupMemoryLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, tc := range []struct {
		name    string
		content string
		want    uint64
	}{
		{"numeric limit", "8589934592\n", 8 << 30},
		{"unlimited max", "max\n", 0},
		{"empty", "", 0},
		{"garbage", "not-a-number\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := cgroupMemoryLimit(p); got != tc.want {
				t.Errorf("cgroupMemoryLimit(%q) = %d, want %d", tc.content, got, tc.want)
			}
		})
	}
	if got := cgroupMemoryLimit(filepath.Join(dir, "missing")); got != 0 {
		t.Errorf("missing file = %d, want 0", got)
	}
}
