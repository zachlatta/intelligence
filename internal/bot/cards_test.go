package bot

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func (f *engineFixture) seedPendingTargets(account int64) (proposalID, signoffRunID, scheduleID, tokenID string) {
	f.t.Helper()
	var wfID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
		VALUES ($1, 'Example Task', '', 1, now(), now()) RETURNING id::text`, account).Scan(&wfID); err != nil {
		f.t.Fatal(err)
	}
	def := `{"steps":[{"title":"Sign off","kind":"signoff"}]}`
	f.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2::uuid, 1, $3::jsonb, now())`, account, wfID, def)

	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, proposer, before_state, expires_at, created_at)
		SELECT $1, 'run', w.id, 'Ship docs update', 'Update README', 'bot',
		       jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		       now() + interval '1 day', now()
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $2::uuid RETURNING id::text`, account, wfID).Scan(&proposalID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'Deploy release', 'Ship v1', 0, 'waiting', now(), now()) RETURNING id::text`, account, wfID).Scan(&signoffRunID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, cron, timezone, status, created_by, updated_by, source, created_at, updated_at)
		VALUES ($1, $2::uuid, 'Nightly check', 'Check status', '0 8 * * *', 'UTC', 'pending_approval', 'host:host-1', 'host:host-1', 'host', now(), now()) RETURNING id::text`, account, wfID).Scan(&scheduleID); err != nil {
		f.t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-1', 'Approve routine deploys', 'all', '', ARRAY['approve'], 3600, $2, now() + interval '1 hour', now())
		RETURNING id::text`, account, "claim-"+wfID).Scan(&tokenID); err != nil {
		f.t.Fatal(err)
	}
	return proposalID, signoffRunID, scheduleID, tokenID
}

func (f *engineFixture) messageInvocations(msgID int64) []MCPAppInvocation {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT `+mcpAppColumns+` FROM bot_mcp_app_invocations WHERE message_id = $1 ORDER BY created_at, id`, msgID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []MCPAppInvocation
	for rows.Next() {
		inv, err := scanMCPApp(rows)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, inv)
	}
	return out
}

func (f *engineFixture) addToolCallEntry(host, agentID string, seq int, item any) {
	f.t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ($1, $2, 'e1', now()) ON CONFLICT DO NOTHING`, host, agentID)
	f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, received_at) VALUES ($1, $2, $3, $3, $4::jsonb, $5)`,
		host, agentID, seq, string(b), f.clock.Now())
}

func TestCaptureMCPAppsFromTranscriptStripsEmbedURLAndEnforcesAccountBoundary(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	annProp, annRun, annSched, annTok := f.seedPendingTargets(f.ann)
	bobProp, _, _, _ := f.seedPendingTargets(f.bob)

	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Review pending items", "ag-1")

	// 1. Real Paseo Claude provider MCP tool call shape:
	// name: "mcp__intelligence__show_proposal", mcp: {server, tool}, detail: {type: "unknown", output: {output: ...}}.
	f.addToolCallEntry("host-1", "ag-1", 1, map[string]any{
		"type":   "tool_call",
		"name":   "mcp__intelligence__show_proposal",
		"mcp":    map[string]any{"server": "intelligence", "tool": "show_proposal"},
		"status": "completed",
		"detail": map[string]any{
			"type": "unknown",
			"output": map[string]any{
				"output": map[string]any{
					"id":          annProp,
					"approvalURL": "https://intel.example.com/workflow-proposals/" + annProp,
					"embedURL":    "https://intel.example.com/embed/workflow-proposals/" + annProp + "?token=secret-tok",
				},
			},
		},
	})
	// 2. Shell `pdw call intelligence__show_agent_token` returning MCP CallToolResult JSON.
	pdwTokOut, _ := json.Marshal(map[string]any{
		"content": []any{map[string]any{
			"type": "text",
			"text": `{"id":"` + annTok + `","agentTokenURL":"https://intel.example.com/agent-tokens#token-` + annTok + `","embedURL":"https://intel.example.com/embed/agent-tokens/` + annTok + `?token=secret-tok2"}`,
		}},
	})
	f.addToolCallEntry("host-1", "ag-1", 2, map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call intelligence__show_agent_token --data '{"id":"` + annTok + `"}'`,
			"output":  string(pdwTokOut),
		},
	})
	// 3. Direct MCP tool call for show_schedule + show_signoff.
	f.addToolCallEntry("host-1", "ag-1", 3, map[string]any{
		"type":   "tool_call",
		"name":   "show_schedule",
		"status": "completed",
		"detail": map[string]any{
			"type": "mcp",
			"output": map[string]any{
				"id":          annSched,
				"scheduleURL": "https://intel.example.com/schedules/" + annSched,
			},
		},
	})
	f.addToolCallEntry("host-1", "ag-1", 4, map[string]any{
		"type":   "tool_call",
		"name":   "show_signoff",
		"status": "completed",
		"detail": map[string]any{
			"type": "mcp",
			"output": map[string]any{
				"id":         annRun,
				"askEventId": 42,
				"signoffURL": "https://intel.example.com/workflow-runs/" + annRun,
			},
		},
	})
	// 4. PDW MCP App tool with explicit _meta.ui.resourceUri.
	pdwMutOut, _ := json.Marshal(map[string]any{
		"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://pdw/mutation"}},
		"structuredContent": map[string]any{
			"mutationId": "mut-1",
			"embedURL":   "https://pdw.example.com/embed/mut-1?token=stripme",
		},
	})
	f.addToolCallEntry("host-1", "ag-1", 5, map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call propose_mutation --data '{}'`,
			"output":  string(pdwMutOut),
		},
	})
	// 5. Cross-account proposal from bob: MUST NOT be captured.
	f.addToolCallEntry("host-1", "ag-1", 6, map[string]any{
		"type":   "tool_call",
		"name":   "intelligence__show_proposal",
		"status": "completed",
		"detail": map[string]any{
			"type": "unknown",
			"output": map[string]any{
				"id":          bobProp,
				"approvalURL": "https://intel.example.com/workflow-proposals/" + bobProp,
			},
		},
	})
	// 6. Failed tool call: MUST NOT be captured.
	f.addToolCallEntry("host-1", "ag-1", 7, map[string]any{
		"type":   "tool_call",
		"name":   "pdw__propose_mutation",
		"status": "failed",
		"detail": map[string]any{
			"type":   "unknown",
			"output": map[string]any{"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://pdw/mutation"}}, "mutationId": "mut-failed"},
		},
	})

	// 7. Real Paseo mcp__pdw__propose_mutation WITHOUT _meta: MUST NOT be misclassified as Intelligence!
	f.addToolCallEntry("host-1", "ag-1", 8, map[string]any{
		"type":   "tool_call",
		"name":   "mcp__pdw__propose_mutation",
		"mcp":    map[string]any{"server": "pdw", "tool": "propose_mutation"},
		"status": "completed",
		"detail": map[string]any{
			"type": "unknown",
			"output": map[string]any{
				"output": map[string]any{"id": annProp, "approvalURL": "https://pdw.example.com/mutations/1"},
			},
		},
	})
	// 8. Unsupported MCP server (e.g. figma): MUST NOT be captured (avoids dead 404 iframes).
	f.addToolCallEntry("host-1", "ag-1", 9, map[string]any{
		"type":   "tool_call",
		"name":   "mcp__figma__show_design",
		"mcp":    map[string]any{"server": "figma", "tool": "show_design"},
		"status": "completed",
		"detail": map[string]any{
			"type": "unknown",
			"output": map[string]any{
				"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://figma/canvas"}},
				"id":    "frame-1",
			},
		},
	})

	// Writing a living page MUST NOT create any custom page card.
	if _, err := f.s.HostWriteFile(f.ctx, f.ann, "host-1", m.TurnID, "pages/weekly-plan.md", "# Weekly Plan\n\nBody.\n", "new"); err != nil {
		t.Fatal(err)
	}

	// Plain reply text with URLs (no tool call) MUST NOT be regex-scraped into cards;
	// only the 5 valid MCP App tool calls above are captured.
	reply, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Here are your reviews. Also see /workflow-proposals/"+bobProp)
	if err != nil {
		t.Fatal(err)
	}

	invs := f.messageInvocations(reply.ID)
	if len(invs) != 5 {
		t.Fatalf("captured invocations = %d, want 5: %+v", len(invs), invs)
	}
	for _, inv := range invs {
		raw := strings.ToLower(string(inv.ToolResult))
		if strings.Contains(raw, "embedurl") || strings.Contains(raw, "secret-tok") || strings.Contains(raw, "stripme") {
			t.Errorf("invocation %s leaked embedURL/token: %s", inv.ID, inv.ToolResult)
		}
		if strings.Contains(string(inv.ToolResult), bobProp) {
			t.Errorf("invocation %s leaked cross-account proposal %s", inv.ID, bobProp)
		}
	}
	var intelCount, pdwCount int
	for _, inv := range invs {
		switch inv.Server {
		case MCPServerIntelligence:
			if inv.ResourceURI != MCPReviewAppURI {
				t.Errorf("intelligence inv URI = %q, want %q", inv.ResourceURI, MCPReviewAppURI)
			}
			intelCount++
		case MCPServerPDW:
			if inv.ResourceURI != "ui://pdw/mutation" {
				t.Errorf("pdw inv URI = %q, want ui://pdw/mutation", inv.ResourceURI)
			}
			pdwCount++
		default:
			t.Errorf("unexpected server %q in %+v", inv.Server, inv)
		}
	}
	if intelCount != 4 || pdwCount != 1 {
		t.Errorf("counts = (intel:%d, pdw:%d), want (4, 1)", intelCount, pdwCount)
	}
}

func TestNoRegexURLScrapingWithoutToolCalls(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	annProp, _, _, _ := f.seedPendingTargets(f.ann)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Just mention the link", "ag-1")
	reply, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "See /workflow-proposals/"+annProp)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.messageInvocations(reply.ID); len(got) != 0 {
		t.Fatalf("plain URL in reply produced %d invocations, want 0", len(got))
	}
}

func TestExtractPDWCallNamespacedProxiedTool(t *testing.T) {
	t.Parallel()
	out, _ := json.Marshal(map[string]any{
		"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://pdw/mutation-review"}},
		"structuredContent": map[string]any{
			"mutationId": "mut-outliner-1",
		},
	})
	item, _ := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call outliner__propose_mutation --data '{"title":"Update doc"}'`,
			"output":  string(out),
		},
	})
	ext, ok := ExtractMCPAppFromToolCall(item)
	if !ok {
		t.Fatalf("ExtractMCPAppFromToolCall(outliner__propose_mutation) = false, want true")
	}
	if ext.Server != MCPServerPDW || ext.ResourceURI != "ui://pdw/mutation-review" || ext.ToolName != "outliner__propose_mutation" {
		t.Fatalf("extracted = %+v, want server=pdw uri=ui://pdw/mutation-review tool=outliner__propose_mutation", ext)
	}
}

// antigravityShellItem is a tool_call transcript item the way Paseo records an Antigravity
// run_command: a shell detail whose output carries Antigravity's exit-code header before stdout.
func antigravityShellItem(t *testing.T, command, output string) []byte {
	t.Helper()
	item, err := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "run_command",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": command,
			"output":  output,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// crlf turns s's line endings into \r\n, as Antigravity's captured stdout has them.
func crlf(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

const exampleTokenID = "00000000-0000-4000-8000-0000000000a1"

func agentTokenStdout() string {
	inner := `{"agentTokenURL":"https://intel.example.com/agent-tokens#token-` + exampleTokenID +
		`","embedURL":"https://intel.example.com/embed/agent-tokens/` + exampleTokenID + `?token=secret-embed",` +
		`"id":"` + exampleTokenID + `","needsDecision":true,"status":"pending"}`
	b, _ := json.MarshalIndent(map[string]any{
		"content": []any{map[string]any{"type": "text", "text": inner}},
		"structuredContent": map[string]any{
			"agentTokenURL": "https://intel.example.com/agent-tokens#token-" + exampleTokenID,
			"embedURL":      "https://intel.example.com/embed/agent-tokens/" + exampleTokenID + "?token=secret-embed",
			"id":            exampleTokenID,
			"needsDecision": true,
			"status":        "pending",
		},
	}, "", "  ")
	return string(b) + "\n"
}

func TestExtractAntigravityRunCommandPDWCall(t *testing.T) {
	t.Parallel()
	cmd := `pdw call intelligence__show_agent_token --data '{"id":"` + exampleTokenID + `"}'`
	headers := map[string]string{
		"plain":           "Command exited with code 0.\n\nCommand output:\n",
		"crlf header":     "Command exited with code 0.\r\n\r\nCommand output:\r\n",
		"with timestamps": "Created At: 2026-01-02T03:04:05-05:00\nCompleted At: 2026-01-02T03:04:06-05:00\nCommand exited with code 0.\n\nCommand output:\n",
	}
	for name, header := range headers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ext, ok := ExtractMCPAppFromToolCall(antigravityShellItem(t, cmd, header+crlf(agentTokenStdout())))
			if !ok {
				t.Fatal("ExtractMCPAppFromToolCall(antigravity run_command) = false, want true")
			}
			if ext.Server != MCPServerIntelligence || ext.ResourceURI != MCPReviewAppURI || ext.ToolName != "intelligence__show_agent_token" {
				t.Fatalf("extracted = %+v, want intelligence %s intelligence__show_agent_token", ext, MCPReviewAppURI)
			}
			raw := strings.ToLower(string(ext.ToolResult))
			if strings.Contains(raw, "embedurl") || strings.Contains(raw, "secret-embed") {
				t.Fatalf("tool result kept the embedURL: %s", ext.ToolResult)
			}
			if kind, id := ReviewTargetFromResult(ext.ToolResult); kind != "agent_token" || id != exampleTokenID {
				t.Fatalf("review target = (%q, %q), want (agent_token, %s)", kind, id, exampleTokenID)
			}
		})
	}
}

func TestExtractShellOutputRejectsFailedOrTruncatedWrappers(t *testing.T) {
	t.Parallel()
	cmd := `pdw call intelligence__show_agent_token --data '{"id":"` + exampleTokenID + `"}'`
	outputs := map[string]string{
		"antigravity exit 1":   "Command exited with code 1.\n\nCommand output:\n" + crlf(agentTokenStdout()),
		"antigravity exit 127": "Created At: 2026-01-02T03:04:05-05:00\nCompleted At: 2026-01-02T03:04:06-05:00\nCommand exited with code 127.\n\nCommand output:\n" + agentTokenStdout(),
		"exit code missing":    "Command exited with code .\n\nCommand output:\n" + agentTokenStdout(),
		"no output line":       "Command exited with code 0.\n\n" + agentTokenStdout(),
		"truncated preview": "The tool's output was truncated due to being too long. You can find the full output in a file at file:///example/output.txt.\n\n" +
			"Here is a preview with the middle of the output truncated:\nCommand exited with code 0.\n\nCommand output:\n" + agentTokenStdout(),
		"codex exit 2": "Exit code: 2\nWall time: 0.1 seconds\nOutput:\n" + agentTokenStdout(),
	}
	for name, out := range outputs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if ext, ok := ExtractMCPAppFromToolCall(antigravityShellItem(t, cmd, out)); ok {
				t.Fatalf("ExtractMCPAppFromToolCall = %+v, want rejected", ext)
			}
		})
	}
}

func TestExtractCodexExitCodeWrappedPDWCall(t *testing.T) {
	t.Parallel()
	cmd := `pdw call intelligence__show_agent_token --data '{"id":"` + exampleTokenID + `"}'`
	for name, header := range map[string]string{
		"with wall time": "Exit code: 0\nWall time: 0.4 seconds\nOutput:\n",
		"bare":           "Exit code: 0\r\nOutput:\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ext, ok := ExtractMCPAppFromToolCall(antigravityShellItem(t, cmd, header+agentTokenStdout()))
			if !ok || ext.Server != MCPServerIntelligence || ext.ToolName != "intelligence__show_agent_token" {
				t.Fatalf("ExtractMCPAppFromToolCall = (%+v, %v), want the agent token app", ext, ok)
			}
		})
	}
}

func TestExtractAntigravityWrappedPDWProposeMutation(t *testing.T) {
	t.Parallel()
	out, _ := json.MarshalIndent(map[string]any{
		"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://pdw/mutation-review"}},
		"structuredContent": map[string]any{
			"mutationId": "mut-example-1",
			"embedURL":   "https://pdw.example.com/embed/mut-example-1?token=stripme",
		},
	}, "", "  ")
	for _, tc := range []struct{ tool, server string }{
		{"propose_mutation", MCPServerPDW},
		{"outliner__propose_mutation", MCPServerPDW},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			item := antigravityShellItem(t, `pdw call `+tc.tool+` --data '{"title":"Example"}'`,
				"Command exited with code 0.\n\nCommand output:\n"+crlf(string(out))+"\r\n")
			ext, ok := ExtractMCPAppFromToolCall(item)
			if !ok {
				t.Fatalf("ExtractMCPAppFromToolCall(%s) = false, want true", tc.tool)
			}
			if ext.Server != tc.server || ext.ResourceURI != "ui://pdw/mutation-review" || ext.ToolName != tc.tool {
				t.Fatalf("extracted = %+v, want server=%s uri=ui://pdw/mutation-review tool=%s", ext, tc.server, tc.tool)
			}
			if strings.Contains(string(ext.ToolResult), "stripme") {
				t.Fatalf("tool result kept the embedURL: %s", ext.ToolResult)
			}
		})
	}
}

// An Antigravity turn answers in its transcript (no `intelligence bot reply`), so its MCP Apps are
// captured when the engine finalizes the turn and posts that answer.
func TestCaptureAntigravityRunCommandOnFinalize(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	_, _, _, tokID := f.seedPendingTargets(f.ann)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Ask for a session token", "ag-1")
	out := strings.ReplaceAll(agentTokenStdout(), exampleTokenID, tokID)
	f.addToolCallEntry("host-1", "ag-1", 1, map[string]any{
		"type":   "tool_call",
		"name":   "run_command",
		"status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call intelligence__show_agent_token --data '{"id":"` + tokID + `"}'`,
			"output":  "Command exited with code 0.\n\nCommand output:\n" + crlf(out),
		},
	})
	f.agent("ag-1", "idle", 2, "Approve the token below.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded || !turn.Replied {
		t.Fatalf("turn = %+v, want succeeded and replied", turn)
	}
	var msgID int64
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	invs := f.messageInvocations(msgID)
	if len(invs) != 1 {
		t.Fatalf("captured invocations = %d, want 1: %+v", len(invs), invs)
	}
	inv := invs[0]
	if inv.Server != MCPServerIntelligence || inv.ResourceURI != MCPReviewAppURI || inv.ToolName != "intelligence__show_agent_token" || inv.TurnID != m.TurnID {
		t.Fatalf("invocation = %+v", inv)
	}
	if strings.Contains(strings.ToLower(string(inv.ToolResult)), "embedurl") {
		t.Fatalf("invocation kept the embedURL: %s", inv.ToolResult)
	}
}

// claudeBashItem is a tool_call transcript item the way Paseo records Claude Code's Bash tool.
func claudeBashItem(t *testing.T, command, output string) []byte {
	t.Helper()
	item, err := json.Marshal(map[string]any{
		"type":   "tool_call",
		"name":   "Bash",
		"status": "completed",
		"error":  nil,
		"detail": map[string]any{"type": "shell", "command": command, "output": output},
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// Claude Code's Bash tool appends "Shell cwd was reset to <dir>" after stdout when a command
// changes directory, so `cd ~; pdw call …` output ends in that line after the JSON.
func TestExtractClaudeBashPDWCallWithCwdResetTrailer(t *testing.T) {
	t.Parallel()
	cmd := `cd ~; pdw call intelligence__show_agent_token --data '{"id":"` + exampleTokenID + `"}' 2>&1 | head -c 1500`
	trailer := "Shell cwd was reset to /example/bots/00000000-0000-4000-8000-0000000000a1"
	stdout := strings.TrimSuffix(agentTokenStdout(), "\n")
	for name, out := range map[string]string{
		"lf":               stdout + "\n" + trailer,
		"lf, final lf":     stdout + "\n" + trailer + "\n",
		"crlf":             crlf(stdout) + "\r\n" + trailer + "\r\n",
		"no newline after": stdout + "\n\n" + trailer + "  ",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ext, ok := ExtractMCPAppFromToolCall(claudeBashItem(t, cmd, out))
			if !ok {
				t.Fatal("ExtractMCPAppFromToolCall(cd; pdw call … + cwd trailer) = false, want true")
			}
			if ext.Server != MCPServerIntelligence || ext.ResourceURI != MCPReviewAppURI || ext.ToolName != "intelligence__show_agent_token" {
				t.Fatalf("extracted = %+v", ext)
			}
			if strings.Contains(strings.ToLower(string(ext.ToolResult)), "embedurl") {
				t.Fatalf("tool result kept the embedURL: %s", ext.ToolResult)
			}
		})
	}
}

func TestExtractShellOutputRejectsOtherTrailersAndFailedExitsWithCwdTrailer(t *testing.T) {
	t.Parallel()
	cmd := `cd ~; pdw call intelligence__show_agent_token --data '{"id":"` + exampleTokenID + `"}'`
	trailer := "\nShell cwd was reset to /example/bots/00000000-0000-4000-8000-0000000000a1"
	for name, out := range map[string]string{
		"other trailing text":    agentTokenStdout() + "pdw call: upstream tool reported isError=true",
		"text after the trailer": agentTokenStdout() + trailer + "\nmore output",
		"trailer only":           strings.TrimPrefix(trailer, "\n"),
		"antigravity exit 1":     "Command exited with code 1.\n\nCommand output:\n" + agentTokenStdout() + trailer,
		"codex exit 2":           "Exit code: 2\nOutput:\n" + agentTokenStdout() + trailer,
		"truncated preview":      "The tool's output was truncated due to being too long.\n\nCommand exited with code 0.\n\nCommand output:\n" + agentTokenStdout() + trailer,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if ext, ok := ExtractMCPAppFromToolCall(claudeBashItem(t, cmd, out)); ok {
				t.Fatalf("ExtractMCPAppFromToolCall = %+v, want rejected", ext)
			}
		})
	}
}

func TestStripPanelAddresses(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../web/testdata/embed_fields.json")
	if err != nil {
		t.Fatal(err)
	}
	got := string(StripEmbedURLs(raw))
	if strings.Contains(got, "private") || !strings.Contains(got, "public") || !strings.Contains(got, "keep") {
		t.Fatalf("clean result %s", got)
	}
}
