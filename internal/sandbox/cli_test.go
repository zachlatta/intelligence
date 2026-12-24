package sandbox

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// `intelligence sandbox exec` stays the provider command hosts were set up with: it runs the
// binary named after -- on the host (in place of itself), so a missing one fails as a shell would,
// and with nothing to run it prints its usage.
func TestExecIsAPassThrough(t *testing.T) {
	t.Parallel()
	getenv := func(string) string { return "" }
	var out, errb bytes.Buffer
	if code := CLI(context.Background(), []string{"exec"}, getenv, nil, &out, &errb, nil, nil); code != 2 || !strings.Contains(errb.String(), "usage") {
		t.Fatalf("exec with nothing to run = %d %q", code, errb.String())
	}
	errb.Reset()
	kept := func(env, args []string) (int, string, bool) { return 9, "", args[0] == "kept-cli" }
	if code := CLI(context.Background(), []string{"exec", "--", "kept-cli"}, getenv, nil, &out, &errb, nil, kept); code != 9 {
		t.Errorf("a CLI the leased runner takes = %d, want its 9", code)
	}
	declined := func([]string, []string) (int, string, bool) { return 0, "why not", false }
	if code := CLI(context.Background(), []string{"exec", "--", "intelligence-no-such-provider-cli"}, getenv, nil, &out, &errb, nil, declined); code != 127 || !strings.Contains(errb.String(), "why not") {
		t.Errorf("a CLI it declines = %d, %q; want it started as usual, and why", code, errb.String())
	}
	if code := CLI(context.Background(), []string{"exec", "--", "intelligence-no-such-provider-cli"}, getenv, nil, &out, &errb, nil, nil); code != 127 {
		t.Fatalf("exec of a missing binary = %d %q", code, errb.String())
	}
	for _, retired := range []string{"probe", "list", "setup-paseo"} {
		if code := CLI(context.Background(), []string{retired}, getenv, nil, &out, &errb, nil, nil); code != 2 {
			t.Errorf("%s = %d, want unknown command", retired, code)
		}
	}
}
