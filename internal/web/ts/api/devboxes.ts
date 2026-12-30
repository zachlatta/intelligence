// Typed JSON API calls for burst devboxes (/hosts#devboxes).

import { fetchJSON } from "./client";
import type {
  AddDevboxRepoRequest,
  AddDevboxRepoResponse,
  AllowDevboxWorkRequest,
  ApproveDevboxProposalRequest,
  ApproveDevboxProposalResponse,
  DevboxProposeDefaults,
  DevboxQuoteOverrides,
  DevboxSpendLimits,
  EndDevboxResponse,
  ProposeDevboxRequest,
  ProposeDevboxResponse,
  SaveDevboxMaxActiveRequest,
  SaveDevboxSpendLimitRequest,
  VerifyDevboxResponse,
} from "./types.gen";

const OPTS = { redirectOnUnauthorized: true } as const;

export function addDevboxRepo(idOrHost: string, req: AddDevboxRepoRequest): Promise<AddDevboxRepoResponse> {
  return fetchJSON<AddDevboxRepoResponse, AddDevboxRepoRequest>(
    "POST",
    `/api/devboxes/${encodeURIComponent(idOrHost)}/repos`,
    req,
    OPTS,
  );
}

export function verifyDevbox(idOrHost: string): Promise<VerifyDevboxResponse> {
  return fetchJSON<VerifyDevboxResponse, Record<string, never>>(
    "POST",
    `/api/devboxes/${encodeURIComponent(idOrHost)}/verify`,
    {},
    OPTS,
  );
}

/** Ends a box for its owner: its runs move to the account's own hosts, then it is wiped and returned. */
export function endDevbox(id: string): Promise<EndDevboxResponse> {
  return fetchJSON<EndDevboxResponse, Record<string, never>>("POST", `/api/devboxes/${encodeURIComponent(id)}/end`, {}, OPTS);
}

/** Lists a workflow on a repository as needing no login, so its runs may go to a box. */
export async function allowDevboxWork(req: AllowDevboxWorkRequest): Promise<void> {
  await fetchJSON<unknown, AllowDevboxWorkRequest>("POST", "/api/devbox/allowed-work", req, OPTS);
}

/** Takes a workflow and repository (owner/name) off that list: its runs stay on the account's own hosts. */
export async function disallowDevboxWork(workflowId: string, repository: string): Promise<void> {
  const path = [workflowId, ...repository.split("/")].map(encodeURIComponent).join("/");
  await fetchJSON<unknown>("DELETE", `/api/devbox/allowed-work/${path}`, undefined, OPTS);
}

/**
 * Quotes a burst devbox now and records it as a pending proposal. Nothing is provisioned until
 * someone approves the proposal (approveDevboxProposal).
 */
export function proposeDevbox(req: ProposeDevboxRequest = {}): Promise<ProposeDevboxResponse> {
  return fetchJSON<ProposeDevboxResponse, ProposeDevboxRequest>("POST", "/api/devbox/proposals", req, OPTS);
}

/**
 * Saves the account's burst devbox quote defaults: each set field replaces the server's default for
 * every later proposal, and an empty request clears them. It answers with the defaults as they are.
 */
export function saveDevboxQuoteDefaults(req: DevboxQuoteOverrides): Promise<DevboxProposeDefaults> {
  return fetchJSON<DevboxProposeDefaults, DevboxQuoteOverrides>("POST", "/api/devbox/quote-defaults", req, OPTS);
}

/** Saves one of the account's spend limits; null brings the server's value back. */
export function saveDevboxSpendLimit(limit: string, req: SaveDevboxSpendLimitRequest): Promise<DevboxSpendLimits> {
  return fetchJSON<DevboxSpendLimits, SaveDevboxSpendLimitRequest>(
    "PUT",
    `/api/devbox/spend-limits/${encodeURIComponent(limit)}`,
    req,
    OPTS,
  );
}

/** Saves how many of the account's devboxes may be active at once; null brings the server's value back. */
export function saveDevboxMaxActive(req: SaveDevboxMaxActiveRequest): Promise<DevboxSpendLimits> {
  return fetchJSON<DevboxSpendLimits, SaveDevboxMaxActiveRequest>("PUT", "/api/devbox/max-active", req, OPTS);
}

/** Approves a pending burst devbox proposal: the box is recorded and provisions on the server. */
export function approveDevboxProposal(
  proposalId: string,
  req: ApproveDevboxProposalRequest = {},
): Promise<ApproveDevboxProposalResponse> {
  return fetchJSON<ApproveDevboxProposalResponse, ApproveDevboxProposalRequest>(
    "POST",
    `/api/devbox/proposals/${encodeURIComponent(proposalId)}/approve`,
    req,
    OPTS,
  );
}

/** Denies a pending burst devbox proposal; nothing is provisioned. */
export async function denyDevboxProposal(proposalId: string): Promise<void> {
  await fetchJSON<unknown, Record<string, never>>(
    "POST",
    `/api/devbox/proposals/${encodeURIComponent(proposalId)}/deny`,
    {},
    OPTS,
  );
}
