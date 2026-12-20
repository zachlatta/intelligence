// Synthetic OpenSSH public host key lines for the SSH targets page's tests, fresh for each run.

import { generateKeyPairSync } from "node:crypto";

// wire is SSH wire data: each part as a length-prefixed string.
export function wire(...parts: Uint8Array[]): string {
  const len = parts.reduce((n, p) => n + 4 + p.length, 0);
  const out = new Uint8Array(len);
  let off = 0;
  for (const p of parts) {
    new DataView(out.buffer).setUint32(off, p.length);
    out.set(p, off + 4);
    off += 4 + p.length;
  }
  return Buffer.from(out).toString("base64");
}
export const str = (s: string): Uint8Array => new TextEncoder().encode(s);
const b64url = (s: string): Uint8Array => new Uint8Array(Buffer.from(s, "base64url"));

// synthetic public host key lines, fresh for each run
export function ed25519Line(): string {
  const jwk = generateKeyPairSync("ed25519").publicKey.export({ format: "jwk" });
  return "ssh-ed25519 " + wire(str("ssh-ed25519"), b64url(jwk.x!));
}
export function ecdsaLine(): string {
  const jwk = generateKeyPairSync("ec", { namedCurve: "P-256" }).publicKey.export({ format: "jwk" });
  const point = new Uint8Array([4, ...b64url(jwk.x!), ...b64url(jwk.y!)]);
  return "ecdsa-sha2-nistp256 " + wire(str("ecdsa-sha2-nistp256"), str("nistp256"), point);
}
export function rsaLine(): string {
  const jwk = generateKeyPairSync("rsa", { modulusLength: 2048 }).publicKey.export({ format: "jwk" });
  return "ssh-rsa " + wire(str("ssh-rsa"), b64url(jwk.e!), new Uint8Array([0, ...b64url(jwk.n!)]));
}
