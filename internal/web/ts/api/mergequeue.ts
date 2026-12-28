// Typed JSON API calls for the merge queue (/queue).

import { fetchJSON } from "./client";
import type { QueueSettingsChange, RemoveFromQueueRequest, StopQueueRequest } from "./types.gen";

/** What the check of the release login found (secretbroker.ReleaseAppCheck). reason is fit to show. */
export interface ReleaseLoginCheck {
  ok: boolean;
  reason?: string;
}

const send = <T, R = unknown>(path: string, body: T): Promise<R> => fetchJSON<R, T>("POST", "/api/queue/" + path, body, { redirectOnUnauthorized: true });

export const stopQueue = (req: StopQueueRequest): Promise<unknown> => send("stop", req);
export const startQueue = (req: StopQueueRequest): Promise<unknown> => send("start", req);
export const saveQueueSettings = (req: QueueSettingsChange): Promise<unknown> => send("settings", req);
export const checkReleaseLogin = (repo: string): Promise<ReleaseLoginCheck> => send("check-login", { repo });
export const resolveStuckRelease = (train: string): Promise<unknown> => send(`trains/${encodeURIComponent(train)}/resolve`, {});
export const takeOutOfQueue = (run: string, req: RemoveFromQueueRequest): Promise<unknown> => send(`items/${encodeURIComponent(run)}/remove`, req);
export const putFirstInQueue = (run: string): Promise<unknown> => send(`items/${encodeURIComponent(run)}/prioritize`, {});
