// The SSH targets page's logic, apart from its DOM (ssh_targets.ts): what the page refuses to send
// (a private key, token or password, mirroring the server's own refusal in
// internal/secretbroker/ssh.go), the target it sends, what removing a target would end, and each
// refusal's wording, which never repeats what was typed.

// A private key's armour or PuTTY's file header, wherever it appears.
const PRIVATE_KEY_RE = /PRIVATE KEY|Proc-Type:\s*4,ENCRYPTED|PuTTY-User-Key-File|BEGIN SSH2 ENCRYPTED/i;
// Common token shapes and a labelled password, outside a key's base64 (which may hold any of
// these by chance).
const TOKEN_RE =
  /\b(gh[pousr]_|github_pat_|glpat-|xox[abprs]-|sk-|sk_live_|rk_live_|pdw_|ibk_|ibak_|imcp_|iwfk_|irt_|igt_)[A-Za-z0-9_-]{8,}|\bAKIA[0-9A-Z]{16}\b|\b(password|passphrase|passwd|secret|token|api[_-]?key)\s*[:=]/i;

// looksSecret is whether a metadata field's value looks like a private key or credential.
export function looksSecret(value: string): boolean {
  return PRIVATE_KEY_RE.test(value) || TOKEN_RE.test(value);
}

// The host key types a target may pin, and what each one's wire data holds after its type.
const KEY_TYPES = new Set(["ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521", "ssh-rsa"]);
const ECDSA_POINT: Record<string, number> = { nistp256: 65, nistp384: 97, nistp521: 133 };
const B64_RE = /^[A-Za-z0-9+/]+={0,2}$/;

export interface KeyLine {
  type: string;
  // the base64 wire data
  data: string;
  comment: string;
}

function decodeBase64(b64: string): Uint8Array | null {
  if (b64.length % 4 !== 0 || !B64_RE.test(b64)) return null;
  try {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  } catch {
    return null;
  }
}

// wireStrings splits SSH wire data into its length-prefixed strings, or null when it does not
// split exactly.
function wireStrings(b: Uint8Array): Uint8Array[] | null {
  const out: Uint8Array[] = [];
  let off = 0;
  while (off < b.length) {
    if (off + 4 > b.length) return null;
    const n = ((b[off]! << 24) >>> 0) + (b[off + 1]! << 16) + (b[off + 2]! << 8) + b[off + 3]!;
    off += 4;
    if (n > b.length - off) return null;
    out.push(b.subarray(off, off + n));
    off += n;
  }
  return out;
}

function ascii(b: Uint8Array | undefined): string {
  return b ? String.fromCharCode(...b) : "";
}

// parseKeyLine is line as a supported OpenSSH public host key line (a type, wire data that is
// that type's public key, then an optional comment), or null for anything else.
export function parseKeyLine(line: string): KeyLine | null {
  const fields = line.trim().split(/\s+/);
  const [type, data] = fields;
  if (!type || !data || !KEY_TYPES.has(type)) return null;
  const raw = decodeBase64(data);
  const parts = raw && wireStrings(raw);
  if (!parts || ascii(parts[0]) !== type) return null;
  let ok = false;
  if (type === "ssh-ed25519") {
    ok = parts.length === 2 && parts[1]!.length === 32;
  } else if (type.startsWith("ecdsa-sha2-")) {
    const curve = type.slice("ecdsa-sha2-".length);
    ok = parts.length === 3 && ascii(parts[1]) === curve && parts[2]!.length === ECDSA_POINT[curve] && parts[2]![0] === 4;
  } else {
    ok = parts.length === 3 && parts[1]!.length >= 1 && parts[2]!.length >= 128; // e, then n of at least 1024 bits
  }
  return ok ? { type, data, comment: fields.slice(2).join(" ") } : null;
}

// looksSecretKeyLines is whether the host keys box holds (part of) a private key or anything
// credential-shaped. Only a valid public key line's type and wire data are exempt from the
// token check (its base64 may hold any of those shapes by chance); its comment is not, and
// neither is any other line, in whole.
export function looksSecretKeyLines(text: string): boolean {
  if (PRIVATE_KEY_RE.test(text)) return true;
  return keyLines(text).some((line) => {
    const k = parseKeyLine(line);
    return looksSecret(k ? k.comment : line);
  });
}

// keyLines are the box's non-empty lines.
export function keyLines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter((l) => l !== "");
}

// pinnedKeys are the box's lines as the page sends them (type and wire data, comments
// stripped), or the first line (1-based) that is not a supported public host key line.
export function pinnedKeys(text: string): { keys: string[] } | { badLine: number } {
  const keys: string[] = [];
  const lines = keyLines(text);
  for (let i = 0; i < lines.length; i++) {
    const k = parseKeyLine(lines[i]!);
    if (!k) return { badLine: i + 1 };
    keys.push(k.type + " " + k.data);
  }
  return { keys };
}

// BadKeyLine: line (1-based) of the host keys box is not a supported public host key line.
export class BadKeyLine extends Error {
  readonly line: number;
  constructor(line: number) {
    super(
      `Pinned host keys line ${line} is not an OpenSSH public host key line (ssh-ed25519, ecdsa-sha2-nistp256/384/521 or ssh-rsa, ` +
        "then its base64). The box was cleared and nothing was sent: paste only the target's public key lines.",
    );
    this.line = line;
  }
}

export interface TargetDraft {
  name: string;
  address: string;
  port: number;
  login: string;
  principal: string;
  host_keys: string[];
  max_session_seconds: number;
}

export interface DraftFields {
  name: string;
  address: string;
  port: string;
  login: string;
  principal: string;
  maxMinutes: string;
  hostKeys: string;
}

// draftOf is the target the form describes. The server validates it again (and fully).
// It throws when a host key line is not a supported public key line: nothing is sent then.
export function draftOf(f: DraftFields): TargetDraft {
  const pinned = pinnedKeys(f.hostKeys);
  if ("badLine" in pinned) throw new BadKeyLine(pinned.badLine);
  const keys = pinned.keys;
  return {
    name: f.name.trim(),
    address: f.address.trim(),
    port: Number.parseInt(f.port, 10) || 0,
    login: f.login.trim(),
    principal: f.principal.trim(),
    host_keys: keys,
    max_session_seconds: Math.round((Number.parseFloat(f.maxMinutes) || 0) * 60),
  };
}

export interface HostKeyReview {
  type: string;
  fingerprint: string;
}

export interface TargetReview {
  name: string;
  address: string;
  port: number;
  login: string;
  principal: string;
  max_session_seconds: number;
  host_keys: HostKeyReview[];
}

// sessionText is a longest session, briefly: 45s, 30m, 1h, 1h 30m (the page's own format).
export function sessionText(secs: number): string {
  const h = Math.floor(secs / 3600);
  const m = Math.floor((secs % 3600) / 60);
  const s = secs % 60;
  const parts: string[] = [];
  if (h) parts.push(h + "h");
  if (m) parts.push(m + "m");
  if (s || parts.length === 0) parts.push(s + "s");
  return parts.join(" ");
}

export interface Impact {
  live: boolean;
  liveGrants: number;
  runs: number;
  openSessions: number;
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

// impactSQL reads, fresh, what removing target id would end (read-only SQL, as /api/sql runs it).
export function impactSQL(id: string): string {
  if (!UUID_RE.test(id)) throw new Error("not a target ID");
  return `SELECT t.disabled_at IS NULL,
    (SELECT count(*) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
    (SELECT count(DISTINCT g.run_id) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
    (SELECT count(*) FROM ssh_sessions s WHERE s.target_id = t.id AND s.ended_at IS NULL)
  FROM ssh_targets t WHERE t.id = '${id}'`;
}

// impactOf reads impactSQL's rows: null when the target is not the account's.
export function impactOf(rows: unknown[][]): Impact | null {
  const r = rows[0];
  if (!r) return null;
  return { live: r[0] === true, liveGrants: Number(r[1]) || 0, runs: Number(r[2]) || 0, openSessions: Number(r[3]) || 0 };
}

function plural(n: number, one: string, many: string): string {
  return n + " " + (n === 1 ? one : many);
}

// impactText says what removing name would do, before the owner confirms.
export function impactText(name: string, i: Impact): string {
  const grants =
    i.liveGrants === 0
      ? "It has no live grant, so no run loses access now."
      : `It revokes ${plural(i.liveGrants, "live grant", "live grants")} at once (${plural(i.runs, "run", "runs")} ${i.runs === 1 ? "loses" : "lose"} access).`;
  const sessions =
    i.openSessions === 0
      ? "No session is open."
      : `The gateway ends ${plural(i.openSessions, "open session", "open sessions")}, and their commands on the target, at once.`;
  return (
    `Remove ${name}? ${grants} ${sessions} A grant made before you confirm is revoked too. ` +
    `The target stays on record as removed; registering the name again makes a new target with a new ID, and needs new grants. ` +
    `Nothing on the target itself changes.`
  );
}

// errorText is what the page says for a refused request: the server's own wording for a bad
// draft (fixed messages that never repeat the input), else the status's meaning.
export function errorText(action: "review" | "register" | "remove", status: number, serverText: string): string {
  const text = serverText.trim().slice(0, 300);
  switch (status) {
    case 400:
      return "Not taken: " + (text || "the server refused the draft") + ".";
    case 401:
      return "You are signed out: sign in again, then start over (nothing was kept).";
    case 403:
      return "Refused: changes come only from this page, signed in, in this browser.";
    case 404:
      return action === "remove"
        ? "That target is already removed, or is not this account's: this page was stale. Reloading the list…"
        : "Not found.";
    case 409:
      if (action === "register" && text === "already exists") {
        return "A live target already has this name (perhaps registered from another tab or by someone else signed in). Reload to see it, or pick another name.";
      }
      return "Changed since you reviewed it: " + (text || "review it again") + ".";
    default:
      return "The server could not do that just now (" + status + "). Nothing was changed by this page; try again.";
  }
}
