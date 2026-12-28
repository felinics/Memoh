#!/usr/bin/env node
// Escape-hatch diff-guard for PRs (Memoh OSS).
// Fails on newly added unjustified lint/type/test suppressions and highlights
// justified high-sensitivity //nolint directives and touched high-risk paths.

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

export const DEFAULT_EXCLUDED_FILES = new Set([
  ".github/scripts/pr-diff-guard.mjs",
  ".github/scripts/pr-diff-guard.test.mjs",
]);

export const HIGH_SENSITIVITY_LINTERS = new Set([
  "gosec",
  "errcheck",
  "noctx",
  "bodyclose",
  "rowserrcheck",
  "sqlclosecheck",
  "forbidigo",
  "sloglint",
]);

export const DEFAULT_HIGH_RISK_PATTERNS = [
  "server/db/migrations/**",
  "server/db/agentevents/migrations/**",
  "server/db/agentevents/migrationlint.json",
  "server/db/agentevents/roles/init-roles.sql",
  "deploy/postgres/init-agent-events-roles.sh",
  "server/policy/**",
  ".golangci.yml",
  ".github/workflows/**",
  "server/domains/iam/**",
];

const JS_TS_EXT_RE = /\.(?:[cm]?[jt]sx?|vue|svelte)$/i;
const GO_TEST_HELPER_PATH_RE = /(?:^|\/)(?:[a-z0-9_]*test|harness)\/[^/]+\.go$/;
const GO_TEST_SKIP_RE = /(?:^|[^A-Za-z0-9_.])(?:t|tb|b)\.Skip(?:f|Now)?\s*\(/;
const GO_TEST_SKIP_PREFIX_RE = /(^|[^A-Za-z0-9_.])(?:t|tb|b)\.Skip(?:f|Now)?\s*\(/;
const TESTING_SHORT_RE = /\btesting\.Short\s*\(\s*\)/;
const NEGATED_TESTING_SHORT_RE = /!\s*testing\.Short\s*\(\s*\)/;

const VALID_SKIP_GUARD_PATTERNS = [
  /\b(?:require|check)(?:Postgres|PgBouncer|PG|Redis|Integration)\w*\b/i,
];

const VALID_SKIP_HELPER_FUNC_RE =
  /\bfunc\s+(?:\([^)]*\)\s*)?(?:[Rr]equire|[Ss]kip(?:If|Unless)?)(?:Postgres|PgBouncer|PG|Redis|Integration)\w*\s*\(/;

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

function unquoteGitPath(raw) {
  const trimmed = raw.trim();
  if (trimmed.startsWith('"') && trimmed.endsWith('"')) {
    return trimmed
      .slice(1, -1)
      .replace(/\\"/g, '"')
      .replace(/\\\\/g, "\\");
  }
  return trimmed;
}

const NOSEC_DIRECTIVE_RE = /(#nosec|\bgosec:disable)(.*)$/i;
const NOSEC_RULE_ID_RE = /^G\d{3}$/;
const REASON_TEXT_RE = /[a-z0-9\u4e00-\u9fff]{2,}/i;

function scanGoLineComments(
  line,
  initialState = { inBlock: false, inRaw: false },
) {
  const comments = [];
  let inBlock = Boolean(initialState.inBlock);
  let inRaw = Boolean(initialState.inRaw);
  let inDouble = false;
  let inRune = false;

  for (let i = 0; i < line.length; i += 1) {
    const ch = line[i];
    const next = line[i + 1];

    if (inBlock) {
      const end = line.indexOf("*/", i);
      if (end === -1) {
        comments.push({
          kind: "block",
          raw: line.slice(i),
          body: line.slice(i),
        });
        break;
      }
      comments.push({
        kind: "block",
        raw: line.slice(i, end + 2),
        body: line.slice(i, end),
      });
      inBlock = false;
      i = end + 1;
      continue;
    }

    if (inDouble) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === '"') {
        inDouble = false;
      }
      continue;
    }
    if (inRune) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === "'") {
        inRune = false;
      }
      continue;
    }
    if (inRaw) {
      if (ch === "`") {
        inRaw = false;
      }
      continue;
    }

    if (ch === '"') {
      inDouble = true;
    } else if (ch === "'") {
      inRune = true;
    } else if (ch === "`") {
      inRaw = true;
    } else if (ch === "/" && next === "*") {
      const end = line.indexOf("*/", i + 2);
      if (end === -1) {
        comments.push({
          kind: "block",
          raw: line.slice(i),
          body: line.slice(i + 2),
        });
        inBlock = true;
        break;
      }
      comments.push({
        kind: "block",
        raw: line.slice(i, end + 2),
        body: line.slice(i + 2, end),
      });
      i = end + 1;
    } else if (ch === "/" && next === "/") {
      comments.push({
        kind: "line",
        raw: line.slice(i),
        body: line.slice(i + 2),
      });
      break;
    }
  }
  return { comments, nextState: { inBlock, inRaw } };
}

function computeGoLineStartStates(lines) {
  const states = new Array(lines.length);
  let state = { inBlock: false, inRaw: false };
  for (let i = 0; i < lines.length; i += 1) {
    states[i] = state;
    state = scanGoLineComments(lines[i], state).nextState;
  }
  return states;
}

function extractGoLineComment(line, initialState) {
  const { comments } = scanGoLineComments(line, initialState);
  const lineComment = comments.find((c) => c.kind === "line");
  return lineComment ? lineComment.raw : "";
}

function stripGoStringsAndComments(line, preserveQuotes = false) {
  let out = "";
  let inDouble = false;
  let inRune = false;
  let inRaw = false;
  let inBlock = false;

  for (let i = 0; i < line.length; i += 1) {
    const ch = line[i];
    const next = line[i + 1];

    if (inBlock) {
      if (ch === "*" && next === "/") {
        inBlock = false;
        i += 1;
      }
      continue;
    }
    if (inDouble) {
      if (preserveQuotes) {
        out += ch;
      }
      if (ch === "\\") {
        if (preserveQuotes && next !== undefined) {
          out += next;
        }
        i += 1;
      } else if (ch === '"') {
        inDouble = false;
      }
      continue;
    }
    if (inRune) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === "'") {
        inRune = false;
      }
      continue;
    }
    if (inRaw) {
      if (ch === "`") {
        inRaw = false;
      }
      continue;
    }

    if (ch === '"') {
      inDouble = true;
      out += preserveQuotes ? '"' : '""';
    } else if (ch === "'") {
      inRune = true;
      out += "''";
    } else if (ch === "`") {
      inRaw = true;
      out += "``";
    } else if (ch === "/" && next === "*") {
      inBlock = true;
      i += 1;
    } else if (ch === "/" && next === "/") {
      break;
    } else {
      out += ch;
    }
  }
  return out;
}

function extractJsComments(line) {
  const comments = [];
  let inSingle = false;
  let inDouble = false;
  let inTemplate = false;

  for (let i = 0; i < line.length; i += 1) {
    const ch = line[i];
    const next = line[i + 1];

    if (inSingle) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === "'") {
        inSingle = false;
      }
      continue;
    }
    if (inDouble) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === '"') {
        inDouble = false;
      }
      continue;
    }
    if (inTemplate) {
      if (ch === "\\") {
        i += 1;
      } else if (ch === "`") {
        inTemplate = false;
      }
      continue;
    }

    if (ch === "'") {
      inSingle = true;
    } else if (ch === '"') {
      inDouble = true;
    } else if (ch === "`") {
      inTemplate = true;
    } else if (ch === "/" && next === "/") {
      comments.push(line.slice(i + 2));
      break;
    } else if (ch === "/" && next === "*") {
      const end = line.indexOf("*/", i + 2);
      if (end === -1) {
        comments.push(line.slice(i + 2));
        break;
      }
      comments.push(line.slice(i + 2, end));
      i = end + 1;
    }
  }
  return comments;
}

function inspectGoNolint(file, lineNum, line, initialState) {
  const comment = extractGoLineComment(line, initialState);
  if (!comment) {
    return { violation: null, highlight: null };
  }

  const match = comment.match(/^\/\/([ \t]*)nolint(?=$|[: \t/])(.*)$/i);
  if (!match) {
    return { violation: null, highlight: null };
  }

  const leadingSpace = match[1];
  const rest = match[2];

  if (leadingSpace.length > 0) {
    return {
      violation: {
        rule: "nolint-space",
        file,
        line: lineNum,
        message: 'Malformed "// nolint" directive (remove whitespace between // and nolint, specify linter(s), and include "// <reason>").',
        text: line.trim(),
      },
      highlight: null,
    };
  }

  if (!rest.startsWith(":")) {
    return {
      violation: {
        rule: "nolint-bare",
        file,
        line: lineNum,
        message: 'Bare //nolint directive is forbidden; name specific linter(s) and include "// <reason>".',
        text: line.trim(),
      },
      highlight: null,
    };
  }

  const afterColon = rest.slice(1);
  const splitMatch = afterColon.match(/^([^\s/]*)(.*)$/);
  const lintersRaw = splitMatch ? splitMatch[1] : "";
  const trailing = splitMatch ? splitMatch[2] : "";

  if (!lintersRaw) {
    return {
      violation: {
        rule: "nolint-bare",
        file,
        line: lineNum,
        message: 'Bare //nolint: directive is missing specific linter name(s) and "// <reason>".',
        text: line.trim(),
      },
      highlight: null,
    };
  }

  const linters = lintersRaw.split(",");
  for (const rawLinter of linters) {
    const linter = rawLinter.trim().toLowerCase();
    if (!linter || !/^[a-z0-9_-]+$/.test(linter)) {
      return {
        violation: {
          rule: "nolint-invalid",
          file,
          line: lineNum,
          message: `Invalid //nolint linter specification "${lintersRaw}".`,
          text: line.trim(),
        },
        highlight: null,
      };
    }
    if (linter === "all") {
      return {
        violation: {
          rule: "nolint-all",
          file,
          line: lineNum,
          message: '//nolint:all is forbidden; name specific linter(s) and include "// <reason>".',
          text: line.trim(),
        },
        highlight: null,
      };
    }
  }

  if (!/^[ \t]*\/\/[ \t]*\S/.test(trailing)) {
    return {
      violation: {
        rule: "nolint-missing-reason",
        file,
        line: lineNum,
        message: `//nolint:${lintersRaw} must include an inline "// <reason>" explanation.`,
        text: line.trim(),
      },
      highlight: null,
    };
  }

  const sensitive = linters
    .map((l) => l.trim().toLowerCase())
    .filter((l) => HIGH_SENSITIVITY_LINTERS.has(l));

  if (sensitive.length > 0) {
    return {
      violation: null,
      highlight: {
        file,
        line: lineNum,
        linters: [...new Set(sensitive)],
        text: line.trim(),
      },
    };
  }

  return { violation: null, highlight: null };
}

function inspectGoNosec(file, lineNum, line, initialState) {
  const { comments } = scanGoLineComments(line, initialState);
  const violations = [];
  const highlights = [];

  for (const comment of comments) {
    const match = comment.body.match(NOSEC_DIRECTIVE_RE);
    if (!match) {
      continue;
    }

    const directive = match[1];
    const after = match[2].replace(/^:/, "").trim();
    const sepMatch = after.match(/(?:^|\s)--(?:\s|$)|\/\//);
    let rulesPart = "";
    let reasonPart = "";

    if (sepMatch && sepMatch.index !== undefined) {
      rulesPart = after.slice(0, sepMatch.index).trim();
      reasonPart = after.slice(sepMatch.index + sepMatch[0].length).trim();
    } else {
      rulesPart = after;
      reasonPart = "";
    }

    const ruleTokens = rulesPart
      .split(/[\s,]+/)
      .map((s) => s.trim())
      .filter(Boolean);

    if (ruleTokens.length === 0) {
      violations.push({
        rule: "nosec-bare",
        file,
        line: lineNum,
        message: `Bare ${directive} directive is forbidden; specify exact uppercase gosec rule ID(s) (e.g. G101) and include "-- <reason>".`,
        text: line.trim(),
      });
      continue;
    }

    const invalidRule = ruleTokens.find((tok) => !NOSEC_RULE_ID_RE.test(tok));
    if (invalidRule) {
      violations.push({
        rule: "nosec-invalid",
        file,
        line: lineNum,
        message: `Invalid ${directive} rule specification "${rulesPart}"; specify exact uppercase gosec rule ID(s) (e.g. G101) and include "-- <reason>".`,
        text: line.trim(),
      });
      continue;
    }

    if (!sepMatch || !REASON_TEXT_RE.test(reasonPart)) {
      violations.push({
        rule: "nosec-missing-reason",
        file,
        line: lineNum,
        message: `${directive} ${ruleTokens.join(",")} must include an inline "-- <reason>" (or "// <reason>") explanation.`,
        text: line.trim(),
      });
      continue;
    }

    highlights.push({
      file,
      line: lineNum,
      linters: ["gosec"],
      text: line.trim(),
    });
  }

  return { violations, highlights };
}

function pushNolintHighlight(list, item) {
  const existing = list.find(
    (entry) => entry.file === item.file && entry.line === item.line,
  );
  if (!existing) {
    list.push({ ...item, linters: [...new Set(item.linters)] });
    return;
  }
  existing.linters = [...new Set([...existing.linters, ...item.linters])];
}

function inspectJsTsLine(file, lineNum, line) {
  const comments = extractJsComments(line);
  const violations = [];

  for (const rawComment of comments) {
    const eslintMatch = rawComment.match(/\beslint-disable(?:-(?:next-)?line)?\b(.*)$/);
    if (eslintMatch) {
      const after = eslintMatch[1].trim();
      const sepMatch = after.match(/(?:^|\s)--(?:\s|$)|\/\//);
      let rulesPart = "";
      let reasonPart = "";

      if (sepMatch && sepMatch.index !== undefined) {
        rulesPart = after.slice(0, sepMatch.index).trim();
        reasonPart = after.slice(sepMatch.index + sepMatch[0].length).trim();
      } else {
        rulesPart = after;
        reasonPart = "";
      }

      const ruleTokens = rulesPart
        .split(/[,\s]+/)
        .map((s) => s.trim())
        .filter(Boolean);

      const hasValidRules =
        ruleTokens.length > 0 &&
        ruleTokens.every(
          (tok) =>
            tok.toLowerCase() !== "all" &&
            tok !== "*" &&
            /^[@a-z0-9_/-]+$/i.test(tok),
        );
      const hasReason = /[a-z0-9]{2,}/i.test(reasonPart);

      if (!hasValidRules || !hasReason) {
        violations.push({
          rule: "eslint-disable",
          file,
          line: lineNum,
          message:
            'Unjustified eslint-disable directive; specify exact rule name(s) and a "-- <reason>" justification.',
          text: line.trim(),
        });
      }
    }

    const tsMatch = rawComment.match(/(@ts-(?:ignore|expect-error))\b(.*)$/);
    if (tsMatch) {
      const directive = tsMatch[1];
      const reason = tsMatch[2].replace(/^[\s:-]+/, "").trim();
      if (!/[a-z0-9]{2,}/i.test(reason)) {
        violations.push({
          rule: directive.slice(1),
          file,
          line: lineNum,
          message: `Unjustified ${directive} directive requires an inline reason.`,
          text: line.trim(),
        });
      }
    }
  }

  return violations;
}

function isGoTestFile(filePath) {
  const normalized = filePath.replace(/\\/g, "/");
  return (
    normalized.endsWith("_test.go") || GO_TEST_HELPER_PATH_RE.test(normalized)
  );
}

function isDomainGoFile(filePath) {
  const normalized = filePath.replace(/\\/g, "/").replace(/^\/+/, "");
  return /^server\/domains\//.test(normalized);
}

function matchesSkipGuardText(text, file = "") {
  if (
    !isDomainGoFile(file) &&
    TESTING_SHORT_RE.test(text) &&
    !NEGATED_TESTING_SHORT_RE.test(text)
  ) {
    return true;
  }
  return VALID_SKIP_GUARD_PATTERNS.some((re) => re.test(text));
}

function extractHeaderBeforeBrace(codeNoStr, openIdx) {
  const openBraces = [];
  let start = 0;
  let parenDepth = 0;

  for (let p = 0; p < openIdx; p += 1) {
    const ch = codeNoStr[p];
    if (ch === "(") {
      parenDepth += 1;
    } else if (ch === ")") {
      if (parenDepth > 0) {
        parenDepth -= 1;
      }
    } else if (ch === ";" && parenDepth === 0 && openBraces.length === 0) {
      start = p + 1;
    } else if (ch === "{" && parenDepth === 0) {
      openBraces.push(p);
    } else if (ch === "}" && parenDepth === 0) {
      if (openBraces.length > 0) {
        openBraces.pop();
        if (
          openBraces.length === 0 &&
          /^\s*else\b/.test(codeNoStr.slice(p + 1, openIdx))
        ) {
          start = p + 1;
        }
      } else {
        start = p + 1;
      }
    }
  }

  if (openBraces.length > 0) {
    start = Math.max(start, openBraces[openBraces.length - 1] + 1);
  }

  return {
    header: codeNoStr.slice(start, openIdx),
    hasPriorBoundary: start > 0,
  };
}

function hasValidSkipContext(file, line, precedingLines) {
  const codeLine = stripGoStringsAndComments(line, false);
  const skipMatch = codeLine.match(GO_TEST_SKIP_PREFIX_RE);
  const prefixEnd = skipMatch
    ? (skipMatch.index ?? 0) + skipMatch[1].length
    : 0;
  const scanLines = precedingLines.map((raw) =>
    stripGoStringsAndComments(raw, false),
  );
  if (prefixEnd > 0) {
    scanLines.push(codeLine.slice(0, prefixEnd));
  }

  let braceDepth = 0;
  for (let i = scanLines.length - 1; i >= 0; i -= 1) {
    const codeNoStr = scanLines[i];

    for (let j = codeNoStr.length - 1; j >= 0; j -= 1) {
      const ch = codeNoStr[j];
      if (ch === "}") {
        braceDepth += 1;
      } else if (ch === "{") {
        braceDepth -= 1;
        if (braceDepth < 0) {
          const { header: lineHeader, hasPriorBoundary } =
            extractHeaderBeforeBrace(codeNoStr, j);
          const headerParts = [lineHeader];
          if (!hasPriorBoundary) {
            let k = i - 1;
            while (
              k >= 0 &&
              i - k <= 4 &&
              !/\b(?:if|func)\b/.test(headerParts[0])
            ) {
              const prevCode = scanLines[k].trim();
              if (!prevCode || /[;{}]$/.test(prevCode)) {
                break;
              }
              headerParts.unshift(prevCode);
              k -= 1;
            }
          }
          const header = headerParts.join(" ");

          if (/\bif\b/.test(header) && matchesSkipGuardText(header, file)) {
            return true;
          }
          if (VALID_SKIP_HELPER_FUNC_RE.test(header)) {
            return true;
          }
          if (/^\s*func\b/.test(header)) {
            return false;
          }
          braceDepth = 0;
        }
      }
    }
  }

  return false;
}

function inspectGoTestSkip(file, lineNum, line, precedingLines) {
  const codeOnly = stripGoStringsAndComments(line, false);
  if (!GO_TEST_SKIP_RE.test(codeOnly)) {
    return null;
  }

  if (hasValidSkipContext(file, line, precedingLines)) {
    return null;
  }

  return {
    rule: "bare-test-skip",
    file,
    line: lineNum,
    message: isDomainGoFile(file)
      ? "Raw testing.Short() or bare t.Skip/t.Skipf/t.SkipNow is forbidden in server/domains/**; gate integration tests with dbtest.RequirePostgres, dbtest.RequirePgBouncer, or redistest.RequireRedis."
      : "Bare t.Skip/t.Skipf/t.SkipNow added outside a testing.Short() or integration availability guard.",
    text: line.trim(),
  };
}

export function analyzeDiff(diffText, options = {}) {
  const excludedFiles = options.excludedFiles ?? DEFAULT_EXCLUDED_FILES;
  const highRiskPatterns = options.highRiskPatterns ?? DEFAULT_HIGH_RISK_PATTERNS;
  const readFileLines = options.readFileLines ?? null;

  const violations = [];
  const nolintHighlights = [];
  const touchedFilesSet = new Set();
  const fileLinesCache = new Map();
  const goLexStatesCache = new Map();

  function getFileLines(filePath) {
    if (!readFileLines) {
      return null;
    }
    if (!fileLinesCache.has(filePath)) {
      fileLinesCache.set(filePath, readFileLines(filePath));
    }
    return fileLinesCache.get(filePath);
  }

  function getGoLexState(filePath, lineNum, fallbackState) {
    const diskLines = getFileLines(filePath);
    if (Array.isArray(diskLines) && lineNum >= 1 && lineNum <= diskLines.length) {
      if (!goLexStatesCache.has(filePath)) {
        goLexStatesCache.set(filePath, computeGoLineStartStates(diskLines));
      }
      return goLexStatesCache.get(filePath)[lineNum - 1];
    }
    return fallbackState;
  }

  let currentFile = "";
  let currentLine = 0;
  let hunkAddedLines = [];
  let hunkGoLexState = { inBlock: false, inRaw: false };

  const lines = diffText.split(/\r?\n/);
  for (const rawLine of lines) {
    if (rawLine.startsWith("diff --git ")) {
      currentFile = "";
      currentLine = 0;
      hunkAddedLines = [];
      hunkGoLexState = { inBlock: false, inRaw: false };
      const m = rawLine.match(/^diff --git ("[^"]+"|\S+) ("[^"]+"|\S+)$/);
      if (m) {
        const aPath = unquoteGitPath(m[1]).replace(/^a\//, "");
        const bPath = unquoteGitPath(m[2]).replace(/^b\//, "");
        if (aPath && aPath !== "/dev/null") {
          touchedFilesSet.add(aPath);
        }
        if (bPath && bPath !== "/dev/null") {
          touchedFilesSet.add(bPath);
        }
      }
      continue;
    }

    if (rawLine.startsWith("--- ")) {
      const oldPath = unquoteGitPath(rawLine.slice(4));
      if (oldPath !== "/dev/null") {
        touchedFilesSet.add(oldPath.replace(/^a\//, ""));
      }
      continue;
    }

    if (rawLine.startsWith("+++ ")) {
      const newPath = unquoteGitPath(rawLine.slice(4));
      if (newPath === "/dev/null") {
        currentFile = "";
      } else {
        currentFile = newPath.replace(/^b\//, "");
        touchedFilesSet.add(currentFile);
      }
      currentLine = 0;
      hunkAddedLines = [];
      hunkGoLexState = { inBlock: false, inRaw: false };
      continue;
    }

    if (rawLine.startsWith("@@ ")) {
      const m = rawLine.match(/^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      currentLine = m ? Number.parseInt(m[1], 10) : 0;
      hunkAddedLines = [];
      hunkGoLexState = { inBlock: false, inRaw: false };
      continue;
    }

    if (!currentFile || currentLine <= 0) {
      continue;
    }

    if (rawLine.startsWith("+") && !rawLine.startsWith("+++")) {
      const addedLine = rawLine.slice(1);
      const lineNum = currentLine;
      currentLine += 1;

      const goLexState = currentFile.endsWith(".go")
        ? getGoLexState(currentFile, lineNum, hunkGoLexState)
        : null;

      if (!excludedFiles.has(currentFile)) {
        if (currentFile.endsWith(".go")) {
          const { violation, highlight } = inspectGoNolint(
            currentFile,
            lineNum,
            addedLine,
            goLexState,
          );
          if (violation) {
            violations.push(violation);
          }
          if (highlight) {
            pushNolintHighlight(nolintHighlights, highlight);
          }

          const nosecResult = inspectGoNosec(
            currentFile,
            lineNum,
            addedLine,
            goLexState,
          );
          if (nosecResult.violations.length > 0) {
            violations.push(...nosecResult.violations);
          }
          for (const h of nosecResult.highlights) {
            pushNolintHighlight(nolintHighlights, h);
          }

          if (isGoTestFile(currentFile)) {
            const diskLines = getFileLines(currentFile);
            let precedingLines;
            if (Array.isArray(diskLines) && lineNum - 1 <= diskLines.length) {
              const start = Math.max(0, lineNum - 1 - 40);
              precedingLines = diskLines.slice(start, lineNum - 1);
            } else {
              precedingLines = hunkAddedLines;
            }
            const skipViolation = inspectGoTestSkip(
              currentFile,
              lineNum,
              addedLine,
              precedingLines,
            );
            if (skipViolation) {
              violations.push(skipViolation);
            }
          }
        } else if (JS_TS_EXT_RE.test(currentFile)) {
          violations.push(...inspectJsTsLine(currentFile, lineNum, addedLine));
        }
      }

      hunkAddedLines.push(addedLine);
      if (currentFile.endsWith(".go")) {
        hunkGoLexState = scanGoLineComments(addedLine, goLexState).nextState;
      }
    } else if (rawLine.startsWith(" ")) {
      const contextLine = rawLine.slice(1);
      currentLine += 1;
      hunkAddedLines.push(contextLine);
      if (currentFile.endsWith(".go")) {
        hunkGoLexState = scanGoLineComments(contextLine, hunkGoLexState).nextState;
      }
    }
  }

  const highRiskFiles = [...touchedFilesSet]
    .filter((file) => matchesAnyGlob(file, highRiskPatterns))
    .sort();

  return {
    violations,
    highlights: {
      nolint: nolintHighlights,
      highRiskFiles,
    },
    touchedFiles: [...touchedFilesSet].sort(),
  };
}

export function formatStepSummary(result) {
  const lines = [];
  const hasViolations = result.violations.length > 0;
  const hasHighlights =
    result.highlights.nolint.length > 0 ||
    result.highlights.highRiskFiles.length > 0;

  if (!hasViolations && !hasHighlights) {
    return "";
  }

  if (hasViolations) {
    lines.push("## Escape-Hatch Diff-Guard: Blocked");
    lines.push("");
    lines.push(
      `Found **${result.violations.length}** disallowed escape-hatch addition(s):`,
    );
    lines.push("");
    for (const v of result.violations) {
      lines.push(`- \`${v.file}:${v.line}\` (\`${v.rule}\`): ${v.message}`);
    }
    lines.push("");
  } else {
    lines.push("## Escape-Hatch Diff-Guard: Reviewer Highlights");
    lines.push("");
  }

  if (result.highlights.nolint.length > 0) {
    lines.push("### Justified High-Sensitivity `//nolint` / `#nosec` Additions");
    lines.push("");
    for (const item of result.highlights.nolint) {
      lines.push(
        `- \`${item.file}:${item.line}\` (\`${item.linters.join(", ")}\`): \`${item.text.replace(/`/g, "'")}\``,
      );
    }
    lines.push("");
  }

  if (result.highlights.highRiskFiles.length > 0) {
    lines.push("### Touched High-Risk Paths");
    lines.push("");
    for (const file of result.highlights.highRiskFiles) {
      lines.push(`- \`${file}\``);
    }
    lines.push("");
  }

  return `${lines.join("\n")}\n`;
}

function parseArgs(argv) {
  const args = {
    base: "",
    head: "HEAD",
    summaryFile: process.env.GITHUB_STEP_SUMMARY || "",
    repoRoot: process.cwd(),
  };
  for (let i = 0; i < argv.length; i += 1) {
    const flag = argv[i];
    if (flag === "--base") {
      args.base = argv[++i] ?? "";
    } else if (flag === "--head") {
      args.head = argv[++i] ?? "HEAD";
    } else if (flag === "--summary-file") {
      args.summaryFile = argv[++i] ?? "";
    } else if (flag === "--repo-root") {
      args.repoRoot = argv[++i] ?? process.cwd();
    } else {
      throw new Error(`Unknown argument: ${flag}`);
    }
  }
  return args;
}

function main() {
  const args = parseArgs(process.argv.slice(2));
  if (!args.base) {
    console.error("::error::pr-diff-guard requires --base <sha>");
    process.exit(1);
  }

  const diffText = execFileSync(
    "git",
    ["diff", "--unified=0", "--no-color", `${args.base}...${args.head}`],
    {
      cwd: args.repoRoot,
      encoding: "utf8",
      maxBuffer: 64 * 1024 * 1024,
    },
  );

  const readFileLines = (relPath) => {
    const absPath = path.resolve(args.repoRoot, relPath);
    if (!fs.existsSync(absPath)) {
      return null;
    }
    return fs.readFileSync(absPath, "utf8").split(/\r?\n/);
  };

  const result = analyzeDiff(diffText, { readFileLines });
  const summary = formatStepSummary(result);

  if (summary && args.summaryFile) {
    fs.appendFileSync(args.summaryFile, summary, "utf8");
  }

  if (result.violations.length > 0) {
    for (const v of result.violations) {
      console.error(`::error file=${v.file},line=${v.line}::${v.message}`);
    }
    process.exit(1);
  }

  console.log(
    `[ok] pr-diff-guard: 0 violations, ${result.highlights.nolint.length} high-sensitivity //nolint highlight(s), ${result.highlights.highRiskFiles.length} high-risk path(s).`,
  );
}

if (
  process.argv[1] &&
  import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href
) {
  main();
}
