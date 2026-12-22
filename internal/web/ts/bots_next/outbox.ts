// The outbox: a message shows the moment it is sent, and is posted behind it. Each has an id of
// its own (clientMessageId), which the server keeps, so trying again never posts it twice; one
// that fails stays with its text until it is sent again or discarded, also over a reload. Messages
// of one thread are posted one at a time, in the order they were sent. No DOM.

import { fetchJSON } from "../api/client";
import type { BotMessage, BotMessageRequest } from "../api/types.gen";
import type { OutMessage } from "./chatstate";
import type { KeyValue } from "./memory";

/** SendFile is a picked file, and its [attachment:<id>] reference once uploaded. */
export interface SendFile {
  name: string;
  isImage: boolean;
  reference: string;
  upload: () => Promise<string>;
}

export interface OutboxDeps {
  storage: KeyValue;
  changed: (list: readonly OutMessage[]) => void;
  /** posted: the server has it; the stream should bring it back soon. */
  posted?: (m: OutMessage) => void;
  post?: (botId: string, body: BotMessageRequest) => Promise<Pick<BotMessage, "id">>;
  newId?: () => string;
  now?: () => Date;
}

const KEY = "outbox";
const POST_TIMEOUT_MS = 30_000;

async function postMessage(botId: string, body: BotMessageRequest): Promise<BotMessage> {
  return fetchJSON<BotMessage, BotMessageRequest>("POST", `/api/bots/${encodeURIComponent(botId)}/messages`, body, {
    redirectOnUnauthorized: true,
    signal: AbortSignal.timeout(POST_TIMEOUT_MS),
  });
}

/** withFiles is a message's words with its files' references under them, as the server reads them. */
export function withFiles(text: string, files: Pick<SendFile, "isImage" | "reference">[]): string {
  if (!files.length) return text;
  const heading = files.every((f) => f.isImage) ? "Attached images:" : "Attached files:";
  return `${text ? `${text}\n\n` : ""}${heading}\n${files.map((f) => f.reference).join("\n")}`;
}

function problem(err: unknown): string {
  if (err instanceof Error) {
    if (err.name === "TimeoutError" || err.name === "AbortError") return "No answer from the server.";
    if (err instanceof TypeError) return "No connection.";
    return err.message;
  }
  return String(err);
}

export class Outbox {
  private list: OutMessage[];
  private readonly files = new Map<string, SendFile[]>();
  private readonly queues = new Map<string, Promise<void>>();

  constructor(private readonly deps: OutboxDeps) {
    // what a reload interrupted may or may not have landed: trying again is safe either way
    this.list = (deps.storage.read<OutMessage[]>(KEY) ?? []).map((m) => ({
      ...m,
      status: "failed" as const,
      error: m.status === "failed" ? m.error : "The page closed before it was sent.",
      lostFiles: m.lostFiles || (m.body === "" && m.files.length > 0),
    }));
  }

  all(): readonly OutMessage[] {
    return this.list;
  }

  /** send shows and posts text with files; it resolves once the server has it, and rejects if that fails. */
  send(botId: string, threadId: string, text: string, files: SendFile[] = []): Promise<void> {
    const m: OutMessage = {
      clientId: (this.deps.newId ?? (() => crypto.randomUUID()))(),
      botId,
      threadId,
      text,
      body: files.length ? "" : text,
      files: files.map((f) => f.name),
      status: files.length ? "uploading" : "sending",
      error: "",
      createdAt: (this.deps.now ?? (() => new Date()))().toISOString(),
      serverId: 0,
    };
    this.files.set(m.clientId, files);
    this.set([...this.list, m]);
    return this.enqueue(m.clientId);
  }

  /** retry sends a failed message again, under the same id. */
  retry(clientId: string): void {
    const m = this.get(clientId);
    if (!m || m.status !== "failed" || m.lostFiles) return;
    this.patch(clientId, { status: m.body ? "sending" : "uploading", error: "" });
    this.enqueue(clientId).catch(() => {}); // it says so itself
  }

  /** discard drops a message that was not sent, and answers its words (to edit them). */
  discard(clientId: string): string {
    const m = this.get(clientId);
    this.remove(clientId);
    return m?.text ?? "";
  }

  /** arrived: the stream brought the message back, so the outbox is done with it. */
  arrived(clientId: string): void {
    if (this.get(clientId)) this.remove(clientId);
  }

  /** keepBots drops what is left of bots the signed-in account does not have. */
  keepBots(ids: Set<string>): void {
    const kept = this.list.filter((m) => ids.has(m.botId));
    if (kept.length !== this.list.length) this.set(kept);
  }

  private get(clientId: string): OutMessage | undefined {
    return this.list.find((m) => m.clientId === clientId);
  }

  private set(list: OutMessage[]): void {
    this.list = list;
    this.deps.storage.write(KEY, list.filter((m) => m.status !== "sent"));
    this.deps.changed(list);
  }

  private patch(clientId: string, change: Partial<OutMessage>): void {
    this.set(this.list.map((m) => (m.clientId === clientId ? { ...m, ...change } : m)));
  }

  private remove(clientId: string): void {
    this.files.delete(clientId);
    this.set(this.list.filter((m) => m.clientId !== clientId));
  }

  private enqueue(clientId: string): Promise<void> {
    const thread = this.get(clientId)?.threadId ?? "";
    const run = (this.queues.get(thread) ?? Promise.resolve()).then(() => this.deliver(clientId));
    this.queues.set(thread, run.catch(() => {}));
    return run;
  }

  private async deliver(clientId: string): Promise<void> {
    const m = this.get(clientId);
    if (!m) return; // discarded, or already back
    try {
      let body = m.body;
      if (!body) {
        const files = this.files.get(clientId) ?? [];
        for (const f of files) f.reference ||= await f.upload();
        body = withFiles(m.text, files);
        this.patch(clientId, { body, status: "sending" });
      }
      const got = await (this.deps.post ?? postMessage)(m.botId, { text: body, threadId: m.threadId, clientMessageId: clientId });
      if (!this.get(clientId)) return;
      this.patch(clientId, { status: "sent", serverId: got.id });
      const sent = this.get(clientId);
      if (sent) this.deps.posted?.(sent);
    } catch (err) {
      this.patch(clientId, { status: "failed", error: problem(err) });
      throw err;
    }
  }
}
