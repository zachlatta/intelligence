package web

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

type auditRouteSpec struct {
	Trail        string // audit_events, or another table audit_log reads (auditTrails)
	ExemptReason string // why this route, or what else it does, needs no audit record; required when Trail == ""
}

// auditTrails are the tables the audit_log view reads.
var auditTrails = []string{"audit_events", "workflow_run_events", "workflow_proposal_events", "agent_approval_token_uses", "secret_events",
	"secret_policy_events", "bot_file_revisions", "bot_owner_rule_revisions", "bot_goal_events", "devbox_instance_events", "gateway_budget_events",
	"devbox_spend_limit_changes"}

// routeAuditPolicy accounts for every changing HTTP route (POST, PUT, PATCH, DELETE, and /mcp)
// registered in internal/web/*.go. Trail is where a request that changes something is recorded; a route
// that also reads (/mcp, a routine list) adds nothing for those. Adding a new mutating route without classifying it here fails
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
	"POST /api/hosts/{host}/bot-turns":    {Trail: "audit_events"},
	"POST /api/hosts/{host}/archived":     {Trail: "audit_events"},
	"POST /api/hosts/{host}/runtime":      {Trail: "audit_events"},
	"PUT /api/hosts/{host}/admission":     {Trail: "audit_events"},
	"DELETE /api/hosts/{host}/admission":  {Trail: "audit_events"},
	"POST /api/hosts/{host}/commands":     {Trail: "audit_events"},

	// --- Connected devices (Web Push) ---
	"POST /api/push-subscriptions":            {Trail: "audit_events"},
	"DELETE /api/push-subscriptions":          {Trail: "audit_events"},
	"DELETE /api/push-subscriptions/{id}":     {Trail: "audit_events"},
	"POST /api/push-subscriptions/card-close": {ExemptReason: "worker capability signal for an existing device, no enrollment or permission change"},
	"POST /api/push-subscriptions/test":       {ExemptReason: "sends a test notification without changing account configuration"},

	// --- Agent approval tokens ---
	"POST /api/agent-tokens":                        {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/claim":             {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/approve":           {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/deny":              {Trail: "audit_events"},
	"POST /api/agent-tokens/{id}/revoke":            {Trail: "audit_events"},
	"POST /api/agent-token/revoke":                  {Trail: "audit_events"},
	"POST /api/agent-token/runs/{id}/{action}":      {Trail: "agent_approval_token_uses"},
	"POST /api/agent-token/proposals":               {Trail: "agent_approval_token_uses"},
	"POST /api/agent-token/proposals/{id}/{action}": {Trail: "agent_approval_token_uses"},
	"POST /api/agent-token/workflows":               {Trail: "audit_events"},
	"POST /api/agent-token/workflows/{id}/runs":     {Trail: "agent_approval_token_uses"},
	"POST /embed/form/agent-tokens/{id}/approve":    {Trail: "audit_events"},
	"POST /embed/form/agent-tokens/{id}/revoke":     {Trail: "audit_events"},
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
	"POST /api/workflow-runs/{id}/suggestions":         {Trail: "workflow_run_events"},
	"POST /api/model-suggestions":                      {ExemptReason: "read-like model-group suggestion lookup"},

	// --- Workflow schedules ---
	"POST /api/workflow-schedules":                      {Trail: "audit_events"},
	"PUT /api/workflow-schedules/{id}":                  {Trail: "audit_events"},
	"DELETE /api/workflow-schedules/{id}":               {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/pause":           {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/resume":          {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/approve":         {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/keep-model":      {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/approve-host":    {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/keep-host":       {Trail: "audit_events"},
	"POST /api/workflow-schedules/{id}/run":             {Trail: "workflow_run_events"},
	"POST /embed/api/workflow-schedules/{id}/approve":   {Trail: "audit_events"},
	"POST /embed/form/workflow-schedules/{id}/{action}": {Trail: "audit_events"},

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
	"POST /api/workflow-runs/{id}/dependencies":            {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/resume":                  {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/schedule/end":            {Trail: "workflow_run_events", ExemptReason: "a schedule a run ends is on that run's events; each request, refused ones too, is on workflow_schedule_end_requests"},
	"PUT /api/workflow-runs/{id}/handover":                 {ExemptReason: "only the burst devbox a run is on stores its work, and only for a save command the server queued; run_handovers keeps the host, commit, size and times"},
	"POST /api/devbox-sessions/offer":                      {ExemptReason: "a burst devbox reports its session files as often as every two seconds; burst_session_lists keeps its latest list and when it looked"},
	"PUT /api/devbox-sessions":                             {ExemptReason: "only an active burst devbox sends its own session files, every few minutes; burst_session_copies keeps the box, size and times"},
	"POST /api/devbox-sessions/collect":                    {ExemptReason: "a permanent host asks every few seconds; burst_session_collectors and burst_session_homes keep which and since when"},
	"POST /api/devbox-sessions/{id}/collected":             {ExemptReason: "burst_session_copies keeps which host has each file and since when"},
	"POST /api/workflow-runs/{id}/retry":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/moves":                   {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/answers":                 {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/test-attempts":           {ExemptReason: "bounded V2 test telemetry, retained in workflow_test_attempts like container agent session reports"},
	"POST /api/workflow-runs/{id}/live-checks":             {Trail: "workflow_run_events"},
	"POST /api/live-checks/{id}/close":                     {Trail: "workflow_run_events"},
	"POST /api/workflow-runs/{id}/answer-resolution":       {Trail: "audit_events"},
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
	"POST /embed/form/signoffs/{id}/choice/{key}":          {Trail: "workflow_run_events"},

	// --- Workflow proposals (already tracked in workflow_proposal_events) ---
	"POST /api/workflow-proposals":                                 {Trail: "audit_events"},
	"POST /api/workflow-proposals/{id}/comments":                   {Trail: "audit_events"},
	"POST /api/workflow-proposals/{id}/comments/agent":             {Trail: "audit_events"},
	"POST /api/workflow-proposals/{id}/questions/{question}/retry": {Trail: "audit_events"},
	"POST /api/workflow-proposals/{id}/withdraw":                   {Trail: "audit_events"},
	"POST /api/workflow-proposals/approve-batch":                   {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/reject-batch":                    {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/edit":                       {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/approve":                    {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/reject":                     {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/undo":                       {Trail: "workflow_proposal_events"},
	"POST /api/workflow-proposals/{id}/reopen":                     {Trail: "workflow_proposal_events"},
	"POST /embed/api/workflow-proposals/{id}/approve":              {Trail: "workflow_proposal_events"},
	"POST /embed/api/workflow-proposals/{id}/reject":               {Trail: "workflow_proposal_events"},
	"POST /embed/form/workflow-proposals/{id}/approve":             {Trail: "workflow_proposal_events"},
	"POST /embed/form/workflow-proposals/{id}/undo":                {Trail: "workflow_proposal_events"},
	"POST /embed/form/bot-groups/{id}/{action}":                    {Trail: "workflow_proposal_events"},
	"POST /embed/form/workflow-proposals/{id}/reject":              {Trail: "workflow_proposal_events"},
	"POST /api/workflow-prefills/{id}/dismiss":                     {ExemptReason: "ephemeral UI suggestion dismissal state"},

	// --- Subscription broker & lease hosts ---
	"PUT /api/usage/fees":                  {Trail: "audit_events"},
	"POST /api/broker/logins":              {Trail: "audit_events"},
	"POST /api/broker/leases/sync":         {ExemptReason: "high-frequency per-minute host credential sync poll (~1600/day)"},
	"POST /api/host-pdw/api/tools/{tool}":  {ExemptReason: "a host's PDW reads, passed on by the read-only route; it changes nothing here or in PDW, which logs them"},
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
	"PUT /api/bots/profile":                                  {Trail: "bot_owner_rule_revisions"},
	"POST /api/bots/profile/revert":                          {Trail: "bot_owner_rule_revisions"},
	"POST /api/bot-turns/{id}/owner-profile":                 {Trail: "bot_owner_rule_revisions", ExemptReason: "a write to About you is audited; a note another bot leaves for it, and its dismissal, stay on bot_owner_profile_notes with the turn"},
	"PUT /api/bots/owner-rules":                              {Trail: "bot_owner_rule_revisions"},
	"POST /api/bots":                                         {Trail: "audit_events"},
	"PUT /api/bots/{id}":                                     {Trail: "audit_events"},
	"DELETE /api/bots/{id}":                                  {Trail: "audit_events"},
	"POST /api/bots/{id}/unarchive":                          {Trail: "audit_events"},
	"PUT /api/bots/{id}/files":                               {Trail: "bot_file_revisions"},
	"DELETE /api/bots/{id}/files":                            {Trail: "bot_file_revisions"},
	"POST /api/bots/{id}/routines":                           {Trail: "audit_events"},
	"PUT /api/bots/{id}/routines/{rid}":                      {Trail: "audit_events"},
	"DELETE /api/bots/{id}/routines/{rid}":                   {Trail: "audit_events"},
	"POST /api/bots/{id}/goals":                              {Trail: "bot_goal_events"},
	"PATCH /api/bots/{id}/goals/{goalId}":                    {Trail: "audit_events"},
	"POST /api/bots/{id}/goals/{goalId}/pause":               {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/goals/{goalId}/resume":              {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/goals/{goalId}/cancel":              {Trail: "bot_goal_events"},
	"POST /api/bots/{id}/threads":                            {ExemptReason: "bot chat thread creation; chat content is kept out of audit_events"},
	"POST /api/bots/{id}/messages":                           {ExemptReason: "bot chat messages; message bodies must not be copied to audit_events"},
	"PUT /api/bots/{id}/messages/{mid}":                      {Trail: "audit_events"},
	"DELETE /api/bots/{id}/messages/{mid}":                   {Trail: "audit_events"},
	"POST /api/bots/{id}/messages/{mid}/send-now":            {ExemptReason: "moves a chat message that waits to the turn at work, recorded on bot_messages and commands"},
	"POST /api/bots/{id}/routines/{rid}/run":                 {ExemptReason: "manual routine turn trigger already recorded in bot_routine_firings and bot_turns"},
	"POST /api/bots/{id}/turns/{tid}/cancel":                 {ExemptReason: "bot turn execution control recorded on bot_turns"},
	"POST /api/bots/{id}/alert-keys":                         {Trail: "audit_events"},
	"POST /api/bots/{id}/alert-keys/{keyId}/revoke":          {Trail: "audit_events"},
	"POST /api/bots/{id}/reflect":                            {ExemptReason: "a reflection asked for is a turn of its own on bot_turns, with who asked in created_by"},
	"POST /api/bot-alerts":                                   {ExemptReason: "a device's alert is itself the record: bot_alert_deliveries keeps its key, text and time"},
	"POST /api/bots/{id}/turns/{tid}/retry":                  {Trail: "audit_events", ExemptReason: "a retry that resumes a paused bot or routine is audited; the retry of the turn itself is on bot_turns"},
	"POST /api/bots/{id}/turns/{tid}/limit":                  {ExemptReason: "bot turn execution control recorded on bot_turns"},
	"POST /api/bots/{id}/requests/dismiss":                   {ExemptReason: "owner dismissal recorded in bot_requests"},
	"POST /api/bot-turns/{id}/request":                       {ExemptReason: "carrier decision and acting turn recorded in bot_requests"},
	"POST /api/bots/{id}/turns/{tid}/dismiss":                {ExemptReason: "ephemeral UI dismissal of a failed turn notice"},
	"POST /api/bots/{id}/routines/{rid}/test-gate":           {ExemptReason: "stateless dry-run gate command test; mutates no persisted state"},
	"POST /api/bots/{id}/test-gate":                          {ExemptReason: "stateless dry-run gate command test; mutates no persisted state"},
	"POST /api/bots/needs-shown":                             {ExemptReason: "presentation recorded directly in needs_you_history"},
	"POST /api/bots/{id}/read":                               {ExemptReason: "high-frequency UI unread cursor update (~1000/day)"},
	"POST /api/bots/{id}/posts/{post}/dismiss":               {ExemptReason: "ephemeral UI dismissal of a bot post"},
	"POST /api/bots/mcp/tools/call":                          {ExemptReason: "MCP App tool invocation recorded in bot_mcp_app_invocations"},
	"POST /api/bot-turns/{id}/reply":                         {ExemptReason: "bot turn chat reply; message text must not be copied to audit_events"},
	"POST /api/bot-turns/{id}/advise":                        {ExemptReason: "bot advisory prefill recorded in workflow_prefill_entries"},
	"POST /api/bot-turns/{id}/delegate":                      {ExemptReason: "bot-to-bot turn delegation recorded in bot_messages and bot_turns"},
	"POST /api/bot-turns/{id}/quiet":                         {ExemptReason: "high-frequency routine quiet outcome recorded on bot_turns"},
	"POST /api/bot-turns/{id}/checks":                        {ExemptReason: "a bot turn's live check before it asks the owner, kept in bot_ask_checks; it grants and changes nothing"},
	"POST /api/bot-turns/{id}/notify":                        {ExemptReason: "bot turn notification recorded in bot_owner_posts and notification_events"},
	"POST /api/bot-turns/{id}/files":                         {Trail: "bot_file_revisions"},
	"POST /api/bot-turns/{id}/routines":                      {Trail: "audit_events"},
	"POST /api/bot-turns/{id}/goals":                         {Trail: "bot_goal_events"},
	"POST /api/bot-turns/{id}/done":                          {ExemptReason: "bot turn completion recorded on bot_turns"},
	"POST /api/bot-turns/{id}/fail":                          {ExemptReason: "bot turn failure recorded on bot_turns"},
	"POST /api/bot-turns/{id}/transcript":                    {ExemptReason: "turn snapshots are kept in transcript_entries, never copied to the audit log"},
	"POST /api/bot-turns/{id}/finish":                        {ExemptReason: "container bot turn exit recorded on bot_turns"},
	"POST /api/bot-turns/{id}/agent-session":                 {Trail: "audit_events"},
	"POST /api/bot-turns/{id}/runs/{run}/{action}":           {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/proposals/{proposal}/{action}": {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/workflows/{workflow}/runs":     {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/workflows/{workflow}/actions":  {Trail: "agent_approval_token_uses"},
	"POST /api/fixed-actions/{run}/grant":                    {Trail: "workflow_run_events"},

	// --- Channels ---
	"PUT /api/comms/settings":                      {Trail: "audit_events"},
	"POST /api/comms/channels":                     {Trail: "audit_events"},
	"POST /api/comms/topics":                       {ExemptReason: "messages in Channels, kept in comms_messages; message text must not be copied to audit_events"},
	"POST /api/comms/topics/{topic}/messages":      {ExemptReason: "messages in Channels, kept in comms_messages; message text must not be copied to audit_events"},
	"POST /api/comms/topics/{topic}/resolve":       {ExemptReason: "each resolve, change of the decision and reopening is a message of the topic (comms_messages: who, when, what was decided)"},
	"POST /api/comms/topics/{topic}/reopen":        {ExemptReason: "each resolve, change of the decision and reopening is a message of the topic (comms_messages: who, when, what was decided)"},
	"POST /api/comms/topics/{topic}/read":          {ExemptReason: "UI unread cursor update, kept in comms_reads"},
	"POST /api/comms/messages/{message}/reactions": {ExemptReason: "emoji reaction to a chat message, kept in comms_reactions; changes no setting and wakes no bot"},
	"POST /api/bot-turns/{id}/comms/{op}":          {ExemptReason: "a bot's reads, messages, reactions and resolves in Channels; what it says and resolves is in comms_messages with its turn"},
	"POST /api/bot-turns/{id}/peer-page":           {ExemptReason: "reads another bot's page; writes nothing"},
	"POST /api/bot-turns/{id}/sql":                 {ExemptReason: "runs SQL under the account's read-only Postgres role"},
	"POST /api/bot-gates/{id}/sql":                 {ExemptReason: "runs SQL under the account's read-only Postgres role"},

	// --- Devboxes, spending limits, and images ---
	"POST /embed/form/standing_input/{id}/{action}":             {Trail: "audit_events"},
	"POST /embed/form/run_access/{id}/{action}":                 {Trail: "audit_events"},
	"POST /embed/form/devbox/{id}/{action}":                     {Trail: "audit_events"},
	"POST /api/devbox/proposals":                                {ExemptReason: "creates a pending devbox quote/proposal in devbox_proposals; approve/deny are audited"},
	"POST /api/devbox/proposals/{id}/approve":                   {Trail: "audit_events"},
	"POST /api/devbox/proposals/{id}/deny":                      {Trail: "audit_events"},
	"POST /api/devboxes/{id}/end":                               {Trail: "audit_events"},
	"POST /api/devbox/quote-defaults":                           {Trail: "audit_events"},
	"PUT /api/devbox/spend-limits/{limit}":                      {Trail: "devbox_spend_limit_changes"},
	"PUT /api/gate-reviews":                                     {Trail: "audit_events"},
	"PUT /api/devbox/max-active":                                {Trail: "audit_events"},
	"POST /api/devbox/allowed-work":                             {Trail: "audit_events"},
	"DELETE /api/devbox/allowed-work/{workflow}/{owner}/{name}": {Trail: "audit_events"},
	"POST /api/devboxes/{id}/repos":                             {Trail: "audit_events"},
	"POST /api/devboxes/{id}/verify":                            {ExemptReason: "asks for a readiness check now; changes no setting, and the check's steps are in devbox_instance_events"},
	"POST /api/devbox-images":                                   {Trail: "audit_events"},
	"POST /api/devbox-images/{version}/activate":                {Trail: "audit_events"},
	"POST /api/runtime-images":                                  {Trail: "audit_events"},

	// --- V2 run credentials, gateway tokens, and containers ---
	"POST /api/v2/runs/{id}/credentials":                       {Trail: "secret_events"},
	"POST /api/v2/run-credentials/heartbeat":                   {ExemptReason: "high-frequency V2 container liveness heartbeat (~500/day)"},
	"POST /api/v2/run-credentials/revoke":                      {Trail: "secret_events"},
	"POST /api/v2/run-credentials/gateway-tokens":              {Trail: "secret_events"},
	"POST /api/v2/run-credentials/git-credential":              {Trail: "secret_events"},
	"POST /api/v2/hosts/gateway-tokens":                        {Trail: "secret_events"},
	"POST /api/v2/hosts/gateway-tokens/{id}/revoke":            {Trail: "secret_events"},
	"POST /api/v2/bot-turns/{id}/credentials":                  {Trail: "secret_events"},
	"POST /api/v2/bot-gates/{id}/credentials":                  {Trail: "secret_events"},
	"POST /api/boxes":                                          {Trail: "audit_events"},
	"POST /api/boxes/sync":                                     {ExemptReason: "refreshes the runner capability heartbeat and reads assignments"},
	"POST /api/boxes/report":                                   {Trail: "audit_events", ExemptReason: "state transitions are audited, routine activity samples only update liveness"},
	"POST /api/boxes/{id}/attach":                              {Trail: "audit_events"},
	"POST /api/boxes/{id}/exec":                                {Trail: "audit_events"},
	"POST /api/boxes/{id}/stop":                                {Trail: "audit_events"},
	"POST /api/boxes/{id}/resume":                              {Trail: "audit_events"},
	"POST /api/boxes/{id}/remove":                              {Trail: "audit_events"},
	"POST /api/v2/shells":                                      {Trail: "audit_events"},
	"POST /api/v2/shells/{id}/credentials":                     {Trail: "secret_events"},
	"POST /api/v2/shells/{id}/end":                             {Trail: "audit_events"},
	"POST /api/v2/bot-turns/{id}/gateway-tokens":               {Trail: "secret_events"},
	"POST /api/v2/bot-turns/{id}/container":                    {ExemptReason: "high-frequency container bot turn telemetry"},
	"POST /api/v2/runs/{id}/container":                         {ExemptReason: "high-frequency V2 run container phase telemetry"},
	"POST /api/v2/runs/{id}/container/usage":                   {ExemptReason: "high-frequency V2 run container resource usage telemetry (~500/day)"},
	"POST /api/v2/runs/{id}/container/transcript":              {ExemptReason: "a run container's transcripts are kept in transcript_entries, never copied to the audit log"},
	"POST /api/v2/runs/{id}/container/agent-sessions":          {ExemptReason: "high-frequency V2 container agent session telemetry (~180/day)"},
	"POST /api/v2/runs/{id}/environment":                       {ExemptReason: "a V2 run's own container settles its environment once; run_environments keeps the commit, source and time"},
	"POST /api/v2/runs/{id}/environment/pinned":                {ExemptReason: "read-like lookup of the environment a V2 run has settled on"},
	"POST /api/v2/runs/{id}/environment/tries":                 {ExemptReason: "a V2 run's own host starts an environment try; run_environment_tries keeps the commit, source and time"},
	"POST /api/v2/runs/{id}/environment/tries/passed":          {ExemptReason: "read-like lookup of the environment file that passed a try, for a land"},
	"POST /api/v2/runs/{id}/environment/tries/{try}/finish":    {ExemptReason: "a V2 run's own host says how its try ended, once; run_environment_tries keeps the result and time"},
	"POST /api/v2/runs/{id}/environment/checks":                {ExemptReason: "a V2 run's own host books memory for the services of a repair run's checks, for as long as they take"},
	"POST /api/v2/runs/{id}/environment/checks/finish":         {ExemptReason: "a V2 run's own host frees the memory booked for a repair run's checks"},
	"POST /api/v2/runs/{id}/environment/setup-status":          {ExemptReason: "a host reports why it could not save a setup. The latest reason is in run_environments"},
	"POST /api/v2/runs/{id}/environment/setup-builds":          {Trail: "secret_events"},
	"POST /api/v2/setup-builds/{build}/alive":                  {ExemptReason: "a host asks every few seconds whether the making of a saved setup is to stop and says what memory it uses; saved_setup_build_minutes keeps that"},
	"POST /api/v2/setup-builds/{build}/finish":                 {ExemptReason: "a host says how the making of a saved setup ended, once; saved_setup_builds keeps the result and time"},
	"POST /api/v2/runs/{id}/checkpoints":                       {ExemptReason: "high-frequency V2 run checkpoint upload initiation"},
	"POST /api/v2/runs/{id}/checkpoints/latest":                {ExemptReason: "read-like presigned checkpoint download lookup"},
	"POST /api/v2/runs/{id}/checkpoints/{checkpoint}/complete": {ExemptReason: "high-frequency V2 run checkpoint completion receipt"},
	"POST /api/v2/runs/{id}/merge-inputs":                      {ExemptReason: "read-like lookup of waiting branch inputs assigned to a merge-agent container"},
	"POST /api/v2/runs/{id}/merge-inputs/{branch}":             {ExemptReason: "read-like download of a sealed waiting branch bundle assigned to a merge-agent container"},
	"POST /api/gateway-tokens":                                 {Trail: "audit_events"},
	"POST /api/gateway-tokens/{id}/revoke":                     {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/gateway/revoke":              {Trail: "secret_events"},

	// --- Secret broker, standing PDW, proxy secrets, SSH ---
	"POST /api/secret-catalog":                           {Trail: "audit_events"},
	"PUT /api/secret-catalog/{id}":                       {Trail: "audit_events"},
	"DELETE /api/secret-catalog/{id}":                    {Trail: "audit_events"},
	"POST /api/secret-grants":                            {Trail: "audit_events"},
	"DELETE /api/secret-grants/{id}":                     {Trail: "audit_events"},
	"PUT /api/workflows/{id}/pdw-access":                 {Trail: "audit_events"},
	"DELETE /api/workflows/{id}/pdw-access":              {Trail: "audit_events"},
	"POST /api/secret-approvals/{id}/approve":            {Trail: "audit_events"},
	"POST /api/secret-approvals/{id}/deny":               {Trail: "audit_events"},
	"POST /api/pdw/standing-read":                        {Trail: "secret_policy_events"},
	"DELETE /api/pdw/standing-read":                      {Trail: "secret_policy_events"},
	"POST /api/proxy-secrets":                            {Trail: "audit_events"},
	"POST /api/proxy-secrets/{id}/grants":                {Trail: "audit_events"},
	"DELETE /api/proxy-secrets/{id}/grants/{grant}":      {Trail: "audit_events"},
	"POST /api/proxy-secrets/{id}/repo-grants":           {Trail: "audit_events"},
	"DELETE /api/proxy-secrets/{id}/repo-grants/{grant}": {Trail: "audit_events"},
	"POST /api/ssh-targets/review":                       {ExemptReason: "stateless SSH host-key fingerprint review; writes nothing"},
	"POST /api/ssh-targets":                              {Trail: "audit_events"},
	"DELETE /api/ssh-targets/{id}":                       {Trail: "audit_events"},
	"POST /api/ssh-grants":                               {Trail: "audit_events"},
	"POST /api/ssh-grants/{id}/revoke":                   {Trail: "audit_events"},
	"POST /api/bot-turns/{id}/proposals":                 {Trail: "audit_events"},

	// --- Email triggers ---
	"POST /api/gmail/sign-in": {ExemptReason: "starts stateless Google OAuth consent flow; completion writes audit_events"},
	"POST /api/gmail/connect": {Trail: "audit_events"},
	"PUT /api/gmail/owners":   {Trail: "audit_events"},
	"DELETE /api/gmail":       {Trail: "audit_events"},

	// --- Read-only POST, telemetry, and misc UI helpers ---
	"POST /api/sql":                          {ExemptReason: "read-only SQL query endpoint running under read-only Postgres role"},
	"POST /api/dictation/token":              {ExemptReason: "mints short-lived third-party dictation token; writes no app state"},
	"POST /api/attachments":                  {ExemptReason: "composer attachment upload; file contents must not be copied to audit_events"},
	"POST /api/bot-chat-openings":            {ExemptReason: "high-frequency browser chat-opening timing telemetry"},
	"POST /api/page-loads":                   {ExemptReason: "high-frequency browser page-load timing telemetry (~140/day)"},
	"POST /api/page-errors":                  {ExemptReason: "browser client error telemetry"},
	"POST /api/whats-new/seen":               {ExemptReason: "ephemeral UI release-note read marker"},
	"POST /api/login-incidents/{id}/resolve": {ExemptReason: "login recovery incident resolution already persisted in login_incidents"},
	"/mcp":                                   {Trail: "audit_events"},
	"/mcp/{$}":                               {Trail: "audit_events"},

	// --- The merge queue ---
	"POST /api/queue/items/{run_id}/remove":                        {Trail: "audit_events"},
	"POST /api/queue/items/{run_id}/prioritize":                    {Trail: "audit_events"},
	"POST /api/merges/switch":                                      {Trail: "audit_events"},
	"POST /api/merges/{id}/retry":                                  {Trail: "audit_events"},
	"POST /api/merges/{id}/remove":                                 {Trail: "audit_events"},
	"POST /api/queue/stop":                                         {Trail: "audit_events"},
	"POST /api/queue/start":                                        {Trail: "audit_events"},
	"POST /api/bot-turns/{id}/queue/{action}":                      {Trail: "agent_approval_token_uses"},
	"POST /api/bot-turns/{id}/queue/items/{run}/{action}":          {Trail: "agent_approval_token_uses"},
	"POST /api/queue/settings":                                     {Trail: "audit_events"},
	"POST /api/workflow-runs/{id}/change-bundle":                   {ExemptReason: "a run's own host hands over the commits its ask (a workflow_run_events row) shows; repo_change_bundles keeps each"},
	"POST /api/workflow-runs/{id}/change-bundle/{bundle}/complete": {ExemptReason: "the end of that upload, kept in repo_change_bundles"},
	"POST /api/queue/plans/{command}/bundles/{bundle}":             {ExemptReason: "reads: a short-lived URL for a bundle that a plan asked of this host names"},
	"POST /api/queue/check-login":                                  {Trail: "audit_events"},
	"POST /api/queue/trains/{id}/resolve":                          {Trail: "audit_events"},
	"POST /api/queue/releases/{command}/claim":                     {Trail: "audit_events"},
	"POST /api/queue/releases/{command}/git/git-receive-pack":      {Trail: "audit_events"},
	"POST /api/queue/releases/{command}/step":                      {ExemptReason: "reads: whether the next check of a triage may still start; it grants nothing"},
	"POST /api/queue/releases/{command}/bundles/{bundle}":          {ExemptReason: "reads: a short-lived URL for a bundle that a release asked of this host names"},
	"POST /api/v2/trains/{id}/credentials":                         {Trail: "secret_events"},
	"POST /api/v2/trains/{id}/acquire-lease":                       {Trail: "audit_events"},
	"POST /api/v2/trains/{id}/revoke-credentials":                  {ExemptReason: "revokes a container train's ephemeral run_credentials row (cascading to derived_credentials and NOTIFY run_credential_revoked)"},
	"POST /api/queue/trains/{id}/bundles/{bundle}":                 {ExemptReason: "reads: streams a verified change bundle for a container train assigned to this host"},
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

// checkChangingRoutesAudited is what is wrong with how files' routes are accounted for in policy: a
// changing route with no entry, an entry for no route, and any registration whose pattern cannot be
// read from the source, since that one could be a changing route nobody accounted for.
func checkChangingRoutesAudited(files map[string]string, policy map[string]auditRouteSpec) []string {
	discovered, errs := changingRegistrations(files)
	seen := map[string]bool{}
	for _, r := range discovered {
		seen[r.pattern] = true
	}
	return append(errs, coverageErrors(discovered, policy, seen)...)
}

func changingRegistrations(files map[string]string) ([]discoveredRoute, []string) {
	var discovered []discoveredRoute
	var errs []string

	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	known := maps.Clone(constantsOnly) // and this package's string constants
	for filename, src := range files {
		file, err := parser.ParseFile(fset, filename, src, 0)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: parse error: %v", filename, err))
			continue
		}
		parsed[filename] = file
		for _, decl := range file.Decls {
			consts, ok := decl.(*ast.GenDecl)
			if !ok || consts.Tok != token.CONST {
				continue
			}
			for _, spec := range consts.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok && len(v.Names) == len(v.Values) {
					for i, name := range v.Names {
						if vals := evalRoutePattern(v.Values[i], nil); vals != nil {
							known[name.Name] = vals
						}
					}
				}
			}
		}
	}
	for filename, file := range parsed {
		walkRouteRegistrations(fset, filename, file, known, func(r discoveredRoute) {
			if isChangingRoutePattern(r.pattern) {
				discovered = append(discovered, r)
			}
		}, func(at token.Pos) {
			errs = append(errs, fmt.Sprintf("%s registers a route this test cannot read: write its pattern as a literal, a constant of this package or a loop over literals (or add its constant to routeStringConsts)", fset.Position(at)))
		})
	}

	return discovered, errs
}

func coverageErrors(discovered []discoveredRoute, policy map[string]auditRouteSpec, seen map[string]bool) []string {
	var errs []string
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

// isChangingRoutePattern reports whether pattern takes requests that can change something: every
// one but those of a reading method. One with no method takes them all, POST included.
func isChangingRoutePattern(pattern string) bool {
	method, _, ok := strings.Cut(pattern, " ")
	return !ok || !slices.Contains([]string{"GET", "HEAD", "OPTIONS"}, method)
}

// walkRouteRegistrations calls emit with each pattern registered in node, and unread with each
// registration whose pattern known (constants and loop variables, by name) does not settle.
func walkRouteRegistrations(fset *token.FileSet, filename string, node ast.Node, known map[string][]string, emit func(discoveredRoute), unread func(token.Pos)) {
	registers := func(name string) bool { return name == "HandleFunc" || name == "Handle" }
	called := map[*ast.SelectorExpr]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.RangeStmt:
			if v, ok := x.Value.(*ast.Ident); ok && v.Name != "_" {
				inner := maps.Clone(known)
				inner[v.Name] = extractStringSlice(x.X) // nil when they cannot be read, whatever a constant of that name says
				walkRouteRegistrations(fset, filename, x.Body, inner, emit, unread)
				return false
			}
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok || !registers(sel.Sel.Name) || len(x.Args) != 2 {
				return true
			}
			called[sel] = true
			patterns := evalRoutePattern(x.Args[0], known)
			if patterns == nil && !startsWithRead(x.Args[0]) {
				unread(x.Pos())
			}
			for _, pattern := range patterns {
				emit(discoveredRoute{file: filename, line: fset.Position(x.Pos()).Line, pattern: pattern})
			}
		case *ast.SelectorExpr: // mux.HandleFunc handed on, for something else to call
			if registers(x.Sel.Name) && !called[x] {
				unread(x.Pos())
			}
		}
		return true
	})
}

// startsWithRead reports whether pattern e, whatever the rest of it, is one of a reading method.
func startsWithRead(e ast.Expr) bool {
	for {
		sum, ok := e.(*ast.BinaryExpr)
		if !ok {
			break
		}
		e = sum.X
	}
	start := evalRoutePattern(e, nil)
	return len(start) == 1 && strings.Contains(start[0], " ") && !isChangingRoutePattern(start[0])
}

func extractStringSlice(e ast.Expr) []string {
	list, ok := e.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range list.Elts {
		vals := evalRoutePattern(item, constantsOnly)
		if len(vals) != 1 {
			return nil
		}
		out = append(out, vals[0])
	}
	return out
}

var constantsOnly = func() map[string][]string {
	known := map[string][]string{}
	for name, value := range routeStringConsts {
		known[name] = []string{value}
	}
	return known
}()

// evalRoutePattern is every value the string expression e can have, or nil when known does not settle it.
func evalRoutePattern(e ast.Expr, known map[string][]string) []string {
	switch v := e.(type) {
	case *ast.BasicLit:
		if s, err := strconv.Unquote(v.Value); err == nil && v.Kind == token.STRING {
			return []string{s}
		}
	case *ast.ParenExpr:
		return evalRoutePattern(v.X, known)
	case *ast.Ident:
		return known[v.Name]
	case *ast.SelectorExpr:
		if pkg, ok := v.X.(*ast.Ident); ok {
			return known[pkg.Name+"."+v.Sel.Name]
		}
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return nil
		}
		var out []string
		for _, a := range evalRoutePattern(v.X, known) {
			for _, b := range evalRoutePattern(v.Y, known) {
				out = append(out, a+b)
			}
		}
		return out
	}
	return nil
}

func TestEveryChangingRouteIsAuditedOrExempt(t *testing.T) {
	t.Parallel()
	for _, msg := range checkChangingRoutesAudited(webSources(t), routeAuditPolicy) {
		t.Error(msg)
	}
}

func webSources(t *testing.T) map[string]string {
	t.Helper()
	entries, err := sourceFiles.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := sourceFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(b)
	}
	return files
}

func TestChangingRouteDiscovery(t *testing.T) {
	t.Parallel()
	// However a new changing route is written, it fails until it is accounted for.
	for name, c := range map[string]struct{ src, finding string }{
		"a literal":              {`func reg(mux M) { mux.HandleFunc("POST /api/widgets", nil) }`, `"POST /api/widgets"`},
		"a constant path":        {`const widgetPath = "/api/widgets"; func reg(mux M) { mux.HandleFunc("POST "+widgetPath, nil) }`, `"POST /api/widgets"`},
		"a constant route":       {`const widgetRoute = "POST /api/widgets"; func reg(mux M) { mux.HandleFunc(widgetRoute, nil) }`, `"POST /api/widgets"`},
		"no method":              {`func reg(mux M) { mux.HandleFunc("/api/widgets", nil) }`, `"/api/widgets"`},
		"another method":         {`func reg(mux M) { mux.HandleFunc("MOVE /api/widgets", nil) }`, `"MOVE /api/widgets"`},
		"a loop":                 {`func reg(mux M) { for _, p := range []string{"widgets"} { mux.Handle("PUT /api/"+p, nil) } }`, `"PUT /api/widgets"`},
		"a variable":             {`func reg(mux M, path string) { mux.HandleFunc("POST "+path, nil) }`, "cannot read"},
		"another package's name": {`func reg(mux M) { mux.HandleFunc(widgets.Route, nil) }`, "cannot read"},
		"a call":                 {`func reg(mux M) { mux.HandleFunc(route("widgets"), nil) }`, "cannot read"},
		"a loop over a variable": {`func reg(mux M, ps []string) { for _, p := range ps { mux.HandleFunc("POST /api/"+p, nil) } }`, "cannot read"},
		"a method value":         {`func reg(mux M) { on := mux.HandleFunc; on("POST /api/widgets", nil) }`, "cannot read"},
	} {
		got := checkChangingRoutesAudited(map[string]string{"widgets.go": "package web; " + c.src}, nil)
		if len(got) != 1 || !strings.Contains(got[0], c.finding) {
			t.Errorf("%s: got %q, want 1 finding saying %s", name, got, c.finding)
		}
	}
	reads := `package web; func reg(mux M) { mux.HandleFunc("GET /widgets", nil); mux.HandleFunc("GET "+widgets.Path("{id}"), nil) }`
	if got := checkChangingRoutesAudited(map[string]string{"widgets.go": reads}, nil); len(got) != 0 {
		t.Errorf("reading routes: got %q, want none", got)
	}
}
