// Local development only. Packs offline npm client packages without signing keys.
import { execFileSync } from "node:child_process";
import { resolve } from "node:path";
import { loadPlatforms, packPackages } from "../../cli/npm/scripts/pack.mjs";

const moduleDir = resolve(import.meta.dirname, "../..");
const outDir = resolve(moduleDir, "tmp/workspace-client/npm");
const platforms = loadPlatforms();

const [goos, goarch] = execFileSync("go", ["env", "GOHOSTOS", "GOHOSTARCH"], {
  encoding: "utf8",
})
  .trim()
  .split(/\s+/);

function goosToNpmTarget(osName, archName) {
  const npmOS = osName === "windows" ? "win32" : osName;
  const npmArch = archName === "amd64" ? "x64" : archName;
  return `${npmOS}-${npmArch}`;
}

const rawTargets = process.env.DEV_WORKSPACE_TARGETS
  ? process.env.DEV_WORKSPACE_TARGETS.split(",").map((s) => s.trim()).filter(Boolean)
  : [goosToNpmTarget(goos, goarch)];

for (const target of rawTargets) {
  if (!Object.prototype.hasOwnProperty.call(platforms, target)) {
    throw new Error(`Unsupported npm client target: ${target}`);
  }
}

const version = process.env.DEV_WORKSPACE_VERSION || "0.0.1";
const manifest = packPackages({
  version,
  outDir,
  targets: rawTargets,
  ossDir: moduleDir,
});
process.stderr.write(`Packed offline npm client ${manifest.package}@${manifest.version} (${rawTargets.join(", ")}) -> ${outDir}\n`);
