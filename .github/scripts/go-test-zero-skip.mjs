#!/usr/bin/env node
// Runs or inspects `go test -json` streams and enforces zero skipped tests and
// zero accidentally empty test packages when MEMOH_REQUIRE_INTEGRATION=1.

import { spawn } from "node:child_process";
import fs from "node:fs";
import { pathToFileURL } from "node:url";

export const NO_TEST_FILES_RE = /^\?\s+\S+\s+\[no test files\]\r?\n?$/;
export const NO_TESTS_TO_RUN_RE =
  /\[no tests to run\]|testing:\s+warning:\s+no tests to run/;
export const PKG_SUMMARY_LINE_RE = /^(?:ok|FAIL|\?)\s+\S/;

const DEFAULT_MAX_BUFFERED_LINES = 200;

export function injectGoTestJsonFlag(cmdArgs) {
  if (!Array.isArray(cmdArgs) || cmdArgs.length === 0) {
    throw new Error("command arguments must not be empty");
  }
  const out = [...cmdArgs];
  if (out[0] !== "go" || out[1] !== "test") {
    return out;
  }

  let hasJsonFlag = false;
  for (let i = 2; i < out.length; i += 1) {
    const arg = out[i];
    if (arg === "--") {
      break;
    }
    if (arg === "-json" || arg === "--json" || arg === "-json=true" || arg === "--json=true") {
      hasJsonFlag = true;
      break;
    }
    if (arg === "-json=false" || arg === "--json=false") {
      throw new Error("go test -json cannot be disabled under go-test-zero-skip");
    }
  }

  if (!hasJsonFlag) {
    out.splice(2, 0, "-json");
  }
  return out;
}

function appendBounded(arr, item, maxLen) {
  if (arr.length < maxLen) {
    arr.push(item);
  }
}

export class GoTestJsonAnalyzer {
  constructor(options = {}) {
    this.requireZeroSkip = options.requireZeroSkip ?? true;
    this.onOutput = typeof options.onOutput === "function" ? options.onOutput : null;
    this.maxBufferedLinesPerTest =
      options.maxBufferedLinesPerTest ?? DEFAULT_MAX_BUFFERED_LINES;
    this.maxBufferedLinesPerPkg =
      options.maxBufferedLinesPerPkg ?? DEFAULT_MAX_BUFFERED_LINES;

    this.packages = new Map();
    this.testOutput = new Map();
    this.buildOutput = new Map();
    this.skippedTests = [];
    this.unexpectedSkippedPackages = [];
    this.failedTests = [];
    this.failedPackages = [];
    this.buildFailures = [];
    this.nonJsonLines = [];
    this.totalEvents = 0;
    this._partialLine = "";
  }

  _ensurePackage(pkg) {
    let state = this.packages.get(pkg);
    if (!state) {
      state = {
        pkg,
        started: false,
        noTestFiles: false,
        noTestsToRun: false,
        testsRun: 0,
        testsPassed: 0,
        testsFailed: 0,
        testsSkipped: 0,
        outcome: null,
        pkgOutput: [],
      };
      this.packages.set(pkg, state);
    }
    return state;
  }

  _emit(text) {
    if (this.onOutput && text) {
      this.onOutput(text);
    }
  }

  feedChunk(chunk) {
    const text = this._partialLine + String(chunk);
    const lines = text.split("\n");
    this._partialLine = lines.pop() ?? "";
    for (const line of lines) {
      this.feedLine(line);
    }
  }

  flush() {
    if (this._partialLine.length > 0) {
      const remaining = this._partialLine;
      this._partialLine = "";
      this.feedLine(remaining);
    }
  }

  feedLine(rawLine) {
    const trimmed = String(rawLine).replace(/\r$/, "");
    if (trimmed.length === 0) {
      return;
    }

    let event;
    try {
      event = JSON.parse(trimmed);
    } catch {
      this.nonJsonLines.push(trimmed);
      this._emit(`${trimmed}\n`);
      return;
    }

    if (!event || typeof event !== "object" || Array.isArray(event)) {
      this.nonJsonLines.push(trimmed);
      this._emit(`${trimmed}\n`);
      return;
    }

    this.totalEvents += 1;
    const action = typeof event.Action === "string" ? event.Action : "";
    const pkg = typeof event.Package === "string" ? event.Package : "";
    const testName = typeof event.Test === "string" ? event.Test : "";
    const output = typeof event.Output === "string" ? event.Output : "";

    if (action === "build-output") {
      const importPath =
        typeof event.ImportPath === "string" && event.ImportPath.length > 0
          ? event.ImportPath
          : pkg || "<build>";
      let lines = this.buildOutput.get(importPath);
      if (!lines) {
        lines = [];
        this.buildOutput.set(importPath, lines);
      }
      appendBounded(lines, output, this.maxBufferedLinesPerPkg);
      this._emit(output);
      return;
    }

    if (action === "build-fail") {
      const importPath =
        typeof event.ImportPath === "string" && event.ImportPath.length > 0
          ? event.ImportPath
          : pkg || "<unknown>";
      const lines = this.buildOutput.get(importPath) ?? [];
      this.buildFailures.push({ importPath, output: lines });
      return;
    }

    if (!pkg) {
      return;
    }

    const pkgState = this._ensurePackage(pkg);

    if (testName) {
      const key = `${pkg}\0${testName}`;
      switch (action) {
        case "run":
          pkgState.testsRun += 1;
          break;
        case "output": {
          let lines = this.testOutput.get(key);
          if (!lines) {
            lines = [];
            this.testOutput.set(key, lines);
          }
          appendBounded(lines, output, this.maxBufferedLinesPerTest);
          break;
        }
        case "pass":
          pkgState.testsPassed += 1;
          this.testOutput.delete(key);
          break;
        case "fail": {
          pkgState.testsFailed += 1;
          const lines = this.testOutput.get(key) ?? [];
          this.testOutput.delete(key);
          this.failedTests.push({ pkg, test: testName, output: lines });
          if (lines.length > 0) {
            this._emit(lines.join(""));
          }
          break;
        }
        case "skip": {
          pkgState.testsSkipped += 1;
          const lines = this.testOutput.get(key) ?? [];
          this.testOutput.delete(key);
          this.skippedTests.push({ pkg, test: testName, output: lines });
          if (this.requireZeroSkip && lines.length > 0) {
            this._emit(lines.join(""));
          }
          break;
        }
        default:
          break;
      }
      return;
    }

    switch (action) {
      case "start":
        pkgState.started = true;
        break;
      case "output":
        if (NO_TEST_FILES_RE.test(output)) {
          pkgState.noTestFiles = true;
        }
        if (NO_TESTS_TO_RUN_RE.test(output)) {
          pkgState.noTestsToRun = true;
        }
        if (PKG_SUMMARY_LINE_RE.test(output)) {
          this._emit(output);
        } else {
          appendBounded(pkgState.pkgOutput, output, this.maxBufferedLinesPerPkg);
        }
        break;
      case "pass":
        pkgState.outcome = "pass";
        if (!pkgState.noTestFiles && pkgState.testsRun > 0 && !pkgState.noTestsToRun) {
          pkgState.pkgOutput = [];
        }
        break;
      case "fail":
        pkgState.outcome = "fail";
        this.failedPackages.push({
          pkg,
          reason: "package failed",
          output: pkgState.pkgOutput,
        });
        if (pkgState.testsFailed === 0 && pkgState.pkgOutput.length > 0) {
          this._emit(pkgState.pkgOutput.join(""));
        }
        break;
      case "skip":
        pkgState.outcome = "skip";
        if (!pkgState.noTestFiles) {
          this.unexpectedSkippedPackages.push({
            pkg,
            output: pkgState.pkgOutput,
          });
          if (this.requireZeroSkip && pkgState.pkgOutput.length > 0) {
            this._emit(pkgState.pkgOutput.join(""));
          }
        }
        break;
      default:
        break;
    }
  }

  finalize({ exitCode = 0 } = {}) {
    this.flush();

    const zeroTestPackages = [];
    const incompletePackages = [];
    let packagesTested = 0;
    let packagesNoTestFiles = 0;
    let testsRun = 0;
    let testsPassed = 0;
    let testsFailed = 0;
    let testsSkipped = 0;

    for (const pkgState of this.packages.values()) {
      testsRun += pkgState.testsRun;
      testsPassed += pkgState.testsPassed;
      testsFailed += pkgState.testsFailed;
      testsSkipped += pkgState.testsSkipped;

      if (pkgState.noTestFiles && pkgState.outcome === "skip") {
        packagesNoTestFiles += 1;
        continue;
      }

      if (pkgState.outcome === "pass") {
        if (!pkgState.noTestFiles && (pkgState.testsRun === 0 || pkgState.noTestsToRun)) {
          zeroTestPackages.push({
            pkg: pkgState.pkg,
            reason: pkgState.noTestsToRun
              ? "[no tests to run]"
              : "passed with 0 executed tests",
          });
        } else {
          packagesTested += 1;
        }
      } else if (pkgState.outcome === "fail") {
        packagesTested += 1;
      } else if (pkgState.outcome === null) {
        incompletePackages.push({
          pkg: pkgState.pkg,
          reason: "missing terminal pass/fail/skip event",
        });
      }
    }

    const violations = [];
    if (exitCode !== 0) {
      violations.push(`go test exited with status ${exitCode}`);
    }
    if (this.totalEvents === 0) {
      violations.push("go test -json emitted 0 events");
    }
    for (const bf of this.buildFailures) {
      violations.push(`build failed: ${bf.importPath}`);
    }
    for (const ft of this.failedTests) {
      violations.push(`test failed: ${ft.pkg} :: ${ft.test}`);
    }
    for (const fp of this.failedPackages) {
      violations.push(`package failed: ${fp.pkg} (${fp.reason})`);
    }
    for (const inc of incompletePackages) {
      violations.push(`incomplete package: ${inc.pkg} (${inc.reason})`);
    }
    if (this.requireZeroSkip) {
      for (const st of this.skippedTests) {
        violations.push(`test skipped: ${st.pkg} :: ${st.test}`);
      }
      for (const sp of this.unexpectedSkippedPackages) {
        violations.push(`package skipped without [no test files]: ${sp.pkg}`);
      }
      for (const zp of zeroTestPackages) {
        violations.push(`package executed 0 tests: ${zp.pkg} (${zp.reason})`);
      }
    }

    return {
      ok: violations.length === 0,
      requireZeroSkip: this.requireZeroSkip,
      exitCode,
      totalEvents: this.totalEvents,
      packagesTotal: this.packages.size,
      packagesTested,
      packagesNoTestFiles,
      testsRun,
      testsPassed,
      testsFailed,
      testsSkipped,
      skippedTests: this.skippedTests,
      unexpectedSkippedPackages: this.unexpectedSkippedPackages,
      zeroTestPackages,
      failedTests: this.failedTests,
      failedPackages: this.failedPackages,
      incompletePackages,
      buildFailures: this.buildFailures,
      nonJsonLines: this.nonJsonLines,
      violations,
    };
  }
}

export function analyzeGoTestJson(text, options = {}) {
  const analyzer = new GoTestJsonAnalyzer(options);
  analyzer.feedChunk(text);
  return analyzer.finalize({ exitCode: options.exitCode ?? 0 });
}

export function formatResultReport(result) {
  if (result.ok) {
    if (result.requireZeroSkip) {
      return `[ok] go-test-zero-skip: ${result.testsPassed} test(s) passed across ${result.packagesTested} package(s) (${result.packagesNoTestFiles} [no test files]), 0 skipped, 0 failed.`;
    }
    return `[ok] go-test-zero-skip (advisory, MEMOH_REQUIRE_INTEGRATION!=1): ${result.testsPassed} test(s) passed across ${result.packagesTested} package(s) (${result.packagesNoTestFiles} [no test files]), ${result.testsSkipped} skipped, 0 failed.`;
  }

  const lines = [
    `::error::go-test-zero-skip failed (${result.violations.length} violation(s); skip_count=${result.testsSkipped}, unexpected_skipped_packages=${result.unexpectedSkippedPackages.length}, zero_test_packages=${result.zeroTestPackages.length}, failed_tests=${result.failedTests.length}, failed_packages=${result.failedPackages.length}, build_failures=${result.buildFailures.length}):`,
  ];
  for (const v of result.violations) {
    lines.push(`  - ${v}`);
  }
  return lines.join("\n");
}

function parseCliArgs(argv, env = process.env) {
  let mode = "exec";
  let filePath = "";
  let requireZeroSkip = env.MEMOH_REQUIRE_INTEGRATION === "1";
  let cmdArgs = [];

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--") {
      cmdArgs = argv.slice(i + 1);
      break;
    }
    if (arg === "--stdin") {
      mode = "stdin";
    } else if (arg === "--file") {
      mode = "file";
      filePath = argv[i + 1] ?? "";
      i += 1;
    } else if (arg === "--require-zero-skip") {
      requireZeroSkip = true;
    } else if (arg === "--allow-skip") {
      requireZeroSkip = false;
    } else {
      throw new Error(`unknown flag ${JSON.stringify(arg)} (pass command after '--')`);
    }
  }

  if (mode === "file" && !filePath) {
    throw new Error("--file requires a path argument");
  }
  if (mode === "exec" && cmdArgs.length === 0) {
    throw new Error(
      "usage: go-test-zero-skip.mjs [--require-zero-skip|--allow-skip] (--stdin | --file <path> | -- go test ...)",
    );
  }

  return { mode, filePath, requireZeroSkip, cmdArgs };
}

async function runExecMode(cmdArgs, requireZeroSkip) {
  const finalArgs = injectGoTestJsonFlag(cmdArgs);
  const analyzer = new GoTestJsonAnalyzer({
    requireZeroSkip,
    onOutput: (chunk) => process.stdout.write(chunk),
  });

  const child = spawn(finalArgs[0], finalArgs.slice(1), {
    stdio: ["inherit", "pipe", "inherit"],
    env: process.env,
  });

  child.stdout.setEncoding("utf8");
  child.stdout.on("data", (chunk) => {
    analyzer.feedChunk(chunk);
  });

  const exitCode = await new Promise((resolve, reject) => {
    child.on("error", reject);
    child.on("close", (code, signal) => {
      if (signal) {
        resolve(128);
        return;
      }
      resolve(code ?? 1);
    });
  });

  return analyzer.finalize({ exitCode });
}

async function runStdinMode(requireZeroSkip) {
  const analyzer = new GoTestJsonAnalyzer({
    requireZeroSkip,
    onOutput: (chunk) => process.stdout.write(chunk),
  });
  process.stdin.setEncoding("utf8");
  for await (const chunk of process.stdin) {
    analyzer.feedChunk(chunk);
  }
  return analyzer.finalize({ exitCode: 0 });
}

function runFileMode(filePath, requireZeroSkip) {
  const text = fs.readFileSync(filePath, "utf8");
  return analyzeGoTestJson(text, {
    requireZeroSkip,
    onOutput: (chunk) => process.stdout.write(chunk),
  });
}

async function main() {
  const parsed = parseCliArgs(process.argv.slice(2));
  let result;
  if (parsed.mode === "stdin") {
    result = await runStdinMode(parsed.requireZeroSkip);
  } else if (parsed.mode === "file") {
    result = runFileMode(parsed.filePath, parsed.requireZeroSkip);
  } else {
    result = await runExecMode(parsed.cmdArgs, parsed.requireZeroSkip);
  }

  const report = formatResultReport(result);
  if (result.ok) {
    process.stdout.write(`${report}\n`);
    return;
  }
  process.stderr.write(`${report}\n`);
  process.exitCode = result.exitCode !== 0 ? result.exitCode : 1;
}

if (
  process.argv[1] &&
  import.meta.url === pathToFileURL(process.argv[1]).href
) {
  main().catch((err) => {
    process.stderr.write(`::error::go-test-zero-skip: ${err.message}\n`);
    process.exitCode = 1;
  });
}
