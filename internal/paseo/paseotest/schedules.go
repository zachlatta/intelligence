package paseotest

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/coder/websocket"
)

// Schedules, as Paseo 0.15 keeps and answers them: schedule/list, pause and delete. The daemon
// pushes nothing when a schedule changes.

// Schedule is a new-agent schedule as the daemon stores it, with a prompt and a config field (MCP
// servers) a reader must never copy. status is active, paused or completed.
func Schedule(id, status string) map[string]any {
	s := map[string]any{"id": id, "name": "Schedule " + id, "prompt": "check the thing",
		"cadence": map[string]any{"type": "cron", "expression": "0 7 * * *", "timezone": "America/New_York"},
		"target": map[string]any{"type": "new-agent", "config": map[string]any{"provider": "claude", "cwd": "/w/app",
			"model": "claude-opus-5-5", "modeId": "bypassPermissions", "thinkingOptionId": "medium", "isolation": "worktree",
			"archiveOnFinish": true, "title": "Daily check",
			"mcpServers": map[string]any{"secret": map[string]any{"headers": map[string]any{"Authorization": "Bearer never copied"}}}}},
		"status": status, "createdAt": "2026-11-01T10:00:00.000Z", "updatedAt": "2026-11-08T12:05:00.000Z",
		"nextRunAt": "2026-11-09T12:00:00.000Z", "lastRunAt": "2026-11-08T12:05:00.000Z", "pausedAt": nil, "expiresAt": nil,
		"maxRuns": nil}
	if status == "paused" {
		s["pausedAt"], s["nextRunAt"] = "2026-11-08T13:00:00.000Z", nil
	}
	return s
}

// SetSchedules replaces the daemon's schedules.
func (f *Daemon) SetSchedules(s ...map[string]any) { f.mu.Lock(); f.schedules = s; f.mu.Unlock() }

// ScheduleStatus is a schedule's status, "" for none.
func (f *Daemon) ScheduleStatus(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.find(f.schedules, id); i >= 0 {
		return fmt.Sprint(f.schedules[i]["status"])
	}
	return ""
}

// schedule answers the schedule requests; false for any other. Called with f.mu held.
func (f *Daemon) schedule(c *websocket.Conn, id string, msg map[string]any) bool {
	typ := fmt.Sprint(msg["type"])
	if !strings.HasPrefix(typ, "schedule/") {
		return false
	}
	fail := func(err string) {
		f.write(c, session("rpc_error", map[string]any{"requestId": id, "requestType": typ, "error": err, "code": "schedule_request_failed"}))
	}
	if typ == "schedule/list" {
		list := []any{}
		for _, s := range f.schedules {
			list = append(list, maps.Clone(s))
		}
		f.write(c, session("schedule/list/response", map[string]any{"requestId": id, "schedules": list, "error": nil}))
		return true
	}
	sid, _ := msg["scheduleId"].(string)
	i := f.find(f.schedules, sid)
	if i < 0 {
		fail("Schedule not found: " + sid)
		return true
	}
	s := f.schedules[i]
	switch typ {
	case "schedule/pause":
		if s["status"] == "completed" {
			fail("Schedule " + sid + " is already completed")
			return true
		}
		if s["status"] == "active" {
			s["status"], s["pausedAt"], s["nextRunAt"], s["updatedAt"] = "paused", "2026-11-08T13:00:00.000Z", nil, "2026-11-08T13:00:00.000Z"
		}
		f.write(c, session("schedule/pause/response", map[string]any{"requestId": id, "schedule": maps.Clone(s), "error": nil}))
	case "schedule/delete":
		f.schedules = slices.Delete(f.schedules, i, i+1)
		f.write(c, session("schedule/delete/response", map[string]any{"requestId": id, "scheduleId": sid, "error": nil}))
	default:
		fail("Invalid message")
	}
	return true
}
