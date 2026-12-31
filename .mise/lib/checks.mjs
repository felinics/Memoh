import { existsSync, globSync, readdirSync, writeFileSync } from "node:fs";
import { dirname } from "node:path/posix";

import { attempt, capture, fail, run } from "./run.mjs";

/** Fails with a diff if two directories differ. */
export function compareDirs(expected, actual) {
  return run("git", ["--no-pager", "diff", "--no-index", "--no-ext-diff", "--exit-code", "--", expected, actual]);
}

export async function checkFormat(golangciArgs, label) {
  // golangci-lint exits with 1 when it prints a diff.
  const { code, output } = await attempt("golangci-lint", ["fmt", "-d", ...golangciArgs], { capture: true });
  if (output) {
    process.stderr.write(output);
    fail(`fmt:check: ${label} formatting drift detected; run 'mise run fmt'`);
  }
  if (code !== 0) process.exit(code);
  await run("buf", ["format", "-d", "--exit-code"]);
}

/** Lints workflows, the given Dockerfiles, and shell scripts. */
export async function lintCi(dockerfiles) {
  if (existsSync(".github/workflows")) {
    await run("actionlint", globSync(".github/workflows/*.yml"));
    await run("zizmor", ["--no-progress", ".github/workflows"]);
  }
  const images = globSync(dockerfiles);
  if (images.length > 0) await run("hadolint", images);
  const scripts = globSync([
    ".github/scripts/*.sh",
    ".githooks/*",
    ".mise/lib/*.sh",
    ".mise/tasks/**/*.sh",
    "deploy/postgres/*.sh",
  ]);
  if (scripts.length > 0) await run("shellcheck", ["-x", "-P", "SCRIPTDIR", ...scripts.sort()]);
}

/**
 * Lints the Go packages that changed since BASE_REV, or that are staged with STAGED_ONLY=1.
 * `classify` may return "full" for a file that affects every package, or "skip" for one outside this module.
 */
export async function lintChanged({ lintArgs, allPackages, configFiles, classify = () => undefined, label, full = false }) {
  const names = async (args) => (await capture("git", args)).split("\0").filter(Boolean);
  const diff = ["diff", "--relative", "--no-renames", "--name-only", "-z"];

  let files = [];
  if (process.env.STAGED_ONLY === "1") {
    files = await names([...diff, "--cached", "--", "."]);
  } else {
    let rev;
    for (const candidate of [process.env.BASE_REV || "HEAD~1", "HEAD"]) {
      const { code } = await attempt("git", ["rev-parse", "--verify", "--quiet", candidate], { capture: true });
      if (code === 0) {
        rev = candidate;
        break;
      }
    }
    if (!rev) full = true;
    if (!full) {
      const untracked = ["ls-files", "--others", "--exclude-standard", "-z", "--", "*.go", ...configFiles];
      files = [...(await names([...diff, rev, "--", "."])), ...(await names(untracked))];
    }
  }

  const packages = new Set();
  for (const file of files) {
    const decision = configFiles.includes(file) ? "full" : classify(file);
    if (decision === "full") full = true;
    if (decision || !file.endsWith(".go") || /(^|\/)testdata\//.test(file)) continue;
    const dir = dirname(file);
    if (existsSync(dir) && readdirSync(dir).some((name) => name.endsWith(".go"))) {
      packages.add(dir === "." ? "." : `./${dir}`);
    } else {
      // A Go package directory was deleted or emptied; run a full lint pass to catch broken callers.
      full = true;
    }
  }

  if (full) {
    await run("golangci-lint", ["run", ...lintArgs, ...allPackages]);
  } else if (packages.size === 0) {
    console.log(`lint:diff: no changed ${label} packages detected`);
  } else {
    await run("golangci-lint", ["run", ...lintArgs, ...[...packages].sort()]);
  }
}

/** Creates an empty migration whose version is unused in both directories. */
export function newMigration({ name, dir, peerDir, objects, schema }) {
  if (!/^[a-z][a-z0-9_]*$/.test(name)) {
    fail(`migration:new: name must match ^[a-z][a-z0-9_]*$ (got '${name}')`);
  }
  const used = [dir, peerDir].flatMap((d) => (d && existsSync(d) ? readdirSync(d) : []));
  let time = Date.now();
  let version;
  do {
    version = new Date(time).toISOString().replace(/\D/g, "").slice(0, 14);
    time += 1000;
  } while (used.some((file) => file.startsWith(`${version}_`) && file.endsWith(".sql")));

  const timeouts = "SET lock_timeout = '2s';\nSET statement_timeout = '30s';\n";
  const file = `${dir}/${version}_${name}.sql`;
  writeFileSync(
    file,
    `-- +goose Up
${timeouts}
-- Add forward ${schema}.* DDL statements here (explicitly schema-qualify all ${objects} objects).
-- Remember: every tenant-scoped table with tenant_id must ENABLE and FORCE ROW LEVEL SECURITY.

-- +goose Down
${timeouts}
-- Add rollback ${schema}.* DDL statements here.
`,
    { flag: "wx" },
  );
  console.log(`Created ${file}`);
}
