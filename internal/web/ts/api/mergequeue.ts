// Typed JSON API calls for the merge queue (/queue).

import { fetchJSON } from "./client";
import type { QueueSettingsChange, RemoveFromQueueRequest, StopQueueRequest } from "./types.gen";

const send = <T>(path: string, body: T): Promise<unknown> => fetchJSON<unknown, T>("POST", "/api/queue/" + path, body, { redirectOnUnauthorized: true });

export const stopQueue = (req: StopQueueRequest): Promise<unknown> => send("stop", req);
export const startQueue = (req: StopQueueRequest): Promise<unknown> => send("start", req);
export const saveQueueSettings = (req: QueueSettingsChange): Promise<unknown> => send("settings", req);
export const takeOutOfQueue = (run: string, req: RemoveFromQueueRequest): Promise<unknown> => send(`items/${encodeURIComponent(run)}/remove`, req);
export const putFirstInQueue = (run: string): Promise<unknown> => send(`items/${encodeURIComponent(run)}/prioritize`, {});
