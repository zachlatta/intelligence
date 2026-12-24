package web

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const agyTokenEnded = `[System Error] agent executor error: generating and executing: request failed: Post "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse": oauth2: token expired and refresh token is not set`

// newLeasedRig is newAgyRig on a devbox that leases lease@example.com from the broker, whose own
// copy works for another hour and which the devbox has synced. A builder works under orch-1.
func newLeasedRig(t *testing.T) *loginRig {
	t.Helper()
	return leaseTo(t, newAgyRig(t, true))
}

func leaseTo(t *testing.T, g *loginRig) *loginRig {
	t.Helper()
	g.rep.Paseo.Agents = append(g.rep.Paseo.Agents, hostclient.Agent{ID: "sub-1", WorkspaceID: "w-run", ParentID: "orch-1", Title: "Builder",
		Provider: "antigravity", Model: "gemini-3-pro", Status: "idle"})
	g.report(t)
	g.execSQL(t, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		SELECT account_id, 'antigravity', 'lease@example.com', '', $1::timestamptz + interval '1 hour', $1, $1 FROM host_keys WHERE host = 'host-1'`, g.clock.Now())
	g.execSQL(t, `INSERT INTO devbox_credential_leases (account_id, host, login_id, provider, login, issued_at, expires_at, last_synced_at, synced_access_expires_at)
		SELECT account_id, 'host-1', id, provider, login, $1, $1::timestamptz + interval '1 day', $1, access_expires_at FROM broker_provider_logins`, g.clock.Now())
	return g
}

// synced has the devbox take its leases now, with a token that ends in left.
func (g *loginRig) synced(t *testing.T, left time.Duration) {
	t.Helper()
	g.execSQL(t, `UPDATE devbox_credential_leases SET last_synced_at = $1, synced_access_expires_at = $2, syncs = syncs + 1`,
		g.clock.Now(), g.clock.Now().Add(left))
}

func (g *loginRig) execSQL(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := g.d.Owner.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// agyEnds sends agent's transcript ending at seq in the error of a token that ended in agy's memory.
func agyEnds(t *testing.T, g *loginRig, agent string, seq int) {
	t.Helper()
	item, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": agyTokenEnded})
	if ack := g.b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{Host: "host-1", AgentID: agent,
		Epoch: "e", Replace: true, Entries: []hostclient.TranscriptEntry{{SeqStart: seq, SeqEnd: seq, Provider: "antigravity", At: g.clock.Now(), Item: item}}}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func (g *loginRig) reloads(t *testing.T) (agents []string) {
	t.Helper()
	for _, r := range g.sql(t, "SELECT args->>'agentId' FROM commands WHERE kind = 'refresh_agent' ORDER BY created_at, id") {
		agents = append(agents, r[0].(string))
	}
	return agents
}

func (g *loginRig) alerts(t *testing.T) int {
	t.Helper()
	return len(g.sql(t, "SELECT 1 FROM login_alerts"))
}

// The broker's login works and only the devbox's agents hold an old token: no one is asked to fix a
// login. The agent is reloaded and carries on at the next pass, and its history says what happened.
func TestAStaleLeasedTokenIsRepairedWithoutAnAlert(t *testing.T) {
	t.Parallel()
	g := newLeasedRig(t)
	agyEnds(t, g, "orch-1", 20)
	if n := g.alerts(t); n != 0 {
		t.Errorf("%d login alerts for a login that works", n)
	}
	if s := g.status(t, "orch-1"); s != "waiting" {
		t.Fatalf("status %q", s)
	}
	g.recover(t) // no wait, no meter reading and no Mark fixed
	if got := g.reloads(t); len(got) != 1 || got[0] != "orch-1" {
		t.Fatalf("reloads = %v, want orch-1's", got)
	}
	if m := g.messages(t); len(m) != 1 || m[0].AgentID != "orch-1" || m[0].AfterCommand == nil {
		t.Fatalf("messages = %+v, want orch-1 resumed after its reload", m)
	}
	rows := g.sql(t, "SELECT i.login, i.resolved_by, i.resolved_note FROM agent_interruptions x JOIN login_incidents i ON i.id = x.incident_id")
	if len(rows) != 1 || rows[0][0] != "lease@example.com" || rows[0][1] != "broker" || !strings.Contains(rows[0][2].(string), "broker") {
		t.Errorf("history = %v", rows)
	}
	if ev := g.sql(t, "SELECT text FROM workflow_run_events WHERE kind = 'interrupted'"); len(ev) != 1 || !strings.Contains(ev[0][0].(string), "the login itself works") {
		t.Errorf("run event = %v", ev)
	}
}

// A sub-agent is reloaded by Intelligence itself, whatever its parent does with the note about it.
func TestAStaleSubAgentIsReloadedForItsParent(t *testing.T) {
	t.Parallel()
	g := newLeasedRig(t)
	agyEnds(t, g, "sub-1", 30)
	g.recover(t)
	if got := g.reloads(t); len(got) != 1 || got[0] != "sub-1" {
		t.Fatalf("reloads = %v, want sub-1's", got)
	}
	if m := g.messages(t); len(m) != 1 || m[0].AgentID != "orch-1" || m[0].AfterCommand != nil || !strings.Contains(m[0].Text, "paseo send sub-1") {
		t.Fatalf("messages = %+v, want its parent told, even if the reload fails", m)
	}
	if n := g.alerts(t); n != 0 {
		t.Errorf("%d login alerts", n)
	}
}

// Reloading helps only once the devbox holds a token that will last: until its next sync, it waits.
func TestARepairWaitsForTheDevboxToSync(t *testing.T) {
	t.Parallel()
	g := newLeasedRig(t)
	g.synced(t, 3*time.Minute)
	agyEnds(t, g, "orch-1", 20)
	g.recover(t)
	if m, r := g.messages(t), g.reloads(t); len(m) != 0 || len(r) != 0 {
		t.Fatalf("resumed onto the token that is ending: %+v, reloads %v", m, r)
	}
	if n := g.alerts(t); n != 0 {
		t.Errorf("%d login alerts while the next sync is due", n)
	}
	g.synced(t, time.Hour)
	g.recover(t)
	if m := g.messages(t); len(m) != 1 {
		t.Fatalf("messages after the sync = %+v", m)
	}
}

// Failing again right after a reload still backs off and stops after three tries.
func TestARepairThatDoesNotHelpBacksOff(t *testing.T) {
	t.Parallel()
	g := newLeasedRig(t)
	g.execSQL(t, `UPDATE broker_provider_logins SET access_expires_at = $1::timestamptz + interval '1 day'`, g.clock.Now())
	for i, wait := range []time.Duration{0, 5 * time.Minute, 15 * time.Minute} {
		g.synced(t, 24*time.Hour)
		agyEnds(t, g, "orch-1", 20+2*i)
		if wait > 0 {
			g.clock.Add(wait - time.Minute)
			g.synced(t, 24*time.Hour)
			g.recover(t)
			if n := len(g.messages(t)); n != i {
				t.Fatalf("try %d: %d messages before %s", i+1, n, wait)
			}
			g.clock.Add(2 * time.Minute)
			g.report(t) // the host is still there
		}
		g.recover(t)
		if n := len(g.messages(t)); n != i+1 {
			t.Fatalf("try %d: %d messages", i+1, n)
		}
		g.clock.Add(time.Second)
	}
	agyEnds(t, g, "orch-1", 40)
	g.recover(t)
	if s := g.status(t, "orch-1"); s != "gave_up" {
		t.Errorf("after three repairs: %q, want gave_up", s)
	}
}

// When the broker's login itself is broken someone has to act: the alert opens as before and nothing
// is resumed. Once the broker works again the alert closes by itself and the agent carries on.
func TestABrokenBrokerLoginStillAlerts(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]string{
		"refused":              `UPDATE broker_provider_logins SET status = 'needs_enroll'`,
		"out of token":         `UPDATE broker_provider_logins SET status = 'refresh_failing', access_expires_at = '2020-01-01Z'`,
		"disabled":             `UPDATE broker_provider_logins SET enabled = false`,
		"not leased here":      `UPDATE devbox_credential_leases SET revoked_at = now(), revoke_reason = 'manual'`,
		"another login leased": `UPDATE devbox_credential_leases SET login = 'other@example.com'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLeasedRig(t)
			g.execSQL(t, broken)
			agyEnds(t, g, "orch-1", 20)
			if len(g.sql(t, "SELECT 1 FROM login_alerts WHERE kind = 'broken' AND host = 'host-1'")) != 1 {
				t.Error("no alert for a login someone has to fix")
			}
			g.clock.Add(3 * time.Minute)
			g.report(t)
			g.recover(t)
			if m := g.messages(t); len(m) != 0 {
				t.Fatalf("resumed on a broken login: %+v", m)
			}
			g.execSQL(t, `UPDATE broker_provider_logins SET status = 'active', enabled = true, access_expires_at = $1::timestamptz + interval '1 hour'`, g.clock.Now())
			g.execSQL(t, `UPDATE devbox_credential_leases SET revoked_at = NULL, revoke_reason = '', login = 'lease@example.com'`)
			g.synced(t, time.Hour)
			g.recover(t)
			if len(g.sql(t, "SELECT 1 FROM login_alerts WHERE host = 'host-1'")) != 0 {
				t.Error("the alert outlives the fix")
			}
			if m := g.messages(t); len(m) != 1 {
				t.Errorf("messages once it works = %+v", m)
			}
		})
	}
}

// A lease says nothing about a host that does not take it: one with a login of its own, which never
// synced it, or one whose sync stopped. There the login may well be what broke, so the warning shows
// and stays, and the agent is resumed as on any host, never held for a token that is not coming.
func TestALeaseTheHostDoesNotTakeChangesNothing(t *testing.T) {
	t.Parallel()
	for name, untaken := range map[string]string{
		"never synced": `UPDATE devbox_credential_leases SET syncs = 0, last_synced_at = NULL, synced_access_expires_at = NULL`,
		"sync stopped": `UPDATE devbox_credential_leases SET last_synced_at = last_synced_at - interval '6 minutes',
			synced_access_expires_at = last_synced_at - interval '1 minute'`,
	} {
		for _, metered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, metered %t", name, metered), func(t *testing.T) {
				t.Parallel()
				g := leaseTo(t, newAgyRig(t, metered))
				g.execSQL(t, untaken)
				agyEnds(t, g, "orch-1", 20)
				g.recover(t)
				if n := g.alerts(t); n != 1 {
					t.Errorf("%d login alerts, want the host's own", n)
				}
				if ev := g.sql(t, "SELECT text FROM workflow_run_events WHERE kind = 'interrupted'"); len(ev) != 1 || strings.Contains(ev[0][0].(string), "the login itself works") {
					t.Errorf("run event = %v", ev)
				}
				if metered { // its meter reads the login as working again, which closes the incident
					agyUsage(t, g)
				}
				g.recover(t)
				if m := g.messages(t); len(m) != 0 {
					t.Fatalf("resumed without the usual wait: %+v", m)
				}
				g.clock.Add(2 * time.Minute)
				g.report(t)
				g.recover(t)
				if m := g.messages(t); len(m) != 1 || m[0].AgentID != "orch-1" || m[0].AfterCommand == nil {
					t.Fatalf("messages after the usual wait = %+v, want orch-1 resumed", m)
				}
				if n := len(g.sql(t, "SELECT 1 FROM login_incidents WHERE resolved_by = 'broker'")); n != 0 {
					t.Error("closed by a lease the host does not take")
				}
			})
		}
	}
}

// A few missed syncs do not make it a login to fix, and once a stopped sync is back the warning goes.
func TestALeaseCountsWhileItsSyncIsRecent(t *testing.T) {
	t.Parallel()
	g := newLeasedRig(t)
	g.clock.Add(4 * time.Minute)
	g.report(t)
	agyEnds(t, g, "orch-1", 20)
	if n := g.alerts(t); n != 0 {
		t.Errorf("%d login alerts 4 minutes after a sync", n)
	}
	g.clock.Add(2 * time.Minute)
	g.report(t)
	agyEnds(t, g, "sub-1", 30)
	if n := g.alerts(t); n != 1 {
		t.Errorf("%d login alerts 6 minutes after a sync, want 1", n)
	}
	g.synced(t, time.Hour)
	g.recover(t)
	if n := g.alerts(t); n != 0 {
		t.Errorf("%d login alerts once it syncs again", n)
	}
}
