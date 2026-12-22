import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import {
  GoTestJsonAnalyzer,
  analyzeGoTestJson,
  formatResultReport,
  injectGoTestJsonFlag,
} from "./go-test-zero-skip.mjs";

const SCRIPT_PATH = path.join(
  path.dirname(fileURLToPath(import.meta.url)),
  "go-test-zero-skip.mjs",
);

function ndjson(events) {
  return `${events.map((e) => JSON.stringify(e)).join("\n")}\n`;
}

test("passes when tests pass and genuinely empty [no test files] packages are skipped", () => {
  const stream = ndjson([
    { Action: "start", Package: "example.com/app/internal/service" },
    {
      Action: "output",
      Package: "example.com/app/internal/service",
      Output: "?\t\texample.com/app/internal/service\t[no test files]\n",
    },
    { Action: "skip", Package: "example.com/app/internal/service", Elapsed: 0 },
    { Action: "start", Package: "example.com/app/public" },
    { Action: "run", Package: "example.com/app/public", Test: "TestValidate" },
    {
      Action: "output",
      Package: "example.com/app/public",
      Test: "TestValidate",
      Output: "=== RUN   TestValidate\n--- PASS: TestValidate (0.00s)\n",
    },
    {
      Action: "pass",
      Package: "example.com/app/public",
      Test: "TestValidate",
      Elapsed: 0,
    },
    {
      Action: "output",
      Package: "example.com/app/public",
      Output: "ok  \texample.com/app/public\t0.005s\n",
    },
    { Action: "pass", Package: "example.com/app/public", Elapsed: 0.005 },
  ]);

  const result = analyzeGoTestJson(stream, { requireZeroSkip: true });
  assert.equal(result.ok, true);
  assert.equal(result.packagesTested, 1);
  assert.equal(result.packagesNoTestFiles, 1);
  assert.equal(result.testsPassed, 1);
  assert.equal(result.testsSkipped, 0);
  assert.equal(result.zeroTestPackages.length, 0);
  assert.match(
    formatResultReport(result),
    /1 test\(s\) passed across 1 package\(s\) \(1 \[no test files\]\), 0 skipped, 0 failed/,
  );
});

test("fails on any test-level skip event and reports exact package and test name", () => {
  const stream = ndjson([
    { Action: "start", Package: "example.com/app/server/policy" },
    {
      Action: "run",
      Package: "example.com/app/server/policy",
      Test: "TestBinaryHygiene",
    },
    {
      Action: "output",
      Package: "example.com/app/server/policy",
      Test: "TestBinaryHygiene",
      Output: "    hygiene_test.go:18: skipping in short mode\n",
    },
    {
      Action: "skip",
      Package: "example.com/app/server/policy",
      Test: "TestBinaryHygiene",
      Elapsed: 0,
    },
    { Action: "pass", Package: "example.com/app/server/policy", Elapsed: 0.01 },
  ]);

  const strict = analyzeGoTestJson(stream, { requireZeroSkip: true });
  assert.equal(strict.ok, false);
  assert.equal(strict.testsSkipped, 1);
  assert.equal(strict.skippedTests.length, 1);
  assert.equal(strict.skippedTests[0].pkg, "example.com/app/server/policy");
  assert.equal(strict.skippedTests[0].test, "TestBinaryHygiene");
  assert.match(
    formatResultReport(strict),
    /test skipped: example\.com\/app\/server\/policy :: TestBinaryHygiene/,
  );

  const advisory = analyzeGoTestJson(stream, { requireZeroSkip: false });
  assert.equal(advisory.ok, true);
  assert.equal(advisory.testsSkipped, 1);
});

test("fails on skipped subtest even when parent test passes", () => {
  const stream = ndjson([
    { Action: "start", Package: "example.com/app/server/domains/iam" },
    {
      Action: "run",
      Package: "example.com/app/server/domains/iam",
      Test: "TestAuthFlow",
    },
    {
      Action: "run",
      Package: "example.com/app/server/domains/iam",
      Test: "TestAuthFlow/oidc_case",
    },
    {
      Action: "skip",
      Package: "example.com/app/server/domains/iam",
      Test: "TestAuthFlow/oidc_case",
      Elapsed: 0,
    },
    {
      Action: "pass",
      Package: "example.com/app/server/domains/iam",
      Test: "TestAuthFlow",
      Elapsed: 0.01,
    },
    {
      Action: "pass",
      Package: "example.com/app/server/domains/iam",
      Elapsed: 0.02,
    },
  ]);

  const result = analyzeGoTestJson(stream, { requireZeroSkip: true });
  assert.equal(result.ok, false);
  assert.equal(result.testsSkipped, 1);
  assert.match(
    formatResultReport(result),
    /test skipped: example\.com\/app\/server\/domains\/iam :: TestAuthFlow\/oidc_case/,
  );
});

test("fails on package-level skip without [no test files] and ignores spoofed test output", () => {
  const stream = ndjson([
    { Action: "start", Package: "example.com/app/spoof" },
    { Action: "run", Package: "example.com/app/spoof", Test: "TestSneaky" },
    {
      Action: "output",
      Package: "example.com/app/spoof",
      Test: "TestSneaky",
      Output: "?   \texample.com/app/spoof\t[no test files]\n",
    },
    {
      Action: "skip",
      Package: "example.com/app/spoof",
      Test: "TestSneaky",
      Elapsed: 0,
    },
    { Action: "skip", Package: "example.com/app/spoof", Elapsed: 0 },
  ]);

  const result = analyzeGoTestJson(stream, { requireZeroSkip: true });
  assert.equal(result.ok, false);
  assert.equal(result.packagesNoTestFiles, 0);
  assert.equal(result.skippedTests.length, 1);
  assert.equal(result.unexpectedSkippedPackages.length, 1);
  assert.match(
    formatResultReport(result),
    /package skipped without \[no test files\]: example\.com\/app\/spoof/,
  );
});

test("fails when a package with test files executes 0 tests ([no tests to run] or silent TestMain)", () => {
  const stream = ndjson([
    { Action: "start", Package: "example.com/app/empty-filter" },
    {
      Action: "output",
      Package: "example.com/app/empty-filter",
      Output: "testing: warning: no tests to run\n",
    },
    {
      Action: "output",
      Package: "example.com/app/empty-filter",
      Output: "ok  \texample.com/app/empty-filter\t0.005s [no tests to run]\n",
    },
    { Action: "pass", Package: "example.com/app/empty-filter", Elapsed: 0.005 },
    { Action: "start", Package: "example.com/app/silent-testmain" },
    {
      Action: "output",
      Package: "example.com/app/silent-testmain",
      Output: "ok  \texample.com/app/silent-testmain\t0.004s\n",
    },
    {
      Action: "pass",
      Package: "example.com/app/silent-testmain",
      Elapsed: 0.004,
    },
  ]);

  const result = analyzeGoTestJson(stream, { requireZeroSkip: true });
  assert.equal(result.ok, false);
  assert.equal(result.zeroTestPackages.length, 2);
  const report = formatResultReport(result);
  assert.match(
    report,
    /package executed 0 tests: example\.com\/app\/empty-filter \(\[no tests to run\]\)/,
  );
  assert.match(
    report,
    /package executed 0 tests: example\.com\/app\/silent-testmain \(passed with 0 executed tests\)/,
  );
});

test("fails on test fail, package fail, and build-fail events", () => {
  const stream = ndjson([
    {
      Action: "build-output",
      ImportPath: "example.com/app/broken",
      Output: "./broken.go:4:2: undefined: missingSymbol\n",
    },
    { Action: "build-fail", ImportPath: "example.com/app/broken" },
    { Action: "start", Package: "example.com/app/failing" },
    { Action: "run", Package: "example.com/app/failing", Test: "TestOops" },
    {
      Action: "output",
      Package: "example.com/app/failing",
      Test: "TestOops",
      Output: "    oops_test.go:10: expected 1, got 2\n",
    },
    {
      Action: "fail",
      Package: "example.com/app/failing",
      Test: "TestOops",
      Elapsed: 0.01,
    },
    {
      Action: "output",
      Package: "example.com/app/failing",
      Output: "FAIL\texample.com/app/failing\t0.012s\n",
    },
    { Action: "fail", Package: "example.com/app/failing", Elapsed: 0.012 },
  ]);

  const chunks = [];
  const result = analyzeGoTestJson(stream, {
    requireZeroSkip: false,
    onOutput: (c) => chunks.push(c),
  });
  assert.equal(result.ok, false);
  assert.equal(result.buildFailures.length, 1);
  assert.equal(result.failedTests.length, 1);
  assert.equal(result.failedPackages.length, 1);
  const streamed = chunks.join("");
  assert.match(streamed, /undefined: missingSymbol/);
  assert.match(streamed, /expected 1, got 2/);
  const report = formatResultReport(result);
  assert.match(report, /build failed: example\.com\/app\/broken/);
  assert.match(report, /test failed: example\.com\/app\/failing :: TestOops/);
});

test("fails on empty output stream and incomplete package stream", () => {
  const empty = analyzeGoTestJson("", { requireZeroSkip: true });
  assert.equal(empty.ok, false);
  assert.match(formatResultReport(empty), /emitted 0 events/);

  const incomplete = analyzeGoTestJson(
    ndjson([
      { Action: "start", Package: "example.com/app/crashed" },
      { Action: "run", Package: "example.com/app/crashed", Test: "TestCrash" },
    ]),
    { requireZeroSkip: true },
  );
  assert.equal(incomplete.ok, false);
  assert.equal(incomplete.incompletePackages.length, 1);
  assert.match(
    formatResultReport(incomplete),
    /incomplete package: example\.com\/app\/crashed/,
  );
});

test("handles arbitrary streaming chunk boundaries cleanly", () => {
  const payload = ndjson([
    { Action: "start", Package: "example.com/app/chunked" },
    { Action: "run", Package: "example.com/app/chunked", Test: "TestChunk" },
    {
      Action: "pass",
      Package: "example.com/app/chunked",
      Test: "TestChunk",
      Elapsed: 0,
    },
    { Action: "pass", Package: "example.com/app/chunked", Elapsed: 0.01 },
  ]);

  const analyzer = new GoTestJsonAnalyzer({ requireZeroSkip: true });
  for (let i = 0; i < payload.length; i += 7) {
    analyzer.feedChunk(payload.slice(i, i + 7));
  }
  const result = analyzer.finalize({ exitCode: 0 });
  assert.equal(result.ok, true);
  assert.equal(result.testsPassed, 1);
  assert.equal(result.packagesTested, 1);
});

test("injectGoTestJsonFlag inserts -json cleanly and rejects -json=false", () => {
  assert.deepEqual(injectGoTestJsonFlag(["go", "test", "-race", "./..."]), [
    "go",
    "test",
    "-json",
    "-race",
    "./...",
  ]);
  assert.deepEqual(
    injectGoTestJsonFlag(["go", "test", "-json", "-race", "./..."]),
    ["go", "test", "-json", "-race", "./..."],
  );
  assert.throws(
    () => injectGoTestJsonFlag(["go", "test", "-json=false", "./..."]),
    /-json cannot be disabled/,
  );
});

test("CLI --stdin enforces MEMOH_REQUIRE_INTEGRATION=1 end-to-end", () => {
  const skippedStream = ndjson([
    { Action: "start", Package: "example.com/app/pkg" },
    { Action: "run", Package: "example.com/app/pkg", Test: "TestSkipped" },
    { Action: "skip", Package: "example.com/app/pkg", Test: "TestSkipped" },
    { Action: "pass", Package: "example.com/app/pkg", Elapsed: 0.01 },
  ]);

  const blocked = spawnSync(process.execPath, [SCRIPT_PATH, "--stdin"], {
    input: skippedStream,
    encoding: "utf8",
    env: { ...process.env, MEMOH_REQUIRE_INTEGRATION: "1" },
  });
  assert.equal(blocked.status, 1);
  assert.match(
    blocked.stderr,
    /test skipped: example\.com\/app\/pkg :: TestSkipped/,
  );

  const allowed = spawnSync(process.execPath, [SCRIPT_PATH, "--stdin"], {
    input: skippedStream,
    encoding: "utf8",
    env: { ...process.env, MEMOH_REQUIRE_INTEGRATION: "0" },
  });
  assert.equal(allowed.status, 0);
  assert.match(allowed.stdout, /advisory/);
});
