package workflow

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// A V2 workflow names its sign-off policy (none, risk or always; empty is risk). A V1 workflow
// cannot: its sign-off steps stay as they are.
func TestDefinitionSignoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtime, signoff, want, err string
	}{
		{RuntimeV2, "", signoff.PolicyRisk, ""},
		{RuntimeV2, signoff.PolicyNone, signoff.PolicyNone, ""},
		{RuntimeV2, signoff.PolicyRisk, signoff.PolicyRisk, ""},
		{RuntimeV2, signoff.PolicyAlways, signoff.PolicyAlways, ""},
		{RuntimeV2, "sometimes", "", `signoff "sometimes"`},
		{"", "", "", ""},
		{RuntimeV1, signoff.PolicyRisk, "", "a sign-off policy needs the V2 runtime"},
		{"", signoff.PolicyNone, "", "a sign-off policy needs the V2 runtime"},
	} {
		d := Starting
		d.Host = "host-1"
		d.Runtime = tc.runtime
		d.Signoff = tc.signoff
		err := d.Validate()
		if tc.err == "" {
			if err != nil {
				t.Errorf("%s/%q: %v", tc.runtime, tc.signoff, err)
			}
			if got := d.SignoffPolicy(); got != tc.want {
				t.Errorf("%s/%q: policy %q, want %q", tc.runtime, tc.signoff, got, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s/%q: error %v, want %q", tc.runtime, tc.signoff, err, tc.err)
		}
	}
}
