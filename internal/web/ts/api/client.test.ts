import { describe, expect, test } from "bun:test";
import { installDom } from "../testutil/dom";
import {
  APIError,
  fetchJSON,
  markWhatsNewSeen,
  querySQL,
  querySQLRows,
  querySQLRowsOrNull,
  reportPageLoad,
  resolveLoginIncident,
  savePushSubscription,
  uploadAttachment,
} from "./client";
import {
  approveWorkflowProposalsBatch,
  archiveGrimmSession,
  createGrimmSession,
  decideGrimmRunLink,
  decideWorkflowProposal,
  postGrimmMessage,
  replyToWorkflowRun,
  requestGrimmReadFile,
  sendGrimmPresence,
  submitWorkflowRunSecrets,
  updateGrimmSession,
} from "./grimm";

describe("typed API fetch client", () => {
  test("fetchJSON sends JSON, parses response, and handles 204", async () => {
    const dom = installDom({ url: "https://example.test/grimm/s1" });
    try {
      const calls: Array<{ url: string; init?: RequestInit }> = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string, init?: RequestInit) => {
        calls.push({ url, init });
        if (url === "/api/attachments") {
          return {
            ok: true,
            status: 201,
            statusText: "Created",
            text: async () => JSON.stringify({ id: "att-1", reference: "[attachment:att-1]" }),
          };
        }
        return { ok: true, status: 204, statusText: "No Content", text: async () => "" };
      };

      const uploaded = await uploadAttachment({ name: "shot.png", data: "AAAA" });
      expect(uploaded).toEqual({ id: "att-1", reference: "[attachment:att-1]" });
      expect(calls[0]?.url).toBe("/api/attachments");
      expect(calls[0]?.init?.method).toBe("POST");
      expect(JSON.parse(String(calls[0]?.init?.body))).toEqual({ name: "shot.png", data: "AAAA" });

      await markWhatsNewSeen(["entry-1"]);
      expect(calls[1]?.url).toBe("/api/whats-new/seen");
      expect(JSON.parse(String(calls[1]?.init?.body))).toEqual({ ids: ["entry-1"] });
    } finally {
      await dom.cleanup();
    }
  });

  test("fetchJSON surfaces structured JSON error and plain text error as APIError", async () => {
    const dom = installDom({ url: "https://example.test/grimm/s1" });
    try {
      (globalThis as Record<string, unknown>).fetch = async (url: string) => {
        if (url === "/json-err") {
          return {
            ok: false,
            status: 409,
            statusText: "Conflict",
            text: async () => JSON.stringify({ error: "already decided" }),
          };
        }
        return {
          ok: false,
          status: 400,
          statusText: "Bad Request",
          text: async () => "invalid file upload",
        };
      };

      await expect(fetchJSON("POST", "/json-err", {})).rejects.toThrow("already decided");
      try {
        await fetchJSON("POST", "/text-err", {});
        throw new Error("expected throw");
      } catch (e) {
        expect(e instanceof APIError).toBe(true);
        const err = e as APIError;
        expect(err.status).toBe(400);
        expect(err.message).toBe("invalid file upload");
      }
    } finally {
      await dom.cleanup();
    }
  });

  test("fetchJSON redirects to /login on 401 when redirectOnUnauthorized is true", async () => {
    const dom = installDom({ url: "https://example.test/grimm/abc" });
    try {
      (globalThis as Record<string, unknown>).fetch = async () => ({
        ok: false,
        status: 401,
        statusText: "Unauthorized",
        text: async () => "",
      });

      await expect(fetchJSON("POST", "/api/grimm/sessions", {}, { redirectOnUnauthorized: true })).rejects.toThrow("signed out");
      expect(location.href).toContain("/login?next=%2Fgrimm%2Fabc");
    } finally {
      await dom.cleanup();
    }
  });

  test("querySQL, querySQLRows, and querySQLRowsOrNull handle json-only mocks and errors", async () => {
    const dom = installDom();
    try {
      (globalThis as Record<string, unknown>).fetch = async (_url: string, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body)) as { query: string; limit?: number };
        if (body.query === "FAIL") {
          return { ok: false, status: 400, statusText: "Bad Request", json: async () => ({ error: "syntax error" }) };
        }
        return {
          ok: true,
          status: 200,
          json: async () => ({
            columns: [{ name: "n", type: "int4" }],
            rows: [[body.limit ?? 1]],
            rowCount: 1,
            truncated: false,
          }),
        };
      };

      const res = await querySQL("SELECT 1", { limit: 50 });
      expect(res.rows).toEqual([[50]]);
      expect(await querySQLRows("SELECT 1")).toEqual([[1]]);
      expect(await querySQLRowsOrNull("FAIL")).toBeNull();
      await expect(querySQLRows("FAIL")).rejects.toThrow("syntax error");
    } finally {
      await dom.cleanup();
    }
  });

  test("core and Grimm typed endpoint helpers build expected paths and payloads", async () => {
    const dom = installDom();
    try {
      const seen: Array<{ method: string; url: string; body?: unknown; keepalive?: boolean }> = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string, init?: RequestInit) => {
        seen.push({
          method: String(init?.method ?? "GET"),
          url,
          body: init?.body ? JSON.parse(String(init.body)) : undefined,
          keepalive: init?.keepalive,
        });
        if (url === "/api/push-subscriptions") {
          return { ok: true, status: 201, text: async () => JSON.stringify({ id: "sub-1" }) };
        }
        if (url === "/api/grimm/sessions") {
          return { ok: true, status: 201, text: async () => JSON.stringify({ id: "s1", url: "/grimm/s1" }) };
        }
        if (url.endsWith("/archive")) {
          return { ok: true, status: 200, text: async () => JSON.stringify({ status: "archived", nextUrl: "/" }) };
        }
        if (url.endsWith("/messages")) {
          return { ok: true, status: 202, text: async () => JSON.stringify({ messageId: 42 }) };
        }
        if (url.endsWith("/read-file")) {
          return { ok: true, status: 202, text: async () => JSON.stringify({ commandId: "c1", path: "/a/b.go", name: "b.go" }) };
        }
        if (url.endsWith("/approve")) {
          return { ok: true, status: 200, text: async () => JSON.stringify({ decision: "approve" }) };
        }
        return { ok: true, status: 204, text: async () => "" };
      };

      await reportPageLoad({ path: "/", navigationType: "navigate", ttfbMs: 1, domContentLoadedMs: 2, loadMs: 3, durationMs: 4 });
      await resolveLoginIncident(7, "fixed");
      const sub = await savePushSubscription({ endpoint: "https://push.test", keys: { p256dh: "k", auth: "a" } });
      expect(sub.id).toBe("sub-1");

      const created = await createGrimmSession({
        host: "h1", repo: "desk", title: "", base: "", maxWorkers: 2,
        managerProvider: "", managerModel: "", managerThinking: "", sandbox: false, sandboxImage: "",
      });
      expect(created.url).toBe("/grimm/s1");

      await updateGrimmSession("s1", { maxWorkers: 4 });
      const arch = await archiveGrimmSession("s1", { deleteWorktree: true });
      expect(arch.nextUrl).toBe("/");

      const msg = await postGrimmMessage("s1", { text: "hello" });
      expect(msg.messageId).toBe(42);

      const rf = await requestGrimmReadFile("s1", "/a/b.go");
      expect(rf.commandId).toBe("c1");

      await sendGrimmPresence("s1", { subscriptionId: "sub-1", visible: true, focused: true }, true);
      await decideGrimmRunLink("s1", 9, "approve");
      const dec = await decideWorkflowProposal("p1", "approve", {});
      expect(dec.decision).toBe("approve");

      await replyToWorkflowRun("r1", { text: "go", approve: true });
      await submitWorkflowRunSecrets("r1", { secrets: [{ id: "sec1", value: "v" }], text: "ok", approve: true });

      expect(seen.map((s) => `${s.method} ${s.url}`)).toEqual([
        "POST /api/page-loads",
        "POST /api/login-incidents/7/resolve",
        "POST /api/push-subscriptions",
        "POST /api/grimm/sessions",
        "PUT /api/grimm/sessions/s1",
        "POST /api/grimm/sessions/s1/archive",
        "POST /api/grimm/sessions/s1/messages",
        "POST /api/grimm/sessions/s1/read-file",
        "POST /api/grimm/sessions/s1/presence",
        "POST /api/grimm/sessions/s1/run-links/9/approve",
        "POST /api/workflow-proposals/p1/approve",
        "POST /api/workflow-runs/r1/reply",
        "POST /api/workflow-runs/r1/secrets",
      ]);
      expect(seen[0]?.keepalive).toBe(true);
      expect(seen[8]?.keepalive).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("approveWorkflowProposalsBatch posts the ids and returns each proposal's result", async () => {
    const dom = installDom();
    try {
      const seen: Array<{ method: string; url: string; body?: unknown }> = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string, init?: RequestInit) => {
        seen.push({ method: String(init?.method ?? "GET"), url, body: init?.body ? JSON.parse(String(init.body)) : undefined });
        return {
          ok: true,
          status: 200,
          text: async () => JSON.stringify({ results: [{ id: "p1", status: "approved" }, { id: "p2", status: "conflict", message: "proposal is applied" }] }),
        };
      };
      const res = await approveWorkflowProposalsBatch(["p1", "p2"]);
      expect(seen).toEqual([{ method: "POST", url: "/api/workflow-proposals/approve-batch", body: { ids: ["p1", "p2"] } }]);
      expect(res.results.map((r) => r.status)).toEqual(["approved", "conflict"]);
    } finally {
      await dom.cleanup();
    }
  });
});
