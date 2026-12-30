// Local development only. Packs offline native client artifacts without signing keys.
import { execFileSync } from "node:child_process";
import { resolve } from "node:path";
import { loadPlatforms, packRelease } from "../../cli/release/scripts/pack.mjs";

const moduleDir = resolve(import.meta.dirname, "../..");
const outDir = resolve(moduleDir, "tmp/workspace-client/release");
const platforms = loadPlatforms();

const [goos, goarch] = execFileSync("go", ["env", "GOHOSTOS", "GOHOSTARCH"], {
  encoding: "utf8",
})
  .trim()
  .split(/\s+/);

const rawTargets = process.env.DEV_WORKSPACE_TARGETS
  ? process.env.DEV_WORKSPACE_TARGETS.split(",").map((s) => s.trim()).filter(Boolean)
  : [`${goos}-${goarch}`];

for (const target of rawTargets) {
  if (!Object.prototype.hasOwnProperty.call(platforms, target)) {
    throw new Error(`Unsupported client release target: ${target}`);
  }
}

const version = process.env.DEV_WORKSPACE_VERSION || "0.0.1";
const baseURL = process.env.DEV_WORKSPACE_BASE_URL || "http://127.0.0.1:18080/workspace-client";

const manifest = packRelease({
  version,
  outDir,
  targets: rawTargets,
  baseURL,
  ossDir: moduleDir,
});
process.stderr.write(
  `Packed offline client ${manifest.product}@${manifest.version} (${manifest.channel}, ${rawTargets.join(", ")}) -> ${outDir}\n`,
);
