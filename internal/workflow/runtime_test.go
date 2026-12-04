package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

// A definition's runtime is optional: "" and "paseo" run on V1 (Paseo), "container" is refused
// until V2 is enabled, and anything else is not a runtime.
func TestDefinitionRuntimeAcceptsOnlyPaseoForNow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtime, want, err string
	}{
		{"", RuntimePaseo, ""},
		{RuntimePaseo, RuntimePaseo, ""},
		{RuntimeContainer, "", "container runtime not enabled yet"},
		{"docker", "", `runtime "docker"`},
	} {
		d := Starting
		d.Host = "host-1"
		d.Runtime = tc.runtime
		err := d.Validate()
		if tc.err == "" {
			if err != nil {
				t.Errorf("runtime %q: %v", tc.runtime, err)
			}
			if got := d.EffectiveRuntime(); got != tc.want {
				t.Errorf("runtime %q: effective %q, want %q", tc.runtime, got, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("runtime %q: error %v, want %q", tc.runtime, err, tc.err)
		}
	}
}

// A definition saved before runtimes existed has no runtime key, and one that names none still
// serializes without one: V1 definitions are unchanged byte for byte.
func TestDefinitionRuntimeIsOmittedWhenUnset(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(Starting)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"runtime"`) {
		t.Fatalf("unset runtime serialized: %s", raw)
	}
	var d Definition
	if err := json.Unmarshal([]byte(`{"runtime":"paseo"}`), &d); err != nil || d.Runtime != RuntimePaseo {
		t.Fatalf("runtime = %q, %v", d.Runtime, err)
	}
}
