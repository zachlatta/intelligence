// Typed JSON API calls for burst devboxes (/hosts#devboxes).

import { fetchJSON } from "./client";
import type {
  AddDevboxRepoRequest,
  AddDevboxRepoResponse,
  ApproveDevboxProposalRequest,
  ApproveDevboxProposalResponse,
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
