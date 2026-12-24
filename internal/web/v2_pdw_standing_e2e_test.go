package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Standing full PDW end to end, by the owner's own requests and each run's own route (its relay, the
// gateway, the secret broker and a fake PDW): with it on, a new V2 run whose workflow names no pdw
// calls a connected tool that writes and files a proposal, as its orchestrator is told; one that
// names read or none, one a stricter grant decides for, and one from before keep what they had, and
// are told that; every one still reads start-here. Turned off, the run is refused both again on its
// next request. A broker that predates it admits a run as read, and the run is told and gets read.
func TestV2StandingFullPDWEndToEnd(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	ctx := t.Context()
	def := func(pdw string) workflow.Definition {
		d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
		d.PDW = pdw
		return d
	}
	wfs := map[string]string{"default": g.workflow("Default", def("")), "read": g.workflow("Reader", def(workflow.PDWRead)),
		"none": g.workflow("None", def(workflow.PDWNone)), "stricter": g.workflow("Stricter", def(""))}
	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT account_id FROM workflows WHERE id = $1`, wfs["default"]).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if err := ch.broker.PutRoot(ctx, acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.Grant(ctx, acct, "owner", secretbroker.GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: wfs["stricter"], Access: "read"}); err != nil {
		t.Fatal(err)
	}
	// decide is the owner's change in PDW settings, on what it shows now.
	decide := func(method string, body map[string]any) secretbroker.StandingPDWRead {
		t.Helper()
		b, _ := json.Marshal(body)
		rec := call(t, g.h, method, "/api/pdw/standing-read", string(b), sameOriginFetch)
		var out secretbroker.StandingPDWRead
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, b, rec.Code, rec.Body)
		}
		return out
	}
	review, err := ch.admin.StandingPDWRead(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	start := func(names ...string) map[string]string {
		t.Helper()
		runs := map[string]string{}
		for _, n := range names {
			runs[n] = g.start(wfs[n], "Tell the example channel")
		}
		g.pass()
		g.deliver()
		for n, run := range runs {
			if st, _, _ := g.run(run); st != workflow.Running {
				t.Fatalf("the %s run is %s, want running", n, st)
			}
		}
		return runs
	}
	// expect checks what run reaches through its own route, and with told, what its orchestrator
	// was told it has.
	expect := func(when, run string, full bool, told string) {
		t.Helper()
		if code, body, _ := g.pdwCall(run, "skills__skill_read", startHereCall); code != http.StatusOK || !strings.Contains(body, "End of start-here.") {
			t.Errorf("%s: start-here: %d %s", when, code, body)
		}
		for _, tool := range []string{"example_chat__send_message", "propose_mutation"} {
			code, body, typ := g.pdwCall(run, tool, `{}`)
			if full && code != http.StatusOK || !full && (code != http.StatusForbidden || typ != "intelligence_forbidden") {
				t.Errorf("%s: %s: %d %s %s, want full access %v", when, tool, code, typ, body, full)
			}
		}
		if p := g.orchestratorPrompt(run); !strings.Contains(p, "PDW in this V2 run: its agents have "+told) {
			t.Errorf("%s: the orchestrator is not told %q", when, told)
		}
	}

	decide(http.MethodPost, map[string]any{"confirm": true, "review_token": review.ReviewToken})
	early := start("default")["default"]
	expect("standing read alone", early, false, "read-only access")

	review, err = ch.admin.StandingPDWRead(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	s := decide(http.MethodPost, map[string]any{"access": "full", "confirm": true, "review_token": review.FullReviewToken})
	runs := start("default", "read", "none", "stricter")
	expect("full access", runs["default"], true, "full access, read and write")
	expect("a workflow that names read", runs["read"], false, "read-only access")
	expect("a stricter grant", runs["stricter"], false, "read-only access")
	expect("a run from before", early, false, "read-only access")
	if a := g.createArgs(runs["none"]); strings.Join(a.Routes, ",") != "ssh" || strings.Contains(g.orchestratorPrompt(runs["none"]), "PDW in this V2 run") {
		t.Errorf("a workflow that names none has PDW: routes %v", a.Routes)
	}
	ch.older.Store(true)
	older := start("default")["default"]
	if p := g.orchestratorPrompt(older); !strings.Contains(p, "its agents have read-only access") {
		t.Error("a run an older broker admitted is told it has more than read")
	}

	decide(http.MethodDelete, map[string]any{"access": "full", "grant_id": s.GrantID})
	expect("turned off", runs["default"], false, "full access, read and write")

	// Each use is the run's own: PDW answered its child, named for the run, and the gateway's
	// record and the broker's refusals name the run.
	wrote := 0
	for _, c := range ch.pdw.answered() {
		if tool, child, _ := strings.Cut(c, " "); tool == "propose_mutation" || tool == "example_chat__send_message" {
			if !strings.HasPrefix(child, "intelligence-run-"+runs["default"]+"-") {
				t.Errorf("PDW answered %s for another run", c)
			}
			wrote++
		}
	}
	if wrote != 2 {
		t.Errorf("PDW answered %d writes, want the full run's two", wrote)
	}
	if n := g.count(`SELECT count(*) FROM secret_events WHERE run_id = $1 AND kind = 'deny' AND secret_name = 'pdw'`, runs["default"]); n != 2 {
		t.Errorf("%d refusals recorded for the run, want the two after it was turned off", n)
	}
	if n := g.count(`SELECT count(*) FROM secret_requests WHERE run_id = $1 AND by_default AND access = 'read' AND admitted_access = 'write'`, runs["default"]); n != 1 {
		t.Error("the run's request does not record the access it was admitted with")
	}
}
