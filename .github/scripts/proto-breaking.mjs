#!/usr/bin/env node
// Runs `buf breaking --error-format=json`, emits GitHub Actions inline file
// annotations + Step Summary, and maintains a single idempotent advisory PR
// comment (created/updated on findings, deleted when clean).
// Zero external dependencies; Node ESM.

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

export const COMMENT_MARKER = "<!-- memoh-proto-breaking-advisory -->";

const REPO_SLUG_RE = /^[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+$/;
const PR_NUM_RE = /^[1-9][0-9]*$/;
const GIT_SHA_RE = /^[0-9a-fA-F]{7,64}$/;
const SCOPE_NAME_RE = /^[A-Za-z0-9._-]+$/;
const SCOPE_DIR_RE = /^(?:\.|[A-Za-z0-9._/-]+)$/;
const MAX_COMMENT_PAGES = 20;
const MAX_COMMENT_ROWS = 100;
const MAX_COMMENT_LENGTH = 60000;
const MAX_BUF_BUFFER_BYTES = 16 * 1024 * 1024;

export function parseArgs(argv) {
  let baseSha = "";
  let headSha = "";
  let failOnBreaking = false;
  const scopes = [];

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--base") {
      baseSha = argv[++i] ?? "";
    } else if (arg === "--head") {
      headSha = argv[++i] ?? "";
    } else if (arg === "--scope") {
      const spec = argv[++i] ?? "";
      const sep = spec.indexOf(":");
      if (sep <= 0 || sep === spec.length - 1) {
        throw new Error(`Invalid --scope value "${spec}" (expected <name>:<dir>)`);
      }
      const name = spec.slice(0, sep).trim();
      const dir = spec.slice(sep + 1).trim();
      if (!SCOPE_NAME_RE.test(name)) {
        throw new Error(`Invalid scope name "${name}"`);
      }
      if (
        !SCOPE_DIR_RE.test(dir) ||
        dir.startsWith("/") ||
        dir.split("/").includes("..")
      ) {
        throw new Error(`Invalid scope directory "${dir}"`);
      }
      scopes.push({ name, dir });
    } else if (arg === "--fail-on-breaking") {
      failOnBreaking = true;
    } else {
      throw new Error(`Unknown argument "${arg}"`);
    }
  }

  if (!GIT_SHA_RE.test(baseSha)) {
    throw new Error(`Invalid or missing --base commit SHA: "${baseSha}"`);
  }
  if (headSha !== "" && !GIT_SHA_RE.test(headSha)) {
    throw new Error(`Invalid --head commit SHA: "${headSha}"`);
  }
  if (scopes.length === 0) {
    scopes.push({ name: "oss", dir: "." });
  }

  return { baseSha, headSha, scopes, failOnBreaking };
}

export function normalizeFindingPath(rawPath, scopeDir) {
  const cleaned = String(rawPath ?? "")
    .replace(/\\/g, "/")
    .replace(/^\.\/+/, "")
    .replace(/^\/+/, "");
  if (!scopeDir || scopeDir === ".") {
    return cleaned;
  }
  const normalizedDir = scopeDir.replace(/\/+$/, "");
  if (cleaned === normalizedDir || cleaned.startsWith(`${normalizedDir}/`)) {
    return cleaned;
  }
  return `${normalizedDir}/${cleaned}`;
}

export function parseBufBreakingJsonOutput(stdout, scope) {
  const findings = [];
  const lines = String(stdout ?? "").split(/\r?\n/);
  for (const rawLine of lines) {
    const trimmed = rawLine.trim();
    if (trimmed === "") {
      continue;
    }
    let parsed;
    try {
      parsed = JSON.parse(trimmed);
    } catch (err) {
      throw new Error(
        `Failed to parse buf breaking JSON line in scope "${scope.name}": ${trimmed} (${err instanceof Error ? err.message : String(err)})`,
      );
    }
    if (!parsed || typeof parsed !== "object" || typeof parsed.message !== "string") {
      throw new Error(
        `Unexpected buf breaking JSON object in scope "${scope.name}": ${trimmed}`,
      );
    }
    const normalizedPath = normalizeFindingPath(parsed.path ?? "", scope.dir);
    const startLine =
      Number.isInteger(parsed.start_line) && parsed.start_line > 0
        ? parsed.start_line
        : 1;
    const startColumn =
      Number.isInteger(parsed.start_column) && parsed.start_column > 0
        ? parsed.start_column
        : 1;
    findings.push({
      scope: scope.name,
      path: normalizedPath,
      startLine,
      startColumn,
      type: String(parsed.type ?? "BREAKING"),
      message: parsed.message.trim(),
    });
  }
  return findings;
}

export function deduplicateAndSortFindings(findings) {
  const seen = new Map();
  for (const item of findings) {
    const key = [
      item.path,
      item.startLine,
      item.startColumn,
      item.type,
      item.message,
    ].join("\0");
    if (!seen.has(key)) {
      seen.set(key, item);
    }
  }
  return [...seen.values()].sort((a, b) => {
    if (a.path !== b.path) return a.path.localeCompare(b.path);
    if (a.startLine !== b.startLine) return a.startLine - b.startLine;
    if (a.startColumn !== b.startColumn) return a.startColumn - b.startColumn;
    if (a.type !== b.type) return a.type.localeCompare(b.type);
    return a.message.localeCompare(b.message);
  });
}

export function runBufBreakingScope(scope, baseSha, { execImpl = execFileSync } = {}) {
  const args = ["breaking"];
  if (scope.dir !== ".") {
    args.push(scope.dir);
  }
  args.push("--error-format=json", "--against");
  if (scope.dir !== ".") {
    args.push(`.git#ref=${baseSha},subdir=${scope.dir}`);
  } else {
    args.push(`.git#ref=${baseSha}`);
  }

  try {
    execImpl("buf", args, {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
      maxBuffer: MAX_BUF_BUFFER_BYTES,
    });
    return [];
  } catch (err) {
    const status = err && typeof err === "object" ? err.status : null;
    const stdout = err && typeof err === "object" ? String(err.stdout ?? "") : "";
    const stderr = err && typeof err === "object" ? String(err.stderr ?? "") : "";
    if (status === 100) {
      const parsed = parseBufBreakingJsonOutput(stdout, scope);
      if (parsed.length === 0) {
        throw new Error(
          `buf breaking exited 100 in scope "${scope.name}" without JSON findings: ${stderr || stdout}`,
        );
      }
      return parsed;
    }
    throw new Error(
      `buf breaking failed in scope "${scope.name}" (exit=${String(status)}): ${stderr || stdout || (err instanceof Error ? err.message : String(err))}`,
    );
  }
}

export function runAllScopes({ baseSha, scopes, execImpl = execFileSync }) {
  const all = [];
  for (const scope of scopes) {
    all.push(...runBufBreakingScope(scope, baseSha, { execImpl }));
  }
  return deduplicateAndSortFindings(all);
}

function escapeAnnotationData(value) {
  return String(value ?? "")
    .replace(/%/g, "%25")
    .replace(/\r/g, "%0D")
    .replace(/\n/g, "%0A");
}

function escapeAnnotationProp(value) {
  return escapeAnnotationData(value)
    .replace(/:/g, "%3A")
    .replace(/,/g, "%2C");
}

export function formatGitHubAnnotation(finding, { failOnBreaking = false } = {}) {
  const level = failOnBreaking ? "error" : "warning";
  const props = [];
  if (finding.path) {
    props.push(`file=${escapeAnnotationProp(finding.path)}`);
    props.push(`line=${finding.startLine}`);
    props.push(`col=${finding.startColumn}`);
  }
  props.push(`title=${escapeAnnotationProp(`Protobuf breaking (${finding.type})`)}`);
  return `::${level} ${props.join(",")}::${escapeAnnotationData(finding.message)}`;
}

function escapeMarkdownTableCell(value) {
  return String(value ?? "")
    .replace(/\\/g, "\\\\")
    .replace(/\|/g, "\\|")
    .replace(/\r?\n/g, " ");
}

function encodePathForGitHubUrl(filePath) {
  return filePath
    .split("/")
    .map((segment) => encodeURIComponent(segment))
    .join("/");
}

function formatLocationCell(finding, { repository = "", headSha = "", serverUrl = "https://github.com" }) {
  const label = finding.path ? `${finding.path}:${finding.startLine}` : "(workspace)";
  if (!finding.path || !REPO_SLUG_RE.test(repository) || !GIT_SHA_RE.test(headSha)) {
    return `\`${escapeMarkdownTableCell(label)}\``;
  }
  const baseUrl = String(serverUrl || "https://github.com").replace(/\/+$/, "");
  const href = `${baseUrl}/${repository}/blob/${headSha}/${encodePathForGitHubUrl(finding.path)}#L${finding.startLine}`;
  return `[\`${escapeMarkdownTableCell(label)}\`](${href})`;
}

export function renderCommentBody({
  findings,
  baseSha,
  headSha = "",
  repository = "",
  serverUrl = "https://github.com",
  failOnBreaking = false,
}) {
  const shortBase = baseSha.slice(0, 7);
  const shortHead = headSha ? headSha.slice(0, 7) : "HEAD";
  const modeNote = failOnBreaking
    ? "Blocking mode is active; resolve the breaking changes before merging."
    : "Pre-GA advisory mode is active (non-blocking); verify these contract changes are intentional and all callers are updated together.";

  const headerLines = [
    COMMENT_MARKER,
    `### Protobuf Breaking Contract Changes (${findings.length} found)`,
    "",
    `> Compared \`${shortBase}\` → \`${shortHead}\` (\`buf breaking\` \`FILE\` rules). ${modeNote}`,
    "",
    "| File & Line | Rule | Message |",
    "| --- | --- | --- |",
  ];

  const rows = [];
  let length = headerLines.join("\n").length;
  let renderedCount = 0;

  for (const finding of findings) {
    if (renderedCount >= MAX_COMMENT_ROWS) {
      break;
    }
    const loc = formatLocationCell(finding, { repository, headSha, serverUrl });
    const row = `| ${loc} | \`${escapeMarkdownTableCell(finding.type)}\` | ${escapeMarkdownTableCell(finding.message)} |`;
    if (length + row.length + 256 > MAX_COMMENT_LENGTH) {
      break;
    }
    rows.push(row);
    length += row.length + 1;
    renderedCount += 1;
  }

  const lines = [...headerLines, ...rows];
  const omitted = findings.length - renderedCount;
  if (omitted > 0) {
    lines.push("", `> ${omitted} additional finding(s) omitted; check the Actions log and Step Summary for the full list.`);
  }
  return lines.join("\n");
}

export function renderStepSummary({
  findings,
  baseSha,
  headSha = "",
  repository = "",
  serverUrl = "https://github.com",
  failOnBreaking = false,
}) {
  if (findings.length === 0) {
    const shortBase = baseSha.slice(0, 7);
    const shortHead = headSha ? headSha.slice(0, 7) : "HEAD";
    return `### Protobuf Breaking Check\n\nNo breaking changes detected (\`${shortBase}\` → \`${shortHead}\`).\n`;
  }
  const body = renderCommentBody({
    findings,
    baseSha,
    headSha,
    repository,
    serverUrl,
    failOnBreaking,
  });
  return `${body.replace(`${COMMENT_MARKER}\n`, "")}\n`;
}

async function githubRequest(fetchImpl, apiBaseUrl, token, method, apiPath, body) {
  const url = `${apiBaseUrl.replace(/\/+$/, "")}${apiPath}`;
  const headers = {
    Accept: "application/vnd.github+json",
    Authorization: `Bearer ${token}`,
    "User-Agent": "memoh-proto-breaking",
    "X-GitHub-Api-Version": "2022-11-28",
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
  return { ok: resp.ok, status: resp.status, data };
}

export async function syncPullRequestComment({
  token,
  repository,
  prNumber,
  body,
  apiBaseUrl = "https://api.github.com",
  fetchImpl = globalThis.fetch,
}) {
  if (!token) {
    throw new Error("GITHUB_TOKEN is required to sync PR comment");
  }
  if (!REPO_SLUG_RE.test(repository)) {
    throw new Error(`Invalid GITHUB_REPOSITORY "${repository}"`);
  }
  const prStr = String(prNumber ?? "").trim();
  if (!PR_NUM_RE.test(prStr)) {
    throw new Error(`Invalid PR_NUMBER "${prStr}"`);
  }

  const existing = [];
  for (let page = 1; page <= MAX_COMMENT_PAGES; page += 1) {
    const resp = await githubRequest(
      fetchImpl,
      apiBaseUrl,
      token,
      "GET",
      `/repos/${repository}/issues/${prStr}/comments?per_page=100&page=${page}`,
    );
    if (!resp.ok || !Array.isArray(resp.data)) {
      throw new Error(
        `Failed to list comments on PR #${prStr} (page ${page}): HTTP ${resp.status} ${JSON.stringify(resp.data)}`,
      );
    }
    for (const comment of resp.data) {
      if (
        comment &&
        comment.user?.type === "Bot" &&
        typeof comment.body === "string" &&
        comment.body.includes(COMMENT_MARKER)
      ) {
        existing.push(comment);
      }
    }
    if (resp.data.length < 100) {
      break;
    }
  }

  if (body === null) {
    if (existing.length === 0) {
      return { action: "none", commentIds: [] };
    }
    const deleted = [];
    for (const comment of existing) {
      const delResp = await githubRequest(
        fetchImpl,
        apiBaseUrl,
        token,
        "DELETE",
        `/repos/${repository}/issues/comments/${comment.id}`,
      );
      if (!delResp.ok && delResp.status !== 404) {
        throw new Error(
          `Failed to delete stale Protobuf breaking comment ${comment.id} on PR #${prStr}: HTTP ${delResp.status} ${JSON.stringify(delResp.data)}`,
        );
      }
      deleted.push(comment.id);
    }
    return { action: "deleted", commentIds: deleted };
  }

  if (existing.length > 0) {
    const [primary, ...duplicates] = existing;
    let action = "unchanged";
    if (primary.body !== body) {
      const patchResp = await githubRequest(
        fetchImpl,
        apiBaseUrl,
        token,
        "PATCH",
        `/repos/${repository}/issues/comments/${primary.id}`,
        { body },
      );
      if (!patchResp.ok) {
        throw new Error(
          `Failed to update Protobuf breaking comment ${primary.id} on PR #${prStr}: HTTP ${patchResp.status} ${JSON.stringify(patchResp.data)}`,
        );
      }
      action = "updated";
    }
    for (const dup of duplicates) {
      const delResp = await githubRequest(
        fetchImpl,
        apiBaseUrl,
        token,
        "DELETE",
        `/repos/${repository}/issues/comments/${dup.id}`,
      );
      if (!delResp.ok && delResp.status !== 404) {
        throw new Error(
          `Failed to delete duplicate Protobuf breaking comment ${dup.id} on PR #${prStr}: HTTP ${delResp.status} ${JSON.stringify(delResp.data)}`,
        );
      }
    }
    return { action, commentIds: [primary.id] };
  }

  const createResp = await githubRequest(
    fetchImpl,
    apiBaseUrl,
    token,
    "POST",
    `/repos/${repository}/issues/${prStr}/comments`,
    { body },
  );
  if (!createResp.ok) {
    throw new Error(
      `Failed to create Protobuf breaking comment on PR #${prStr}: HTTP ${createResp.status} ${JSON.stringify(createResp.data)}`,
    );
  }
  return { action: "created", commentIds: [createResp.data?.id] };
}

async function main() {
  const parsed = parseArgs(process.argv.slice(2));
  const repository = process.env.GITHUB_REPOSITORY ?? "";
  const serverUrl = process.env.GITHUB_SERVER_URL || "https://github.com";
  const prNumber = process.env.PR_NUMBER ?? "";
  const token = process.env.GITHUB_TOKEN ?? "";
  const canComment = process.env.CAN_COMMENT === "true";
  const summaryFile = process.env.GITHUB_STEP_SUMMARY ?? "";

  const findings = runAllScopes({
    baseSha: parsed.baseSha,
    scopes: parsed.scopes,
  });

  for (const finding of findings) {
    console.log(
      formatGitHubAnnotation(finding, { failOnBreaking: parsed.failOnBreaking }),
    );
  }

  if (summaryFile) {
    fs.appendFileSync(
      summaryFile,
      `\n${renderStepSummary({
        findings,
        baseSha: parsed.baseSha,
        headSha: parsed.headSha,
        repository,
        serverUrl,
        failOnBreaking: parsed.failOnBreaking,
      })}`,
    );
  }

  let commentAction = "skipped";
  if (canComment && token && repository && prNumber) {
    const body =
      findings.length > 0
        ? renderCommentBody({
            findings,
            baseSha: parsed.baseSha,
            headSha: parsed.headSha,
            repository,
            serverUrl,
            failOnBreaking: parsed.failOnBreaking,
          })
        : null;
    const syncRes = await syncPullRequestComment({
      token,
      repository,
      prNumber,
      body,
      apiBaseUrl: process.env.GITHUB_API_URL || "https://api.github.com",
    });
    commentAction = syncRes.action;
  }

  console.log(
    `[ok] proto-breaking: findings=${findings.length} comment=${commentAction} mode=${parsed.failOnBreaking ? "blocking" : "advisory"}`,
  );

  if (parsed.failOnBreaking && findings.length > 0) {
    process.exit(1);
  }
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
