// Typed JSON fetch client for Intelligence's Go HTTP APIs.
// Wire types are generated from Go structs in internal/web/ts/api/types.gen.ts.

import { clearOfflineData } from "../lib/offline_clear";
import type {
  BotChatOpeningReport,
  MarkWhatsNewSeenRequest,
  PageErrorReport,
  PageLoadReport,
  ResolveLoginIncidentRequest,
  SavePushSubscriptionRequest,
  SavePushSubscriptionResponse,
  SQLRequest,
  SQLResponse,
  UploadAttachmentRequest,
  UploadAttachmentResponse,
} from "./types.gen";

export class NetworkError extends Error {
  constructor(message = "No connection.", options?: ErrorOptions) {
    super(message, options);
    this.name = "NetworkError";
  }
}

export class APIError extends Error {
  readonly status: number;
  readonly statusText: string;
  readonly body: unknown;
  readonly isAppJSON: boolean;

  constructor(message: string, status: number, statusText: string, body: unknown, isAppJSON = true) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.statusText = statusText;
    this.body = body;
    this.isAppJSON = isAppJSON;
  }
}

export interface FetchJSONOptions {
  redirectOnUnauthorized?: boolean;
  keepalive?: boolean;
  credentials?: RequestCredentials;
  signal?: AbortSignal;
}

export async function fetchJSON<TRes = void, TReq = unknown>(
  method: string,
  path: string,
  body?: TReq,
  opts: FetchJSONOptions = {},
): Promise<TRes> {
  const headers: Record<string, string> = {};
  const init: RequestInit = { method, headers };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  if (opts.keepalive !== undefined) init.keepalive = opts.keepalive;
  if (opts.credentials !== undefined) init.credentials = opts.credentials;
  if (opts.signal !== undefined) init.signal = opts.signal;

  let r: Response;
  try {
    r = await fetch(path, init);
  } catch (err) {
    if (err instanceof Error && (err.name === "TimeoutError" || err.name === "AbortError")) throw err;
    throw new NetworkError("No connection.", { cause: err });
  }
  if (r.status === 401) {
    void clearOfflineData();
    if (opts.redirectOnUnauthorized) {
      if (location.pathname !== "/login") {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
      }
      throw new APIError("signed out", 401, r.statusText ?? "", null, true);
    }
  }

  let rawText = "";
  let parsed: unknown = undefined;
  let parsedJSON = false;
  if (r.status !== 204) {
    if (typeof r.text === "function") {
      rawText = await r.text();
      if (rawText) {
        try {
          parsed = JSON.parse(rawText);
          parsedJSON = Boolean(parsed && typeof parsed === "object");
        } catch {
          parsed = { error: rawText };
        }
      }
    } else if (typeof r.json === "function") {
      try {
        parsed = await r.json();
        parsedJSON = Boolean(parsed && typeof parsed === "object");
      } catch {
        parsed = undefined;
      }
    }
  }

  if (!r.ok) {
    const ct = typeof r.headers?.get === "function" ? (r.headers.get("Content-Type") ?? "") : "";
    const isAppJSON = parsedJSON && (ct === "" || ct.includes("application/json"));
    const obj = parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
    const msg =
      (obj && typeof obj.error === "string" && obj.error)
      || (obj && typeof obj.message === "string" && obj.message)
      || rawText
      || `${r.status} ${r.statusText ?? ""}`.trim();
    throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText, isAppJSON);
  }

  return (parsed === undefined ? {} : parsed) as TRes;
}

export async function querySQL(
  query: string,
  opts: { limit?: number; signal?: AbortSignal; redirectOnUnauthorized?: boolean } = {},
): Promise<SQLResponse> {
  const req: SQLRequest = opts.limit !== undefined ? { query, limit: opts.limit } : { query };
  return fetchJSON<SQLResponse, SQLRequest>("POST", "/api/sql", req, {
    signal: opts.signal,
    redirectOnUnauthorized: opts.redirectOnUnauthorized,
  });
}

export async function querySQLRows(
  query: string,
  opts: { limit?: number; signal?: AbortSignal; redirectOnUnauthorized?: boolean } = {},
): Promise<unknown[][]> {
  const res = await querySQL(query, opts);
  return res.rows || [];
}

// Background-polling variant: returns null on non-2xx (e.g. signed out or database away).
export async function querySQLRowsOrNull(
  query: string,
  opts: { limit?: number; signal?: AbortSignal } = {},
): Promise<unknown[][] | null> {
  try {
    return await querySQLRows(query, opts);
  } catch (err) {
    if (err instanceof APIError) return null;
    throw err;
  }
}

export function uploadAttachment(
  req: UploadAttachmentRequest,
  opts?: FetchJSONOptions,
): Promise<UploadAttachmentResponse> {
  return fetchJSON<UploadAttachmentResponse, UploadAttachmentRequest>("POST", "/api/attachments", req, opts);
}

export async function markWhatsNewSeen(ids: string[]): Promise<void> {
  await fetchJSON<void, MarkWhatsNewSeenRequest>("POST", "/api/whats-new/seen", { ids });
}

export async function reportPageLoad(report: PageLoadReport): Promise<void> {
  await fetchJSON<void, PageLoadReport>("POST", "/api/page-loads", report, {
    keepalive: true,
    credentials: "same-origin",
  });
}

export async function reportBotChatOpening(report: BotChatOpeningReport): Promise<void> {
  await fetchJSON<void, BotChatOpeningReport>("POST", "/api/bot-chat-openings", report, {
    keepalive: true,
    credentials: "same-origin",
  });
}

export async function reportPageError(report: PageErrorReport): Promise<void> {
  await fetchJSON<void, PageErrorReport>("POST", "/api/page-errors", report, {
    keepalive: true,
    credentials: "same-origin",
  });
}

export async function resolveLoginIncident(incidentId: string | number, note: string): Promise<void> {
  await fetchJSON<void, ResolveLoginIncidentRequest>(
    "POST",
    `/api/login-incidents/${encodeURIComponent(String(incidentId))}/resolve`,
    { note },
  );
}

export function savePushSubscription(req: SavePushSubscriptionRequest): Promise<SavePushSubscriptionResponse> {
  return fetchJSON<SavePushSubscriptionResponse, SavePushSubscriptionRequest>("POST", "/api/push-subscriptions", req);
}
