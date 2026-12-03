// Bundles every TypeScript entry in internal/web/ts/*.ts into an unminified IIFE in
// internal/web/dist/*.js with the same served file name.
//
//   bun scripts/build-web.mjs           build and write internal/web/dist/*.js
//   bun scripts/build-web.mjs --check   fail if internal/web/dist/ differs from a fresh build
//
// Minification stays off so Go source-text tests against the served bundles keep passing.
import { mkdirSync, readdirSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

if (typeof Bun === "undefined") {
  console.error("build-web: this script requires Bun (https://bun.sh)");
  process.exit(2);
}

// The bundles are built with this Bun, as the image build (the Dockerfile's oven/bun image) and
// CI (setup-bun) run it; internal/preflight's TestBunPinIsTheDockerfilesAndCIs keeps them equal.
// Another version's bundler names variables differently, so it would rewrite or call stale bundles
// whose sources did not change: refuse (exit 3) and say which version to install.
const PINNED_BUN = "1.4.5";
if (Bun.version !== PINNED_BUN) {
  console.error(
    `build-web: wrong bun: this is Bun ${Bun.version}, and internal/web/dist is built with Bun ${PINNED_BUN} ` +
      `(install it: curl -fsSL https://bun.sh/install | bash -s bun-v${PINNED_BUN}, or run it in oven/bun:${PINNED_BUN}-alpine)`,
  );
  process.exit(3);
}

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
process.chdir(root);

const srcDir = join("internal", "web", "ts");
const distDir = join("internal", "web", "dist");
const checkOnly = process.argv.includes("--check");

const entries = readdirSync(srcDir)
  .filter((name) => name.endsWith(".ts") && !name.endsWith(".d.ts") && !name.endsWith(".test.ts"))
  .sort();

if (entries.length === 0) {
  console.error(`build-web: no entrypoints found in ${srcDir}`);
  process.exit(1);
}

const built = new Map();
for (const name of entries) {
  const entryPath = join(srcDir, name);
  const result = await Bun.build({
    entrypoints: [entryPath],
    target: "browser",
    format: "iife",
    minify: false,
  });
  if (!result.success) {
    console.error(`build-web: failed to build ${entryPath}:`);
    for (const log of result.logs) console.error(" ", log);
    process.exit(1);
  }
  if (result.outputs.length !== 1) {
    console.error(`build-web: expected 1 output for ${entryPath}, got ${result.outputs.length}`);
    process.exit(1);
  }
  const outName = name.slice(0, -".ts".length) + ".js";
  built.set(outName, await result.outputs[0].text());
}

if (checkOnly) {
  const problems = [];
  let existing = [];
  try {
    existing = readdirSync(distDir).filter((name) => name.endsWith(".js")).sort();
  } catch (err) {
    if (err.code !== "ENOENT") throw err;
    problems.push(`${distDir} does not exist`);
  }

  for (const [outName, want] of built) {
    const outPath = join(distDir, outName);
    let got;
    try {
      got = readFileSync(outPath, "utf8");
    } catch (err) {
      if (err.code === "ENOENT") {
        problems.push(`missing ${outPath}`);
        continue;
      }
      throw err;
    }
    if (got !== want) {
      problems.push(`stale ${outPath}`);
    }
  }

  for (const name of existing) {
    if (!built.has(name)) {
      problems.push(`orphaned ${join(distDir, name)}`);
    }
  }

  if (problems.length > 0) {
    console.error("build-web: internal/web/dist is out of date (run `make build-web`):");
    for (const p of problems) console.error("  " + p);
    process.exit(1);
  }
  console.log(`build-web: ok (${built.size} bundles up to date)`);
  process.exit(0);
}

mkdirSync(distDir, { recursive: true });
for (const name of readdirSync(distDir)) {
  if (name.endsWith(".js") && !built.has(name)) {
    unlinkSync(join(distDir, name));
  }
}
for (const [outName, code] of built) {
  writeFileSync(join(distDir, outName), code, "utf8");
}
console.log(`build-web: wrote ${built.size} bundles to ${distDir}`);
