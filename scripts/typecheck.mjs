// Type-checks the browser scripts in internal/web with TypeScript 7 (checkJs) and holds the
// remaining loose-mode errors to a shrinking baseline. The files tsconfig.strict.json lists are
// also checked in strict mode, where any error fails: they have no baseline.
//
//   scripts/bun scripts/typecheck.mjs            check: fail on any error not in the baseline, and on a
//                                                baselined error that is gone (shrink the baseline)
//   scripts/bun scripts/typecheck.mjs --update   rewrite the baseline; refuses to add errors (except
//                                                when no baseline exists yet)
//
// The baseline keys errors by file, code and message, without line numbers, so edits elsewhere
// in a file do not churn it.
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const tsc = join(root, "node_modules", "typescript", "bin", "tsc");
const baselinePath = join(root, "internal", "web", "typecheck-baseline.json");
// One loose project per global environment: pages get the DOM, the service worker gets webworker.
const projects = ["tsconfig.json", "tsconfig.sw.json"];
// Strict projects: files that are clean under `strict` and must stay so. No baseline covers them.
const strictProjects = ["tsconfig.strict.json"];
const update = process.argv.includes("--update");

const errorLine = /^(.+?)\((\d+),(\d+)\): error (TS\d+): (.*)$/;

function run(project) {
  try {
    execFileSync(process.execPath, [tsc, "-p", project, "--pretty", "false"], {
      cwd: root,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    });
    return { output: "", failed: false };
  } catch (err) {
    if (err.stdout === undefined) throw err; // tsc did not run at all
    return { output: err.stdout + err.stderr, failed: true };
  }
}

// check runs one project and returns its errors; a failure without file errors is a broken
// config or install, never a pass.
function check(project) {
  const { output, failed } = run(project);
  const found = []; // { key, text }
  for (const line of output.split("\n")) {
    const m = errorLine.exec(line);
    if (!m) continue;
    const [, file, , , code, message] = m;
    found.push({ key: `${file.replaceAll("\\", "/")}: ${code}: ${message}`, text: line });
  }
  if (failed && found.length === 0) {
    console.error(`typecheck: tsc -p ${project} failed:\n${output}`);
    process.exit(2);
  }
  return found;
}

const strictErrors = strictProjects.flatMap(check);
if (strictErrors.length > 0) {
  console.error("typecheck: strict-mode errors in files tsconfig.strict.json lists (no baseline covers them; fix them):");
  for (const { text } of strictErrors) console.error("  " + text);
  process.exit(1);
}

const errors = projects.flatMap(check); // { key, text }

const current = {};
for (const { key } of errors) current[key] = (current[key] ?? 0) + 1;

let baseline = {};
let haveBaseline = true;
try {
  baseline = JSON.parse(readFileSync(baselinePath, "utf8")).errors ?? {};
} catch (err) {
  if (err.code !== "ENOENT") throw err;
  haveBaseline = false; // --update writes the first one
}

const added = []; // keys with more errors than the baseline allows
const fixed = []; // keys with fewer
for (const key of new Set([...Object.keys(current), ...Object.keys(baseline)])) {
  const now = current[key] ?? 0;
  const was = baseline[key] ?? 0;
  if (now > was) added.push(key);
  if (now < was) fixed.push([key, was - now]);
}

const total = (counts) => Object.values(counts).reduce((a, b) => a + b, 0);

if (added.length > 0 && (haveBaseline || !update)) {
  console.error("typecheck: new type errors (fix them; the baseline only shrinks):");
  const show = new Set(added);
  for (const { key, text } of errors) if (show.has(key)) console.error("  " + text);
  process.exit(1);
}

if (update) {
  const sorted = Object.fromEntries(Object.entries(current).sort(([a], [b]) => (a < b ? -1 : 1)));
  const body = {
    comment:
      "Type errors tolerated while internal/web moves to TypeScript. Only shrink it: make typecheck-baseline.",
    total: total(sorted),
    errors: sorted,
  };
  writeFileSync(baselinePath, JSON.stringify(body, null, 2) + "\n");
  console.log(`typecheck: baseline now ${body.total} errors (was ${total(baseline)})`);
  process.exit(0);
}

if (fixed.length > 0) {
  console.error("typecheck: baselined errors are fixed; shrink the baseline with `make typecheck-baseline`:");
  for (const [key, n] of fixed) console.error(`  -${n} ${key}`);
  process.exit(1);
}

console.log(`typecheck: ok (strict files clean; ${total(current)} baselined errors left)`);
