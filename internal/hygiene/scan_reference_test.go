package hygiene

import (
	"math/rand"
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// scanEveryLine is Scan without the literal prefilter: every check on every line.
func scanEveryLine(path string, data []byte) []Finding {
	var out []Finding
	for i, line := range strings.Split(string(data), "\n") {
		add := func(rule, match string) { out = append(out, Finding{path, i + 1, rule, match}) }
		for _, loc := range ipv4.FindAllStringIndex(line, -1) {
			if loc[0] > 0 && (line[loc[0]-1] == '.' || isDigit(line[loc[0]-1])) ||
				loc[1] < len(line) && (isDigit(line[loc[1]]) || line[loc[1]] == '.' && loc[1]+1 < len(line) && isDigit(line[loc[1]+1])) {
				continue
			}
			addr, err := netip.ParseAddr(line[loc[0]:loc[1]])
			if err != nil {
				continue
			}
			for _, p := range private {
				if p.Contains(addr) {
					add("private-ip", line[loc[0]:loc[1]])
					break
				}
			}
		}
		for _, r := range rules {
			for _, m := range r.re.FindAllStringSubmatch(line, -1) {
				if r.ok == nil || !r.ok(m) {
					add(r.name, m[0])
				}
			}
		}
	}
	return out
}

// The prefilter only skips work: on lines built from every rule's samples, near misses and
// case variants, in random orders and splits, Scan finds what checking every line finds.
func TestScanMatchesEveryLineScan(t *testing.T) {
	t.Parallel()
	pieces := []string{
		"10.1" + ".2.3", "172.20" + ".0.5:80", "192.168" + ".1.20", "100.101" + ".102.103", "1.2.3.4.5",
		"v1.8.15", "0.0.0.0", "203.0.113.1", "fd7a:115c" + ":a1e0::1", "FD7A:115C" + ":A1E0::2",
		"host.tail1234" + ".ts" + ".net", "X.TS" + ".NET", "a.tS" + ".Net/", "a.t\u017f" + ".net", ".network",
		"/home" + "/zach", "/home/someone", "/Users" + "/zach/x", "/users/x",
		"zach" + "@hackclub.com", "someone@example.com", "a@b", "x" + "@y.co.uk",
		"-----BEGIN OPENSSH " + "PRIVATE KEY-----", "-----BEGIN PUBLIC KEY-----",
		"ghp" + "_0123456789abcdefghijABCDEFGHIJ012345", "github" + "_pat_0123456789abcdefghijABCDEFGHIJ_",
		"sk-ant" + "-api03-abcdefghijklmnopqrstuv", "xoxb" + "-1234567890-abcdefghij", "AKIA" + "ABCDEFGHIJKLMNOP",
		"eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghij", "eyJ", "gh", "@",
		" ", "  ", ".", "\n", "\n", "\n", "\t", "word", "1", "9.", ".9", "",
	}
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 60; n++ {
		var b strings.Builder
		for k := rng.Intn(12); k >= 0; k-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		data := []byte(b.String())
		if got, want := Scan("f", data), scanEveryLine("f", data); !reflect.DeepEqual(got, want) {
			t.Fatalf("Scan(%q) = %v, want %v", data, got, want)
		}
	}
}
