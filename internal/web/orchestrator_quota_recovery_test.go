package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (f *quotaRun) boundaryCall(extra string) {
	f.t.Helper()
	f.exec(`INSERT INTO transcript_entries(host,agent_id,provider,seq_start,seq_end,turn_id,at,received_at,item)
 SELECT 'host-1','first','antigravity',0,0,'move',at+interval '240 ms',at+interval '250 ms',
 jsonb_build_object('type','tool_call','name','run_command','status','completed','error',NULL,'detail',
 jsonb_build_object('type','shell','command','intelligence workflow next --run '||run_id||' --summary '||quote_literal(text)||$1::text,
 'exitCode',0,'output',E'Step 1 is done.\\n\\nStep 2 of 3: Inspect\\n\\nVerify receipt.'))
 FROM workflow_run_events WHERE kind='next'`, extra)
}

func (f *quotaRun) count(kind string) int {
	f.t.Helper()
	var n int
	if err := f.h.d.Owner.QueryRow(f.t.Context(), "SELECT count(*) FROM commands WHERE kind=$1", kind).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *quotaRun) phase(want string) {
	f.t.Helper()
	if got := oneRow(f.t, f.h, "SELECT orchestrator_recovery->>'phase' FROM workflow_runs")[0]; got != want {
		f.t.Fatalf("phase %v, want %s", got, want)
	}
}

func (f *quotaRun) meter(used int) {
	f.clock.Add(time.Second)
	f.exec("UPDATE usage_readings SET used_pct=$1,last_observed=$2,resets_at=$2::timestamptz+interval '1 hour' WHERE provider='antigravity'", used, f.clock.Now())
}

func (f *quotaRun) operator() error {
	f.report()
	return f.e.Resume(f.t.Context(), 1, f.id)
}

func TestOrchestratorQuotaHeldWake(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"waiting", "direct"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, true)
			bots := bot.NewEngine(&bot.Store{DB: f.h.d.Owner, Now: f.clock.Now})
			owner, err := bots.Store.Create(t.Context(), f.h.acct.ID, bot.Owner("owner"), bot.Spec{
				Slug: "helper", Name: "Helper", Provider: "claude", Model: "claude-opus-5-5",
			})
			if err != nil {
				t.Fatal(err)
			}
			f.exec("UPDATE workflow_runs SET owner_bot_id=$2, owner_bot_slug=$3 WHERE id=$1", f.id, owner.ID, owner.Slug)
			check := func(phase string, want int) {
				t.Helper()
				f.pass()
				f.phase(phase)
				f.clock.Add(20 * time.Second) // let the bot's runs fall quiet
				if err := bots.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
				if n := countRows(t, f.h.d, "SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='stalled'", f.id); n != want {
					t.Errorf("%s: %d stall events, want %d", phase, n, want)
				}
				if n := countRows(t, f.h.d, `SELECT count(DISTINCT m.id) FROM bot_run_wakes w
					JOIN bot_messages m ON m.id=w.message_id AND m.bot_id=w.bot_id
					JOIN workflow_run_events v ON v.id=w.event_id AND v.run_id=w.run_id
					WHERE w.run_id=$1 AND w.bot_id=$2 AND w.kind='stalled' AND v.kind='stalled'`, f.id, owner.ID); n != want {
					t.Errorf("%s: %d bot wakes, want %d", phase, n, want)
				}
			}
			want := 1
			if name == "direct" {
				f.exec(`UPDATE workflow_runs SET orchestrator_recovery='{"phase":"resumed","old":"first"}' WHERE id=$1`, f.id)
			} else {
				check("waiting", 1)
				check("waiting", 1) // pinned, still waiting for quota
				if got := needsValue[string](t, f.h.d, "SELECT kind FROM workflow_run_events WHERE run_id=$1 ORDER BY id DESC LIMIT 1", f.id); got != "model_wait" {
					t.Errorf("waiting again: got %s, want model_wait", got)
				}
				f.exec(`UPDATE workflow_runs SET orchestrator_recovery=jsonb_set(orchestrator_recovery,'{at}',to_jsonb($2::timestamptz))
					WHERE id=$1`, f.id, f.clock.Now().Add(-25*time.Hour))
				want = 2
			}
			check("held", want)
			check("held", want)
			f.exec(`UPDATE workflow_runs SET error='Still held', orchestrator_recovery=jsonb_set(orchestrator_recovery,'{reason}','"Still held"') WHERE id=$1`, f.id)
			check("held", want)
		})
	}
}

func TestOrchestratorQuotaBeforeStoppedRecovery(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"closed", "error"} {
		t.Run(status, func(t *testing.T) {
			f := newQuotaRun(t, false)
			f.rep.Paseo.Agents[0].Status = status
			if status == "closed" {
				f.exec("UPDATE workflow_runs SET status='stalled'")
				if err := f.operator(); err != nil {
					t.Fatal(err)
				}
			} else {
				f.pass()
			}
			f.phase("waiting")
			f.pass()
			f.meter(10)
			f.pass()
			if err := f.operator(); err == nil {
				t.Fatal("quota recovery resumed a stopped session")
			}
			f.phase("waiting")
			f.noWake()
			if f.count("send_message") != 1 {
				t.Fatal("ordinary continuation bypassed quota recovery")
			}
			f.rep.Paseo.Agents[0].Status = "idle"
			f.pass()
			f.phase("resumed")
			succeed(t, f.b, f.b.command(), "{}")
			if f.count("send_message") != 2 {
				t.Fatal("expected one in-place recovery")
			}
		})
	}
}

func TestOrchestratorQuotaOriginal(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"completed tool", "failed tool", "expired", "second exhaustion", "failed archive", "changed evidence"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, false)
			if name == "second exhaustion" {
				f.exec(`UPDATE workflow_runs SET orchestrator_recovery='{"phase":"resumed","old":"first"}'`)
			}
			inPlace := strings.HasSuffix(name, " tool")
			if inPlace {
				f.exec(`UPDATE transcript_entries SET item=jsonb_build_object('type','tool_call','name','run_command','status',$1::text,'detail','{"type":"shell","command":"submit-ticket"}'::jsonb) WHERE seq_start=1`, strings.TrimSuffix(name, " tool"))
			}
			f.pass()
			switch name {
			case "expired":
				f.exec(`UPDATE workflow_runs SET orchestrator_recovery=jsonb_set(orchestrator_recovery,'{at}',to_jsonb(now()-interval '25 hours'))`)
			case "failed archive":
				f.pass()
				failCommand(t, f.b, f.b.command(), "archive failed")
			case "changed evidence":
				f.exec(`UPDATE transcript_entries SET item=item-'clientMessageId' WHERE seq_start=3`)
			}
			f.clock.Add(time.Minute)
			f.pass()
			if !inPlace {
				f.phase("held")
			}
			if err := f.operator(); err == nil {
				t.Fatal("resumed without fresh quota")
			}
			f.meter(10)
			f.rep.Paseo.Agents[1].Status = "running"
			f.pass()
			if err := f.operator(); err == nil {
				t.Fatal("resumed with active worker")
			}
			f.rep.Paseo.Agents[1].Status = "idle"
			if inPlace {
				f.concurrentPass()
			} else if err := f.operator(); err != nil {
				t.Fatal(err)
			}
			f.phase("resumed")
			c := f.b.command()
			var a hostclient.AgentArgs
			if c.Kind != "send_message" || json.Unmarshal(c.Args, &a) != nil || a.AgentID != "first" || strings.Contains(a.Text, "Submit one ticket") || !strings.Contains(a.Text, "external") {
				t.Fatal("expected a context-preserving continuation only")
			}
			succeed(t, f.b, c, "{}")
			f.pass()
			if f.count("send_message") != 2 || f.count("create_agent") != 0 {
				t.Fatal("duplicate wake")
			}
		})
	}
}

func TestOrchestratorQuotaRestore(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.pass()
	f.pass()
	succeed(t, f.b, f.b.command(), "{}")
	agents := f.rep.Paseo.Agents
	f.rep.Paseo.Agents = agents[1:]
	f.clock.Add(12 * time.Minute)
	f.meter(10)
	f.pass()
	f.phase("held")
	if err := f.operator(); err == nil {
		t.Fatal("resumed a missing original agent")
	}
	// An operator restored the session in Paseo without sending a prompt.
	f.rep.Paseo.Agents = agents
	f.exec(`UPDATE transcript_entries SET item='{"type":"tool_call","status":"running"}' WHERE seq_start=1`)
	if err := f.operator(); err == nil {
		t.Fatal("resumed with unresolved work")
	}
	f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{status}','"completed"') WHERE seq_start=1`)
	if err := f.operator(); err != nil {
		t.Fatal(err)
	}
	f.phase("resumed")
	if err := f.operator(); err == nil || f.count("archive_agent") != 1 || f.count("create_agent") != 0 || f.count("send_message") != 2 {
		t.Fatal("duplicate resume or handoff command")
	}
}

func TestOrchestratorQuotaResync(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.pass()
	f.exec(`UPDATE transcripts SET epoch='new'`)
	f.exec(`UPDATE transcript_entries SET seq_start=8,seq_end=8 WHERE seq_start=4`)
	f.meter(10)
	f.pass()
	f.noWake()
	f.rep.Paseo.Agents[0].AttentionReason = "permission"
	if err := f.operator(); err == nil {
		t.Fatal("ignored permission")
	}
	f.rep.Paseo.Agents[0].AttentionReason = ""
	f.exec(`UPDATE transcript_entries SET at=at-interval '1 minute' WHERE seq_start=8`)
	if err := f.operator(); err == nil {
		t.Fatal("original session not verified")
	}
	f.exec(`UPDATE transcript_entries SET at=at+interval '1 minute' WHERE seq_start=8`)
	if err := f.operator(); err != nil {
		t.Fatal(err)
	}
	f.phase("resumed")
}

func TestOrchestratorQuotaNewerTurn(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"worked", "exhausted again", "unfinished tool", "failed archive", "restored original"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, false)
			exhausted := name == "exhausted again"
			if exhausted {
				f.exec(`UPDATE workflow_runs SET orchestrator_recovery='{"phase":"resumed","old":"first"}'`)
			}
			f.pass()
			archives := 0
			switch name {
			case "failed archive", "restored original":
				f.pass()
				f.phase("archiving")
				archives = 1
				agents := f.rep.Paseo.Agents
				if name == "failed archive" {
					failCommand(t, f.b, f.b.command(), "archive failed")
					f.clock.Add(time.Second)
				} else {
					succeed(t, f.b, f.b.command(), "{}")
					f.rep.Paseo.Agents = agents[1:]
					f.clock.Add(12 * time.Minute)
				}
				f.pass()
				f.phase("held")
				f.rep.Paseo.Agents = agents
				f.report()
			case "exhausted again":
				f.phase("held")
				f.meter(10) // Healthy observations before the next failure no longer suffice.
			default:
				f.phase("waiting")
			}
			checkCommands := func(messages int) {
				t.Helper()
				if f.count("archive_agent") != archives || f.count("create_agent") != 0 || f.count("send_message") != messages {
					t.Fatalf("expected %d archives, no creation and %d messages", archives, messages)
				}
			}

			// A direct session turn has no Intelligence command or continuation.
			f.clock.Add(time.Minute)
			f.exec(`INSERT INTO transcript_entries(host,agent_id,provider,seq_start,seq_end,turn_id,at,received_at,item)
 SELECT host,agent_id,provider,n,n,'later',$1,$1,
 CASE WHEN n=5 THEN '{"type":"user_message","text":"Check progress"}'::jsonb
 WHEN $2 THEN item || '{"messageId":"step-7"}'
 ELSE '{"type":"assistant_message","text":"The receipt is saved."}'::jsonb END
 FROM transcript_entries CROSS JOIN (VALUES(5),(7)) entries(n) WHERE seq_start=4`, f.clock.Now(), exhausted)
			f.concurrentPass()
			checkCommands(1)
			f.move("first", `{"move":"next"}`, 409)
			if err := f.operator(); err == nil {
				t.Fatal("resumed without quota readings after exhaustion")
			}
			f.meter(10)
			f.concurrentPass()
			checkCommands(1)
			if name == "unfinished tool" {
				f.exec(`INSERT INTO transcript_entries(host,agent_id,provider,seq_start,seq_end,turn_id,at,received_at,item)
 SELECT host,agent_id,provider,6,6,turn_id,at,received_at,'{"type":"tool_call","name":"run_command","status":"running"}'
 FROM transcript_entries WHERE seq_start=7`)
				for _, status := range []string{"running", "unknown"} {
					f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{status}',to_jsonb($1::text)) WHERE seq_start=6`, status)
					if err := f.operator(); err == nil {
						t.Fatalf("resumed with %s tool", status)
					}
					checkCommands(1)
				}
				f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{status}','"completed"') WHERE seq_start=6`)
			}
			if err := f.operator(); err != nil {
				t.Fatal(err)
			}
			f.phase("resumed")
			c := f.b.command()
			var a hostclient.AgentArgs
			if c.Kind != "send_message" || json.Unmarshal(c.Args, &a) != nil || a.AgentID != "first" {
				t.Fatal("expected a continuation in the original session")
			}
			succeed(t, f.b, c, "{}")
			if err := f.operator(); err == nil {
				t.Fatal("accepted duplicate Resume")
			}
			f.move("first", `{"move":"next","summary":"Verified receipt"}`, 200)
			f.concurrentPass()
			checkCommands(2) // The initial continuation and one manual resume.
		})
	}
}

func TestOrchestratorQuotaBoundarySafety(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"compound", "separate", "wrong run", "failed", "wrong result", "duplicate", "late", "substitution"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, false)
			extra := ""
			if name == "compound" {
				extra = " && submit-ticket"
			}
			f.boundaryCall(extra)
			switch name {
			case "separate":
				f.exec(`UPDATE transcript_entries SET item='{"type":"tool_call","name":"run_command","status":"completed"}' WHERE seq_start=1`)
			case "wrong run":
				f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{detail,command}',to_jsonb(replace(item->'detail'->>'command',$1::text,'other'))) WHERE seq_start=0`, f.id)
			case "failed":
				f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{detail,exitCode}','1') WHERE seq_start=0`)
			case "wrong result":
				f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{detail,output}','"Step 2 is done."') WHERE seq_start=0`)
			case "duplicate":
				f.exec(`UPDATE transcript_entries SET item=t.item,at=t.at FROM (SELECT item,at FROM transcript_entries WHERE seq_start=0)t WHERE seq_start=1`)
			case "late":
				f.exec(`UPDATE transcript_entries SET at=at+interval '30 seconds' WHERE seq_start=0`)
			case "substitution":
				f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{detail,command}',to_jsonb('intelligence workflow next --run '||$1::text||' --summary "$(submit-ticket)"')) WHERE seq_start=0`, f.id)
			}
			f.pass()
			f.pass()
			f.noWake()
		})
	}
}

func TestOrchestratorQuotaLateArchive(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"late", "held after archive", "held after create"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, false)
			f.rep.Paseo.Agents[1].Status = "running"
			f.pass()
			f.clock.Add(9*time.Minute + 30*time.Second)
			f.rep.Paseo.Agents[1].Status = "idle"
			f.pass()
			f.phase("archiving")
			c := f.b.command()
			succeed(t, f.b, c, "{}")
			f.rep.Paseo.Agents = f.rep.Paseo.Agents[1:]
			advance := func(held bool) {
				t.Helper()
				if !held {
					f.clock.Add(time.Minute)
					f.pass()
					return
				}
				f.clock.Add(12 * time.Minute)
				f.meter(100)
				f.pass()
				f.phase("held")
				if err := f.operator(); err != nil {
					t.Fatal(err)
				}
			}
			advance(name == "held after archive")
			f.phase("creating")
			c = f.b.command()
			succeed(t, f.b, c, `{"agentId":"second","workspaceId":"work"}`)
			f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "second", WorkspaceID: "work", Status: "idle", Provider: "claude", Model: "claude-opus-5-6"})
			advance(name == "held after create")
			f.phase("replaced")
			if f.count("archive_agent") != 1 || f.count("create_agent") != 1 || f.count("send_message") != 2 {
				t.Fatal("duplicate command")
			}
			f.move("first", `{"move":"next"}`, 409)
		})
	}
}

func TestOrchestratorQuotaHistoryAndSecret(t *testing.T) {
	t.Parallel()
	f := quotaFixture(t, false, true)
	f.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,text) SELECT id,account_id,created_at,'status','Checking receipt' FROM workflow_runs`)
	f.pass()
	f.pass()
	succeed(t, f.b, f.b.command(), "{}")
	f.rep.Paseo.Agents = f.rep.Paseo.Agents[1:]
	f.clock.Add(time.Second)
	f.pass()
	f.phase("creating")
	succeed(t, f.b, f.b.command(), `{"agentId":"second","workspaceId":"work"}`)
	f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "second", WorkspaceID: "work", Status: "idle", Provider: "claude", Model: "claude-opus-5-6"})
	f.clock.Add(time.Second)
	f.pass()
	f.phase("replaced")
	var a hostclient.AgentArgs
	if json.Unmarshal(f.b.command().Args, &a) != nil || !strings.Contains(a.Text, "receipt saved.\nstatus Checking receipt") {
		t.Error("history lacks real line break")
	}
	f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "reader", ParentID: "second", WorkspaceID: "work", Status: "idle"})
	f.report()
	// A host's report holds its unfinished runs like this while it is stored: a fetch must not wait.
	defer holdRun(t, f.h.d.Owner, f.id, "KEY SHARE")()
	for _, agent := range []string{"first", "", "builder", "second", "reader"} {
		h := hostJSON(keyOf(t, f.h, "host-1"))
		h[workflow.AgentHeader] = agent
		rec := call(t, anon(f.h), "POST", "/api/workflow-runs/"+f.id+"/secrets/fetch", `{"name":"receipt"}`, h)
		if agent == "second" || agent == "reader" {
			if rec.Code != 200 {
				t.Errorf("replacement fetch %d", rec.Code)
			}
		} else if rec.Code != 409 {
			t.Errorf("untrusted fetch by %q returned %d", agent, rec.Code)
		}
	}
	if n := oneRow(t, f.h, "SELECT count(*) FROM audit WHERE action = 'run.secret_fetched'")[0]; n != float64(2) {
		t.Error("unexpected secret fetch")
	}
}

func TestOrchestratorQuotaPinLanguage(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"Use only GPT models for the orchestrator", "OpenAI", "claude", "opus", "sonnet", "Haiku", "Anthropic", "Codex", "antigravity", "gemini", "Fable", "keep the current provider", "keep this model", "stay on this model", "stay on this provider", "do not switch model", "do not switch provider"} {
		t.Run(s, func(t *testing.T) {
			f := newQuotaRun(t, false)
			f.exec("UPDATE workflow_runs SET input=$1", s)
			f.pass()
			f.pass()
			f.noWake()
			f.phase("waiting")
		})
	}
}
