// Typed JSON API and SSE client for Grimm and Grimm's workflow actions.
// All request, response, and SSE payload types come from Go structs via types.gen.ts.

import { fetchJSON } from "./client";
import { openSSEStream, type SSEEventHandlers, type SSEStream } from "./sse";
import type {
  AddDevboxRepoRequest,
  AddDevboxRepoResponse,
  ApproveDevboxProposalRequest,
  ApproveDevboxProposalResponse,
  ApproveProposalsBatchRequest,
  ApproveProposalsBatchResponse,
  DecideProposalRequest,
  DecideProposalResponse,
  GrimmArchiveSessionRequest,
  GrimmArchiveSessionResponse,
  GrimmArchiveWorkersResponse,
  GrimmCreateSessionRequest,
  GrimmCreateSessionResponse,
  GrimmDirectiveAddRequest,
  GrimmDirectiveAddResponse,
  GrimmMessageRequest,
  GrimmMessageResponse,
  GrimmMessageTextResponse,
  GrimmPresenceRequest,
  GrimmReadFileRequest,
  GrimmReadFileResponse,
  GrimmSessionSSEEvent,
  GrimmSessionSSEEventMap,
  GrimmUpdateSessionRequest,
  GrimmWorkerMessageRequest,
  GrimmWorkerSSEEvent,
  GrimmWorkerSSEEventMap,
  GrimmWorkflowRequestEdit,
  GrimmWorktreeDiffResponse,
  ProposeDevboxRequest,
  ProposeDevboxResponse,
  ReplyToRunRequest,
  SubmitRunSecretsRequest,
  VerifyDevboxResponse,
} from "./types.gen";

const GRIMM_OPTS = { redirectOnUnauthorized: true } as const;

export function createGrimmSession(req: GrimmCreateSessionRequest): Promise<GrimmCreateSessionResponse> {
  return fetchJSON<GrimmCreateSessionResponse, GrimmCreateSessionRequest>("POST", "/api/grimm/sessions", req, GRIMM_OPTS);
}

export async function updateGrimmSession(sessionId: string, req: GrimmUpdateSessionRequest): Promise<void> {
  await fetchJSON<void, GrimmUpdateSessionRequest>("PUT", `/api/grimm/sessions/${sessionId}`, req, GRIMM_OPTS);
}

export function archiveGrimmSession(
  sessionId: string,
  req: GrimmArchiveSessionRequest,
): Promise<GrimmArchiveSessionResponse> {
  return fetchJSON<GrimmArchiveSessionResponse, GrimmArchiveSessionRequest>(
    "POST",
    `/api/grimm/sessions/${sessionId}/archive`,
    req,
    GRIMM_OPTS,
  );
}

export function archiveGrimmWorkers(sessionId: string): Promise<GrimmArchiveWorkersResponse> {
  return fetchJSON<GrimmArchiveWorkersResponse, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${sessionId}/archive-workers`,
    {},
    GRIMM_OPTS,
  );
}

export function postGrimmMessage(sessionId: string, req: GrimmMessageRequest): Promise<GrimmMessageResponse> {
  return fetchJSON<GrimmMessageResponse, GrimmMessageRequest>(
    "POST",
    `/api/grimm/sessions/${sessionId}/messages`,
    req,
    GRIMM_OPTS,
  );
}

export async function interruptGrimmManager(sessionId: string): Promise<void> {
  await fetchJSON<void, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${sessionId}/manager/interrupt`,
    {},
    GRIMM_OPTS,
  );
}

export function addGrimmDirective(sessionId: string, text: string): Promise<GrimmDirectiveAddResponse> {
  return fetchJSON<GrimmDirectiveAddResponse, GrimmDirectiveAddRequest>(
    "POST",
    `/api/grimm/sessions/${sessionId}/directives`,
    { text },
    GRIMM_OPTS,
  );
}

export async function removeGrimmDirective(sessionId: string, seq: number): Promise<void> {
  await fetchJSON<void>("DELETE", `/api/grimm/sessions/${sessionId}/directives/${seq}`, undefined, GRIMM_OPTS);
}

export function messageGrimmWorker(sessionId: string, workerName: string, text: string): Promise<GrimmMessageTextResponse> {
  return fetchJSON<GrimmMessageTextResponse, GrimmWorkerMessageRequest>(
    "POST",
    `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/message`,
    { text },
    GRIMM_OPTS,
  );
}

export function stopGrimmWorker(sessionId: string, workerName: string): Promise<GrimmMessageTextResponse> {
  return fetchJSON<GrimmMessageTextResponse, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/stop`,
    {},
    GRIMM_OPTS,
  );
}

export function archiveGrimmWorker(sessionId: string, workerName: string): Promise<GrimmArchiveWorkersResponse> {
  return fetchJSON<GrimmArchiveWorkersResponse, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/archive`,
    {},
    GRIMM_OPTS,
  );
}

export function requestGrimmWorktreeDiff(sessionId: string): Promise<GrimmWorktreeDiffResponse> {
  return fetchJSON<GrimmWorktreeDiffResponse, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${sessionId}/worktree-diff`,
    {},
    GRIMM_OPTS,
  );
}

export function requestGrimmReadFile(sessionId: string, path: string): Promise<GrimmReadFileResponse> {
  return fetchJSON<GrimmReadFileResponse, GrimmReadFileRequest>(
    "POST",
    `/api/grimm/sessions/${encodeURIComponent(sessionId)}/read-file`,
    { path },
    GRIMM_OPTS,
  );
}

export async function sendGrimmPresence(
  sessionId: string,
  req: GrimmPresenceRequest,
  keepalive = false,
): Promise<void> {
  await fetchJSON<void, GrimmPresenceRequest>(
    "POST",
    `/api/grimm/sessions/${sessionId}/presence`,
    req,
    { keepalive },
  );
}

export async function editGrimmWorkflowRequest(
  sessionId: string,
  proposalId: string,
  req: GrimmWorkflowRequestEdit,
): Promise<void> {
  await fetchJSON<void, GrimmWorkflowRequestEdit>(
    "PUT",
    `/api/grimm/sessions/${encodeURIComponent(sessionId)}/workflow-requests/${encodeURIComponent(proposalId)}`,
    req,
    GRIMM_OPTS,
  );
}

export async function dismissGrimmWorkflowPrefill(sessionId: string, prefillId: string): Promise<void> {
  await fetchJSON<void, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${encodeURIComponent(sessionId)}/workflow-prefills/${encodeURIComponent(prefillId)}/dismiss`,
    {},
    GRIMM_OPTS,
  );
}

export async function decideGrimmRunLink(
  sessionId: string,
  linkId: string | number,
  action: "approve" | "deny",
): Promise<void> {
  await fetchJSON<void, Record<string, never>>(
    "POST",
    `/api/grimm/sessions/${encodeURIComponent(sessionId)}/run-links/${encodeURIComponent(String(linkId))}/${action}`,
    {},
    GRIMM_OPTS,
  );
}

export function decideWorkflowProposal(
  proposalId: string,
  action: "approve" | "reject",
  req: DecideProposalRequest = {},
): Promise<DecideProposalResponse> {
  return fetchJSON<DecideProposalResponse, DecideProposalRequest>(
    "POST",
    `/api/workflow-proposals/${encodeURIComponent(proposalId)}/${action}`,
    req,
    GRIMM_OPTS,
  );
}

// approveWorkflowProposalsBatch approves up to 10 pending proposals in one click, each on its own
// (upstream first); the result says per proposal whether it was approved.
export function approveWorkflowProposalsBatch(ids: string[]): Promise<ApproveProposalsBatchResponse> {
  return fetchJSON<ApproveProposalsBatchResponse, ApproveProposalsBatchRequest>(
    "POST",
    "/api/workflow-proposals/approve-batch",
    { ids },
    GRIMM_OPTS,
  );
}

export async function replyToWorkflowRun(runId: string, req: ReplyToRunRequest): Promise<void> {
  await fetchJSON<void, ReplyToRunRequest>(
    "POST",
    `/api/workflow-runs/${encodeURIComponent(runId)}/reply`,
    req,
    GRIMM_OPTS,
  );
}

export async function submitWorkflowRunSecrets(runId: string, req: SubmitRunSecretsRequest): Promise<void> {
  await fetchJSON<void, SubmitRunSecretsRequest>(
    "POST",
    `/api/workflow-runs/${encodeURIComponent(runId)}/secrets`,
    req,
    GRIMM_OPTS,
  );
}

export function proposeDevbox(req: ProposeDevboxRequest = {}): Promise<ProposeDevboxResponse> {
  return fetchJSON<ProposeDevboxResponse, ProposeDevboxRequest>("POST", "/api/devbox/proposals", req, GRIMM_OPTS);
}

export function approveDevboxProposal(
  proposalId: string,
  req: ApproveDevboxProposalRequest = {},
): Promise<ApproveDevboxProposalResponse> {
  return fetchJSON<ApproveDevboxProposalResponse, ApproveDevboxProposalRequest>(
    "POST",
    `/api/devbox/proposals/${encodeURIComponent(proposalId)}/approve`,
    req,
    GRIMM_OPTS,
  );
}

export async function denyDevboxProposal(proposalId: string): Promise<void> {
  await fetchJSON<void, Record<string, never>>(
    "POST",
    `/api/devbox/proposals/${encodeURIComponent(proposalId)}/deny`,
    {},
    GRIMM_OPTS,
  );
}

export function addDevboxRepo(
  idOrHost: string,
  req: AddDevboxRepoRequest,
): Promise<AddDevboxRepoResponse> {
  return fetchJSON<AddDevboxRepoResponse, AddDevboxRepoRequest>(
    "POST",
    `/api/devboxes/${encodeURIComponent(idOrHost)}/repos`,
    req,
    GRIMM_OPTS,
  );
}

export function verifyDevbox(idOrHost: string): Promise<VerifyDevboxResponse> {
  return fetchJSON<VerifyDevboxResponse, Record<string, never>>(
    "POST",
    `/api/devboxes/${encodeURIComponent(idOrHost)}/verify`,
    {},
    GRIMM_OPTS,
  );
}

const GRIMM_SESSION_EVENTS = [
  "state",
  "thread",
  "bus",
  "activity",
  "workflow_runs",
  "devbox_proposals",
  "hosts",
  "host_resources",
  "now",
] as const satisfies readonly (keyof GrimmSessionSSEEventMap)[];

// Every event the server sends must be listened for: a new one missing here fails the type check.
type MissingGrimmSessionEvent = Exclude<keyof GrimmSessionSSEEventMap, (typeof GRIMM_SESSION_EVENTS)[number]>;
export const grimmSessionEventsComplete: [MissingGrimmSessionEvent] extends [never] ? true : MissingGrimmSessionEvent = true;

const GRIMM_WORKER_EVENTS = [
  "worker",
  "entries",
] as const satisfies readonly (keyof GrimmWorkerSSEEventMap)[];

export interface OpenGrimmSessionStreamOptions {
  lastEventId?: string;
  onEvent?: (event: GrimmSessionSSEEvent) => void;
  on?: SSEEventHandlers<GrimmSessionSSEEventMap>;
  onOpen?: () => void;
  onError?: (ev: Event) => void;
}

export function openGrimmSessionStream(
  sessionId: string,
  opts: OpenGrimmSessionStreamOptions,
): SSEStream<GrimmSessionSSEEventMap> {
  const qs = opts.lastEventId ? `?lastEventId=${encodeURIComponent(opts.lastEventId)}` : "";
  return openSSEStream<GrimmSessionSSEEventMap>(
    `/api/grimm/sessions/${sessionId}/stream${qs}`,
    {
      events: GRIMM_SESSION_EVENTS,
      onEvent: opts.onEvent,
      on: opts.on,
      onOpen: opts.onOpen,
      onError: opts.onError,
    },
  );
}

export interface OpenGrimmWorkerStreamOptions {
  onEvent?: (event: GrimmWorkerSSEEvent) => void;
  on?: SSEEventHandlers<GrimmWorkerSSEEventMap>;
  onOpen?: () => void;
  onError?: (ev: Event) => void;
}

export function openGrimmWorkerStream(
  sessionId: string,
  workerName: string,
  opts: OpenGrimmWorkerStreamOptions,
): SSEStream<GrimmWorkerSSEEventMap> {
  return openSSEStream<GrimmWorkerSSEEventMap>(
    `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/stream`,
    {
      events: GRIMM_WORKER_EVENTS,
      onEvent: opts.onEvent,
      on: opts.on,
      onOpen: opts.onOpen,
      onError: opts.onError,
    },
  );
}
