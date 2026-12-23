// Device alert keys in a bot's Settings tab: create a scoped ibak_ key for one trusted device
// (shown once), list active/expired/revoked keys via SQL (bot_alert_key_status), and revoke live keys.

import { useEffect, useState, type FormEvent, type ReactNode } from "react";
import { fetchJSON } from "../api/client";
import type { BotAlertKey, BotRosterRow, CreateBotAlertKeyRequest, RevokeBotAlertKeyResponse } from "../api/types.gen";
import { cx, Time, useEngine } from "./ui";
import { alertKeyRow, alertKeysQuery, refresh, useQuery, type AlertKeyRow } from "./workspace_data";

function keyStatus(k: AlertKeyRow): { label: string; tone: string } {
  if (k.revokedAt) return { label: "Revoked", tone: "text-muted" };
  if (!k.active) return { label: "Expired", tone: "text-orange" };
  return { label: "Active", tone: "text-green" };
}

export function AlertKeys({ bot }: { bot: BotRosterRow }): ReactNode {
  const engine = useEngine();
  const { rows, error } = useQuery(alertKeysQuery(bot.id));
  const [deviceName, setDeviceName] = useState("");
  const [ttlDays, setTtlDays] = useState("90");
  const [busy, setBusy] = useState(false);
  const [revokingId, setRevokingId] = useState("");
  const [created, setCreated] = useState<BotAlertKey | null>(null);
  const [copied, setCopied] = useState(false);
  const [problem, setProblem] = useState("");
  const [note, setNote] = useState("");

  useEffect(() => {
    const clear = (): void => setCreated(null);
    window.addEventListener("pagehide", clear);
    return () => {
      window.removeEventListener("pagehide", clear);
    };
  }, []);

  const keys = (rows ?? []).map(alertKeyRow);

  const create = async (e: FormEvent<HTMLFormElement>): Promise<void> => {
    e.preventDefault();
    const form = e.currentTarget;
    const fd = new FormData(form);
    const name = (deviceName || String(fd.get("deviceName") ?? "")).trim();
    const daysRaw = (String(fd.get("ttlDays") ?? "") || ttlDays).trim();
    const days = Number(daysRaw || "90");
    if (!name) {
      setProblem("Enter a device name.");
      return;
    }
    setBusy(true);
    setProblem("");
    setNote("");
    setCopied(false);
    try {
      const res = await fetchJSON<BotAlertKey, CreateBotAlertKeyRequest>(
        "POST",
        `/api/bots/${encodeURIComponent(bot.id)}/alert-keys`,
        { deviceName: name, ttlDays: days },
        { redirectOnUnauthorized: true },
      );
      engine.haptics.play("confirm");
      setCreated(res);
      setDeviceName("");
      setTtlDays("90");
      form.reset();
      setNote(`Alert key created for ${res.deviceName}.`);
      await refresh();
    } catch (err) {
      engine.haptics.play("reject");
      setProblem(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const copyKey = async (): Promise<void> => {
    if (!created?.key) return;
    try {
      await navigator.clipboard.writeText(created.key);
      engine.haptics.play("tick");
      setCopied(true);
    } catch {
      setCopied(false);
    }
  };

  const revoke = async (k: AlertKeyRow): Promise<void> => {
    if (!confirm(`Revoke the alert key for ${k.deviceName}? Alerts using it stop working at once.`)) return;
    setRevokingId(k.id);
    setProblem("");
    setNote("");
    try {
      await fetchJSON<RevokeBotAlertKeyResponse, Record<string, never>>(
        "POST",
        `/api/bots/${encodeURIComponent(bot.id)}/alert-keys/${encodeURIComponent(k.id)}/revoke`,
        {},
        { redirectOnUnauthorized: true },
      );
      engine.haptics.play("confirm");
      if (created?.id === k.id) setCreated(null);
      setNote(`Revoked alert key for ${k.deviceName}.`);
      await refresh();
    } catch (err) {
      engine.haptics.play("reject");
      setProblem(err instanceof Error ? err.message : String(err));
    } finally {
      setRevokingId("");
    }
  };

  return (
    <section id="device-alert-keys" data-alert-keys className="flex flex-col gap-3 border-0 border-t border-solid border-line pt-5">
      <div>
        <h3 className="text-[15px] font-semibold">Device alert keys</h3>
        <p className="meta mt-0.5">
          Let one trusted device send plain-text alerts to your phone under this bot, even when every host is offline. It cannot read anything, start turns, or open any other endpoint.
        </p>
      </div>

      {!bot.archived && (
        <form onSubmit={(e) => void create(e)} className="flex flex-col gap-3 rounded-lg border border-solid border-line bg-subtle p-3" aria-label="Create device alert key">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <label className="flex flex-col gap-1">
              <span className="text-[13px] font-medium">Device name</span>
              <input
                id="alert-key-device"
                name="deviceName"
                maxLength={64}
                placeholder="e.g. garage-ups"
                autoComplete="off"
                required
                value={deviceName}
                onChange={(e) => setDeviceName(e.target.value)}
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[13px] font-medium">Expires in <span className="meta font-normal">(days, 1–365)</span></span>
              <input
                id="alert-key-days"
                name="ttlDays"
                type="number"
                min={1}
                max={365}
                required
                value={ttlDays}
                onChange={(e) => setTtlDays(e.target.value)}
              />
            </label>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <button type="submit" className="btn primary" data-alert-key-submit disabled={busy}>
              {busy ? "Creating…" : "Create alert key"}
            </button>
          </div>
        </form>
      )}

      {created?.key && (
        <div data-alert-key-secret className="flex flex-col gap-2 rounded-lg border border-solid border-line bg-raised p-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <strong className="text-[13.5px]">Shown once — copy this key now</strong>
            <span className="meta">{created.deviceName} · expires <Time at={created.expiresAt} /></span>
          </div>
          <div className="flex flex-wrap gap-2">
            <input
              type="text"
              readOnly
              aria-label="New device alert key"
              className="mono min-w-0 flex-1 text-[12.5px]"
              value={created.key}
              spellCheck={false}
              autoComplete="off"
              onFocus={(e) => e.currentTarget.select()}
            />
            <button type="button" className="btn sm" onClick={() => void copyKey()}>
              {copied ? "Copied" : "Copy"}
            </button>
          </div>
          <p className="meta">
            Send <span className="mono">POST /api/bot-alerts</span> with <span className="mono">Authorization: Bearer &lt;key&gt;</span>.
          </p>
          <div>
            <button type="button" className="btn sm" data-alert-key-dismiss onClick={() => setCreated(null)}>
              Done — hide key
            </button>
          </div>
        </div>
      )}

      {problem && <p role="alert" className="text-[13px] text-red">{problem}</p>}
      {note && <p role="status" className="meta">{note}</p>}
      {error && <p role="alert" className="text-[13px] text-red">{error}</p>}

      {!rows && !error ? (
        <p className="meta">Loading…</p>
      ) : keys.length === 0 ? (
        <p className="meta" data-alert-keys-empty>No device alert keys yet.</p>
      ) : (
        <ul className="flex flex-col" data-alert-keys-list>
          {keys.map((k) => {
            const st = keyStatus(k);
            return (
              <li key={k.id} data-alert-key-id={k.id} className="flex flex-wrap items-start justify-between gap-2 border-0 border-b border-solid border-line py-2.5">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                    <strong className="text-[14px] wrap-anywhere">{k.deviceName}</strong>
                    <span className={cx("text-[12px] font-medium", st.tone)}>{st.label}</span>
                    <code className="meta text-[12px]">{k.prefix}…</code>
                  </div>
                  <p className="meta mt-0.5 text-[12.5px]">
                    Expires <Time at={k.expiresAt} />
                    {" · "}Last used {k.lastUsedAt ? <Time at={k.lastUsedAt} /> : "never"}
                    {k.revokedAt && <>{" · "}Revoked <Time at={k.revokedAt} /></>}
                  </p>
                </div>
                {k.active && (
                  <button
                    type="button"
                    className="btn ghost sm shrink-0"
                    data-alert-key-revoke={k.id}
                    disabled={revokingId === k.id}
                    onClick={() => void revoke(k)}
                  >
                    {revokingId === k.id ? "Revoking…" : "Revoke"}
                  </button>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}
