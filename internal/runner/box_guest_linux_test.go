//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBoxGuestSetup(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "")
	c.relay = "127.0.0.1:25347"
	dir, err := c.preparePersonal(t.Context())
	if err != nil || dir != c.home() {
		t.Fatalf("setup %s %v", dir, err)
	}
	if _, err = os.Stat(filepath.Join(c.IO, GatewayName)); !os.IsNotExist(err) {
		t.Fatal("guest gateway token")
	}
	if got := gitT(t, dir, "-c", "include.path="+filepath.Join(dir, ".gitconfig"), "ls-remote", "--get-url", "https://github.com/acme/lib"); got != "http://"+c.relay+"/git/acme/lib" {
		t.Fatal(got)
	}
}
