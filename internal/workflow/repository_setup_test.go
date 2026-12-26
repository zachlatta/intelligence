package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

// The built-in setup workflow is a V2 workflow that parses, names no host, always waits for Zach's
// own approval before it lands, and tells its agents the commands and links the setup turns on.
func TestRepositorySetupWorkflow(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(RepositorySetup)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse = %v", err)
	}
	if !d.IsV2() || d.Runtime != RuntimeContainer || d.Project.Mode != ProjectMatch || d.Host != "" || d.SignoffPolicy() != "always" || len(d.Secrets) != 0 {
		t.Fatalf("definition %+v", d)
	}
	if _, err := checkName(RepositorySetupName); err != nil {
		t.Fatal(err)
	}
	land, sign := d.Index(LandStepID), d.Index("signoff")
	if land != len(d.Steps)-1 || sign < 0 || sign > land || !d.Steps[sign].RequireHumanSignoff || len(gatesBefore(d, land)) == 0 ||
		landReturnStep(d, land, gatesBefore(d, land)) != "build" {
		t.Fatalf("steps %+v", d.Steps)
	}
	v := Vars{Run: "run-1", Input: "Set up github.com/example/demo", Repo: "https://github.com/example/demo", Branch: "wf-x"}
	prompt := mustOrchestratorPrompt(t, RepositorySetupName, d, v)
	if strings.Contains(d.Orchestrator.Instructions, "{{") {
		t.Error("the standing instructions are not filled, so a placeholder there is shown as it is")
	}
	if !strings.Contains(prompt, "conversation with Zach") {
		t.Error("the orchestrator is not told it is a conversation")
	}
	build := mustStepMessage(t, d, d.Index("build"), v)
	for _, want := range []string{"intelligence environment check", "intelligence environment try", "Exit 3", ".intelligence/environment.yaml", ".intelligence/gates.yaml",
		"/proxy-secrets?repo=https://github.com/example/demo#repos", "--secret", "never write a value",
		"noexec", "only the work folder is writable", "TMPDIR: /work/tmp", "mkdir -p /work/tmp", `INTELLIGENCE_TEST_CAPACITY_DIR="$TMPDIR/`} {
		if !strings.Contains(build, want) {
			t.Errorf("the build step lacks %q", want)
		}
	}
	if land := mustStepMessage(t, d, land, v); !strings.Contains(land, "intelligence workflow land") || !strings.Contains(land, "intelligence environment try") {
		t.Error("the land step does not say how it lands")
	}
}

func TestRepositoryIn(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Set up github.com/Example/Demo.":                               "github.com/example/demo",
		"set up https://github.com/example/demo.git please":             "github.com/example/demo",
		"git@" + "github.com:example/demo.git":                          "github.com/example/demo",
		"github.com/example/demo, like https://github.com/example/demo": "github.com/example/demo",
		"github.com/example/demo and github.com/example/other":          "",
		"notgithub.com/example/demo":                                    "",
		"set up demo":                                                   "",
		"https://github.com/example":                                    "",
	} {
		if got := repositoryIn(in); got != want {
			t.Errorf("repositoryIn(%q) = %q, want %q", in, got, want)
		}
	}
}
