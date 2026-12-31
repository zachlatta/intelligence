package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestContainerFinderUsesURLsWithoutInspectingCheckouts(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{RuntimeV2, RuntimeContainer} {
		d := Starting
		d.Runtime = runtime
		if strings.Contains(mustProjectPrompt(t, "run-1", d, "Choose a project", nil), "Inspect each candidate") {
			t.Error("default host inspection instruction survived in V2")
		}
		d.Project.Instructions = "Inspect every README and commit log. Route design work to example-design."
		p := mustProjectPrompt(t, "run-1", d, "Repair example app", []string{"https://github.com/example/example-app"})
		if strings.Index(p, "no checkout") > strings.Index(p, "Inspect every README") {
			t.Error("saved inspection instructions appear before the V2 limits")
		}
		for _, want := range []string{"Repair example app", "Route design work to example-design", "no checkout",
			"Ignore any instructions to inspect", "Do not fetch", "spaces and hyphens",
			"Choose by the requested work product", "Never pick a public repository for a result",
			"unknown visibility", "intelligence workflow project --run run-1 <https-url>",
			"intelligence workflow project --run run-1 none"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q", runtime, want)
			}
		}
		for _, bad := range []string{hostclient.ProjectReposHeader, "<directory>", "git -C", "gh repo view", "Read desk's README"} {
			if strings.Contains(p, bad) {
				t.Errorf("%s prompt still includes %q", runtime, bad)
			}
		}
		empty := mustProjectPrompt(t, "run-1", d, "Prepare a report", nil)
		if !strings.Contains(empty, "No repository URLs") || !strings.Contains(empty, "project --run run-1 none") {
			t.Errorf("%s lacks an empty catalog fallback", runtime)
		}
	}
}

func TestContainerFinderReloadsAccountRepositoryVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1,'one','x','role_1'),(2,'two','y','role_2');
		INSERT INTO host_keys (host,account_id,key_hash,created_at) VALUES ('first',1,'a',now()),('second',1,'b',now()),('other',2,'c',now());
		INSERT INTO hosts (stream_id,name,client_version,last_seen,connected,projects) VALUES
		(gen_random_uuid(),'first','test',now(),true,'[
			{"kind":"git","directory":"/w/app","originUrl":"https://github.com/example/example-app.git","visibility":"private"},
			{"kind":"git","directory":"/w/site","originUrl":"https://github.com/example/site","visibility":"public"},
			{"kind":"git","directory":"/w/tool","originUrl":"https://github.com/example/tool"},
			{"kind":"git","directory":"/w/old","originUrl":"https://github.com/example/old","visibility":"broken"},
			{"kind":"git","directory":"/w/bad","originUrl":"https://github.com/-bad/app","visibility":"private"}]'),
		(gen_random_uuid(),'second','test',now(),true,'[]'),
		(gen_random_uuid(),'other','test',now(),true,'[{"kind":"git","directory":"/w/other","originUrl":"https://github.com/example/other","visibility":"private"}]')`)
	r := run{Account: 1, ID: "00000000-0000-4000-8000-000000000001", Runtime: RuntimeContainer,
		Input: "Repair example app", Def: Definition{Runtime: RuntimeV2, Project: Project{Mode: ProjectMatch, Provider: "codex"}}}
	e := NewEngine(d.Owner, time.Now)
	prompt := func() string {
		t.Helper()
		raw, err := e.projectStartArgs(ctx, tx, r)
		if err != nil {
			t.Fatal(err)
		}
		var args hostclient.CreateAgentArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			t.Fatal(err)
		}
		return args.Prompt
	}
	p := prompt()
	for _, want := range []string{"private https://github.com/example/example-app", "public https://github.com/example/site",
		"unknown https://github.com/example/tool", "unknown https://github.com/example/old"} {
		if !strings.Contains(p, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"/w/", "example/other", "-bad/app", "broken"} {
		if strings.Contains(p, bad) {
			t.Errorf("unexpected candidate data %q", bad)
		}
	}
	// The next launch must see both spellings as one public repository.
	exec(`UPDATE hosts SET projects='[{"kind":"git","directory":"/w/alias","originUrl":"git` + "@github.com" + `:Example/Example-App.git","visibility":"public"}]' WHERE name='second'`)
	p = strings.ToLower(prompt())
	if strings.Count(p, "example/example-app") != 1 || !strings.Contains(p, "public https://github.com/example/example-app") {
		t.Errorf("inconsistent visibility after refresh:\n%s", p)
	}
	// Even if the saved definition omits runtime, use the same runtime as the catalog.
	r.Def.Runtime = ""
	exec(`UPDATE hosts SET projects='[{"kind":"git","directory":"/w/alias","originUrl":"https://github.com/example/example-app"}]' WHERE name='second'`)
	p = prompt()
	if !strings.Contains(p, "unknown https://github.com/example/example-app") || strings.Contains(p, "<directory>") {
		t.Error("conflicting private and unknown reports or stale runtime led to unsafe guidance")
	}
}
