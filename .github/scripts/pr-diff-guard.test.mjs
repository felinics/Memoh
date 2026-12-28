import assert from "node:assert/strict";
import test from "node:test";
import { analyzeDiff, formatStepSummary } from "./pr-diff-guard.mjs";

function makeDiff(file, addedLines, startLine = 10) {
  const body = addedLines.map((line) => `+${line}`).join("\n");
  return [
    `diff --git a/${file} b/${file}`,
    `--- a/${file}`,
    `+++ b/${file}`,
    `@@ -${startLine},0 +${startLine},${addedLines.length} @@`,
    body,
    "",
  ].join("\n");
}

test("blocks bare, spaced, all, and reasonless //nolint directives in Go files", () => {
  const diff = makeDiff("server/domains/iam/internal/service/auth.go", [
    "x := 1 //nolint",
    "y := 2 //nolint // missing linter",
    "z := 3 //nolint:all // too broad",
    "w := 4 //nolint:gosec,all // sneaking all",
    "a := 5 //nolint:gosec",
    "b := 6 //nolint:gosec //",
    "c := 7 // nolint:gosec // space after slashes",
    "d := 8 // nolint",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 8);
  assert.deepEqual(
    result.violations.map((v) => v.rule),
    [
      "nolint-bare",
      "nolint-bare",
      "nolint-all",
      "nolint-all",
      "nolint-missing-reason",
      "nolint-missing-reason",
      "nolint-space",
      "nolint-space",
    ],
  );
});

test("allows justified //nolint:gosec and highlights high-sensitivity linters in summary", () => {
  const diff = makeDiff("server/domains/iam/internal/service/credential/resolver.go", [
    'const keyPrefix = "iam:token:" //nolint:gosec // G101: synthetic benchmark secret',
    "return nil, nil //nolint:nilnil // empty scope represents personal preference",
    "defer rows.Close() //nolint:errcheck,sqlclosecheck // handled on outer path",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);
  assert.equal(result.highlights.nolint.length, 2);
  assert.deepEqual(result.highlights.nolint[0].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[1].linters, [
    "errcheck",
    "sqlclosecheck",
  ]);

  const summary = formatStepSummary(result);
  assert.match(summary, /Reviewer Highlights/);
  assert.match(summary, /resolver\.go:10/);
  assert.match(summary, /G101: synthetic benchmark secret/);
});

test("ignores //nolint inside Go string literals and removed lines", () => {
  const diff = [
    "diff --git a/server/policy/fixture.go b/server/policy/fixture.go",
    "--- a/server/policy/fixture.go",
    "+++ b/server/policy/fixture.go",
    "@@ -10,1 +10,2 @@",
    "-x := 1 //nolint",
    '+const sample = "//nolint:all"',
    "+// documentation mentions nolint guidelines",
    "",
  ].join("\n");

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);
});

test("blocks bare, invalid, punctuation-delimited, lowercase, multi-line, and gosec:disable directives in Go files", () => {
  const diff = makeDiff("daemon/memohd/internal/config/config.go", [
    "x := 1 // #nosec",
    "y := 2 //#nosec",
    "z := 3 /* #nosec */",
    "a := 4 // #nosec -- missing rule id",
    "b := 5 // #nosec all -- wildcard forbidden",
    "c := 6 // #nosec G101",
    "d := 7 // #nosec G101,G115 --",
    "e := 8 /* #nosec G304 */",
    "f := 9 /* #nosec G304 -- */",
    "g := 10 // harmless prose #nosec",
    "h := 11 // #nosec;",
    "i := 12 // #nosec.",
    "j := 13 // #nosec(G101)",
    "k := 14 /**#nosec*/",
    "l := 15 //note:#nosec",
    "m := 16 // #nosec g101 -- lowercase rule id",
    "n := 17 //gosec:disable",
    "o := 18 //gosec:disable G101",
    "/*",
    " * #nosec",
    " */",
    "const q = `SELECT *",
    "FROM t` // #nosec",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 20);
  assert.deepEqual(
    result.violations.map((v) => v.rule),
    [
      "nosec-bare",
      "nosec-bare",
      "nosec-bare",
      "nosec-bare",
      "nosec-invalid",
      "nosec-missing-reason",
      "nosec-missing-reason",
      "nosec-missing-reason",
      "nosec-missing-reason",
      "nosec-bare",
      "nosec-invalid",
      "nosec-invalid",
      "nosec-invalid",
      "nosec-bare",
      "nosec-bare",
      "nosec-invalid",
      "nosec-bare",
      "nosec-missing-reason",
      "nosec-bare",
      "nosec-bare",
    ],
  );

  // Also verify --unified=0 single-line edits inside existing multi-line block comments and raw strings via readFileLines.
  const singleBlockEdit = makeDiff(
    "daemon/memohd/internal/config/config.go",
    [" * #nosec"],
    2,
  );
  const blockDiskResult = analyzeDiff(singleBlockEdit, {
    readFileLines: () => ["/*", " * #nosec", " */"],
  });
  assert.deepEqual(
    blockDiskResult.violations.map((v) => v.rule),
    ["nosec-bare"],
  );

  const singleRawEdit = makeDiff(
    "daemon/memohd/internal/config/config.go",
    ["FROM t` // #nosec"],
    2,
  );
  const rawDiskResult = analyzeDiff(singleRawEdit, {
    readFileLines: () => ["const q = `SELECT *", "FROM t` // #nosec"],
  });
  assert.deepEqual(
    rawDiskResult.violations.map((v) => v.rule),
    ["nosec-bare"],
  );
});

test("allows justified #nosec / gosec:disable directives, supports colon style, and deduplicates same-line highlights", () => {
  const diff = makeDiff("daemon/memohd/internal/quarantine/quarantine.go", [
    "n := int32(limit) // #nosec G115 -- limit is bounded to [1, 10000].",
    "/* #nosec G304 -- path is rooted via os.OpenRoot */ f, err := root.Open(rel)",
    "resp, err := client.Do(req) // #nosec G101,G704 // validated loopback endpoint",
    "p := 1 // #nosec: G101 -- colon style with explanation",
    "q := 2 //gosec:disable G104 -- best-effort cleanup",
    "s := 4 //nolint:gosec,errcheck // #nosec G101 -- combined directives share one highlight",
    'const sample = "// #nosec and /* #nosec */ inside string literal"',
    "const multilineRaw = `line1",
    "/* #nosec */ inside raw string",
    "line3`",
    "// documentation mentions nosec policy without hash directive",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);
  assert.equal(result.highlights.nolint.length, 6);
  assert.deepEqual(result.highlights.nolint[0].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[1].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[2].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[3].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[4].linters, ["gosec"]);
  assert.deepEqual(result.highlights.nolint[5].linters, ["gosec", "errcheck"]);

  const summary = formatStepSummary(result);
  assert.match(summary, /Reviewer Highlights/);
  assert.match(summary, /quarantine\.go:10/);
  assert.match(summary, /quarantine\.go:11/);
  assert.match(summary, /quarantine\.go:12/);
  assert.match(summary, /quarantine\.go:15/);
  assert.match(summary, /#nosec G115 -- limit is bounded/);
  assert.match(summary, /#nosec G304 -- path is rooted/);
});

test("blocks unjustified eslint-disable, @ts-ignore, and @ts-expect-error in JS/TS", () => {
  const diff = makeDiff("packages/api-sdk/src/client.ts", [
    "/* eslint-disable */",
    "// eslint-disable-next-line",
    "// eslint-disable-next-line no-console",
    "// eslint-disable-next-line -- missing rule name",
    "// eslint-disable-line no-console --",
    "// @ts-ignore",
    "// @ts-expect-error",
    "// @ts-expect-error --",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 8);
  assert.deepEqual(
    result.violations.map((v) => v.rule),
    [
      "eslint-disable",
      "eslint-disable",
      "eslint-disable",
      "eslint-disable",
      "eslint-disable",
      "ts-ignore",
      "ts-expect-error",
      "ts-expect-error",
    ],
  );
});

test("allows justified eslint-disable and @ts-expect-error/@ts-ignore in JS/TS", () => {
  const diff = makeDiff("packages/api-sdk/src/client.ts", [
    "// eslint-disable-next-line no-console -- CLI startup diagnostics",
    "/* eslint-disable-next-line @typescript-eslint/no-explicit-any -- protobuf JSON boundary */",
    "// eslint-disable-line no-bitwise // bitmask flag check",
    "// @ts-expect-error -- testing invalid union discriminant handling",
    "// @ts-ignore: external third-party global lacks declaration",
    'const doc = "// @ts-ignore and eslint-disable inside string";',
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);
});

test("blocks bare t.Skip/t.Skipf/t.SkipNow outside -short or integration guards", () => {
  const diff = makeDiff("server/domains/iam/internal/service/auth_test.go", [
    "func TestAuth(t *testing.T) {",
    '\tt.Skip("flaky")',
    '\tt.Skip("todo: fix later")',
    '\tt.Skipf("broken on %s", "ci")',
    "\tt.SkipNow()",
    "\tif err != nil {",
    '\t\tt.Skip("hiding error")',
    "\t}",
    "\tif testing.Short() {",
    '\t\tt.Log("short mode")',
    "\t}",
    '\tt.Skip("docker flaky without actual guard")',
    "}",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 6);
  assert.ok(result.violations.every((v) => v.rule === "bare-test-skip"));
});

test("allows t.Skip guarded by testing.Short(), integration availability, or disk context", () => {
  const diff = makeDiff("server/kernel/db/dbtest/cluster_test.go", [
    "func TestShortGuard(t *testing.T) {",
    "\tif testing.Short() {",
    '\t\tt.Skip("skipping in -short mode")',
    "\t}",
    '\tif testing.Short() { t.Skip("inline short skip") }',
    '\t// do not call t.Skip("flaky") in comments',
    "}",
    "func TestIntegrationGuard(t *testing.T) {",
    "\tif !checkIntegrationReady() {",
    '\t\tt.Skip("integration target is not configured")',
    "\t}",
    "}",
    "func RequireRedisHelper(tb testing.TB) {",
    '\ttb.Skip("redis unavailable")',
    "}",
    "func RequirePgBouncerHelper(tb testing.TB) {",
    '\ttb.Skip("pgbouncer unavailable")',
    "}",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);

  const singleLineEdit = makeDiff(
    "server/policy/binary_hygiene_test.go",
    ['\t\tt.Skip("updated -short skip message")'],
    3,
  );
  const diskLines = [
    "func TestBinaryHygiene(t *testing.T) {",
    "\tif testing.Short() {",
    '\t\tt.Skip("updated -short skip message")',
    "\t}",
    "}",
  ];
  const diskResult = analyzeDiff(singleLineEdit, {
    readFileLines: () => diskLines,
  });
  assert.equal(diskResult.violations.length, 0);
});

test("blocks t.Skip in else branch of testing.Short(), negated !testing.Short(), and shared *test helper files", () => {
  const diff = [
    makeDiff("server/domains/iam/internal/service/auth_test.go", [
      "func TestElseBranchAndNegatedShort(t *testing.T) {",
      "\tif testing.Short() {",
      '\t\tt.Log("short")',
      "\t} else {",
      '\t\tt.Skip("skipping in non-short else branch")',
      "\t}",
      "\tif !testing.Short() {",
      '\t\tt.Skip("negated short guard")',
      "\t}",
      "\tif ! testing.Short() {",
      '\t\tt.Skip("spaced negated short guard")',
      "\t}",
      '\tif testing.Short() { t.Log("short") } else { t.Skip("inline else skip") }',
      '\tif !testing.Short() { t.Skip("inline negated skip") }',
      "}",
    ]),
    makeDiff("server/domains/iam/internal/iamtest/helpers.go", [
      "func SetupFixture(tb testing.TB) {",
      '\ttb.Skip("bare skip inside shared test helper")',
      "}",
      "func RequirePostgres(tb testing.TB) {",
      '\ttb.Skip("allowed inside RequirePostgres helper")',
      "}",
    ]),
    makeDiff("server/policy/binary_hygiene_test.go", [
      "func TestElseIfShortAllowed(t *testing.T) {",
      "\tif otherCond {",
      '\t\tt.Log("other")',
      "\t} else if testing.Short() {",
      '\t\tt.Skip("allowed else-if short guard")',
      "\t}",
      "}",
    ]),
  ].join("\n");

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 6);
  assert.ok(result.violations.every((v) => v.rule === "bare-test-skip"));
  assert.deepEqual(
    result.violations.map((v) => v.file),
    [
      "server/domains/iam/internal/service/auth_test.go",
      "server/domains/iam/internal/service/auth_test.go",
      "server/domains/iam/internal/service/auth_test.go",
      "server/domains/iam/internal/service/auth_test.go",
      "server/domains/iam/internal/service/auth_test.go",
      "server/domains/iam/internal/iamtest/helpers.go",
    ],
  );
});

test("blocks raw testing.Short() skips in server/domains/**", () => {
  const diff = makeDiff("server/domains/iam/internal/integration/auth_pg_test.go", [
    "func TestRawShortInDomain(t *testing.T) {",
    "\tif testing.Short() {",
    '\t\tt.Skip("skipping in short mode")',
    "\t}",
    '\tif testing.Short() { t.Skip("inline short skip") }',
    "\tif otherCond {",
    '\t\tt.Log("other")',
    "\t} else if testing.Short() {",
    '\t\tt.Skip("else-if short skip")',
    "\t}",
    "}",
  ]);

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 3);
  assert.ok(result.violations.every((v) => v.rule === "bare-test-skip"));
  assert.ok(
    result.violations.every(
      (v) =>
        v.message.includes("dbtest.RequirePostgres") &&
        v.message.includes("redistest.RequireRedis"),
    ),
  );
});

test("event migration setup uses exact standalone paths", () => {
  for (const file of [
    "server/db/agentevents/migrationlint.json",
    "server/db/agentevents/roles/init-roles.sql",
    "deploy/postgres/init-agent-events-roles.sh",
  ]) {
    const diff = [file, `oss/${file}`, `${file}.bak`].map((name) => makeDiff(name, ["changed"])).join("\n");
    assert.deepEqual(analyzeDiff(diff).highlights.highRiskFiles, [file]);
  }
});

test("highlights touched OSS high-risk paths and excludes guard script/test and markdown docs", () => {
  const diff = [
    makeDiff(".github/scripts/pr-diff-guard.test.mjs", [
      "// @ts-ignore",
      "/* eslint-disable */",
    ]),
    makeDiff("docs/self-hosting.md", [
      'Never add bare `//nolint` or `t.Skip("flaky")`.',
    ]),
    makeDiff("server/db/migrations/20261205000001_iam_idx.sql", ["-- migration"]),
    makeDiff("server/db/agentevents/migrations/0001_init.sql", ["-- migration"]),
    makeDiff("server/domains/iam/service.go", ["// clean change"]),
    makeDiff("server/policy/boundaries.go", ["// policy update"]),
    makeDiff(".github/workflows/ci.yml", ["# ci update"]),
    makeDiff(".golangci.yml", ["# linter update"]),
  ].join("\n");

  const result = analyzeDiff(diff);
  assert.equal(result.violations.length, 0);
  assert.deepEqual(result.highlights.highRiskFiles, [
    ".github/workflows/ci.yml",
    ".golangci.yml",
    "server/db/agentevents/migrations/0001_init.sql",
    "server/db/migrations/20261205000001_iam_idx.sql",
    "server/domains/iam/service.go",
    "server/policy/boundaries.go",
  ]);
});
