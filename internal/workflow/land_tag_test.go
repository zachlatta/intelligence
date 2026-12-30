package workflow

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// tagRig is what the server knows of a release: a commit that landed after its checks, and later commits on
// main, which is live. It has no Git: the host's side is internal/cli's (land_tag_cli_test.go there).
type tagRig struct {
	*releaseRig
	target, main string
	version      string // the server's
	between      []string
}

func newTagRig(t *testing.T, later int) *tagRig {
	t.Helper()
	g := &tagRig{releaseRig: releaseFixture(t, "true"), target: strings.Repeat("e", 40)}
	g.exec(`UPDATE hosts SET projects = jsonb_build_array(jsonb_build_object('directory','first','kind','git','originUrl',$1::text)) WHERE name = 'builder'`, "https://"+ReleaseTagRepo+".git")
	g.main = g.target
	for i := range later {
		g.main = strings.Repeat(string(rune('1'+i)), 40)
		g.between = append(g.between, g.main)
	}
	g.version = g.main
	g.landing("first", g.target, true)
	return g
}

func (g *tagRig) engine() *Engine {
	e := g.releaseRig.engine()
	e.trains, e.Version = nil, g.version
	return e
}

func (g *tagRig) newRun(folder string, step int) string {
	g.t.Helper()
	return g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,created_at,updated_at,orchestrator_id)
		VALUES(1,$1,1,'builder','task','in','running',$2,$3,'paseo',now(),now(),'operator') RETURNING id::text`, g.wf, step, folder)
}

// landing records that a run in folder landed sha, with its checks passed or not.
func (g *tagRig) landing(folder, sha string, tested bool) string {
	g.t.Helper()
	id := g.newRun(folder, 1)
	change := g.one(`INSERT INTO signoff_changes(account_id,run_id,step,sha,created_at) VALUES(1,$1,0,$2,now()) RETURNING id::text`, id, sha)
	g.exec(`INSERT INTO land_checks(account_id,run_id,change_id,step,head,base,outcome,why,detail,created_at)
		VALUES(1,$1,$2::text::bigint,1,$3,'','land','the same patch',jsonb_build_object('tested',$4::boolean),now())`, id, change, sha, tested)
	g.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'landed',1,$2)`,
		id, "Pushed 0123456789ab.."+shortSha(sha)+" to the base branch: 1 file changed.")
	return id
}

// released records what the land service or the merge queue kept of sha, in place of any V1 landing: the
// request, and its deployment's verification when that is not "".
func (g *tagRig) released(sha, status string, pushed *bool, deploy string) {
	g.t.Helper()
	g.exec("DELETE FROM land_checks")
	base := strings.Repeat("d", 40)
	id := g.one(`INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,status,base_sha,landed_sha,land_range,pushed,finished_at)
		VALUES(1,$1,$2,1,$3,$4::text,$5::text,$3,$5::text||'..'||$3,$6,CASE WHEN $4::text<>'landing' THEN now() END) RETURNING id::text`,
		g.newRun("first", 1), ReleaseTagRepo, sha, status, base, pushed)
	if deploy != "" {
		g.exec(`INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,base_sha,version_url,timeout_seconds,status,finished_at)
			SELECT account_id,run_id,id,repo,step,landed_sha,base_sha,'app',60,$2::text,CASE WHEN $2::text<>'verifying' THEN now() END FROM repo_land_requests WHERE id=$1::text::bigint`, id, deploy)
	}
}

func (g *tagRig) reviewed(name string) ReleaseTag {
	return ReleaseTag{Name: name, Repo: ReleaseTagRepo, Target: g.target, Main: g.main, Live: g.version, Intervening: g.between}
}

func (g *tagRig) askFor(id string, v ReleaseTag) error {
	_, err := g.engine().MoveRun(WithCallerAgentID(g.t.Context(), "operator"), "builder", id, Move{Move: "ask", Note: "Please approve.", Tag: &v})
	return err
}

// asked is a run that waits on its ask to publish name.
func (g *tagRig) asked(name string) string {
	g.t.Helper()
	id := g.newRun("first", 0)
	if err := g.askFor(id, g.reviewed(name)); err != nil {
		g.t.Fatal(err)
	}
	return id
}

func (g *tagRig) approve(id, text string) error {
	return g.engine().ReplyFromBrowser(g.t.Context(), 1, id, text, true)
}

func (g *tagRig) toLand(id string) {
	g.t.Helper()
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'next',0,1,'')", id)
	g.exec("UPDATE workflow_runs SET status='running',step=1 WHERE id=$1", id)
}

// approved is a run at its land step with an approval to publish name.
func (g *tagRig) approved(name string) string {
	g.t.Helper()
	id := g.asked(name)
	if err := g.approve(id, "Publish "+name); err != nil {
		g.t.Fatal(err)
	}
	g.toLand(id)
	return id
}

func (g *tagRig) state(id string) string {
	g.t.Helper()
	return g.one("SELECT coalesce((SELECT state FROM release_tag_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1),'')", id)
}

// proven is a dispatch the server takes, as the CLI makes it.
func (g *tagRig) proven(name string) ReleaseTag {
	v := g.reviewed(name)
	v.Phase, v.Object, v.DryRun = TagPhaseDispatch, strings.Repeat("b", 40), "refs/tags/"+name
	v.CISha, v.CI = v.Target, []string{"test", "lint"}
	return v
}

func (g *tagRig) move(id string, m Move) error {
	_, err := g.engine().MoveRun(WithCallerAgentID(g.t.Context(), "operator"), "builder", id, m)
	return err
}

// Both ways to land prove the target, and each only when it was checked, pushed and is well in deployment.
func TestTagLandingProof(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 0)
	yes, no := true, false
	proof := func(sha string) error {
		return pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
			run, err := checkedLanding(t.Context(), tx, 1, ReleaseTagRepo, sha)
			if err == nil && !uuidRe.MatchString(run) {
				t.Errorf("no run is named: %q", run)
			}
			return err
		})
	}
	if err := proof(g.target); err != nil {
		t.Errorf("a V1 run's landing: %v", err)
	}
	if err := proof(strings.Repeat("a", 40)); err == nil {
		t.Error("a commit that never landed was taken")
	}
	// A V1 run's own push has a row as well, whether or not a land check passed before it.
	g.released(g.target, "landed", &yes, "")
	g.exec("UPDATE repo_land_requests SET direct_why='It pushed without asking to land.'")
	if err := proof(g.target); err == nil || !strings.Contains(err.Error(), "No checked landing") {
		t.Errorf("a V1 run's push with no passing land check: %v", err)
	}
	for name, tc := range map[string]struct {
		status string
		pushed *bool
		deploy string
		says   string // "" is taken
	}{
		"a queue's release, verified":       {"landed", &yes, "verified", ""},
		"a land with no deployment to read": {"landed", &yes, "", ""},
		"a push nobody confirmed":           {"landed", nil, "", "No checked landing"},
		"an unconfirmed push that is well":  {"landed", nil, "verified", "No checked landing"},
		"nothing pushed":                    {"landed", &no, "", "No checked landing"},
		"an uncertain land":                 {"uncertain", nil, "", "No checked landing"},
		"the base branch had it":            {"equivalent", &no, "", "No checked landing"},
		// The queue delivered it, then its watch failed: the request fails, and pushed is not kept.
		"a queue's release that failed":   {"failed", nil, "failed", "has not passed its checks (failed)"},
		"a queue's failure on its own":    {"failed", nil, "", "has not passed its checks (failed)"},
		"a queue's release still watched": {"landing", nil, "verifying", "has not passed its checks (verifying)"},
		// The land service keeps the push as landed, and the failure beside it.
		"a land never deployed":          {"landed", &yes, "timed_out", "has not passed its checks (timed out)"},
		"a land with a smoke failure":    {"landed", &yes, "smoke_failed", "has not passed its checks (smoke failed)"},
		"a land whose check failed":      {"landed", &yes, "failed", "has not passed its checks (failed)"},
		"a land whose check was dropped": {"landed", &yes, "canceled", "has not passed its checks (canceled)"},
	} {
		g.exec("DELETE FROM repo_land_requests") // and its verifications
		g.released(g.target, tc.status, tc.pushed, tc.deploy)
		err := proof(g.target)
		if tc.says == "" && err != nil || tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)) {
			t.Errorf("%s: %v, want %q", name, err, tc.says)
		}
		if err := proof(strings.Repeat("a", 40)); err == nil {
			t.Errorf("%s: it proves another commit", name)
		}
	}
	g.exec("DELETE FROM repo_land_requests")
	g.released(g.target, "landed", &yes, "verified")
	g.exec("UPDATE repo_land_requests SET kind='revert'")
	if err := proof(g.target); err == nil {
		t.Error("a revert was taken for a landing")
	}
	// A failed deployment counts against the commit, though a V1 run's landing of it is recorded too.
	g.released(g.target, "failed", nil, "failed")
	g.landing("first", g.target, true)
	if err := proof(g.target); err == nil || !strings.Contains(err.Error(), "has not passed its checks") {
		t.Errorf("beside a V1 landing: %v", err)
	}
}

// The server does not take the host's word for what was approved.
func TestLandTagIsBoundToItsApproval(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 1)
	id := g.approved("gateway-v7")
	good, other := g.proven("gateway-v7"), strings.Repeat("a", 40)
	g.landing("first", g.main, true) // so a wrong target is refused for being another than the approved one
	for name, change := range map[string]func(*ReleaseTag){
		"another tag":        func(v *ReleaseTag) { v.Name, v.DryRun = "gateway-v8", "refs/tags/gateway-v8" },
		"no gateway tag":     func(v *ReleaseTag) { v.Name = "v7" },
		"a refspec":          func(v *ReleaseTag) { v.Name = "gateway-v7:refs/heads/main" },
		"a forced refspec":   func(v *ReleaseTag) { v.Name = "+gateway-v7" },
		"another commit":     func(v *ReleaseTag) { v.Target, v.CISha, v.Intervening = g.main, g.main, nil },
		"a short commit":     func(v *ReleaseTag) { v.Target = v.Target[:12] },
		"another repository": func(v *ReleaseTag) { v.Repo = "github.com/example/other" },
		"another main":       func(v *ReleaseTag) { v.Main = v.Target },
		"another live":       func(v *ReleaseTag) { v.Live = v.Target },
		"one commit more":    func(v *ReleaseTag) { v.Intervening = append(slices.Clone(v.Intervening), other) },
		"one commit less":    func(v *ReleaseTag) { v.Intervening = nil },
		"no CI":              func(v *ReleaseTag) { v.CI = nil },
		"another's CI":       func(v *ReleaseTag) { v.CISha = g.main },
		"no dry run":         func(v *ReleaseTag) { v.DryRun = "" },
		"a branch's dry run": func(v *ReleaseTag) { v.DryRun = "refs/heads/main" },
		"no object":          func(v *ReleaseTag) { v.Object = "" },
		"a lightweight tag":  func(v *ReleaseTag) { v.Object = v.Target },
		"no phase":           func(v *ReleaseTag) { v.Phase = "" },
		"a result first":     func(v *ReleaseTag) { v.Phase, v.Outcome = TagPhaseOutcome, runner.TagPublished },
	} {
		v := good
		change(&v)
		if err := g.move(id, Move{Move: "land", Tag: &v}); err == nil {
			t.Errorf("%s was taken", name)
		}
		if got := g.state(id); got != TagStateApproved {
			t.Fatalf("%s: the approval is %s", name, got)
		}
	}
	for name, m := range map[string]Move{
		"with a branch": {Move: "land", Tag: &good, Check: &runner.LandCheck{Head: g.main, Base: g.target}},
		"with a train":  {Move: "land", Tag: &good, Train: true},
		"with next":     {Move: "next", Tag: &good},
	} {
		if err := g.move(id, m); err == nil {
			t.Errorf("a tag %s was taken", name)
		}
	}
	if err := g.move(id, Move{Move: "land", Tag: &good}); err != nil {
		t.Fatal(err)
	}
	if err := g.move(id, Move{Move: "land", Tag: &good}); err == nil || !strings.Contains(err.Error(), "used up") {
		t.Errorf("one approval allowed two pushes: %v", err)
	}
}

func TestTagResultMustFit(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 0)
	id := g.approved("gateway-v7")
	v := g.proven("gateway-v7")
	if err := g.move(id, Move{Move: "land", Tag: &v}); err != nil {
		t.Fatal(err)
	}
	result := func(outcome, object, target string) ReleaseTag {
		return ReleaseTag{Name: "gateway-v7", Phase: TagPhaseOutcome, Object: v.Object, Outcome: outcome, RemoteObject: object, RemoteTarget: target}
	}
	another := result(runner.TagPublished, v.Object, v.Target)
	another.Object = strings.Repeat("c", 40)
	made := result("done", "", "")
	for name, bad := range map[string]ReleaseTag{"another push": another, "an outcome of its own": made} {
		if err := g.move(id, Move{Move: "land", Tag: &bad}); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	unknown, rejected := result(runner.TagUnknown, "", ""), result(runner.TagRejected, "", "")
	if err := g.move(id, Move{Move: "land", Tag: &unknown}); err != nil {
		t.Fatal(err)
	}
	if err := g.move(id, Move{Move: "land", Tag: &rejected}); err == nil {
		t.Error("an unknown push was called rejected, which frees its name")
	}
	// A receipt of a lightweight tag is no publication, whatever the host calls it.
	light := result(runner.TagPublished, v.Target, "")
	if err := g.move(id, Move{Move: "land", Tag: &light}); err != nil {
		t.Fatal(err)
	}
	if got := g.state(id); got != runner.TagMismatch {
		t.Errorf("recorded %s", got)
	}
}

// Answering a sign-off in its panel is as it was, with an ask for another step before it, after it or
// neither. Only a tag's approval is held to the ask it was shown.
func TestInlineSignoffBesideAsksForOtherSteps(t *testing.T) {
	t.Parallel()
	other := func(g *tagRig, id string, step int) {
		g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'ask',$2,1,'Which name?')", id, step)
	}
	decide := func(g *tagRig, id, action string) error {
		s, err := g.engine().SignoffAskOf(g.t.Context(), 1, id, 0)
		if err != nil {
			return err
		}
		return g.engine().DecideSignoffInline(g.t.Context(), 1, "owner", id, SignoffDecision{Version: s.Version(), Action: action, Text: "Yes"}, g.now.Add(-time.Hour))
	}
	for _, kind := range []string{"branch", "tag"} {
		for _, when := range []string{"none", "before", "after"} {
			for _, action := range []string{SignoffInlineApprove, SignoffInlineReply} {
				t.Run(kind+", "+when+", "+action, func(t *testing.T) {
					t.Parallel()
					g := newTagRig(t, 0)
					id := g.newRun("first", 0)
					if when == "before" {
						other(g, id, 0)
					}
					m := Move{Move: "ask", Note: "Please approve."}
					if v := g.reviewed("gateway-v7"); kind == "tag" {
						m.Tag = &v
					}
					if err := g.move(id, m); err != nil {
						t.Fatal(err)
					}
					if when == "after" {
						other(g, id, 1)
					}
					if err := decide(g, id, action); err != nil {
						t.Fatal(err)
					}
					approved := "0"
					if action == SignoffInlineApprove {
						approved = "1"
					}
					if n := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='signoff_approved'", id); n != approved {
						t.Errorf("%s approvals, want %s", n, approved)
					}
					if n := g.one("SELECT count(*)::text FROM signoff_changes WHERE run_id=$1 AND approved_at IS NOT NULL", id); n != approved {
						t.Errorf("%s changes approved, want %s", n, approved)
					}
					if n := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='reply'", id); n != "1" {
						t.Errorf("%s replies", n)
					}
					want := ""
					if kind == "tag" {
						want = map[string]string{SignoffInlineApprove: TagStateApproved, SignoffInlineReply: TagStateRequested}[action]
					}
					if got := g.state(id); got != want {
						t.Errorf("the tag's approval is %q, want %q", got, want)
					}
				})
			}
		}
	}
}
