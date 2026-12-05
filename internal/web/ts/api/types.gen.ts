// Code generated from Go structs in internal/web/api_types.go (and internal/grimm, internal/workflow).
// DO NOT EDIT. Regenerate with `make gen-web-types`.

import type {
  DevboxProposal,
  GrimmBusMessage,
  GrimmDirective,
  GrimmHostsPayload,
  GrimmLogEntry,
  GrimmQuotaCandidate,
  GrimmSession,
  GrimmThreadItem,
  GrimmWorker,
  GrimmWorkflowItem,
} from "../grimm/types";

export interface SQLRequest {
  query: string;
  limit?: number;
}

export interface SQLColumn {
  name: string;
  type: string;
}

export interface SQLResponse {
  columns: SQLColumn[];
  rows: unknown[][];
  rowCount: number;
  truncated: boolean;
}

export interface UploadAttachmentRequest {
  name: string;
  data: string;
}

export interface UploadAttachmentResponse {
  id: string;
  reference: string;
}

export interface MarkWhatsNewSeenRequest {
  ids: string[];
}

export interface PageLoadReport {
  path: string;
  navigationType: string;
  ttfbMs: number;
  domContentLoadedMs: number;
  loadMs: number;
  durationMs: number;
}

export interface ResolveLoginIncidentRequest {
  note: string;
}

export interface PushSubscriptionKeys {
  p256dh: string;
  auth: string;
}

export interface SavePushSubscriptionRequest {
  endpoint: string;
  keys: PushSubscriptionKeys;
}

export interface SavePushSubscriptionResponse {
  id: string;
}

export interface GrimmCreateSessionRequest {
  host: string;
  repo: string;
  title: string;
  base: string;
  maxWorkers: number;
  managerProvider: string;
  managerModel: string;
  managerThinking: string;
  managerServiceTier?: string;
  sandbox: boolean;
  sandboxImage: string;
  runtime?: string;
  pool?: string;
}

export interface GrimmCreateSessionResponse {
  id: string;
  url: string;
}

export interface GrimmUpdateSessionRequest {
  maxWorkers?: number | null;
  maxDepth?: number | null;
  title?: string | null;
  managerProvider?: string | null;
  managerModel?: string | null;
  managerThinking?: string | null;
  managerServiceTier?: string | null;
}

export interface GrimmWorktreeDiffResponse {
  commandId: string;
  noWorkspace?: boolean;
}

export interface GrimmArchiveSessionRequest {
  deleteWorktree: boolean;
}

export interface GrimmArchiveSessionResponse {
  status: string;
  nextUrl: string;
}

export interface GrimmMessageRequest {
  text: string;
  deviceId?: string;
  subscriptionId?: string;
  isPhone?: boolean | null;
}

export interface GrimmMessageResponse {
  messageId: number;
}

export interface GrimmPresenceRequest {
  subscriptionId: string;
  visible: boolean;
  focused: boolean;
}

export interface GrimmWorkerMessageRequest {
  text: string;
}

export interface GrimmMessageTextResponse {
  message: string;
}

export interface GrimmArchiveWorkersResponse {
  archived: string[];
}

export interface GrimmDirectiveAddRequest {
  text: string;
}

export interface GrimmDirectiveAddResponse {
  seq: number;
  pushedTo: string[];
}

export interface GrimmReadFileRequest {
  path: string;
}

export interface GrimmReadFileResponse {
  commandId: string;
  path: string;
  name: string;
}

export interface GrimmWorkflowRequestEdit {
  input: string;
  summary: string;
  repo?: string | null;
  host: string;
}

export interface WorkflowLaunchSecretSubmission {
  name: string;
  value: string;
  multiline?: boolean;
}

export interface WorkflowSecretSubmission {
  id: string;
  value: string;
}

export interface DecideProposalRequest {
  reason?: string;
  secrets?: WorkflowLaunchSecretSubmission[];
}

export interface DecideProposalResponse {
  decision: string;
}

export interface ApproveProposalsBatchRequest {
  ids: string[];
}

export interface ApproveProposalsBatchResult {
  id: string;
  status: string;
  message?: string;
}

export interface ApproveProposalsBatchResponse {
  results: ApproveProposalsBatchResult[];
}

export interface ReplyToRunRequest {
  text: string;
  approve?: boolean;
}

export interface SubmitRunSecretsRequest {
  secrets: WorkflowSecretSubmission[];
  text?: string;
  approve?: boolean;
}

export interface DevboxRepoSpec {
  repo: string;
  directory?: string;
}

export interface DevboxReadinessCheck {
  name: string;
  ok: boolean;
  detail?: string;
  error?: string;
}

export interface DevboxReadinessReport {
  ok: boolean;
  checkedAt: string;
  checks: DevboxReadinessCheck[];
  summary?: string;
}

export interface ProposeDevboxRequest {
  sessionId?: string;
  repos?: DevboxRepoSpec[];
}

export interface ProposeDevboxResponse {
  proposalId: string;
  sessionId: string;
  provider: string;
  cpus: number;
  ramGiB: number;
  hourlyUsd: number;
  estTotalUsd: number;
  idleTimeoutMin: number;
  hardLifetimeMin: number;
  spendCapUsd: number;
  triggerReason: string;
  repos?: DevboxRepoSpec[];
  expiresAt: string;
}

export interface ApproveDevboxProposalRequest {
  idleTimeoutMin?: number | null;
  hardLifetimeMin?: number | null;
  spendCapUsd?: number | null;
  repos?: DevboxRepoSpec[];
}

export interface ApproveDevboxProposalResponse {
  proposalId: string;
  devboxId: string;
  hostName: string;
  provider: string;
  providerInstanceId: string;
  state: string;
  hourlyUsd: number;
  idleTimeoutMin: number;
  hardLifetimeMin: number;
  spendCapUsd: number;
}

export interface AddDevboxRepoRequest {
  repo: string;
  directory?: string;
}

export interface AddDevboxRepoResponse {
  devboxId: string;
  hostName: string;
  repo: string;
  directory?: string;
  repos: DevboxRepoSpec[];
  commandId?: string;
}

export interface VerifyDevboxResponse {
  devboxId: string;
  hostName: string;
  state: string;
}

export interface DevboxesPayload {
  configured: boolean;
  month_spent_usd: number;
  month_budget_usd: number;
  boxes: DevboxView[];
}

export interface DevboxView {
  id: string;
  host_name: string;
  provider: string;
  hourly_usd: number;
  state: string;
  step: string;
  step_at?: string | null;
  created_at: string;
  ready_at?: string | null;
  last_active_at?: string | null;
  idle_since?: string | null;
  idle_timeout_min: number;
  hard_expires_at: string;
  spend_cap_usd: number;
  accrued_usd: number;
  hard_cap_warned_at?: string | null;
  wiping_started_at?: string | null;
  wipe_method: string;
  wipe_verified_at?: string | null;
  deleted_at?: string | null;
  delete_reason: string;
  last_error: string;
  active: boolean;
  online: boolean;
  availability: string;
  host_draining: boolean;
  agents: number;
  running_agents: number;
  minute?: string | null;
  cpus: number;
  cpu_avg_pct?: number | null;
  load1?: number | null;
  mem_total: number;
  mem_used_pct?: number | null;
  active_runs: number;
  burst_moves: number;
  repos: DevboxRepoSpec[];
  reported_repos: string[];
  ssh_host_key: string;
  ssh_fingerprint: string;
  readiness_json?: DevboxReadinessReport | null;
  readiness_checked_at?: string | null;
  events: DevboxEventView[];
  runs: DevboxRunView[];
  burst_runs: DevboxRunView[];
}

export interface DevboxEventView {
  at: string;
  state: string;
  step: string;
  detail: string;
  error: string;
}

export interface DevboxRunView {
  id: string;
  title: string;
  status: string;
  from_host?: string;
}

export interface GrimmThreadDelta {
  item_id: string;
  kind: string;
  offset: number;
  append: string;
}

export interface GrimmStreamStateEvent {
  session: GrimmSession;
  workers: GrimmWorker[];
  directives: GrimmDirective[];
  quota: GrimmQuotaCandidate[];
}

export interface GrimmStreamThreadEvent {
  items: GrimmThreadItem[] | null;
  deltas?: GrimmThreadDelta[];
  reset: boolean;
  more: boolean;
  before?: string;
}

export interface GrimmStreamBusEvent {
  items: GrimmBusMessage[] | null;
}

export interface GrimmStreamActivityEvent {
  items: unknown[] | null;
}

export interface GrimmStreamWorkflowRunsEvent {
  items: GrimmWorkflowItem[] | null;
}

export interface GrimmStreamDevboxProposalsEvent {
  items: DevboxProposal[] | null;
}

export interface GrimmNowRunningItem {
  kind: string;
  item_key: string;
  title: string;
  role: string;
  status: string;
  host: string;
  run_id: string;
  since?: string | null;
  step?: number | null;
  step_count?: number | null;
  step_title: string;
  step_since?: string | null;
  eta?: string | null;
  eta_estimated: boolean;
  wait_kind: string;
  wait_reason: string;
}

export interface GrimmSessionConnection {
  state: string;
  host: string;
  host_availability: string;
  paseo_error: string;
  queued_messages: number;
}

export interface GrimmStreamNowEvent {
  items: GrimmNowRunningItem[];
  connection: GrimmSessionConnection;
}

export interface GrimmStreamHostResourcesEvent {
  host: string;
}

export interface GrimmWorkerStreamEntriesEvent {
  items: GrimmLogEntry[];
  reset: boolean;
}

export interface GrimmSessionSSEEventMap {
  state: GrimmStreamStateEvent;
  thread: GrimmStreamThreadEvent;
  bus: GrimmStreamBusEvent;
  activity: GrimmStreamActivityEvent;
  workflow_runs: GrimmStreamWorkflowRunsEvent;
  devbox_proposals: GrimmStreamDevboxProposalsEvent;
  hosts: GrimmHostsPayload;
  host_resources: GrimmStreamHostResourcesEvent;
  now: GrimmStreamNowEvent;
}

export type GrimmSessionSSEEvent =
  | { type: "state"; data: GrimmStreamStateEvent; lastEventId: string }
  | { type: "thread"; data: GrimmStreamThreadEvent; lastEventId: string }
  | { type: "bus"; data: GrimmStreamBusEvent; lastEventId: string }
  | { type: "activity"; data: GrimmStreamActivityEvent; lastEventId: string }
  | { type: "workflow_runs"; data: GrimmStreamWorkflowRunsEvent; lastEventId: string }
  | { type: "devbox_proposals"; data: GrimmStreamDevboxProposalsEvent; lastEventId: string }
  | { type: "hosts"; data: GrimmHostsPayload; lastEventId: string }
  | { type: "host_resources"; data: GrimmStreamHostResourcesEvent; lastEventId: string }
  | { type: "now"; data: GrimmStreamNowEvent; lastEventId: string };

export interface GrimmWorkerSSEEventMap {
  worker: GrimmWorker;
  entries: GrimmWorkerStreamEntriesEvent;
}

export type GrimmWorkerSSEEvent =
  | { type: "worker"; data: GrimmWorker; lastEventId: string }
  | { type: "entries"; data: GrimmWorkerStreamEntriesEvent; lastEventId: string };

export interface DevboxesSSEEventMap {
  devboxes: DevboxesPayload;
}

export type DevboxesSSEEvent =
  | { type: "devboxes"; data: DevboxesPayload; lastEventId: string };
