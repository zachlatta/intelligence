// Bundles every TypeScript entry in internal/web/ts/*.ts into an unminified IIFE in
// internal/web/dist/*.js with the same served file name, and every React app in
// internal/web/ts/*.tsx into a minified production bundle, with its Tailwind style sheet
// (<app>.css beside it) compiled to internal/web/dist/<app>.css.
//
//   scripts/bun scripts/build-web.mjs           build and write internal/web/dist/
//   scripts/bun scripts/build-web.mjs --check   fail if internal/web/dist/ differs from a fresh build
//   scripts/bun scripts/build-web.mjs --dry-run verify every entry builds without writing to disk
//
// Minification stays off for the plain scripts so Go source-text tests against the served bundles
// keep passing. Tailwind runs as its own JavaScript compiler (the tailwindcss package), with no
// native scanner or command line tool: the class names it is given are the words in the app's own
// sources, so the output depends on nothing but them, and needs no install script.
import { mkdirSync, readdirSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { compile } from "tailwindcss";

if (typeof Bun === "undefined") {
  console.error("build-web: this script requires Bun (https://bun.sh)");
  process.exit(2);
}

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
process.chdir(root);

// The bundles are built with one Bun, .bun-version's, which scripts/bun runs. Another version's
// bundler names variables differently, so it would rewrite or call stale bundles whose sources did
// not change: refuse (exit 3).
const pinnedBun = readFileSync(".bun-version", "utf8").trim();
if (Bun.version !== pinnedBun) {
  console.error(
    `build-web: wrong bun: this is Bun ${Bun.version}, and internal/web/dist is built with Bun ${pinnedBun} ` +
      "(run it as scripts/bun scripts/build-web.mjs, which has that version, or make build-web)",
  );
  process.exit(3);
}

const srcDir = join("internal", "web", "ts");
const distDir = join("internal", "web", "dist");
const checkOnly = process.argv.includes("--check");
const dryRun = process.argv.includes("--dry-run");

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

const apps = readdirSync(srcDir)
  .filter((name) => name.endsWith(".tsx") && !name.endsWith(".test.tsx"))
  .sort();
for (const name of apps) {
  const app = name.slice(0, -".tsx".length);
  const result = await Bun.build({
    entrypoints: [join(srcDir, name)],
    target: "browser",
    format: "iife",
    minify: true,
    define: { "process.env.NODE_ENV": '"production"' }, // React's production build
  });
  if (!result.success || result.outputs.length !== 1) {
    console.error(`build-web: failed to build ${name}:`);
    for (const log of result.logs) console.error(" ", log);
    process.exit(1);
  }
  built.set(app + ".js", await result.outputs[0].text());
  built.set(app + ".css", await appStyles(app));
}

// appStyles is app's style sheet (ts/<app>.css) with the Tailwind utilities its sources
// (ts/<app>.tsx and ts/<app>/) use.
async function appStyles(app) {
  const words = new Set();
  const sources = [join(srcDir, app + ".tsx")];
  for (const file of readdirSync(join(srcDir, app), { recursive: true })) {
    if (/\.tsx?$/.test(file) && !/\.test\.tsx?$/.test(file)) sources.push(join(srcDir, app, file));
  }
  for (const file of sources) {
    for (const word of readFileSync(file, "utf8").split(/[\s"'`<>]+/)) if (word) words.add(word);
  }
  const compiler = await compile(readFileSync(join(srcDir, app + ".css"), "utf8"), {
    base: root,
    loadStylesheet: async (id, base) => {
      if (id.startsWith(`./${app}/`) && /^[a-z_]+\.css$/.test(id.slice(app.length + 3))) { // a part of the app's own sheet
        const path = join(srcDir, id);
        return { path, base, content: readFileSync(path, "utf8") };
      }
      const rest = id.startsWith("tailwindcss/") ? id.slice("tailwindcss/".length) : "";
      if (!/^[a-z]+\.css$/.test(rest)) throw new Error(`${app}.css imports ${id}: only tailwindcss/*.css and ./${app}/*.css may be`);
      const path = join(root, "node_modules", "tailwindcss", rest);
      return { path, base, content: readFileSync(path, "utf8") };
    },
  });
  return compiler.build([...words].sort());
}

if (dryRun) {
  console.log(`build-web: ok (${built.size} files built, dry run)`);
  process.exit(0);
}

if (checkOnly) {
  const problems = [];
  let existing = [];
  try {
    existing = readdirSync(distDir).filter((name) => /\.(js|css)$/.test(name)).sort();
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
  console.log(`build-web: ok (${built.size} files up to date)`);
  process.exit(0);
}

mkdirSync(distDir, { recursive: true });
for (const name of readdirSync(distDir)) {
  if (/\.(js|css)$/.test(name) && !built.has(name)) {
    unlinkSync(join(distDir, name));
  }
}
for (const [outName, code] of built) {
  writeFileSync(join(distDir, outName), code, "utf8");
}
console.log(`build-web: wrote ${built.size} files to ${distDir}`);
