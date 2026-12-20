import { describe, expect, test } from "bun:test";
import {
  draftOf,
  errorText,
  impactOf,
  impactSQL,
  impactText,
  keyLines,
  looksSecret,
  looksSecretKeyLines,
  sessionText,
} from "./lib/sshtargets";

// A PEM line's dashes, kept apart so no line here reads as a key.
const D = "-----";
const KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBhG3ghpL2u0ZsKsk1sYjcm0tZWhrSkZ9tYXV0aBAKIA";

describe("secret refusal", () => {
  test("private keys anywhere", () => {
    expect(looksSecretKeyLines(D + "BEGIN OPENSSH PRIVATE KEY" + D + "\nb3BlbnNzaC1rZXktdjEAAAAA\n")).toBe(true);
    expect(looksSecretKeyLines(KEY + "\n" + D + "BEGIN RSA PRIVATE KEY" + D)).toBe(true);
    expect(looksSecretKeyLines("Proc-Type: 4,ENCRYPTED")).toBe(true);
    expect(looksSecretKeyLines("PuTTY-User-Key-File-3: ssh-ed25519")).toBe(true);
    expect(looksSecret(D + "BEGIN PRIVATE KEY" + D)).toBe(true);
  });
  test("tokens and labelled passwords", () => {
    expect(looksSecret("ghp_" + "A1b2C3d4".repeat(4))).toBe(true);
    expect(looksSecret("igt_" + "a".repeat(40))).toBe(true);
    expect(looksSecret("password=hunter2hunter2")).toBe(true);
    expect(looksSecretKeyLines(KEY + " passphrase: example")).toBe(true);
    expect(looksSecretKeyLines(KEY + " github_pat_" + "x".repeat(20))).toBe(true);
  });
  test("public metadata passes, whatever the base64 holds", () => {
    expect(looksSecretKeyLines(KEY + " root@web-1\n" + KEY)).toBe(false);
    for (const v of ["web-1", "198.51.100.10", "web-1.example.com", "ops", "intelligence-target-web-1"]) {
      expect(looksSecret(v)).toBe(false);
    }
  });
});

test("draftOf trims, splits key lines and turns minutes into seconds", () => {
  expect(keyLines(" a \n\n b\r\n")).toEqual(["a", "b"]);
  expect(
    draftOf({ name: " web-1 ", address: "web-1.example.com", port: "2222", login: "ops", principal: "", maxMinutes: "30", hostKeys: KEY + "\n" }),
  ).toEqual({ name: "web-1", address: "web-1.example.com", port: 2222, login: "ops", principal: "", host_keys: [KEY], max_session_seconds: 1800 });
});

test("sessionText", () => {
  expect(sessionText(1800)).toBe("30m");
  expect(sessionText(3600)).toBe("1h");
  expect(sessionText(5400)).toBe("1h 30m");
  expect(sessionText(45)).toBe("45s");
});

describe("removal impact", () => {
  test("only a target ID reaches the query", () => {
    expect(impactSQL("00000000-0000-4000-8000-000000000001")).toContain("'00000000-0000-4000-8000-000000000001'");
    expect(() => impactSQL("x' OR true --")).toThrow();
  });
  test("reads the row, or none", () => {
    expect(impactOf([])).toBeNull();
    expect(impactOf([[true, 2, 1, 3]])).toEqual({ live: true, liveGrants: 2, runs: 1, openSessions: 3 });
  });
  test("says what ends before acting", () => {
    const t = impactText("web-1", { live: true, liveGrants: 2, runs: 1, openSessions: 1 });
    expect(t).toContain("revokes 2 live grants");
    expect(t).toContain("1 run loses access");
    expect(t).toContain("ends 1 open session");
    expect(t).toContain("new ID");
    expect(impactText("web-1", { live: true, liveGrants: 0, runs: 0, openSessions: 0 })).toContain("no live grant");
  });
});

test("errorText never needs the draft, and explains stale and conflicting changes", () => {
  expect(errorText("remove", 404, "no such run")).toContain("stale");
  expect(errorText("register", 409, "already exists")).toContain("already has this name");
  expect(errorText("register", 409, "the host keys are not the ones you reviewed: review them again")).toContain("review them again");
  expect(errorText("review", 500, "boom")).not.toContain("boom");
});
