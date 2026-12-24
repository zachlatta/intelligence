package web

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

type auditRouteSpec struct {
	Trail        string // audit_events, or another table audit_log reads (auditTrails)
	ExemptReason string // required when Trail == "": why this route needs no audit record
}

// auditTrails are the tables the audit_log view reads.
var auditTrails = []string{"audit_events", "workflow_run_events", "workflow_proposal_events", "agent_approval_token_uses", "secret_events",
	"secret_policy_events", "bot_file_revisions", "bot_owner_rule_revisions", "bot_goal_events", "devbox_instance_events", "gateway_budget_events"}

// routeAuditPolicy accounts for every changing HTTP route (POST, PUT, PATCH, DELETE, and /mcp)
// registered in internal/web/*.go. Adding a new mutating route without classifying it here fails
// TestEveryChangingRouteIsAuditedOrExempt.
var routeAuditPolicy = map[string]auditRouteSpec{
	// --- Account, authentication, sessions, and tokens ---
	"POST /api/accounts":                          {Trail: "audit_events"},
	"POST /api/session":                           {Trail: "audit_events"},
	"DELETE /api/session":                         {Trail: "audit_events"},
	"DELETE /api/sessions/{id}":                   {Trail: "audit_events"},
	"PUT /api/account/password":                   {Trail: "audit_events"},
	"POST /api/mcp-tokens":                        {Trail: "audit_events"},
	"DELETE /api/mcp-tokens/{id}":                 {Trail: "audit_events"},
	"POST /api/sql-tokens":                        {Trail: "audit_events"},
	"POST /api/sql-tokens/{id}/revoke":            {Trail: "audit_events"},
	"POST /api/workflows/{id}/api-keys":           {Trail: "audit_events"},
	"DELETE /api/workflows/{id}/api-keys/{keyId}": {Trail: "audit_events"},

	// --- Hosts and host keys ---
	"POST /api/host-enrollments":          {ExemptReason: "unauthenticated pre-claim enrollment code generation with no account; claiming and key issuance are audited"},
	"POST /api/host-enrollments/{id}/key": {Trail: "audit_events"},
	"POST /api/host-enrollments/claim":    {Trail: "audit_events"},
	"DELETE /api/hosts/{host}":            {Trail: "audit_events"},
	"POST /api/hosts/{host}/intermittent": {Trail: "audit_events"},
	"POST /api/hosts/{host}/archived":     {Trail: "audit_events"},
	"PUT /api/hosts/{host}/admission":     {Trail: "audit_events"},
	"DELETE /api/hosts/{host}/admission":  {Trail: "audit_events"},
	"POST /api/hosts/{host}/commands":     {ExemptReason: "interactive Paseo daemon commands are persisted with full status and results in commands table"},

	// --- Connected devices (Web Push) ---
	"POST /api/push-subscriptions":        {Trail: "audit_events"},
	"DELETE /api/push-subscriptions":      {Trail: "audit_events"},
	"DELETE /api/push-subscriptions/{id}": {Trail: "audit_events"},
	"POST /api/push-subscriptions/test":   {ExemptReason: "sends a test notification without changing account configuration"},

	// --- Agent approval tokens ---
	"POST /api/agent-tokens":                        {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/claim":             {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/approve":           {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/deny":              {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/revoke":            {Trail: "audit_events"},
	"POST /api/agent-token/revoke":                  {Trail: "audit_events"},
	"POST /api/agent-token/runs/{id}/{action}":      {Trail: "agent_approval_token_uses"},
	"POST /api/agent-token/proposals/{id}/{action}": {Trail: "agent_approval_token_uses"},
	"POST /api/agent-token/workflows":               {Trail: "audit_events"},
	"POST /api/agent-token/workflows/{id}/runs":     {Trail: "agent_approval_token_uses"},
	"POST /embed/form/agent-tokens/{id}/approve":    {Trail: "audit_events"},
	"POST /embed/form/agent-tokens/{id}/deny":       {Trail: "audit_events"},

	// --- Workflows, model groups, and standing inputs ---
	"POST /api/workflows":                              {Trail: "audit_events"},
	"PUT /api/workflows/{id}":                          {Trail: "audit_events"},
	"PUT /api/workflows/{id}/default":                  {Trail: "audit_events"},
	"DELETE /api/workflows/{id}":                       {Trail: "audit_events"},
	"POST /api/model-groups":                           {Trail: "audit_events"},
	"PUT /api/model-groups/{id}":                       {Trail: "audit_events"},
	"DELETE /api/model-groups/{id}":                    {Trail: "audit_events"},
	"POST /api/workflow-standing-inputs":               {Trail: "audit_events"},
	"POST /api/workflow-standing-inputs/{id}/approve":  {Trail: "audit_events"},
	"POST /api/workflow-standing-inputs/{id}/withdraw": {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/suggestions":         {ExemptReason: "read-like model-group suggestion lookup; high frequency"},
	"POST /api/model-suggestions":                      {ExemptReason: "read-like model-group suggestion lookup"},

	// --- Workflow schedules ---
	"POST /api/workflow-schedules":                     {Trail: "audit_events"},
	"PUT /api/workflow-schedules/{id}":                 {Trail: "audit_events"},
	"DELETE /api/workflow-schedules/{id}":              {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/pause":          {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/resume":         {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/approve":        {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/run":            {Trail: "workflow_run_events"},
	"POST /embed/api/workflow-schedules/{id}/approve":  {Trail: "audit_events"},
	"POST /embed/form/workflow-schedules/{id}/approve": {Trail: "audit_events"},

	// --- Workflow runs (already tracked in workflow_run_events) ---
	"POST /api/workflow-runs":                              {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/reply":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/replies":                      {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/input":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/follow-up":               {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/cancel":                  {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/start":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/host":                    {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/start-anyway":            {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/dependencies":            {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/resume":                  {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/retry":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/moves":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/answers":                 {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/answer-resolution":       {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/answer-dismissal":        {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/secrets":                 {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/secrets/fetch":           {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/secrets/{secret}/delete": {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs":                          {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/cancel":              {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/reply":               {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/input":               {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/retry":               {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/resume":              {Trail: "workflow_run_events"},
	"POST /api/workflow-api/runs/{id}/start":               {Trail: "workflow_run_events"},
	"POST /embed/form/signoffs/{id}/approve":               {Trail: "workflow_run_events"},
	"POST /embed/form/signoffs/{id}/reply":                 {Trail: "workflow_run_events"},

	// --- Workflow proposals (already tracked in workflow_proposal_events) ---
	"POST /api/workflow-proposals":                                 {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/comments":                   {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/comments/agent":             {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/questions/{question}/retry": {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/withdraw":                   {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/approve-batch":                   {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/edit":                       {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/approve":                    {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/reject":                     {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/undo":                       {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/reopen":                     {Trail: "workflow_proposal_events"},
	"POST /embed/api/workflow-proposals/{id}/approve":              {Trail: "workflow_proposal_events"},
	"POST /embed/api/workflow-proposals/{id}/reject":               {Trail: "workflow_proposal_events"},
	"POST /embed/form/workflow-proposals/{id}/approve":             {Trail: "workflow_proposal_events"},
	"POST /embed/form/workflow-proposals/{id}/reject":              {Trail: "workflow_proposal_events"},
	"POST /api/workflow-prefills/{id}/dismiss":                     {ExemptReason: "ephemeral UI suggestion dismissal state"},

	// --- Subscription broker & lease hosts ---
	"POST /api/broker/logins":              {Trail: "audit_events"},
	"POST /api/broker/leases/sync":         {ExemptReason: "high-frequency per-minute host credential sync poll (~1600/day)"},
	"POST /api/broker/leases":              {Trail: "audit_events"},
	"POST /api/broker/leases/revoke":       {Trail: "audit_events"},
	"POST /api/broker/enroll/file":         {Trail: "audit_events"},
	"POST /api/broker/enroll/start":        {ExemptReason: "starts stateless OAuth enrollment ticket; completion writes audit_events"},
	"POST /api/broker/enroll/finish":       {Trail: "audit_events"},
	"POST /api/broker/logins/{id}/refresh": {ExemptReason: "manual trigger of routine OAuth refresh already recorded in broker_refreshes"},
	"POST /api/broker/logins/{id}/enabled": {Trail: "audit_events"},
	"DELETE /api/broker/logins/{id}":       {Trail: "audit_events"},
	"POST /api/broker/leases/{id}/revoke":  {Trail: "audit_events"},
	"POST /api/broker/hosts":               {Trail: "audit_events"},
	"DELETE /api/broker/hosts/{host}":      {Trail: "audit_events"},

	// --- Bots, routines, files, owner rules, goals ---
	"PUT /api/bots/owner-rules":                              {Trail: "bot_owner_rule_revisions"},
	"POST /api/bots":                                         {Trail: "audit_events"},
	"PUT /api/bots/{id}":                                     {Trail: "audit_events"},
	"DELETE /api/bots/{id}":                                  {Trail: "audit_events"},
	"PUT /api/bots/{id}/files":                               {Trail: "bot_file_revisions"},
	"DELETE /api/bots/{id}/files":                            {Trail: "bot_file_revisions"},
	"POST /api/bots/{id}/routines":                           {Trail: "audit_events"},
	"PUT /api/bots/{id}/routines/{rid}":                      {Trail: "audit_events"},
	"DELETE /api/bots/{id}/routines/{rid}":                   {Trail: "audit_events"},
	"POST /api/bots/{id}/goals":                              {Trail: "bot_goal_events"},
	"PATCH /api/bots/{id}/goals/{goalId}":                    {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/goals/{goalId}/pause":               {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/goals/{goalId}/resume":              {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/goals/{goalId}/cancel":              {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/threads":                            {ExemptReason: "bot chat thread creation; chat content is kept out of audit_events"},
	"POST /api/bots/{id}/messages":                           {ExemptReason: "bot chat messages; message bodies must not be copied to audit_events"},
	"POST /api/bots/{id}/routines/{rid}/run":                 {ExemptReason: "manual routine turn trigger already recorded in bot_routine_firings and bot_turns"},
	"POST /api/bots/{id}/turns/{tid}/cancel":                 {ExemptReason: "bot turn execution control recorded on bot_turns"},
	"POST /api/bots/{id}/turns/{tid}/retry":                  {ExemptReason: "bot turn execution retry recorded on bot_turns"},
	"POST /api/bots/{id}/turns/{tid}/dismiss":                {ExemptReason: "ephemeral UI dismissal of a failed turn notice"},
	"POST /api/bots/{id}/routines/{rid}/test-gate":           {ExemptReason: "stateless dry-run gate command test; mutates no persisted state"},
	"POST /api/bots/{id}/test-gate":                          {ExemptReason: "stateless dry-run gate command test; mutates no persisted state"},
	"POST /api/bots/{id}/read":                               {ExemptReason: "high-frequency UI unread cursor update (~1000/day)"},
	"POST /api/bots/{id}/posts/{post}/dismiss":               {ExemptReason: "ephemeral UI dismissal of a bot post"},
	"POST /api/bots/mcp/tools/call":                          {ExemptReason: "MCP App tool invocation recorded in bot_mcp_app_invocations"},
	"POST /api/bot-turns/{id}/reply":                         {ExemptReason: "bot turn chat reply; message text must not be copied to audit_events"},
	"POST /api/bot-turns/{id}/advise":                        {ExemptReason: "bot advisory prefill recorded in workflow_prefill_entries"},
	"POST /api/bot-turns/{id}/delegate":                      {ExemptReason: "bot-to-bot turn delegation recorded in bot_messages and bot_turns"},
	"POST /api/bot-turns/{id}/quiet":                         {ExemptReason: "high-frequency routine quiet outcome recorded on bot_turns"},
	"POST /api/bot-turns/{id}/notify":                        {ExemptReason: "bot turn notification recorded in bot_owner_posts and notification_events"},
	"POST /api/bot-turns/{id}/files":                         {Trail: "bot_file_revisions"},
	"POST /api/bot-turns/{id}/routines":                      {Trail: "audit_events"},
	"POST /api/bot-turns/{id}/goals":                         {Trail: "bot_goal_events"},
	"POST /api/bot-turns/{id}/done":                          {ExemptReason: "bot turn completion recorded on bot_turns"},
	"POST /api/bot-turns/{id}/fail":                          {ExemptReason: "bot turn failure recorded on bot_turns"},
	"POST /api/bot-turns/{id}/finish":                        {ExemptReason: "container bot turn exit recorded on bot_turns"},
	"POST /api/bot-turns/{id}/agent-session":                 {ExemptReason: "bot session request/revoke delegates to agent_approval_tokens which writes audit_events"},
	"POST /api/bot-turns/{id}/runs/{run}/{action}":           {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/proposals/{proposal}/{action}": {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/workflows/{workflow}/runs":     {Trail: "agent_approval_token_uses"},

	// --- Devboxes, spending limits, and images ---
	"POST /api/devbox/proposals":                                {ExemptReason: "creates a pending devbox quote/proposal in devbox_proposals; approve/deny are audited"},
	"POST /api/devbox/proposals/{id}/approve":                   {Trail: "audit_events"},
	"POST /api/devbox/proposals/{id}/deny":                      {Trail: "audit_events"},
	"POST /api/devbox/quote-defaults":                           {Trail: "audit_events"},
	"POST /api/devbox/allowed-work":                             {Trail: "audit_events"},
	"DELETE /api/devbox/allowed-work/{workflow}/{owner}/{name}": {Trail: "audit_events"},
	"POST /api/devboxes/{id}/repos":                             {Trail: "audit_events"},
	"POST /api/devboxes/{id}/verify":                            {ExemptReason: "asks for a readiness check now; changes no setting, and the check's steps are in devbox_instance_events"},
	"POST /api/devbox-images":                                   {ExemptReason: "CI/builder devbox image catalog registration recorded in devbox_images"},
	"POST /api/devbox-images/{version}/activate":                {ExemptReason: "CI/builder devbox image activation recorded in devbox_images"},
	"POST /api/runtime-images":                                  {ExemptReason: "CI/builder V2 runtime image publishing recorded in runtime_images"},

	// --- V2 run credentials, gateway tokens, and containers ---
	"POST /api/v2/runs/{id}/credentials":                       {Trail: "secret_events"},
	"POST /api/v2/run-credentials/heartbeat":                   {ExemptReason: "high-frequency V2 container liveness heartbeat (~500/day)"},
	"POST /api/v2/run-credentials/revoke":                      {Trail: "secret_events"},
	"POST /api/v2/run-credentials/gateway-tokens":              {Trail: "secret_events"},
	"POST /api/v2/run-credentials/git-credential":              {Trail: "secret_events"},
	"POST /api/v2/hosts/gateway-tokens":                        {Trail: "secret_events"},
	"POST /api/v2/hosts/gateway-tokens/{id}/revoke":            {Trail: "secret_events"},
	"POST /api/v2/bot-turns/{id}/credentials":                  {Trail: "secret_events"},
	"POST /api/v2/bot-turns/{id}/gateway-tokens":               {Trail: "secret_events"},
	"POST /api/v2/bot-turns/{id}/container":                    {ExemptReason: "high-frequency container bot turn telemetry"},
	"POST /api/v2/runs/{id}/container":                         {ExemptReason: "high-frequency V2 run container phase telemetry"},
	"POST /api/v2/runs/{id}/container/usage":                   {ExemptReason: "high-frequency V2 run container resource usage telemetry (~500/day)"},
	"POST /api/v2/runs/{id}/container/agent-sessions":          {ExemptReason: "high-frequency V2 container agent session telemetry (~180/day)"},
	"POST /api/v2/runs/{id}/checkpoints":                       {ExemptReason: "high-frequency V2 run checkpoint upload initiation"},
	"POST /api/v2/runs/{id}/checkpoints/latest":                {ExemptReason: "read-like presigned checkpoint download lookup"},
	"POST /api/v2/runs/{id}/checkpoints/{checkpoint}/complete": {ExemptReason: "high-frequency V2 run checkpoint completion receipt"},
	"POST /api/gateway-tokens":                                 {Trail: "audit_events"},
	"POST /api/gateway-tokens/{id}/revoke":                     {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/gateway/revoke":              {Trail: "secret_events"},

	// --- Secret broker, standing PDW, proxy secrets, SSH ---
	"POST /api/secret-catalog":                      {Trail: "audit_events"},
	"PUT /api/secret-catalog/{id}":                  {Trail: "audit_events"},
	"DELETE /api/secret-catalog/{id}":               {Trail: "audit_events"},
	"POST /api/secret-grants":                       {Trail: "audit_events"},
	"DELETE /api/secret-grants/{id}":                {Trail: "audit_events"},
	"PUT /api/workflows/{id}/pdw-access":            {Trail: "audit_events"},
	"DELETE /api/workflows/{id}/pdw-access":         {Trail: "audit_events"},
	"POST /api/secret-approvals/{id}/approve":       {Trail: "audit_events"},
	"POST /api/secret-approvals/{id}/deny":          {Trail: "audit_events"},
	"POST /api/pdw/standing-read":                   {Trail: "secret_policy_events"},
	"DELETE /api/pdw/standing-read":                 {Trail: "secret_policy_events"},
	"POST /api/proxy-secrets":                       {Trail: "audit_events"},
	"POST /api/proxy-secrets/{id}/grants":           {Trail: "audit_events"},
	"DELETE /api/proxy-secrets/{id}/grants/{grant}": {Trail: "audit_events"},
	"POST /api/ssh-targets/review":                  {ExemptReason: "stateless SSH host-key fingerprint review; writes nothing"},
	"POST /api/ssh-targets":                         {Trail: "audit_events"},
	"DELETE /api/ssh-targets/{id}":                  {Trail: "audit_events"},
	"POST /api/ssh-grants":                          {Trail: "audit_events"},
	"POST /api/ssh-grants/{id}/revoke":              {Trail: "audit_events"},

	// --- Email triggers ---
	"POST /api/gmail/sign-in": {ExemptReason: "starts stateless Google OAuth consent flow; completion writes audit_events"},
	"POST /api/gmail/connect": {Trail: "audit_events"},
	"PUT /api/gmail/owners":   {Trail: "audit_events"},
	"DELETE /api/gmail":       {Trail: "audit_events"},

	// --- Read-only POST, telemetry, and misc UI helpers ---
	"POST /api/sql":                          {ExemptReason: "read-only SQL query endpoint running under read-only Postgres role"},
	"POST /api/dictation/token":              {ExemptReason: "mints short-lived third-party dictation token; writes no app state"},
	"POST /api/attachments":                  {ExemptReason: "composer attachment upload; file contents must not be copied to audit_events"},
	"POST /api/page-loads":                   {ExemptReason: "high-frequency browser page-load timing telemetry (~140/day)"},
	"POST /api/page-errors":                  {ExemptReason: "browser client error telemetry"},
	"POST /api/whats-new/seen":               {ExemptReason: "ephemeral UI release-note read marker"},
	"POST /api/login-incidents/{id}/resolve": {ExemptReason: "login recovery incident resolution already persisted in login_incidents"},
	"/mcp":                                   {ExemptReason: "MCP JSON-RPC endpoint; reads write nothing and mutating tools record to workflow_proposals/workflow_run_events"},
	"/mcp/{$}":                               {ExemptReason: "MCP JSON-RPC endpoint; reads write nothing and mutating tools record to workflow_proposals/workflow_run_events"},
}

type discoveredRoute struct {
	file    string
	line    int
	pattern string
}

var routeStringConsts = map[string]string{
	"dictationTokenPath":            dictationTokenPath,
	"workflow.SignoffInlineApprove": workflow.SignoffInlineApprove,
	"workflow.SignoffInlineReply":   workflow.SignoffInlineReply,
}

func checkChangingRoutesAudited(files map[string]string, policy map[string]auditRouteSpec) []string {
	var discovered []discoveredRoute
	seen := map[string]bool{}
	var errs []string

	for filename, src := range files {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filename, src, 0)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: parse error: %v", filename, err))
			continue
		}
		walkRouteRegistrations(fset, filename, file, map[string][]string{}, func(r discoveredRoute) {
			if isChangingRoutePattern(r.pattern) {
				discovered = append(discovered, r)
				seen[r.pattern] = true
			}
		})
	}

	for _, r := range discovered {
		spec, ok := policy[r.pattern]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s:%d registers changing route %q with no entry in routeAuditPolicy: add audit_events recording (or document an existing trail / ExemptReason)", r.file, r.line, r.pattern))
			continue
		}
		if strings.TrimSpace(spec.Trail) == "" && strings.TrimSpace(spec.ExemptReason) == "" {
			errs = append(errs, fmt.Sprintf("routeAuditPolicy[%q] must set either Trail or ExemptReason", r.pattern))
		}
		if spec.Trail != "" && !slices.Contains(auditTrails, spec.Trail) {
			errs = append(errs, fmt.Sprintf("routeAuditPolicy[%q]: audit_log reads no trail %q", r.pattern, spec.Trail))
		}
	}

	var stale []string
	for pattern := range policy {
		if !seen[pattern] {
			stale = append(stale, pattern)
		}
	}
	slices.Sort(stale)
	for _, pattern := range stale {
		errs = append(errs, fmt.Sprintf("routeAuditPolicy[%q] is stale: no longer registered in internal/web/*.go", pattern))
	}
	return errs
}

func isChangingRoutePattern(pattern string) bool {
	if pattern == "/mcp" || pattern == "/mcp/{$}" {
		return true
	}
	method, _, ok := strings.Cut(pattern, " ")
	if !ok {
		return false
	}
	switch method {
	case "POST", "PUT", "PATCH", "DELETE":
		return true
	}
	return false
}

func walkRouteRegistrations(fset *token.FileSet, filename string, node ast.Node, loopVars map[string][]string, emit func(discoveredRoute)) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.RangeStmt:
			if vals := extractStringSlice(x.X); len(vals) > 0 {
				if vIdent, ok := x.Value.(*ast.Ident); ok && vIdent.Name != "_" {
					child := make(map[string][]string, len(loopVars)+1)
					for k, v := range loopVars {
						child[k] = v
					}
					child[vIdent.Name] = vals
					walkRouteRegistrations(fset, filename, x.Body, child, emit)
					return false
				}
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") || len(x.Args) == 0 {
				return true
			}
			pos := fset.Position(x.Pos())
			for _, pat := range evalRoutePattern(x.Args[0], loopVars) {
				if pat != "" {
					emit(discoveredRoute{file: filename, line: pos.Line, pattern: pat})
				}
			}
		}
		return true
	})
}

func extractStringSlice(e ast.Expr) []string {
	cl, ok := e.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []string
	for _, elt := range cl.Elts {
		vals := evalRoutePattern(elt, nil)
		if len(vals) != 1 || vals[0] == "" {
			return nil
		}
		out = append(out, vals[0])
	}
	return out
}

func evalRoutePattern(e ast.Expr, loopVars map[string][]string) []string {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind == token.STRING {
			s, err := strconv.Unquote(v.Value)
			if err == nil {
				return []string{s}
			}
		}
	case *ast.Ident:
		if vals, ok := loopVars[v.Name]; ok {
			return vals
		}
		if c, ok := routeStringConsts[v.Name]; ok {
			return []string{c}
		}
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok {
			if c, ok := routeStringConsts[pkg.Name+"."+v.Sel.Name]; ok {
				return []string{c}
			}
		}
	case *ast.BinaryExpr:
		if v.Op == token.ADD {
			xs := evalRoutePattern(v.X, loopVars)
			ys := evalRoutePattern(v.Y, loopVars)
			var out []string
			for _, a := range xs {
				for _, b := range ys {
					out = append(out, a+b)
				}
			}
			return out
		}
	}
	return nil
}

func TestEveryChangingRouteIsAuditedOrExempt(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(b)
	}
	for _, msg := range checkChangingRoutesAudited(files, routeAuditPolicy) {
		t.Error(msg)
	}

	// Prove that adding a new changing route without an audit record or written reason fails.
	replayFiles := map[string]string{
		"widgets.go": `package web
func reg(mux any) { mux.HandleFunc("POST /api/unlisted-widget", nil) }`,
	}
	got := checkChangingRoutesAudited(replayFiles, map[string]auditRouteSpec{})
	if len(got) != 1 || !strings.Contains(got[0], "POST /api/unlisted-widget") {
		t.Fatalf("replay unlisted changing route: got %v, want 1 finding naming POST /api/unlisted-widget", got)
	}
}
