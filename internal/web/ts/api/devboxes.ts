// Typed JSON API calls for burst devboxes (/hosts#devboxes).

import { fetchJSON } from "./client";
import type { AddDevboxRepoRequest, AddDevboxRepoResponse, VerifyDevboxResponse } from "./types.gen";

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
