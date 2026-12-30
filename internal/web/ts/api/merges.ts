// Typed JSON API calls for merging (/queue).

import { fetchJSON } from "./client";
import type { RemoveMergeRequest, SwitchMergingRequest } from "./types.gen";

const send = <T>(path: string, body: T): Promise<unknown> => fetchJSON<unknown, T>("POST", "/api/merges/" + path, body, { redirectOnUnauthorized: true });

export const switchMerging = (req: SwitchMergingRequest): Promise<unknown> => send("switch", req);
export const retryMerge = (id: string): Promise<unknown> => send(`${encodeURIComponent(id)}/retry`, {});
export const removeMerge = (id: string, req: RemoveMergeRequest): Promise<unknown> => send(`${encodeURIComponent(id)}/remove`, req);
