#!/usr/bin/env node
// Deterministic, config-driven PR auto-labeler (zero external dependencies).
// Reads ../.github config files (pr-labeler.json + labels.json), fetches PR
// metadata and changed files via GitHub REST API, ensures missing managed
// labels exist, and synchronizes only managed labels without touching manual ones.

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const CONVENTIONAL_TITLE_RE = /^([a-z]+)(?:\([a-z0-9._/-]+\))?!?: .+/;
const REPO_SLUG_RE = /^[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+$/;
const PR_NUM_RE = /^[1-9][0-9]*$/;
const MAX_FILE_PAGES = 30;

export function globToRegExp(pattern) {
  const normalized = pattern.replace(/^\/+/, "");
  let out = "^";
  for (let i = 0; i < normalized.length; i += 1) {
    const ch = normalized[i];
    if (ch === "*") {
      if (normalized[i + 1] === "*") {
        if (normalized[i + 2] === "/") {
          out += "(?:.*/)?";
          i += 2;
        } else {
          out += ".*";
          i += 1;
        }
      } else {
        out += "[^/]*";
      }
    } else if (ch === "?") {
      out += "[^/]";
    } else if ("\\.^$+{}()|[]".includes(ch)) {
      out += `\\${ch}`;
    } else {
      out += ch;
    }
  }
  out += "$";
  return new RegExp(out);
}

export function matchesAnyGlob(filePath, patterns) {
  const normalized = filePath.replace(/\\/g, "/").replace(/^\/+/, "");
  return patterns.some((pattern) => globToRegExp(pattern).test(normalized));
}

export function getManagedLabels(config) {
  const managed = new Set();
  for (const threshold of config.size_thresholds ?? []) {
    managed.add(threshold.label);
  }
  for (const label of Object.values(config.title_type_labels ?? {})) {
    managed.add(label);
  }
  for (const label of Object.keys(config.risk_rules ?? {})) {
    managed.add(label);
  }
  return managed;
}

export function computeSizeLabel(countedLines, thresholds) {
  for (const threshold of thresholds) {
    if (threshold.max_lines === null || countedLines <= threshold.max_lines) {
      return threshold.label;
    }
  }
  return thresholds.length > 0 ? thresholds[thresholds.length - 1].label : null;
}

export function computeTitleTypeLabel(title, titleTypeLabels) {
  const match = String(title ?? "")
    .trim()
    .match(CONVENTIONAL_TITLE_RE);
  if (!match) {
    return null;
  }
  const type = match[1];
  if (Object.hasOwn(titleTypeLabels, type)) {
    return titleTypeLabels[type];
  }
  return null;
}

export function computeDesiredLabels({ title, files, config }) {
  const excludePatterns = config.exclude_from_size ?? [];
  const ignoredFiles = [];
  let countedLines = 0;

  for (const file of files) {
    const filePath = file.filename ?? "";
    if (matchesAnyGlob(filePath, excludePatterns)) {
      ignoredFiles.push(filePath);
      continue;
    }
    const additions = Number(file.additions ?? 0);
    const deletions = Number(file.deletions ?? 0);
    countedLines += additions + deletions;
  }

  const desired = new Set();
  const sizeLabel = computeSizeLabel(countedLines, config.size_thresholds ?? []);
  if (sizeLabel) {
    desired.add(sizeLabel);
  }

  const typeLabel = computeTitleTypeLabel(title, config.title_type_labels ?? {});
  if (typeLabel) {
    desired.add(typeLabel);
  }

  const riskLabels = [];
  for (const [label, patterns] of Object.entries(config.risk_rules ?? {})) {
    const matched = files.some((file) => {
      if (file.filename && matchesAnyGlob(file.filename, patterns)) {
        return true;
      }
      if (
        file.previous_filename &&
        matchesAnyGlob(file.previous_filename, patterns)
      ) {
        return true;
      }
      return false;
    });
    if (matched) {
      desired.add(label);
      riskLabels.push(label);
    }
  }

  return {
    desired: [...desired].sort(),
    countedLines,
    ignoredFiles: ignoredFiles.sort(),
    sizeLabel,
    typeLabel,
    riskLabels: riskLabels.sort(),
  };
}

export function computeLabelDiff({
  currentLabels,
  desiredLabels,
  managedLabels,
}) {
  const currentLower = new Set(currentLabels.map((l) => l.toLowerCase()));
  const desiredLower = new Set(desiredLabels.map((l) => l.toLowerCase()));
  const managedLower = new Set([...managedLabels].map((l) => l.toLowerCase()));

  const toAdd = desiredLabels
    .filter((label) => !currentLower.has(label.toLowerCase()))
    .sort();
  const toRemove = currentLabels
    .filter(
      (label) =>
        managedLower.has(label.toLowerCase()) &&
        !desiredLower.has(label.toLowerCase()),
    )
    .sort();

  return { toAdd, toRemove };
}

async function githubRequest(
  fetchImpl,
  apiBaseUrl,
  token,
  method,
  endpoint,
  body,
) {
  const url = `${apiBaseUrl.replace(/\/+$/, "")}${endpoint}`;
  const headers = {
    Accept: "application/vnd.github+json",
    Authorization: `Bearer ${token}`,
    "X-GitHub-Api-Version": "2022-11-28",
    "User-Agent": "memoh-pr-labeler",
  };
  const init = { method, headers };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  const resp = await fetchImpl(url, init);
  const text = await resp.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = text;
    }
  }
  return { status: resp.status, ok: resp.ok, data };
}

async function ensureLabelsExist({
  fetchImpl,
  apiBaseUrl,
  token,
  repository,
  labelsToAdd,
  labelDefs,
}) {
  const created = [];
  for (const name of labelsToAdd) {
    const check = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "GET",
      `/repos/${repository}/labels/${encodeURIComponent(name)}`,
    );
    if (check.status === 200) {
      continue;
    }
    if (check.status !== 404) {
      throw new Error(
        `Failed to check label "${name}": HTTP ${check.status} ${JSON.stringify(check.data)}`,
      );
    }

    const def = labelDefs[name] ?? { color: "ededed", description: "" };
    const createResp = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "POST",
      `/repos/${repository}/labels`,
      {
        name,
        color: def.color,
        description: def.description,
      },
    );
    if (createResp.status === 201) {
      created.push(name);
      continue;
    }
    const alreadyExists =
      createResp.status === 422 &&
      Array.isArray(createResp.data?.errors) &&
      createResp.data.errors.some((e) => e?.code === "already_exists");
    if (!alreadyExists) {
      throw new Error(
        `Failed to create label "${name}": HTTP ${createResp.status} ${JSON.stringify(createResp.data)}`,
      );
    }
  }
  return created;
}

export async function syncPullRequestLabels({
  token,
  repository,
  prNumber,
  apiBaseUrl = "https://api.github.com",
  config,
  labelDefs,
  fetchImpl = globalThis.fetch,
}) {
  if (!token) {
    throw new Error("GITHUB_TOKEN is required");
  }
  if (!REPO_SLUG_RE.test(String(repository ?? ""))) {
    throw new Error(`Invalid GITHUB_REPOSITORY: "${repository}"`);
  }
  const prStr = String(prNumber ?? "").trim();
  if (!PR_NUM_RE.test(prStr)) {
    throw new Error(`Invalid PR_NUMBER: "${prNumber}"`);
  }

  const prResp = await githubRequest(
    fetchImpl,
    apiBaseUrl,
    token,
    "GET",
    `/repos/${repository}/pulls/${prStr}`,
  );
  if (!prResp.ok) {
    throw new Error(
      `Failed to fetch PR #${prStr}: HTTP ${prResp.status} ${JSON.stringify(prResp.data)}`,
    );
  }

  const files = [];
  for (let page = 1; page <= MAX_FILE_PAGES; page += 1) {
    const filesResp = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "GET",
      `/repos/${repository}/pulls/${prStr}/files?per_page=100&page=${page}`,
    );
    if (!filesResp.ok || !Array.isArray(filesResp.data)) {
      throw new Error(
        `Failed to list PR #${prStr} files (page ${page}): HTTP ${filesResp.status} ${JSON.stringify(filesResp.data)}`,
      );
    }
    files.push(...filesResp.data);
    if (filesResp.data.length < 100) {
      break;
    }
  }

  const currentLabels = (prResp.data.labels ?? [])
    .map((label) => (typeof label === "string" ? label : label?.name))
    .filter(Boolean);

  const computed = computeDesiredLabels({
    title: prResp.data.title ?? "",
    files,
    config,
  });
  const managedLabels = getManagedLabels(config);
  const diff = computeLabelDiff({
    currentLabels,
    desiredLabels: computed.desired,
    managedLabels,
  });

  const createdLabels = await ensureLabelsExist({
    fetchImpl,
    apiBaseUrl,
    token,
    repository,
    labelsToAdd: diff.toAdd,
    labelDefs,
  });

  if (diff.toAdd.length > 0) {
    const addResp = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "POST",
      `/repos/${repository}/issues/${prStr}/labels`,
      { labels: diff.toAdd },
    );
    if (!addResp.ok) {
      throw new Error(
        `Failed to add labels to PR #${prStr}: HTTP ${addResp.status} ${JSON.stringify(addResp.data)}`,
      );
    }
  }

  for (const label of diff.toRemove) {
    const delResp = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "DELETE",
      `/repos/${repository}/issues/${prStr}/labels/${encodeURIComponent(label)}`,
    );
    if (!delResp.ok && delResp.status !== 404) {
      throw new Error(
        `Failed to remove label "${label}" from PR #${prStr}: HTTP ${delResp.status} ${JSON.stringify(delResp.data)}`,
      );
    }
  }

  return {
    prNumber: Number.parseInt(prStr, 10),
    countedLines: computed.countedLines,
    ignoredFilesCount: computed.ignoredFiles.length,
    desired: computed.desired,
    createdLabels,
    added: diff.toAdd,
    removed: diff.toRemove,
  };
}

export function loadDefaultConfigs(scriptDir) {
  const configPath = path.resolve(scriptDir, "../pr-labeler.json");
  const labelsPath = path.resolve(scriptDir, "../labels.json");
  const config = JSON.parse(fs.readFileSync(configPath, "utf8"));
  const labelDefs = JSON.parse(fs.readFileSync(labelsPath, "utf8"));
  return { config, labelDefs };
}

async function main() {
  const scriptDir = path.dirname(fileURLToPath(import.meta.url));
  const { config, labelDefs } = loadDefaultConfigs(scriptDir);

  const result = await syncPullRequestLabels({
    token: process.env.GITHUB_TOKEN ?? "",
    repository: process.env.GITHUB_REPOSITORY ?? "",
    prNumber: process.env.PR_NUMBER ?? "",
    apiBaseUrl: process.env.GITHUB_API_URL || "https://api.github.com",
    config,
    labelDefs,
  });

  console.log(
    `[ok] pr-labeler #${result.prNumber}: lines=${result.countedLines} (ignored=${result.ignoredFilesCount}) desired=[${result.desired.join(", ")}] added=[${result.added.join(", ")}] removed=[${result.removed.join(", ")}] created=[${result.createdLabels.join(", ")}]`,
  );
}

if (
  process.argv[1] &&
  import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href
) {
  main().catch((err) => {
    console.error(`::error::${err instanceof Error ? err.message : String(err)}`);
    process.exit(1);
  });
}
