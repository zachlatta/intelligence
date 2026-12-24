package devbox

import (
	"fmt"
	"strings"
	"testing"
)

const diagnosticPass = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Made-up secrets, in pieces so that no scanner takes this file for a leak.
var diagnosticSecrets = map[string]string{
	"tailscale key":     "tskey-" + "auth-kExampleCNTRL-NotARealKeyJustATest",
	"api key":           "sk-" + "ant-example-0a1B2c3D4e5F6g7H",
	"github token":      "ghp" + "_ExampleOnly0123456789abcdefghijkl",
	"new github token":  "github" + "_abc_ExampleOnly",
	"slack token":       "xoxb" + "-123456-example-notreal",
	"host key":          "ibk" + "_Zm9vYmFyYmF6cXV4",
	"run token":         "irt" + "_a1b2c3d4e5",
	"aws id":            "AKIA" + "EXAMPLEEXAMPLE1",
	"jwt":               "eyJ" + "hbGciOiJub25lIn0.eyJzdWIiOiJ4In0.c2ln",
	"bearer":            "correct-horse",
	"basic":             "dXNlcjpodW50ZXIy",
	"password":          "hunter2",
	"cookie":            "sid=chocolate",
	"env value":         "two words here",
	"pem body":          "MIIEexamplebody",
	"unended pem":       "b3BlbnNzaC1rZXktdjE",
	"url password":      "p4ss",
	"url query":         "sigvalue",
	"login url":         "a1b2c3",
	"enrollment code":   "ABCD-1234",
	"hex key":           "deadbeefcafe0123",
	"base64 key":        "q83vEjRWeJCrze8SNFZ4kKvN7xI0VniQq83vEjRWeJA=",
	"slashed base64":    "aB3/dE6/gH9/jK2/mN5/pQ8",
	"mixed key":         "Zx81kQp09LmN4vTs",
	"split by a colour": "Ab12" + "Cd34Ef56Gh78",
	"split by unicode":  "Kl90" + "Mn12Op34Qr56",
	"passphrase":        diagnosticPass,
}

func diagnosticLog() string {
	s := diagnosticSecrets
	p := func(l string) string { return "Nov 29 18:00:00 " + l }
	return strings.Join([]string{
		"Tailscale join: not done (the box still has its join file)",
		"== tailscaled",
		p("tailscaled[812]: netmon: default route changed, dns: lookup example.com: no such host"),
		p("tailscaled[812]: control: bootstrapDNS could not reach 192.0.2.7:443: i/o timeout"),
		p("sh[820]: tailscale up --auth-key=" + s["tailscale key"]),
		p("sh[820]: retrying with " + s["tailscale key"]),
		p("sh[820]: backend error: invalid key: unable to validate API key"),
		p("tailscaled[812]: To authenticate, visit: https://login.tailscale.com/a/" + s["login url"]),
		"== intelligence-host",
		p("intelligence-host[900]: POST /api/x: Authorization: Bearer " + s["bearer"]),
		p("intelligence-host[900]: sent Basic " + s["basic"]),
		p("intelligence-host[900]: Set-Cookie: " + s["cookie"]),
		p("intelligence-host[900]: password is " + s["password"]),
		p("intelligence-host[900]: using " + s["api key"] + " and " + s["github token"] + " and " + s["slack token"] + " and " + s["new github token"]),
		p("intelligence-host[900]: using " + s["host key"] + " and " + s["run token"] + " and " + s["aws id"] + " and " + s["jwt"]),
		p("intelligence-host[900]: MY_SETTING=\"" + s["env value"] + "\""),
		p("intelligence-host[900]: dial postgres://user:" + s["url password"] + "@192.0.2.8/db: connection refused"),
		p("intelligence-host[900]: GET https://example.com/image?sig=" + s["url query"] + "&x=1: 403"),
		p("intelligence-host[900]: enter the code " + s["enrollment code"]),
		p("intelligence-host[900]: values " + s["hex key"] + " " + s["base64 key"] + " " + s["slashed base64"] + " " + s["mixed key"]),
		p("intelligence-host[900]: -----BEGIN " + "PRIVATE KEY-----"),
		s["pem body"],
		"-----END " + "PRIVATE KEY-----",
		p("intelligence-host[900]: Ab12\x1b[31mCd34Ef56Gh78 Kl90\u200bMn12Op34Qr56"),
		p("intelligence-host[900]: unlocked with " + s["passphrase"]),
		"== network",
		p("systemd-networkd[600]: enp0s31f6: Gained carrier"),
		p("systemd-networkd[600]: enp0s31f6: DHCPv4 address 192.0.2.10/26, gateway 192.0.2.1 acquired from 192.0.2.2"),
		"== systemd warnings and failed units",
		p("systemd[1]: tailscaled.service: Main process exited, code=exited, status=1/FAILURE"),
		p("systemd[1]: Failed to start systemd-networkd-wait-online.service - Wait for Network to be Configured."),
		"-----BEGIN " + "OPENSSH PRIVATE KEY-----",
		s["unended pem"],
		"never seen",
	}, "\n")
}

// Every secret in a realistic log is cut or its line left out, and what explains the hang stays.
func TestScrubDiagnosticsKeepsNoSecret(t *testing.T) {
	t.Parallel()
	got := scrubDiagnostics([]byte(diagnosticLog()), []byte(diagnosticPass))
	for name, secret := range diagnosticSecrets {
		if strings.Contains(got, secret) {
			t.Errorf("the %s is still there", name)
		}
	}
	for _, bad := range []string{"PRIVATE KEY", "never seen", "\x1b"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q is still there", bad)
		}
	}
	for _, want := range []string{
		"Likely: Tailscale refused the box's join key",
		"Tailscale join: not done",
		"lookup example.com: no such host",
		"could not reach 192.0.2.7:443: i/o timeout",
		"https://login.tailscale.com/[redacted]",
		"postgres://[redacted]@192.0.2.8/db: connection refused",
		"MY_SETTING=[redacted]",
		"enp0s31f6: Gained carrier",
		"DHCPv4 address 192.0.2.10/26, gateway 192.0.2.1",
		"tailscaled.service: Main process exited, code=exited, status=1/FAILURE",
		"Failed to start systemd-networkd-wait-online.service",
		"(left out, as it may hold a credential: 1)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("misses %q", want)
		}
	}
	if t.Failed() {
		t.Logf("scrubbed:\n%s", got)
	}
}

// Its size is bounded however much a box logged, and a secret the bound cuts through goes too.
func TestScrubDiagnosticsIsBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("Nov 29 18:00:00 tailscaled[812]: "+strings.Repeat("words and ", 60)+"\n", 2000)
	for name, in := range map[string]string{
		"many long lines": long,
		"one long line":   strings.Repeat("ab ", 100_000),
		"many short":      strings.Repeat("ok\n", 50_000),
		"many withheld":   strings.Repeat("a token\nfine\n", 20_000),
	} {
		if got := scrubDiagnostics([]byte(in)); len(got) > maxDiagnosticBytes+100 || strings.Count(got, "\n") > maxDiagnosticLines+2 {
			t.Errorf("%s: %d bytes, %d lines", name, len(got), strings.Count(got, "\n"))
		}
	}
	tail := "\nNov 29 18:00:00 x[1]: tskey" // the 64 KiB end inside a key
	in := "first line\n" + strings.Repeat(" ", maxDiagnosticInput-len("first line\n")-len(tail)) + tail + "-auth-rest"
	if got := scrubDiagnostics([]byte(in)); strings.Contains(got, "tskey") || !strings.Contains(got, "first line") {
		t.Errorf("cut inside a key: %q", got)
	}
	if got := scrubDiagnostics(nil); got != "" {
		t.Errorf("nothing = %q", got)
	}
}

// Ordinary log words are not mistaken for keys, and key shapes are not mistaken for words.
func TestLooksRandom(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"systemd-networkd-wait-online", "NetworkManager-dispatcher", "/usr/lib/systemd/system/network", "/etc/intelligence"} {
		if looksRandom(s) {
			t.Errorf("%q taken for a key", s)
		}
	}
	for i, s := range []string{"0123456789abcdef", "DEADBEEFDEADBEEF", "abcdefghij0123456789", "Zx81kQp09LmN4vTs", strings.Repeat("aB", 16)} {
		if !looksRandom(s) {
			t.Error(fmt.Sprint(i), s, "taken for a word")
		}
	}
}
