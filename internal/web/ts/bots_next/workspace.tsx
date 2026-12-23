// A bot's workspace, over its chat: goals, living pages, memory, skills, routines, settings, and
// the editor for any of its files. Its tab is in the address (#memory), so back closes it.

import { useEffect, useRef, useState, type ReactNode } from "react";
import { APIError, fetchJSON, querySQLRows } from "../api/client";
import type { BotFileRequest, BotRosterRow } from "../api/types.gen";
import { fileQuery, highlightSegments, newFileContent, newFilePath, revisionsQuery, searchQuery, SKILLS_DIR } from "../bots/logic";
import { AlertKeys } from "./alert_keys";
import { Engine } from "./engine";
import { Settings } from "./forms";
import { GoalsTab } from "./goals";
import { TABS, type Tab } from "./router";
import { RoutinesTab } from "./routines";
import { cx, Dialog, IconButton, Link, Time, useApp, useEngine } from "./ui";
import { filesQuery, groupFiles, opening, originLabel, pageName, refresh, routinesQuery, useQuery, type FileRow } from "./workspace_data";

const NAMES: Record<Tab, string> = { goals: "Goals", pages: "Pages", memory: "Memory", skills: "Skills", routines: "Routines", settings: "Settings" };
const SKILL_SIZE_WARN_BYTES = 16 * 1024;
const SKILL_MD_RE = new RegExp(`^${SKILLS_DIR}/[^/]+/SKILL\\.md$`);

const showTab = (el: HTMLElement | null): void => el?.scrollIntoView?.({ block: "nearest", inline: "nearest" });

interface OpenFile {
  path: string;
  content: string;
  isNew: boolean;
}

export function Workspace({ bot, threadId, tab }: { bot: BotRosterRow; threadId: string; tab: Tab }): ReactNode {
  const engine = useEngine();
  const ref = Engine.refOf(bot);
  const thread = threadId === bot.defaultThreadId ? "" : threadId;
  const [file, setFile] = useState<OpenFile | null>(() => (opening.path ? { path: opening.path, content: "", isNew: false } : null));
  useEffect(() => {
    opening.path = "";
  }, []);
  const dirty = useRef(false);
  const leaveEditor = (): boolean => {
    if (dirty.current && !confirm("Leave without saving your changes?")) return false;
    dirty.current = false;
    setFile(null);
    return true;
  };
  const close = (): void => {
    if (leaveEditor()) engine.router.back({ bot: ref, thread });
  };
  // the bot may change its files, goals and routines while this is open
  const stamp = useApp((s) => {
    const b = s.roster.find((x) => x.id === bot.id);
    return b ? `${b.label} ${b.lastMessageAt} ${b.openGoals} ${b.goalStatus}` : "";
  });
  const first = useRef(true);
  useEffect(() => {
    if (first.current) first.current = false;
    else void refresh();
  }, [stamp]);
  const openFile = (path: string, content: string | null = null): void => {
    dirty.current = false;
    setFile({ path, content: content ?? "", isNew: content !== null });
  };
  const files = useQuery(filesQuery(bot.id)).rows;
  const routines = useQuery(routinesQuery(bot.id)).rows;
  const { pages, skills } = groupFiles(files ?? []);
  const counts: Partial<Record<Tab, number>> = { goals: bot.openGoals, pages: pages.length, skills: skills.length, routines: routines?.length };
  return (
    <Dialog label={`${bot.name} workspace`} onClose={close} className="ml-auto h-full max-h-full w-[min(44rem,100vw)] border-0 md:border-l border-solid border-line bg-panel text-fg shadow-md">
      <div className="flex h-full flex-col pt-[env(safe-area-inset-top,0px)]" data-workspace>
        <header className="flex shrink-0 items-center gap-2 px-4 pt-2.5">
          <div className="min-w-0 flex-1"><h2 className="truncate text-base font-semibold">{bot.name}</h2><p className="meta truncate">{bot.model}{bot.host && ` · ${bot.host}`}</p></div>
          <IconButton icon="close" label="Close workspace" onClick={close} />
        </header>
        <div role="tablist" aria-label="Workspace" className="flex shrink-0 overflow-x-auto border-0 border-b border-solid border-line px-2">
          {TABS.map((t) => (
            <button key={t} type="button" role="tab" aria-selected={t === tab} ref={t === tab ? showTab : undefined}
              onClick={() => {
                if (!leaveEditor() || t === tab) return; // the current tab closes an open file
                engine.haptics.play("tick");
                engine.router.go({ bot: ref, thread, tab: t }, "replace");
              }}
              className={cx("tap min-w-11 shrink-0 border-0 border-b-2 border-solid px-2.5 py-2 text-[13.5px]", t === tab ? "border-accent font-semibold" : "border-transparent text-muted hover:text-fg")}>
              {NAMES[t]}{counts[t] ? ` · ${counts[t]}` : ""}
            </button>
          ))}
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4 pb-[calc(1rem+env(safe-area-inset-bottom,0px))]" role="tabpanel">
          {file ? <Editor key={file.path} bot={bot} file={file} setDirty={(v) => (dirty.current = v)} onClose={leaveEditor} />
            : tab === "goals" ? <GoalsTab bot={bot} />
              : tab === "routines" ? <RoutinesTab bot={bot} />
                : <Files bot={bot} tab={tab} open={openFile} />}
        </div>
      </div>
    </Dialog>
  );
}

function Files({ bot, tab, open }: { bot: BotRosterRow; tab: Tab; open: (path: string, content?: string | null) => void }): ReactNode {
  const { rows, error } = useQuery(filesQuery(bot.id));
  if (!rows) return <p className={error ? "text-red" : "meta"}>{error || "Loading…"}</p>;
  const files = groupFiles(rows);
  const add = (kind: string, placeholder: string, label: string): ReactNode => !bot.archived && <NewFile kind={kind} placeholder={placeholder} label={label} open={open} />;
  if (tab === "pages") {
    return (
      <div className="flex flex-col gap-3">
        <p className="meta">Living pages the bot keeps up to date (<span className="mono">pages/*.md</span>).</p>
        <FileList files={files.pages} open={open} bot={bot} none="No living pages yet. Ask the bot to keep one, or write one." />
        {add("pages", "new page name", "New page")}
      </div>
    );
  }
  if (tab === "skills") {
    const oversized = files.skills.filter((f) => SKILL_MD_RE.test(f.path) && f.size > SKILL_SIZE_WARN_BYTES);
    return (
      <div className="flex flex-col gap-3">
        <p className="meta">These are this bot's own skills (<span className="mono">SKILL.md</span> and companion text files under <span className="mono">{SKILLS_DIR}/&lt;name&gt;/</span>). Fleet-wide skills live in PDW's shared skill library.</p>
        {oversized.length > 0 && (
          <p role="note" data-skill-size-note className="rounded-lg border border-solid border-line bg-raised px-3 py-2 text-[13px] text-orange">
            {oversized.map((f) => `${f.path} (${Math.ceil(f.size / 1024)} KiB)`).join(", ")} exceeds 16 KiB — consider moving detailed reference material into a companion file under <span className="mono">{SKILLS_DIR}/&lt;name&gt;/</span>.
          </p>
        )}
        <FileList files={files.skills} open={open} bot={bot} none="No skills of its own yet." />
        {add("skills", "skill name", "New skill")}
      </div>
    );
  }
  if (tab === "settings") return <div className="flex flex-col gap-5"><FileList files={files.soul} open={open} bot={bot} none="" /><Settings bot={bot} /><AlertKeys bot={bot} /></div>;
  return (
    <div className="flex flex-col gap-3">
      <Search bot={bot} open={open} />
      <FileList files={files.memory} open={open} bot={bot} none="No memory yet." />
      {add("memory", "note name (memory/name.md)", "New note")}
    </div>
  );
}

function FileList({ files, bot, none, open }: { files: FileRow[]; bot: BotRosterRow; none: string; open: (path: string) => void }): ReactNode {
  if (!files.length) return none && <p className="meta">{none}</p>;
  return (
    <ul className="flex flex-col">
      {files.map((f) => {
        const page = pageName(f.path);
        const name = "tap inline-flex min-w-0 items-center text-left font-mono text-[13px] text-link hover:underline wrap-anywhere";
        return (
          <li key={f.path} className="flex flex-wrap items-center gap-x-2.5 border-0 border-b border-solid border-line py-1.5">
            {page ? <Link to={{ bot: Engine.refOf(bot), page }} className={name}>{f.path}</Link> : <button type="button" className={name} onClick={() => open(f.path)}>{f.path}</button>}
            <span className="meta flex-1">
              {f.size} bytes{SKILL_MD_RE.test(f.path) && f.size > SKILL_SIZE_WARN_BYTES && <span className="ml-1 text-orange font-medium">(&gt;16 KiB)</span>} · rev {f.revision} · {originLabel(f.origin)} · <Time at={f.updatedAt} />
            </span>
            {page && <button type="button" className="btn sm" aria-label={`Edit ${f.path}`} onClick={() => open(f.path)}>Edit</button>}
          </li>
        );
      })}
    </ul>
  );
}

function NewFile({ kind, placeholder, label, open }: { kind: string; placeholder: string; label: string; open: (path: string, content: string) => void }): ReactNode {
  const engine = useEngine();
  const [name, setName] = useState("");
  return (
    <form className="flex gap-2" onSubmit={(e) => {
      e.preventDefault();
      const path = newFilePath(kind, name);
      if (path) open(path, newFileContent(kind, name));
      else engine.say("Give it a name first.", true);
    }}>
      <input className="mono min-w-0 flex-1" aria-label={`${label} name`} placeholder={placeholder} value={name} onChange={(e) => setName(e.target.value)} />
      <button type="submit" className="btn shrink-0">{label}</button>
    </form>
  );
}

function Search({ bot, open }: { bot: BotRosterRow; open: (path: string) => void }): ReactNode {
  const [words, setWords] = useState("");
  const [asked, setAsked] = useState("");
  const { rows, error } = useQuery(asked && searchQuery(bot.id, asked));
  return (
    <div>
      <form role="search" className="flex gap-2" onSubmit={(e) => {
        e.preventDefault();
        setAsked(words.trim());
      }}>
        <input type="search" className="min-w-0 flex-1" aria-label="Search the bot's files" placeholder="Search its files" value={words} onChange={(e) => {
          setWords(e.target.value);
          if (!e.target.value.trim()) setAsked("");
        }} />
        <button type="submit" className="btn shrink-0">Search</button>
      </form>
      {asked && (
        <ul className="mt-2 flex flex-col gap-2" data-hits>
          {error && <li className="text-red">{error}</li>}
          {rows && !rows.length && <li className="meta">Nothing matches.</li>}
          {rows?.map((r) => (
            <li key={String(r[0])}>
              <button type="button" className="tap font-mono text-[13px] text-link hover:underline" onClick={() => open(String(r[0]))}>{String(r[0])}</button>
              <p className="meta wrap-anywhere">{highlightSegments(String(r[1] ?? "")).map((s, i) => (s.hit ? <mark key={i}>{s.text}</mark> : s.text))}</p>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** Editor writes one file, with the SHA-256 it read: when the bot changed it meanwhile (409), what was typed stays. */
function Editor({ bot, file, setDirty, onClose }: { bot: BotRosterRow; file: OpenFile; setDirty: (v: boolean) => void; onClose: () => void }): ReactNode {
  const engine = useEngine();
  const [text, setText] = useState(file.content);
  const [read, setRead] = useState<{ sha: string; note: string } | null>(file.isNew ? { sha: "new", note: "new file" } : null);
  const [problem, setProblem] = useState("");
  const [conflict, setConflict] = useState(false);
  const [history, setHistory] = useState(false);
  const url = `/api/bots/${encodeURIComponent(bot.id)}/files`;
  const load = async (): Promise<void> => {
    setProblem("");
    try {
      const r = (await querySQLRows(fileQuery(bot.id, file.path), { redirectOnUnauthorized: true }))[0];
      if (!r) {
        setProblem(`${file.path} is gone.`);
        return;
      }
      setText(String(r[1] ?? ""));
      setRead({ sha: String(r[2]), note: `revision ${String(r[3])} · by ${originLabel(String(r[4]))}` });
      setConflict(false);
      setDirty(false);
    } catch (err) {
      setProblem(err instanceof Error ? err.message : String(err));
    }
  };
  useEffect(() => {
    if (!file.isNew) void load();
  }, []);
  const save = async (): Promise<void> => {
    if (!read) return;
    setProblem("");
    try {
      await fetchJSON<unknown, BotFileRequest>("PUT", url, { path: file.path, content: text, expectSha256: read.sha }, { redirectOnUnauthorized: true });
      setDirty(false);
      engine.say(`Saved ${file.path}.`);
      await refresh();
      onClose();
    } catch (err) {
      setConflict(err instanceof APIError && err.status === 409);
      setProblem(err instanceof Error ? err.message : String(err));
    }
  };
  const remove = async (): Promise<void> => {
    if (!confirm(`Delete ${file.path}? Its revisions stay.`)) return;
    if (!(await engine.attempt(() => fetchJSON("DELETE", url, { path: file.path }, { redirectOnUnauthorized: true }), `Deleted ${file.path}.`))) return;
    setDirty(false);
    await refresh();
    onClose();
  };
  return (
    <form className="flex min-h-full flex-col gap-3" data-editor={file.path} onSubmit={(e) => {
      e.preventDefault();
      void save();
    }}>
      <div className="flex flex-wrap items-baseline gap-2"><strong className="mono flex-1 wrap-anywhere">{file.path}</strong><span className="meta">{read?.note ?? (problem ? "" : "Loading…")}</span></div>
      <textarea aria-label="File content" className="min-h-64 flex-1 font-mono text-[13px]" value={text} disabled={!read || bot.archived} spellCheck={false}
        onChange={(e) => {
          setText(e.target.value);
          setDirty(true);
        }} />
      {problem && (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-red"><span>{problem}{conflict && " What you wrote is still here."}</span>
          {conflict && <button type="button" className="btn sm" onClick={() => confirm("Replace what you wrote with the latest version?") && void load()}>Load latest</button>}</div>
      )}
      <div className="flex flex-wrap gap-2">
        {!bot.archived && <button type="submit" className="btn primary" disabled={!read}>Save</button>}
        {!file.isNew && <button type="button" className="btn" aria-expanded={history} onClick={() => { engine.haptics.play("tick"); setHistory(!history); }}>History</button>}
        {!file.isNew && !bot.archived && <button type="button" className="btn ghost" onClick={() => void remove()}>Delete</button>}
        <button type="button" className="btn" onClick={onClose}>Close</button>
      </div>
      {history && <History bot={bot} path={file.path} use={(content) => {
        setText(content);
        setDirty(true);
      }} />}
    </form>
  );
}

function History({ bot, path, use }: { bot: BotRosterRow; path: string; use: (content: string) => void }): ReactNode {
  const { rows, error } = useQuery(revisionsQuery(bot.id, path));
  if (!rows) return <p className="meta">{error || "Loading…"}</p>;
  if (!rows.length) return <p className="meta">No revisions.</p>;
  return (
    <ul className="flex flex-col gap-1.5" data-revisions>
      {rows.map((r) => (
        <li key={String(r[0])} className="flex flex-wrap items-center gap-2">
          <button type="button" className="btn sm" title="Put this revision in the editor" onClick={() => use(String(r[6] ?? ""))}>rev {String(r[0])}</button>
          <span className="meta">{String(r[1])} by {originLabel(String(r[2]))} ({String(r[3])}) · {String(r[5])} bytes · <Time at={String(r[4])} /></span>
        </li>
      ))}
    </ul>
  );
}
