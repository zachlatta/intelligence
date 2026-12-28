package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestMain(m *testing.M) { os.Exit(dbtest.RunWithTemplate(m)) }

// tagRig publishes tags with the CLI's own code, against the engine and a local bare repository. One test
// server is the Intelligence server, its SQL and the forge's list of CI checks.
type tagRig struct {
	t                  *testing.T
	p                  *pgxpool.Pool
	now                time.Time
	wf                 string
	srv                *httptest.Server
	home, bare, work   string
	seed               string
	target, main       string
	version, health    string // the server's
	ci                 string // the check runs' answer; %s is the commit asked for
	allowed            func() // after a dispatch is recorded, before the host hears of it
	loseDispatch, lose bool   // the answer to the dispatch, or the report of the result, does not arrive
	between            []string
}

// newTagRig has a commit that landed after its checks, and later commits on top of it. Main is live.
func newTagRig(t *testing.T, later int) *tagRig {
	t.Helper()
	g := &tagRig{t: t, p: dbtest.New(t).Owner, now: time.Now().UTC(), health: "ok", ci: tagTestCI}
	g.exec("INSERT INTO accounts (id,username,password_hash,role_name) VALUES (1,'owner','x','reader') ON CONFLICT DO NOTHING")
	g.exec(`INSERT INTO hosts (stream_id,name,client_version,last_seen,connected,projects) VALUES (gen_random_uuid(),'builder','current',now(),true,
		jsonb_build_array(jsonb_build_object('directory','first','kind','git','originUrl',$1::text),
			jsonb_build_object('directory','second','kind','git','originUrl','ssh://github.com/example/other.git')))`, "https://"+workflow.ReleaseTagRepo+".git")
	g.exec("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('builder',1,'synthetic',now())")
	g.wf = g.one(`INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES(1,'task',1,now(),now()) RETURNING id::text`)
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,1,1,'{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',now())`, g.wf)
	root := t.TempDir()
	g.seed, g.bare, g.work = filepath.Join(root, "seed"), filepath.Join(root, "app.git"), filepath.Join(root, "work")
	siblingGit(t, root, "init", "-q", "-b", "main", g.seed)
	siblingCommit(t, g.seed, "first", map[string]string{"README.md": "hello\n"})
	g.target = siblingCommit(t, g.seed, "the gateway's change", map[string]string{runner.ReleaseFile: `{"CI":["test","lint"]}`})
	siblingGit(t, root, "clone", "-q", "--bare", g.seed, g.bare)
	siblingGit(t, root, "clone", "-q", g.bare, g.work)
	siblingGit(t, g.seed, "remote", "add", "origin", g.bare)
	g.main = g.target
	for i := range later {
		g.main = g.moveMain(fmt.Sprintf("later %d", i))
		g.between = append(g.between, g.main)
	}
	g.version = g.main
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	g.home = boxHome(t, g.srv.URL)
	g.landing("first", g.target, true)
	return g
}

func (g *tagRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.p.Exec(g.t.Context(), q, args...); err != nil {
		g.t.Fatal(q, err)
	}
}

func (g *tagRig) one(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.p.QueryRow(g.t.Context(), q, args...).Scan(&s); err != nil {
		g.t.Fatal(q, err)
	}
	return s
}

func (g *tagRig) engine() *workflow.Engine {
	now := g.now
	e := workflow.NewEngine(g.p, func() time.Time { return now })
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		g.t.Error(err)
	}
	e.Version, e.SecretBox = g.version, box
	return e
}

// proven is a dispatch the server takes, as the CLI makes it.
func (g *tagRig) proven(name string) workflow.ReleaseTag {
	g.t.Helper()
	l, _ := g.lander()
	c, v, err := l.check(g.t.Context(), g.reviewed(name))
	if err != nil {
		g.t.Fatal(err)
	}
	if v.Object, err = c.Make(g.t.Context(), name, v.Target); err != nil {
		g.t.Fatal(err)
	}
	if v.DryRun, err = c.DryRun(g.t.Context(), name, v.Object); err != nil {
		g.t.Fatal(err)
	}
	v.Phase = workflow.TagPhaseDispatch
	return v
}

const tagTestCI = `{"total_count":2,"check_runs":[{"name":"test","head_sha":"%[1]s","status":"completed","conclusion":"success"},` +
	`{"name":"lint","head_sha":"%[1]s","status":"completed","conclusion":"success"}]}`

func (g *tagRig) moveMain(name string) string {
	g.t.Helper()
	sha := siblingCommit(g.t, g.seed, name, map[string]string{name: name})
	siblingGit(g.t, g.seed, "push", "-q", "origin", "HEAD:main")
	return sha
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
		id, "Pushed 0123456789ab.."+sha[:12]+" to the base branch: 1 file changed.")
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
		g.newRun("first", 1), workflow.ReleaseTagRepo, sha, status, base, pushed)
	if deploy != "" {
		g.exec(`INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,base_sha,version_url,timeout_seconds,status,finished_at)
			SELECT account_id,run_id,id,repo,step,landed_sha,base_sha,'app',60,$2::text,CASE WHEN $2::text<>'verifying' THEN now() END FROM repo_land_requests WHERE id=$1::text::bigint`, id, deploy)
	}
}

func (g *tagRig) serve(w http.ResponseWriter, r *http.Request) {
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.URL.Path == "/healthz":
		answer(http.StatusOK, map[string]string{"status": g.health, "version": g.version, "database": "ok"})
	case strings.HasSuffix(r.URL.Path, "/check-runs"):
		sha := strings.Split(r.URL.Path, "/")[5]
		w.Header().Set("Content-Type", "application/json")
		body := g.ci
		if strings.Contains(body, "%[1]s") {
			body = fmt.Sprintf(body, sha)
		}
		_, _ = w.Write([]byte(body))
	case r.URL.Path == "/api/sql":
		var q struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			answer(http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		rows, err := g.p.Query(r.Context(), q.Query)
		if err != nil {
			answer(http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		defer rows.Close()
		all := [][]any{}
		for rows.Next() {
			row, err := rows.Values()
			if err != nil {
				answer(http.StatusBadRequest, map[string]string{"message": err.Error()})
				return
			}
			all = append(all, row)
		}
		answer(http.StatusOK, map[string]any{"columns": []any{}, "rows": all, "rowCount": len(all)})
	case strings.HasSuffix(r.URL.Path, "/moves"):
		var m workflow.Move
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&m); err != nil {
			answer(http.StatusBadRequest, map[string]string{"message": err.Error()})
			return
		}
		if g.lose && m.Tag != nil && m.Tag.Phase == workflow.TagPhaseOutcome {
			answer(http.StatusBadGateway, map[string]string{"message": "lost"})
			return
		}
		msg, err := g.engine().MoveRun(workflow.WithCallerAgentID(r.Context(), "operator"), "builder", strings.Split(r.URL.Path, "/")[3], m)
		if err != nil {
			answer(http.StatusConflict, map[string]string{"message": err.Error()})
			return
		}
		if m.Tag != nil && m.Tag.Phase == workflow.TagPhaseDispatch {
			if g.allowed != nil {
				g.allowed()
			}
			if g.loseDispatch {
				answer(http.StatusBadGateway, map[string]string{"message": "lost"})
				return
			}
		}
		answer(http.StatusOK, map[string]string{"message": msg})
	default:
		answer(http.StatusNotFound, map[string]string{"message": r.URL.Path})
	}
}

func (g *tagRig) lander() (*tagLander, *bytes.Buffer) {
	out := new(bytes.Buffer)
	env := map[string]string{"HOME": g.home, "PWD": g.work, "PASEO_AGENT_ID": "operator"}
	return &tagLander{getenv: func(k string) string { return env[k] }, stdout: out, stderr: out, client: g.srv.Client(),
		env:  append(os.Environ(), "HOME="+g.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_COMMITTER_NAME=Run", "GIT_COMMITTER_EMAIL=run@example.com"),
		repo: workflow.ReleaseTagRepo, ciAPI: g.srv.URL, key: func(remote string) (string, bool) {
			if remote == g.bare {
				return workflow.ReleaseTagRepo, true
			}
			return workflow.RemoteKey(remote)
		}}, out
}

func (g *tagRig) land(id, name string) (int, string) {
	g.t.Helper()
	l, out := g.lander()
	code := l.land(g.t.Context(), id, name)
	return code, out.String()
}

func (g *tagRig) reviewed(name string) workflow.ReleaseTag {
	return workflow.ReleaseTag{Name: name, Repo: workflow.ReleaseTagRepo, Target: g.target, Main: g.main, Live: g.version, Intervening: g.between}
}

func (g *tagRig) askFor(id string, v workflow.ReleaseTag) error {
	_, err := g.engine().MoveRun(workflow.WithCallerAgentID(g.t.Context(), "operator"), "builder", id, workflow.Move{Move: "ask", Note: "Please approve.", Tag: &v})
	return err
}

// asked is a run that waits on its ask to publish name.
func (g *tagRig) asked(name string) string {
	g.t.Helper()
	id := g.newRun("first", 0)
	v := g.reviewed(name)
	l, _ := g.lander()
	if err := l.ask(g.t.Context(), &v); err != nil {
		g.t.Fatal(err)
	}
	if err := g.askFor(id, v); err != nil {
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

// refs is every ref of dir but its remote-tracking ones.
func (g *tagRig) refs(dir string) string {
	g.t.Helper()
	return siblingGit(g.t, dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/", "refs/tags/")
}

func (g *tagRig) hook(name, body string) {
	g.t.Helper()
	if err := os.MkdirAll(filepath.Join(g.bare, "hooks"), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.bare, "hooks", name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		g.t.Fatal(err)
	}
}

func TestLandTagPublishes(t *testing.T) {
	t.Parallel()
	yes := true
	for name, tc := range map[string]struct {
		later int
		rig   func(*tagRig)
	}{
		"at main":                   {0, func(*tagRig) {}},
		"behind main":               {2, func(*tagRig) {}},
		"landed by the merge queue": {1, func(g *tagRig) { g.released(g.target, "landed", &yes, "verified") }},
		"with a pre-push hook that talks": {0, func(g *tagRig) {
			dir := filepath.Join(g.work, ".git", "hooks")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				g.t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "pre-push"), []byte("#!/bin/sh\necho checking\necho slow >&2\nprintf ok\n"), 0o755); err != nil {
				g.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t, tc.later)
			tc.rig(g)
			id := g.approved("gateway-v7")
			local := g.refs(g.work)
			code, out := g.land(id, "gateway-v7")
			if code != 0 || !strings.Contains(out, "Published gateway-v7 at "+g.target) {
				t.Fatalf("exit %d\n%s", code, out)
			}
			object := g.one("SELECT tag_object FROM release_tag_requests WHERE run_id=$1 AND state='published' AND remote_object=tag_object AND remote_target=target_sha AND target_sha=$2 AND finished_at IS NOT NULL", id, g.target)
			if want := "refs/heads/main " + g.main + "\nrefs/tags/gateway-v7 " + object; g.refs(g.bare) != want {
				t.Errorf("the remote has\n%s\nwant\n%s", g.refs(g.bare), want)
			}
			if kind := siblingGit(t, g.bare, "cat-file", "-t", object); kind != "tag" {
				t.Errorf("the tag is a %s", kind)
			}
			if at := siblingGit(t, g.bare, "rev-parse", "gateway-v7^{commit}"); at != g.target {
				t.Errorf("the tag is at %s", at)
			}
			if after := g.refs(g.work); after != local {
				t.Errorf("the checkout's refs changed:\n%s", after)
			}
			if got := g.one("SELECT string_agg(kind, ',' ORDER BY id) FROM workflow_run_events WHERE run_id=$1 AND kind LIKE 'tag\\_%'", id); got != "tag_requested,tag_dispatched,tag_published" {
				t.Errorf("events: %s", got)
			}
			// The approval is used up.
			before := g.refs(g.bare)
			if code, out := g.land(id, "gateway-v7"); code == 0 || !strings.Contains(out, "used up") {
				t.Errorf("a second land: exit %d\n%s", code, out)
			}
			if g.refs(g.bare) != before {
				t.Error("a second land changed the remote")
			}
			if err := g.askFor(g.newRun("first", 0), g.reviewed("gateway-v7")); err == nil || !strings.Contains(err.Error(), "not used again") {
				t.Errorf("a published name was asked for again: %v", err)
			}
		})
	}
}

// Each of these is found before the approval is used: nothing is pushed, no ref is made and the approval stays.
func TestLandTagRefusesBeforeThePush(t *testing.T) {
	t.Parallel()
	check := func(head, conclusion string) string {
		return `{"total_count":1,"check_runs":[{"name":"test","head_sha":"` + head + `","status":"completed","conclusion":"` + conclusion + `"}]}`
	}
	for name, tc := range map[string]struct {
		rig  func(g *tagRig, id string)
		says string
	}{
		"CI failed": {func(g *tagRig, _ string) { g.ci = strings.Replace(tagTestCI, "success", "failure", 1) }, "CI has not passed"},
		"CI still runs": {func(g *tagRig, _ string) {
			g.ci = strings.Replace(tagTestCI, "completed", "in_progress", 1)
		}, "CI has not passed"},
		"a required check is missing": {func(g *tagRig, _ string) { g.ci = check(g.target, "success") }, "check lint"},
		"no CI":                       {func(g *tagRig, _ string) { g.ci = `{"total_count":0,"check_runs":[]}` }, "CI has not passed"},
		"CI of another commit":        {func(g *tagRig, _ string) { g.ci = check(strings.Repeat("a", 40), "success") }, "could not be read"},
		"CI unreadable":               {func(g *tagRig, _ string) { g.ci = "no" }, "could not be read"},
		"live is not healthy":         {func(g *tagRig, _ string) { g.health = "database unreachable" }, "not healthy"},
		"live changed":                {func(g *tagRig, _ string) { g.version = g.target }, "review the release again"},
		"main moved":                  {func(g *tagRig, _ string) { g.moveMain("news") }, "review the release again"},
		"a local tag": {func(g *tagRig, _ string) {
			siblingGit(g.t, g.work, "tag", "gateway-v7", "HEAD")
		}, "already has a tag"},
		"a remote tag": {func(g *tagRig, _ string) {
			siblingGit(g.t, g.bare, "update-ref", "refs/tags/gateway-v7", g.main)
		}, "already has the tag"},
		"another origin": {func(g *tagRig, _ string) {
			siblingGit(g.t, g.work, "remote", "set-url", "origin", "https://github.com/example/other.git")
		}, "no other repository"},
		"no landing": {func(g *tagRig, _ string) { g.exec("DELETE FROM land_checks") }, "No checked landing"},
		"a landing without its checks": {func(g *tagRig, _ string) {
			g.exec(`UPDATE land_checks SET detail = '{"tested":false}'`)
		}, "No checked landing"},
		"a landing never reported": {func(g *tagRig, _ string) {
			g.exec("DELETE FROM workflow_run_events WHERE kind='landed'")
		}, "No checked landing"},
		"a landing of another commit": {func(g *tagRig, _ string) {
			g.exec("UPDATE land_checks SET head=$1", strings.Repeat("a", 40))
		}, "No checked landing"},
		"a landing in another repository": {func(g *tagRig, id string) {
			g.exec("UPDATE workflow_runs SET repo='second' WHERE id<>$1", id)
		}, "No checked landing"},
		"an unchecked landing": {func(g *tagRig, _ string) {
			other := g.landing("first", g.target, true)
			g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'land_unchecked',1,$2)", other,
				"Pushed "+g.target+" without a passing intelligence workflow land check.")
		}, "land_unchecked"},
		"a push nobody confirmed": {func(g *tagRig, _ string) { g.released(g.target, "landed", nil, "") }, "No checked landing"},
		"a release whose deployment failed": {func(g *tagRig, _ string) {
			g.released(g.target, "failed", nil, "failed")
		}, "has not passed its checks"},
		"the run is on another repository": {func(g *tagRig, id string) {
			g.exec("UPDATE workflow_runs SET repo='second' WHERE id=$1", id)
		}, "Another repository"},
		"asked again since": {func(g *tagRig, id string) {
			g.exec("INSERT INTO signoff_changes(account_id,run_id,step,sha,created_at) VALUES(1,$1,0,$2,now())", id, g.main)
		}, "no longer stands"},
		"went back since": {func(g *tagRig, id string) {
			g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'back',1,0,'')", id)
		}, "no longer stands"},
		"denied since": {func(g *tagRig, id string) {
			g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", id)
		}, "no longer stands"},
		"not at the land step": {func(g *tagRig, id string) { g.exec("UPDATE workflow_runs SET step=0 WHERE id=$1", id) }, "is published at a step"},
		"a branch land under way": {func(g *tagRig, _ string) {
			g.exec("INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,expires_at) VALUES(1,$1,$2,$3,$4,'shared',now()+interval '1 hour')",
				workflow.ReleaseTagRepo, g.newRun("first", 1), g.target, g.main)
		}, "under way"},
		"another run's push of the name": {func(g *tagRig, _ string) {
			g.exec(`INSERT INTO release_tag_requests(account_id,run_id,step,ask_event_id,repo,tag,target_sha,reviewed_main,reviewed_live,landing_run_id,state,created_at,approved_at,approved_event_id,dispatched_at,tag_object,evidence)
				SELECT 1,r.run_id,0,r.id,$1,'gateway-v7',$2,$2,$2,r.run_id,'dispatched',now(),now(),r.id,now(),$3,'{}' FROM workflow_run_events r WHERE r.kind='landed' LIMIT 1`,
				workflow.ReleaseTagRepo, g.target, strings.Repeat("c", 40))
		}, "not used again"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t, 1)
			id := g.approved("gateway-v7")
			tc.rig(g, id)
			remote, local := g.refs(g.bare), g.refs(g.work)
			code, out := g.land(id, "gateway-v7")
			if code != 1 || !strings.Contains(strings.ToLower(out), strings.ToLower(tc.says)) || !strings.Contains(out, "Nothing was pushed") {
				t.Fatalf("exit %d, want %q\n%s", code, tc.says, out)
			}
			if g.refs(g.bare) != remote || g.refs(g.work) != local {
				t.Errorf("refs changed: the remote has\n%s\nthe checkout\n%s", g.refs(g.bare), g.refs(g.work))
			}
			if got := g.state(id); got != workflow.TagStateApproved {
				t.Errorf("the approval is %s", got)
			}
		})
	}
}

func (g *tagRig) move(id string, m workflow.Move) error {
	_, err := g.engine().MoveRun(workflow.WithCallerAgentID(g.t.Context(), "operator"), "builder", id, m)
	return err
}

// Between the dispatch and the end of the push, whatever is found ends the approval.
func TestLandTagAfterTheDispatch(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rig  func(*tagRig)
		want string
		left func(*tagRig) string // the remote's tag after it
	}{
		"a competing tag": {func(g *tagRig) {
			g.allowed = func() { siblingGit(g.t, g.bare, "update-ref", "refs/tags/gateway-v7", g.main) }
		}, runner.TagNotSent, func(g *tagRig) string { return g.main }},
		"main moved":   {func(g *tagRig) { g.allowed = func() { g.moveMain("news") } }, runner.TagNotSent, nil},
		"live changed": {func(g *tagRig) { g.allowed = func() { g.version = g.target } }, runner.TagNotSent, nil},
		"live failed":  {func(g *tagRig) { g.allowed = func() { g.health = "gone" } }, runner.TagNotSent, nil},
		"the remote refuses": {func(g *tagRig) {
			g.hook("pre-receive", "exit 1")
		}, runner.TagRejected, nil},
		"a lightweight tag comes out": {func(g *tagRig) {
			g.hook("post-receive", "git update-ref refs/tags/gateway-v7 "+g.target)
		}, runner.TagMismatch, func(g *tagRig) string { return g.target }},
		"no tag comes out": {func(g *tagRig) {
			g.hook("post-receive", "git update-ref -d refs/tags/gateway-v7")
		}, runner.TagUnknown, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t, 1)
			id := g.approved("gateway-v7")
			tc.rig(g)
			local := g.refs(g.work)
			if code, out := g.land(id, "gateway-v7"); code != 1 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			if got := g.state(id); got != tc.want {
				t.Fatalf("recorded %s, want %s", got, tc.want)
			}
			want := ""
			if tc.left != nil {
				want = "refs/tags/gateway-v7 " + tc.left(g)
			}
			tags := func() string {
				return siblingGit(t, g.bare, "for-each-ref", "--format=%(refname) %(objectname)", "refs/tags/")
			}
			if got := tags(); got != want {
				t.Errorf("the remote's tags: %q, want %q", got, want)
			}
			if g.refs(g.work) != local {
				t.Errorf("the checkout has\n%s", g.refs(g.work))
			}
			// Again, with nothing in the way: the used approval pushes nothing.
			_ = os.RemoveAll(filepath.Join(g.bare, "hooks"))
			g.allowed, g.health, g.version = nil, "ok", g.main
			if code, out := g.land(id, "gateway-v7"); code != 1 {
				t.Errorf("a second land: exit %d\n%s", code, out)
			}
			if got := tags(); got != want {
				t.Errorf("a second land changed the remote's tags: %q", got)
			}
		})
	}
}

// A result that was lost is read from the remote, never pushed for.
func TestLandTagSettlesALostResult(t *testing.T) {
	t.Parallel()
	t.Run("the report", func(t *testing.T) {
		t.Parallel()
		g := newTagRig(t, 0)
		id := g.approved("gateway-v7")
		g.lose = true
		if code, out := g.land(id, "gateway-v7"); code != 1 || !strings.Contains(out, "not recorded") {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if got := g.state(id); got != workflow.TagStateDispatched {
			t.Fatalf("the approval is %s", got)
		}
		g.lose = false
		before := g.refs(g.bare)
		g.hook("pre-receive", "exit 1") // a push would fail
		if code, out := g.land(id, "gateway-v7"); code != 0 || !strings.Contains(out, "nothing is pushed") {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if got := g.state(id); got != runner.TagPublished || g.refs(g.bare) != before {
			t.Fatalf("recorded %s, with\n%s", got, g.refs(g.bare))
		}
	})
	t.Run("the dispatch", func(t *testing.T) {
		t.Parallel()
		g := newTagRig(t, 0)
		id := g.approved("gateway-v7")
		before := g.refs(g.bare)
		g.loseDispatch = true
		if code, out := g.land(id, "gateway-v7"); code != 1 || !strings.Contains(out, "Nothing was pushed") {
			t.Fatalf("exit %d\n%s", code, out)
		}
		g.loseDispatch = false
		for range 2 {
			if code, out := g.land(id, "gateway-v7"); code != 1 || !strings.Contains(out, "Do not push it again") {
				t.Fatalf("exit %d\n%s", code, out)
			}
			if got := g.state(id); got != runner.TagUnknown || g.refs(g.bare) != before {
				t.Fatalf("recorded %s, with\n%s", got, g.refs(g.bare))
			}
		}
	})
}

// A branch's approval publishes no tag, and a tag's lands no branch.
func TestTagAndBranchApprovalsAreApart(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 0)
	branch, head, base := g.newRun("first", 1), strings.Repeat("c", 40), strings.Repeat("d", 40) // signed off for its change, at the land step
	event := g.one(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'signoff_approved',0,'') RETURNING id::text`, branch)
	g.exec(`INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id,patch)
		VALUES(1,$1,0,$2,$3,now(),now(),$4::text::bigint,$5)`, branch, head, base, event, []string{"1 one"})
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,now(),'next',0,1,'')", branch)
	g.exec("UPDATE workflow_runs SET note='Publish gateway-v7' WHERE id=$1", branch)
	before := g.refs(g.bare)
	if code, out := g.land(branch, "gateway-v7"); code != 1 || !strings.Contains(out, "no approval to publish") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	v := g.proven("gateway-v7")
	if err := g.move(branch, workflow.Move{Move: "land", Tag: &v}); err == nil || !strings.Contains(err.Error(), "No approval to publish") {
		t.Fatalf("a branch's approval: %v", err)
	}
	if g.refs(g.bare) != before {
		t.Fatal("the remote changed")
	}

	tag := g.approved("gateway-v7")
	check := &runner.LandCheck{Head: g.main, Approved: g.main, Base: g.main, From: g.main, Branch: "main", Tested: true}
	for name, m := range map[string]workflow.Move{"with a check": {Move: "land", Check: check}, "with none": {Move: "land"}} {
		if err := g.move(tag, m); err == nil || !strings.Contains(err.Error(), "not for a branch") {
			t.Errorf("a branch land %s on a tag's approval: %v", name, err)
		}
	}
	if n := g.one("SELECT count(*)::text FROM land_checks WHERE run_id=$1", tag); n != "0" {
		t.Errorf("%s land checks", n)
	}
	if got := g.state(tag); got != workflow.TagStateApproved {
		t.Errorf("the approval is %s", got)
	}
	// The branch's own land is as it was.
	if msg, err := g.engine().MoveRun(workflow.WithCallerAgentID(t.Context(), "operator"), "builder", branch, workflow.Move{Move: "land",
		Check: &runner.LandCheck{Head: head, Approved: head, Base: base, From: base, Branch: "main", Tested: true}}); err != nil || !strings.Contains(msg, "Push now") {
		t.Errorf("a branch land: %q %v", msg, err)
	}
}

func TestTagApprovalNamesTheTag(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 1)
	id := g.asked("gateway-v7")
	if note := g.one("SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='ask'", id); !strings.Contains(note, "publishes one release tag, and lands no branch") ||
		!strings.Contains(note, g.target) || !strings.Contains(note, g.between[0]) || !strings.Contains(note, workflow.ReleaseTagRepo) {
		t.Errorf("the ask does not show what it is for:\n%s", note)
	}
	if code, out := g.land(id, "gateway-v7"); code != 1 || !strings.Contains(out, "not approved") {
		t.Errorf("an ask alone: exit %d\n%s", code, out)
	}
	for _, text := range []string{"", "Ship it", "Publish gateway-v70", "Publish gateway-v8"} {
		if err := g.approve(id, text); err == nil || !strings.Contains(err.Error(), "gateway-v7") {
			t.Errorf("%q approved it: %v", text, err)
		}
	}
	if err := g.engine().ReplyFromBrowser(workflow.WithSignoffHold(t.Context(), "land after run 11111111-2222-4333-8444-555555555555 lands"), 1, id, "Publish gateway-v7", true); err == nil || !strings.Contains(err.Error(), "no hold") {
		t.Errorf("a hold: %v", err)
	}
	if got := g.state(id); got != workflow.TagStateRequested {
		t.Fatalf("the approval is %s", got)
	}
	ask := g.one("SELECT ask_event_id::text FROM release_tag_requests WHERE run_id=$1", id)
	var n int64
	if _, err := fmt.Sscan(ask, &n); err != nil {
		t.Fatal(err)
	}
	if err := g.engine().ReplyFromBrowserForAsk(t.Context(), 1, id, "Yes", true, n); err != nil {
		t.Fatalf("on the very ask: %v", err)
	}
	if got := g.state(id); got != workflow.TagStateApproved {
		t.Errorf("the approval is %s", got)
	}
}

// A run that has no commit of its own, from its first step to its end: it asks for the tag, passes the public
// repository check, publishes and finishes. It lands nothing, so it owes neither a landing nor a live check.
func TestTagRunWithNoCommitFinishes(t *testing.T) {
	t.Parallel()
	for name, says := range map[string]string{"as it is": "", "and says nothing was to land": "This run only published a release tag."} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t, 1)
			siblingGit(t, g.work, "fetch", "-q", "origin")
			siblingGit(t, g.work, "checkout", "-q", "-b", "wf-release", "origin/main")
			g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) VALUES($1,2,1,$2,now())`, g.wf, `{"steps":[
				{"id":"build","kind":"step","title":"Do the work","instructions":"Review the release."},
				{"id":"signoff","kind":"signoff","title":"Sign-off","instructions":"Ask."},
				{"id":"step-1","kind":"gate","title":"Public repo check","instructions":"Read each outgoing commit."},
				{"id":"land","kind":"step","title":"Land","instructions":"Publish."}]}`)
			g.exec("INSERT INTO workspaces(host,id,directory) VALUES('builder','w1',$1)", g.work)
			id := g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,created_at,updated_at,orchestrator_id,workspace_id,branch)
				VALUES(1,$1,2,'builder','task','in','running',0,'first','paseo',now(),now(),'operator','w1','wf-release') RETURNING id::text`, g.wf)
			if g.one("SELECT finish_rule::text FROM workflow_runs WHERE id=$1", id) != "true" {
				t.Fatal("the run is not held to the finish rule, so this shows nothing")
			}
			cli := func(args ...string) string {
				t.Helper()
				l, out := g.lander()
				if code := CLI(t.Context(), append([]string{args[0], "--run", id}, args[1:]...), l.getenv, strings.NewReader(""), out, out, g.srv.Client()); code != 0 {
					t.Fatalf("%v: exit %d\n%s", args, code, out)
				}
				return out.String()
			}
			at := func(status, step string) {
				t.Helper()
				if got := g.one("SELECT status||' '||step FROM workflow_runs WHERE id=$1", id); got != status+" "+step {
					t.Fatalf("the run is %s, want %s %s", got, status, step)
				}
			}
			cli("next", "--summary", "Reviewed the release.")
			at(workflow.Running, "1")
			v := g.reviewed("gateway-v7")
			l, _ := g.lander()
			if err := l.ask(t.Context(), &v); err != nil {
				t.Fatal(err)
			}
			if err := g.askFor(id, v); err != nil {
				t.Fatal(err)
			}
			at(workflow.Waiting, "1")
			if err := g.approve(id, "Publish gateway-v7"); err != nil {
				t.Fatal(err)
			}
			g.exec("UPDATE workflow_runs SET status='running' WHERE id=$1", id) // the host has room again
			if out := cli("next", "--summary", "Approved."); !strings.Contains(out, "Public repo check") {
				t.Errorf("the check's step was not given:\n%s", out)
			}
			at(workflow.Running, "2")
			cli("next", "--summary", "No outgoing commit; the tag names a public commit.")
			at(workflow.Running, "3")
			// The gate keeps the commit the checkout was at: origin's main, as the run has none of its own.
			if got := g.one("SELECT string_agg(step||' '||sha, ',') FROM workflow_run_gate_heads WHERE run_id=$1", id); got != "2 "+g.main {
				t.Errorf("the gate recorded %q", got)
			}
			if code, out := g.land(id, "gateway-v7"); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			at(workflow.Running, "3")
			if says != "" {
				cli("landed", "--nothing", says)
			}
			cli("next", "--summary", "Published gateway-v7.")
			at(workflow.Succeeded, "3")
			if got := g.state(id); got != runner.TagPublished {
				t.Errorf("the tag is %s", got)
			}
			if got := g.one("SELECT coalesce((SELECT reason||' '||cardinality(commits) FROM workflow_run_landing_answers WHERE run_id=$1),'')", id); got != strings.TrimSpace(says+strings.Repeat(" 0", min(len(says), 1))) {
				t.Errorf("the landing answer is %q", got)
			}
			if got := g.one(`SELECT ((SELECT count(*) FROM land_checks WHERE run_id=$1) + (SELECT count(*) FROM repo_land_requests WHERE run_id=$1)
				+ (SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind IN ('landed','land_unchecked')))::text`, id); got != "0" {
				t.Errorf("%s records of a branch land", got)
			}
			if got := g.refs(g.bare); !strings.HasPrefix(got, "refs/heads/main "+g.main+"\nrefs/tags/gateway-v7 ") || strings.Count(got, "\n") != 1 {
				t.Errorf("the remote has\n%s", got)
			}
		})
	}
}

// A plain reply approves nothing, however it reads.
func TestTagReplyIsNoApproval(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 0)
	id := g.asked("gateway-v7")
	if err := g.engine().ReplyFromBrowser(t.Context(), 1, id, "Yes, publish gateway-v7", false); err != nil {
		t.Fatal(err)
	}
	g.toLand(id)
	if code, out := g.land(id, "gateway-v7"); code != 1 || !strings.Contains(out, "not approved") {
		t.Errorf("exit %d\n%s", code, out)
	}
	if got := g.refs(g.bare); got != "refs/heads/main "+g.main {
		t.Errorf("the remote has\n%s", got)
	}
}

func TestTagAskIsChecked(t *testing.T) {
	t.Parallel()
	g := newTagRig(t, 2)
	l, _ := g.lander()
	for name, change := range map[string]func(*workflow.ReleaseTag){
		"a commit not named": func(v *workflow.ReleaseTag) { v.Intervening = v.Intervening[1:] },
		"a commit of nowhere": func(v *workflow.ReleaseTag) {
			v.Intervening = append(slices.Clone(v.Intervening), strings.Repeat("a", 40))
		},
		"an older main":        func(v *workflow.ReleaseTag) { v.Main = v.Intervening[0] },
		"an older live":        func(v *workflow.ReleaseTag) { v.Live = v.Intervening[0] },
		"a commit not on main": func(v *workflow.ReleaseTag) { v.Target = strings.Repeat("a", 40) },
	} {
		v := g.reviewed("gateway-v7")
		change(&v)
		if err := l.ask(t.Context(), &v); err == nil {
			t.Errorf("%s: the CLI would ask", name)
		}
	}
	good := g.reviewed("gateway-v7")
	id := g.newRun("first", 0)
	for name, m := range map[string]workflow.Move{
		"with a change": {Change: &workflow.SignoffChange{Head: g.main}},
		"ahead":         {ForStep: workflow.LandStepID},
		"with a secret": {Secrets: []workflow.SecretRequest{{Name: "Key"}}},
	} {
		m.Move, m.Note, m.Tag = "ask", "Please.", &good
		if err := g.move(id, m); err == nil {
			t.Errorf("an ask %s was taken", name)
		}
	}
	if err := g.askFor(g.newRun("second", 0), good); err == nil || !strings.Contains(err.Error(), "another repository") {
		t.Errorf("a run on another repository: %v", err)
	}
	if err := g.askFor(g.newRun("first", 1), good); err == nil {
		t.Error("an ask at another step was taken")
	}
	if n := g.one("SELECT count(*)::text FROM release_tag_requests"); n != "0" {
		t.Errorf("%s requests were kept", n)
	}
}

func TestTagFlags(t *testing.T) {
	t.Parallel()
	const run = "11111111-2222-4333-8444-555555555555"
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	review := []string{"--target", a, "--reviewed-main", b, "--reviewed-live", b, "--intervening", b}
	ask := append([]string{"ask", "--run", run, "--note", "-", "--tag", "gateway-v7"}, review...)
	m, _, _, err := parseCLI(ask, strings.NewReader("Please."))
	if err != nil || m.Tag == nil || m.Tag.Name != "gateway-v7" || m.Tag.Target != a || !slices.Equal(m.Tag.Intervening, []string{b}) {
		t.Fatalf("%+v %v", m.Tag, err)
	}
	if m, _, _, err := parseCLI([]string{"land", "--run", run, "--tag", "gateway-v7"}, strings.NewReader("")); err != nil || m.Tag == nil {
		t.Fatalf("%+v %v", m.Tag, err)
	}
	if m, _, _, err := parseCLI([]string{"land", "--run", run}, strings.NewReader("")); err != nil || m.Tag != nil {
		t.Fatalf("a branch land: %+v %v", m.Tag, err)
	}
	for _, args := range [][]string{
		{"land", "--tag", "main"},
		{"land", "--tag", ""},
		{"land", "--tag", "refs/tags/gateway-v7"},
		{"land", "--tag", "+gateway-v7"},
		{"land", "--tag", "gateway-v7", "--train"},
		{"land", "--tag", "gateway-v7", "--test", "true"},
		{"land", "--tag", "gateway-v7", "--target", a},
		{"land", "--target", a},
		{"next", "--tag", "gateway-v7"},
		{"ask", "--note", "-", "--tag", "gateway-v7"},
		{"ask", "--note", "-", "--tag", "gateway-v7", "--target", a, "--reviewed-main", b, "--reviewed-live", b},
	} {
		if _, _, _, err := parseCLI(append([]string{args[0], "--run", run}, args[1:]...), strings.NewReader("Please.")); err == nil {
			t.Errorf("%q was taken", args)
		}
	}
}
