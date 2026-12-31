package v2web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/runner"
)

func setupStatusRun(t *testing.T) (*v2Rig, string, func(string, string, int) map[string]any) {
	t.Helper()
	g, _ := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: "version: 1\nsetup: ['true']\n"})
	run := g.startFixed(t)
	var st struct{ Root, Container string }
	b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatal("reading the container's state")
	}
	return g, run, func(action, value string, want int) map[string]any {
		t.Helper()
		headers := map[string]string{"Authorization": "Bearer " + g.key, runTokenHeader: st.Root}
		path := "/api/v2/runs/" + run + "/environment/" + action
		in := map[string]any{"container_id": st.Container}
		switch action {
		case "setup-status":
			in["status"] = value
		case "setup-builds":
			in["source"], in["commit"] = "version: 1\nsetup: ['true']\n", strings.Repeat("b", 40)
		default:
			path = "/api/v2/setup-builds/" + action + "/finish"
			in = map[string]any{"result": value, "removed": true}
			delete(headers, runTokenHeader)
		}
		rec := call(t, anon(g.h), http.MethodPost, path, mustJSON(t, in), headers)
		if rec.Code != want {
			t.Fatalf("%s: HTTP %d, want %d", action, rec.Code, want)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
}

func TestSavedSetupReasonInSQLAndOnRun(t *testing.T) {
	t.Parallel()
	g, run, post := setupStatusRun(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, g.d.Owner, g.d.Readonly); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		rows := call(t, g.h, http.MethodPost, "/api/sql", q("SELECT coalesce(setup_build_reason, 'clear') FROM run_environments WHERE run_id = '"+run+"'"), sameOriginFetch)
		page := g.page(run)
		if rows.Code != 200 || !strings.Contains(rows.Body.String(), want) || g.count(`SELECT count(*) FROM run_environments WHERE run_id = $1`, run) != 1 {
			t.Fatalf("SQL, want %q: %s", want, rows.Body)
		}
		if want == "clear" {
			if strings.Contains(page, `id="run-setup-reason"`) {
				t.Error("the run still shows an old refusal")
			}
		} else if !strings.Contains(page, `id="run-setup-reason"`) || !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	setMemory := func(gib int) {
		t.Helper()
		if _, err := g.d.Owner.Exec(ctx, `UPDATE hosts SET mem_total = $1::bigint << 30 WHERE name = 'host-a'`, gib); err != nil {
			t.Fatal(err)
		}
	}
	setMemory(8)
	for range 2 {
		if post("setup-builds", "", 200)["no_room"] == nil {
			t.Fatal("made one with no room")
		}
	}
	check("to spare")
	post("setup-status", "busy", 200)
	check("another is being made")
	post("setup-status", "anything", 400)
	if g.count(`SELECT count(*) FROM saved_setup_builds`) != 0 {
		t.Fatal("a refusal created a build")
	}
	setMemory(32)
	id := post("setup-builds", "", 200)["id"].(string)
	check("clear")
	if post("setup-builds", "", 200)["no_room"] == nil {
		t.Fatal("a second ask displaced the active build")
	}
	check("another is being made")
	post("setup-status", "busy", 200)
	if g.count(`SELECT count(*) FROM saved_setup_builds WHERE id = $1 AND finished_at IS NULL`, id) != 1 {
		t.Fatal("reporting local contention interrupted a build")
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE saved_setup_builds SET result = 'yielded', finished_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if got := post(id, runner.SetupSaved, 200)["result"]; got != runner.SetupYielded {
		t.Fatalf("lost the yield: %v", got)
	}
	check("a run needed the room")
	post("setup-status", "fresh", 200)
	check("clear")
	post(id, runner.SetupFailed, 200)
	check("clear")
	next := post("setup-builds", "", 200)["id"].(string)
	post(next, runner.SetupFailed, 200)
	check("setup or check failed")
	last := post("setup-builds", "", 200)["id"].(string)
	post(last, runner.SetupSaved, 200)
	check("clear")
	// The server accepted the finish but the host could not publish its copy.
	post("setup-status", "publish", 200)
	check("the host could not store the finished setup")
	retry := post("setup-builds", "", 200)["id"].(string)
	post(retry, runner.SetupSaved, 200)
	check("clear")
}

func TestSavedSetupAsksCannotExtendTheCredential(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"idle", "revoked"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			g, run, post := setupStatusRun(t)
			ctx := t.Context()
			lifetime := func() string {
				t.Helper()
				var got string
				if err := g.d.Owner.QueryRow(ctx, `SELECT concat_ws('/', id, last_used_at, hard_expires_at, idle_timeout)
					FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, run).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			if _, err := g.d.Owner.Exec(ctx, `UPDATE hosts SET mem_total = 8::bigint << 30 WHERE name = 'host-a'`); err != nil {
				t.Fatal(err)
			}
			before := lifetime()
			for range 3 {
				post("setup-status", "busy", 200)
				post("setup-builds", "", 200)
			}
			if lifetime() != before {
				t.Fatal("asking again changed the run credential or its idle clock")
			}
			query := `UPDATE run_credentials SET last_used_at = now() - idle_timeout - interval '1 minute' WHERE run_id = $1`
			if end == "revoked" {
				query = `UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'manual' WHERE run_id = $1`
			}
			if _, err := g.d.Owner.Exec(ctx, query, run); err != nil {
				t.Fatal(err)
			}
			post("setup-status", "fresh", 401)
			post("setup-builds", "", 401)
			if g.count(`SELECT count(*) FROM run_credentials WHERE run_id = $1 AND revoked_at IS NULL`, run) != 0 {
				t.Fatal("a retry brought a credential back")
			}
		})
	}
}
