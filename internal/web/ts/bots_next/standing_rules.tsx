// Account-level owner standing rules editor: shared across every bot in the account.

import { useEffect, useState, type ReactNode } from "react";
import { APIError, fetchJSON, querySQLRows } from "../api/client";
import type { BotOwnerRules, BotOwnerRulesRequest } from "../api/types.gen";
import { Dialog, IconButton, Time, useEngine } from "./ui";

const MAX_BYTES = 16 * 1024;
const PROMPT_CHAR_BUDGET = 4000;
const REVISIONS_QUERY = `SELECT revision, size_bytes, actor, at, content FROM bot_owner_rule_revisions ORDER BY revision DESC LIMIT 20`;

export function StandingRulesDialog({ onClose }: { onClose: () => void }): ReactNode {
  const engine = useEngine();
  const [text, setText] = useState("");
  const [read, setRead] = useState<{ sha: string; revision: number; updatedBy: string; updatedAt: string } | null>(null);
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [problem, setProblem] = useState("");
  const [conflict, setConflict] = useState(false);
  const [historyOpen, setHistoryOpen] = useState(false);
  const [revisions, setRevisions] = useState<unknown[][] | null>(null);
  const [historyError, setHistoryError] = useState("");

  const load = async (): Promise<void> => {
    setProblem("");
    try {
      const r = await fetchJSON<BotOwnerRules>("GET", "/api/bots/owner-rules", undefined, { redirectOnUnauthorized: true });
      setText(r.content ?? "");
      setRead({ sha: r.sha256 ?? "", revision: r.revision ?? 0, updatedBy: r.updatedBy ?? "", updatedAt: r.updatedAt ?? "" });
      setConflict(false);
      setDirty(false);
    } catch (err) {
      setProblem(err instanceof Error ? err.message : String(err));
    }
  };

  useEffect(() => {
    void load();
  }, []);

  const loadHistory = async (): Promise<void> => {
    setHistoryError("");
    try {
      setRevisions(await querySQLRows(REVISIONS_QUERY, { redirectOnUnauthorized: true }));
    } catch (err) {
      setHistoryError(err instanceof Error ? err.message : String(err));
    }
  };

  const leave = (): void => {
    if (dirty && !confirm("Leave without saving your changes?")) return;
    onClose();
  };

  const save = async (): Promise<void> => {
    if (!read || saving) return;
    setSaving(true);
    setProblem("");
    try {
      const expect = read.revision === 0 ? "new" : read.sha;
      const saved = await fetchJSON<BotOwnerRules, BotOwnerRulesRequest>("PUT", "/api/bots/owner-rules", {
        content: text,
        expectSha256: expect,
      }, { redirectOnUnauthorized: true });
      setRead({ sha: saved.sha256, revision: saved.revision, updatedBy: saved.updatedBy, updatedAt: saved.updatedAt });
      setDirty(false);
      setConflict(false);
      engine.say("Saved standing rules.");
      onClose();
    } catch (err) {
      setConflict(err instanceof APIError && err.status === 409);
      setProblem(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  };

  const bytes = new TextEncoder().encode(text).length;
  const chars = [...text].length;
  const overMax = bytes > MAX_BYTES;
  const overPrompt = chars > PROMPT_CHAR_BUDGET;

  return (
    <Dialog label="Standing rules" onClose={leave} className="m-auto w-[min(40rem,96vw)] max-h-[min(42rem,92dvh)] rounded-2xl border border-solid border-line bg-panel text-fg shadow-md">
      <form className="flex max-h-[min(42rem,92dvh)] flex-col gap-3 p-4" data-standing-rules onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}>
        <header className="flex items-start gap-2">
          <div className="min-w-0 flex-1">
            <h2 className="text-base font-semibold">Standing rules</h2>
            <p className="meta">Your bots follow these on every turn, except a bot whose Settings say Use legacy prompt: untick it there first.</p>
          </div>
          <IconButton icon="close" label="Close standing rules" onClick={leave} />
        </header>

        <div className="flex flex-wrap items-center justify-between gap-2 text-[12.5px] text-muted">
          <span>
            {read
              ? read.revision > 0
                ? <>rev {read.revision}{read.updatedBy && ` · by ${read.updatedBy}`}{read.updatedAt && <> · <Time at={read.updatedAt} /></>}</>
                : "Not set yet"
              : problem ? "" : "Loading…"}
          </span>
          <span className={overMax ? "text-red font-medium" : overPrompt ? "text-orange" : undefined}>
            {bytes.toLocaleString()} / {MAX_BYTES.toLocaleString()} bytes
            {overPrompt && !overMax && ` · prompt clips at ${PROMPT_CHAR_BUDGET.toLocaleString()} chars`}
          </span>
        </div>

        <textarea
          aria-label="Owner standing rules"
          className="min-h-56 flex-1 font-mono text-[13px]"
          placeholder="- Never send external emails without owner approval.&#10;- Prefer concise bullet points."
          value={text}
          disabled={!read || saving}
          spellCheck={false}
          onChange={(e) => {
            setText(e.target.value);
            setDirty(true);
          }}
        />

        {problem && (
          <div role="alert" className="flex flex-wrap items-center gap-2 text-red text-[13px]">
            <span>{problem}{conflict && " What you wrote is still here."}</span>
            {conflict && (
              <button type="button" className="btn sm" onClick={() => confirm("Replace what you wrote with the latest version?") && void load()}>
                Load latest
              </button>
            )}
          </div>
        )}

        <div className="flex flex-wrap items-center gap-2">
          <button type="submit" className="btn primary" disabled={!read || saving || overMax}>
            {saving ? "Saving…" : "Save"}
          </button>
          {read && read.revision > 0 && (
            <button type="button" className="btn" aria-expanded={historyOpen} onClick={() => {
              const next = !historyOpen;
              setHistoryOpen(next);
              if (next) void loadHistory();
            }}>
              History
            </button>
          )}
          <button type="button" className="btn" onClick={leave}>Close</button>
        </div>

        {historyOpen && (
          <div className="max-h-40 overflow-y-auto border-0 border-t border-solid border-line pt-2" data-standing-rules-history>
            {historyError && <p className="text-red text-[13px]">{historyError}</p>}
            {!revisions && !historyError && <p className="meta">Loading…</p>}
            {revisions && !revisions.length && <p className="meta">No revisions yet.</p>}
            {revisions && revisions.length > 0 && (
              <ul className="flex flex-col gap-1.5">
                {revisions.map((r) => (
                  <li key={String(r[0])} className="flex flex-wrap items-center gap-2">
                    <button type="button" className="btn sm" title="Load this revision into the editor" onClick={() => {
                      setText(String(r[4] ?? ""));
                      setDirty(true);
                    }}>
                      rev {String(r[0])}
                    </button>
                    <span className="meta">{String(r[2])} · {String(r[1])} bytes · <Time at={String(r[3])} /></span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </form>
    </Dialog>
  );
}
