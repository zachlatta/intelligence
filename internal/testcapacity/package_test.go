package testcapacity

import (
	"strings"
	"testing"
)

func TestPackageFallback(t *testing.T) {
	h := newHost(t)
	for _, tc := range []struct{ name, env string }{
		{"no-tools", "PATH=" + h.bin},
		{"no-manager", "DBUS_SESSION_BUS_ADDRESS=unix:path=" + h.bin + "/absent"},
	} {
		p := h.start(tc.name, []string{"--package", "/bin/sh", "-c", `echo "$GOFLAGS $INTELLIGENCE_TEST_CAPACITY_HELD $1"; exit 17`, "sh", "$HOME"}, helperEnv+"="+asCommand, tc.env, "GOFLAGS=-run=TestExample -p=9")
		p.wantExit(17)
		p.wantSaid("-run=TestExample -p=9 -p=2 1 $HOME")
		if out := p.finalOutput(); strings.Contains(out, "exceeded") {
			t.Fatal(out)
		}
	}
}

func TestPackageInvalidLimit(t *testing.T) {
	h := newHost(t)
	for _, value := range []string{"0", "-1", "max", "512M", "999999999999999999"} {
		p := h.start(value, []string{"--package", "/bin/sh", "-c", "exit 17"}, helperEnv+"="+asCommand, "INTELLIGENCE_TEST_PACKAGE_MIB="+value, "PATH="+h.bin)
		p.wantExit(2)
		p.wantSaid("INTELLIGENCE_TEST_PACKAGE_MIB", "positive")
	}
	full := h.start("suite", []string{"/bin/sh", "-c", `echo "flags=$GOFLAGS.";exit 11`}, helperEnv+"="+asCommand, "INTELLIGENCE_TEST_PACKAGE_MIB=invalid", "GOFLAGS=-p=7")
	full.wantExit(11)
	full.wantSaid("flags=-p=7.")
}
