package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// eachFieldChanged calls test once for each field in base, however deep, with a copy of base in which
// only that field differs. Every field of base has to be set, or what it holds would be passed over.
func eachFieldChanged[S any](t *testing.T, base S, test func(path string, changed S)) {
	t.Helper()
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var walk func(v reflect.Value, path string, visit func(string, reflect.Value))
	walk = func(v reflect.Value, path string, visit func(string, reflect.Value)) {
		switch {
		case v.Kind() == reflect.Pointer || v.Kind() == reflect.Slice:
			if v.IsNil() || v.Kind() == reflect.Slice && v.Len() == 0 {
				t.Fatalf("%s is not set in the test's base", path)
			}
			if v.Kind() == reflect.Pointer {
				walk(v.Elem(), path, visit)
				return
			}
			for i := range v.Len() {
				walk(v.Index(i), path, visit)
			}
		case v.Type() == reflect.TypeFor[time.Time]() || v.Kind() != reflect.Struct:
			visit(path, v)
		default:
			for i := range v.NumField() {
				walk(v.Field(i), path+"."+v.Type().Field(i).Name, visit)
			}
		}
	}
	count := 0
	walk(reflect.ValueOf(&base), "", func(string, reflect.Value) { count++ })
	for n := range count {
		var changed S
		if err := json.Unmarshal(raw, &changed); err != nil {
			t.Fatal(err)
		}
		i, at := 0, ""
		walk(reflect.ValueOf(&changed), "", func(path string, v reflect.Value) {
			if i++; i != n+1 {
				return
			}
			at = path
			switch {
			case v.Kind() == reflect.String:
				v.SetString(v.String() + "x")
			case v.Kind() == reflect.Bool:
				v.SetBool(!v.Bool())
			case v.CanInt():
				v.SetInt(v.Int() + 1)
			case v.CanFloat():
				v.SetFloat(v.Float() + 1)
			default:
				moment, ok := v.Interface().(time.Time)
				if !ok {
					t.Fatalf("%s: no change for a %s", path, v.Type())
				}
				v.Set(reflect.ValueOf(moment.Add(time.Millisecond)))
			}
		})
		test(at, changed)
	}
}

func fullStep() workflow.Step {
	return workflow.Step{ID: "ok", Kind: workflow.KindSignoff, Title: "Sign off", Instructions: "Ask.", RequireHumanSignoff: true}
}

// Whatever an update can change of a workflow, the review names: what is not shown is approved unseen.
func TestProposalChangesShowEveryFieldOfAWorkflow(t *testing.T) {
	t.Parallel()
	base := workflow.WorkflowState{Name: "Digest", Description: "Daily.", Version: 1, Definition: workflow.Definition{
		Priority: "normal", Host: "host-1", Trigger: workflow.TriggerTask, APITrigger: true,
		Email:     &workflow.EmailFilter{From: []string{"a@example.com"}, To: "b", Subject: "c", Words: "d", Without: "e", Attachment: true, Replies: "new"},
		VoiceMemo: &workflow.VoiceMemoFilter{Title: "a", Words: "b", Without: "c"},
		Project: workflow.Project{Mode: "match", Directory: "/w/app", Routes: []workflow.ProjectRoute{{Keys: []string{"k"}, Directory: "/w/app", Slug: "s"}},
			TreeSource: &workflow.ProjectTreeSource{Directory: "/w/app", Path: "tree.md"}, ModelGroup: "g", Provider: "p", Model: "m", Thinking: "t", ServiceTier: "s", Instructions: "i"},
		Orchestrator: workflow.Orchestrator{ModelGroup: "g", Provider: "p", Model: "m", Thinking: "t", ServiceTier: "s", Instructions: "i"},
		Steps:        []workflow.Step{fullStep()},
		Runtime:      "v2", Driver: workflow.DriverDirect,
		Direct: &workflow.DirectCodingConfig{
			Builder:            &workflow.DirectModelConfig{ModelGroup: "g", Provider: "p", Model: "m", Thinking: "t", ServiceTier: "s"},
			Reviewer:           &workflow.DirectModelConfig{ModelGroup: "g", Provider: "p", Model: "m", Thinking: "t", ServiceTier: "s"},
			MaxCheckRetries:    2,
			MaxReviewSendBacks: 1,
			BuildTokenCap:      10_000_000,
			ReviewTokenCap:     5_000_000,
			Checks:             []runner.GateCheck{{Name: "test-unit", Run: "make test-unit", Required: true, Heavy: false, Timeout: time.Minute}},
		},
		Signoff: "always", PDW: "read", Secrets: []string{"acme/KEY"},
		Resources: &workflow.ContainerResources{CPUs: 2, MemoryMB: 1024, DiskGB: 5},
	}}
	eachFieldChanged(t, base, func(path string, changed workflow.WorkflowState) {
		if path == ".Version" { // approval counts it
			return
		}
		if len(proposalChanges(&base, &changed)) == 0 {
			t.Errorf("a change of only %s is not shown", path)
		}
	})
}

// A step that comes or goes takes its need of a person's own sign-off with it.
func TestProposalChangesShowTheHumanSignoffOfAStepAddedOrRemoved(t *testing.T) {
	t.Parallel()
	with, without := &workflow.WorkflowState{}, &workflow.WorkflowState{}
	with.Definition.Steps = []workflow.Step{fullStep()}
	for name, c := range map[string][]proposalChange{"added": proposalChanges(without, with), "removed": proposalChanges(with, without)} {
		if len(c) != 1 || !strings.Contains(c[0].Before+c[0].After, "browser sign-off") {
			t.Errorf("%s: %+v, want its need of a browser sign-off", name, c)
		}
	}
}

func TestScheduleChangesShowEveryFieldOfASchedule(t *testing.T) {
	t.Parallel()
	every, most, at := 3600, 5, time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	base := schedule.Snapshot{Name: "Digest", WorkflowID: "w", WorkflowName: "Digest", Input: "Look.", Host: "host-1", Repo: "/w/app",
		Model: schedule.Model{ModelGroup: "g", Provider: "p", Model: "m", Thinking: "t"}, Cron: "0 9 * * 0", Timezone: "UTC", EverySeconds: &every, RunAt: &at,
		Overlap: "skip", QueuePriority: "normal", CatchUpSeconds: 3600, MaxRuns: &most, ExpiresAt: &at, Source: "s", RunsMayEnd: true, Status: "active", Revision: 1}
	eachFieldChanged(t, base, func(path string, changed schedule.Snapshot) {
		switch path {
		case ".WorkflowName", ".Status", ".Revision": // no patch sets them
			return
		}
		if len(scheduleChanges(&base, &changed)) == 0 {
			t.Errorf("a change of only %s is not shown", path)
		}
	})
	base.EverySeconds, base.RunAt = nil, nil
	sunday := base
	sunday.Cron = "0 9 * * 7" // in words, the same
	if len(scheduleChanges(&base, &sunday)) != 1 {
		t.Error("another cron expression for the same time is not shown")
	}
}

// Both pages that approve a group show each workflow's one change, whichever setting it is of.
func TestGroupUpdatePagesShowASettingChangedAlone(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	v1 := func() workflow.Definition {
		d := groupWorkflow(f.repos[0], "Do it.")
		d.Steps = append(d.Steps, workflow.Step{ID: "ok", Kind: workflow.KindSignoff, Title: "Sign off", Instructions: "Ask."})
		return d
	}
	v2 := func() workflow.Definition {
		d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/acme/app"})
		d.Runtime, d.Host = "v2", ""
		return d
	}
	cases := []struct {
		name, label, after string
		base               func() workflow.Definition
		change             func(d *workflow.Definition)
	}{
		{"By API", "API trigger", "true", v1, func(d *workflow.Definition) { d.APITrigger = true }},
		{"By person", "Step “Sign off”: requires a browser sign-off", "true", v1, func(d *workflow.Definition) { d.Steps[1].RequireHumanSignoff = true }},
		{"In runtime", "Runtime", "paseo", v1, func(d *workflow.Definition) { d.Runtime = workflow.RuntimePaseo }},
		{"With policy", "Sign-off policy", "always", v2, func(d *workflow.Definition) { d.Signoff = "always" }},
		{"With PDW", "PDW access", "write", v2, func(d *workflow.Definition) { d.PDW = workflow.PDWWrite }},
		{"With secret", "Secrets", "acme/STRIPE_KEY", v2, func(d *workflow.Definition) { d.Secrets = []string{"acme/STRIPE_KEY"} }},
	}
	var ids []string
	var items []map[string]any
	for _, c := range cases {
		rec := call(t, f.h, http.MethodPost, "/api/workflows", wfBody(t, c.name, c.base()), sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", c.name, rec.Code, rec.Body)
		}
		var made struct{ ID string }
		decodeBotBody(t, rec.Body.Bytes(), &made)
		d := c.base()
		c.change(&d)
		ids = append(ids, made.ID)
		items = append(items, map[string]any{"workflowId": made.ID, "baseVersion": 1, "workflow": json.RawMessage(wfBody(t, c.name, d))})
	}
	_, token := mintMCP(t, f.h)
	var filed proposedAnswer
	decodeBotBody(t, []byte(mcpOK(t, f.h, token, "propose_mutation", f.request(items...))), &filed)
	page := get(t, f.h, "/workflow-proposals/"+filed.ID, nil).Body.String()
	embed := call(t, anon(f.h), http.MethodGet, "/embed/workflow-proposals/"+filed.ID+"?token="+extractEmbedToken(t, filed.EmbedURL), "", nil).Body.String()
	for i, c := range cases {
		for surface, item := range map[string]string{
			"page":  between(t, page, `data-group-item="`+ids[i]+`"`, `</section>`),
			"embed": between(t, embed, `<p class="substance-wf">`+c.name, `</ul>`),
		} {
			if !strings.Contains(item, c.label) || !strings.Contains(item, c.after) {
				t.Errorf("%s of %q does not show %s as %s: %s", surface, c.name, c.label, c.after, item)
			}
		}
		if surface := between(t, page, `data-group-item="`+ids[i]+`"`, `</section>`); !strings.Contains(surface, "1 changed") {
			t.Errorf("page of %q does not count 1 change", c.name)
		}
	}
}
