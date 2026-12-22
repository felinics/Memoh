import { execFileSync } from "node:child_process";
import { copyFileSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const pkgRoot = process.cwd();
const outDir = join(pkgRoot, "node_modules", ".cache", "api-sdk-test");

rmSync(outDir, { recursive: true, force: true });
mkdirSync(outDir, { recursive: true });
try {
  writeFileSync(join(outDir, "package.json"), JSON.stringify({ type: "module" }));
  copyFileSync(join(pkgRoot, "src", "build-options.js"), join(outDir, "build-options.js"));
  execFileSync(
    "pnpm",
    ["exec", "tsc", "--noEmit", "false", "--outDir", outDir, "--rootDir", "src"],
    { cwd: pkgRoot, stdio: "inherit" },
  );
  execFileSync(
    process.execPath,
    [
      "--test",
      join(pkgRoot, "scripts", "errors.test.mjs"),
      join(pkgRoot, "scripts", "error-tracking.test.mjs"),
      join(pkgRoot, "scripts", "error-tracking-browser.test.mjs"),
      join(pkgRoot, "scripts", "exports.test.mjs"),
      join(pkgRoot, "scripts", "session-activity.test.mjs"),
    ],
    { cwd: pkgRoot, stdio: "inherit" },
  );
} finally {
  rmSync(outDir, { recursive: true, force: true });
}
