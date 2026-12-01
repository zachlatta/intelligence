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
  sandbox: boolean;
  sandboxImage: string;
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

export interface ProposeDevboxRequest {
  sessionId?: string;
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
  expiresAt: string;
}

export interface ApproveDevboxProposalRequest {
  idleTimeoutMin?: number | null;
  hardLifetimeMin?: number | null;
  spendCapUsd?: number | null;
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
}

export type GrimmSessionSSEEvent =
  | { type: "state"; data: GrimmStreamStateEvent; lastEventId: string }
  | { type: "thread"; data: GrimmStreamThreadEvent; lastEventId: string }
  | { type: "bus"; data: GrimmStreamBusEvent; lastEventId: string }
  | { type: "activity"; data: GrimmStreamActivityEvent; lastEventId: string }
  | { type: "workflow_runs"; data: GrimmStreamWorkflowRunsEvent; lastEventId: string }
  | { type: "devbox_proposals"; data: GrimmStreamDevboxProposalsEvent; lastEventId: string }
  | { type: "hosts"; data: GrimmHostsPayload; lastEventId: string }
  | { type: "host_resources"; data: GrimmStreamHostResourcesEvent; lastEventId: string };

export interface GrimmWorkerSSEEventMap {
  worker: GrimmWorker;
  entries: GrimmWorkerStreamEntriesEvent;
}

export type GrimmWorkerSSEEvent =
  | { type: "worker"; data: GrimmWorker; lastEventId: string }
  | { type: "entries"; data: GrimmWorkerStreamEntriesEvent; lastEventId: string };
