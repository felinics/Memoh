import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import {
  computeDesiredLabels,
  computeLabelDiff,
  computeSizeLabel,
  getManagedLabels,
  loadDefaultConfigs,
  syncPullRequestLabels,
} from "./pr-labeler.mjs";

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const { config, labelDefs } = loadDefaultConfigs(scriptDir);

test("pr-labeler.json and labels.json stay in exact 1:1 sync and ASCII-only", () => {
  const managed = getManagedLabels(config);
  const defined = new Set(Object.keys(labelDefs));

  for (const label of managed) {
    assert.ok(defined.has(label), `Missing label definition in labels.json: ${label}`);
    const def = labelDefs[label];
    assert.match(def.color, /^[0-9a-f]{6}$/i, `Invalid hex color for ${label}`);
    assert.ok(
      typeof def.description === "string" &&
        def.description.length > 0 &&
        def.description.length <= 100,
      `Invalid description length for ${label}`,
    );
  }
  for (const label of defined) {
    assert.ok(managed.has(label), `Orphan label definition in labels.json: ${label}`);
  }

  for (const rel of ["../pr-labeler.json", "../labels.json"]) {
    const raw = fs.readFileSync(path.resolve(scriptDir, rel), "utf8");
    assert.ok(/^[\x00-\x7f]*$/.test(raw), `${rel} must remain pure ASCII`);
  }
});

test("computes size thresholds accurately and excludes generated files from line count", () => {
  assert.equal(computeSizeLabel(0, config.size_thresholds), "size:XS");
  assert.equal(computeSizeLabel(50, config.size_thresholds), "size:XS");
  assert.equal(computeSizeLabel(51, config.size_thresholds), "size:S");
  assert.equal(computeSizeLabel(200, config.size_thresholds), "size:S");
  assert.equal(computeSizeLabel(201, config.size_thresholds), "size:M");
  assert.equal(computeSizeLabel(500, config.size_thresholds), "size:M");
  assert.equal(computeSizeLabel(501, config.size_thresholds), "size:L");
  assert.equal(computeSizeLabel(1000, config.size_thresholds), "size:L");
  assert.equal(computeSizeLabel(1001, config.size_thresholds), "size:XL");

  const res = computeDesiredLabels({
    title: "feat(iam): add passkey login",
    files: [
      { filename: "api/gen/go/iam.pb.go", additions: 2500, deletions: 400 },
      { filename: "server/domains/iam/internal/store/sqlcgen/db.go", additions: 900, deletions: 0 },
      { filename: "docs/schema.gen.md", additions: 500, deletions: 500 },
      { filename: "deploy/configs/schemas/api.schema.json", additions: 800, deletions: 100 },
      { filename: "server/domains/notifications/internal/templates/dist/welcome.html.tmpl", additions: 300, deletions: 0 },
      { filename: "packages/api-sdk/src/gen/client.ts", additions: 600, deletions: 0 },
      { filename: "pnpm-lock.yaml", additions: 1000, deletions: 500 },
      { filename: "go.sum", additions: 200, deletions: 50 },
      { filename: "server/domains/iam/internal/service/passkey.go", additions: 30, deletions: 10 },
    ],
    config,
  });

  assert.equal(res.countedLines, 40);
  assert.equal(res.sizeLabel, "size:XS");
  assert.equal(res.typeLabel, "feat");
  assert.deepEqual(res.riskLabels, ["risk:auth"]);
});

test("maps Conventional Commits title types and ignores wip or unmapped types", () => {
  const cases = [
    ["feat(iam): add passkey challenge", "feat"],
    ["feat(iam): 新增会话吊销接口", "feat"],
    ["fix(notifications)!: 修复退订令牌校验漏洞", "fix"],
    ["fix!: reject expired state token", "fix"],
    ["perf(db): add composite index", "perf"],
    ["refactor: simplify retry loop", "refactor"],
    ["docs: document backup procedure", "docs"],
    ["test(fuzz): add edge parser fuzzers", "test"],
    ["ci: add PR labeler", "ci"],
    ["chore(deps): bump golangci-lint", "chore"],
    ["wip: do not merge", null],
    ["build: tweak flags", null],
    ["random non-conventional title", null],
  ];

  for (const [title, expectedType] of cases) {
    const res = computeDesiredLabels({
      title,
      files: [{ filename: "README.md", additions: 5, deletions: 0 }],
      config,
    });
    assert.equal(res.typeLabel, expectedType, `title=${title}`);
  }
});

test("matches all OSS risk rules including renames", () => {
  const res = computeDesiredLabels({
    title: "chore(ci): harden workflows",
    files: [
      { filename: "server/db/migrations/20261205_iam_idx.sql", additions: 10, deletions: 0 },
      { filename: "server/domains/iam/module.go", additions: 5, deletions: 0 },
      { filename: "server/kernel/db/pool.go", additions: 5, deletions: 0 },
      { filename: "server/policy/boundaries_test.go", additions: 5, deletions: 0 },
      { filename: "README.md", previous_filename: ".github/workflows/ci.yml", additions: 1, deletions: 1 },
    ],
    config,
  });

  assert.deepEqual(res.riskLabels, [
    "risk:auth",
    "risk:ci",
    "risk:kernel",
    "risk:migrations",
    "risk:policy",
  ]);

  for (const path of [
    "server/db/agentevents/migrations/0001_init.sql",
    "server/db/agentevents/migrationlint.json",
    "server/db/agentevents/roles/init-roles.sql",
    "deploy/postgres/init-agent-events-roles.sh",
  ]) {
    const risks = (filename) => computeDesiredLabels({
      title: "fix(db): update event tables",
      files: [{ filename, additions: 1, deletions: 0 }],
      config,
    }).riskLabels;
    assert.deepEqual(risks(path), ["risk:migrations"], path);
    assert.ok(!risks(`oss/${path}`).includes("risk:migrations"), path);
    if (!path.includes("/migrations/")) {
      assert.ok(!risks(`${path}.bak`).includes("risk:migrations"), path);
    }
  }

  const miseOnly = computeDesiredLabels({
    title: "refactor(mise): split task scripts",
    files: [{ filename: ".mise/tasks/doctor.sh", additions: 5, deletions: 0 }],
    config,
  });
  assert.deepEqual(miseOnly.riskLabels, ["risk:ci"]);

  const dockerignoreOnly = computeDesiredLabels({
    title: "fix(deploy): tighten dockerignore",
    files: [{ filename: ".dockerignore", additions: 5, deletions: 0 }],
    config,
  });
  assert.deepEqual(dockerignoreOnly.riskLabels, ["risk:ci"]);
});

test("preserves manual labels and removes only stale managed labels", () => {
  const managed = getManagedLabels(config);
  const diff = computeLabelDiff({
    currentLabels: [
      "needs:manual-qa",
      "run-bench",
      "size:L",
      "fix",
      "risk:auth",
      "risk:kernel",
    ],
    desiredLabels: ["size:S", "feat", "risk:auth"],
    managedLabels: managed,
  });

  assert.deepEqual(diff.toAdd, ["feat", "size:S"]);
  assert.deepEqual(diff.toRemove, ["fix", "risk:kernel", "size:L"]);
});

test("syncPullRequestLabels paginates files, ensures missing labels exist, and preserves manual labels", async () => {
  const calls = [];
  const existingRepoLabels = new Set(["feat", "size:XS"]);

  const mockFetch = async (url, init = {}) => {
    const method = init.method ?? "GET";
    const body = init.body ? JSON.parse(init.body) : undefined;
    calls.push({ method, url, body });

    if (method === "GET" && url.endsWith("/repos/felinics/memoh/pulls/17")) {
      return new Response(
        JSON.stringify({
          title: "feat(iam): add token rotation",
          labels: [{ name: "needs:manual-qa" }, { name: "size:XL" }, { name: "fix" }],
        }),
        { status: 200 },
      );
    }
    if (method === "GET" && url.includes("/pulls/17/files?per_page=100&page=1")) {
      return new Response(
        JSON.stringify([
          { filename: "server/domains/iam/internal/service/token.go", additions: 20, deletions: 5 },
          { filename: "api/gen/go/iam.pb.go", additions: 2000, deletions: 0 },
        ]),
        { status: 200 },
      );
    }
    if (method === "GET" && url.includes("/repos/felinics/memoh/labels/")) {
      const name = decodeURIComponent(url.split("/labels/")[1]);
      return new Response(
        JSON.stringify(existingRepoLabels.has(name) ? { name } : { message: "Not Found" }),
        { status: existingRepoLabels.has(name) ? 200 : 404 },
      );
    }
    if (method === "POST" && url.endsWith("/repos/felinics/memoh/labels")) {
      existingRepoLabels.add(body.name);
      return new Response(JSON.stringify(body), { status: 201 });
    }
    if (method === "POST" && url.endsWith("/repos/felinics/memoh/issues/17/labels")) {
      return new Response(JSON.stringify([]), { status: 200 });
    }
    if (method === "DELETE" && url.includes("/repos/felinics/memoh/issues/17/labels/")) {
      return new Response("", { status: 200 });
    }
    throw new Error(`Unexpected request: ${method} ${url}`);
  };

  const result = await syncPullRequestLabels({
    token: "test-token",
    repository: "felinics/memoh",
    prNumber: "17",
    config,
    labelDefs,
    fetchImpl: mockFetch,
  });

  assert.equal(result.countedLines, 25);
  assert.deepEqual(result.desired, ["feat", "risk:auth", "size:XS"]);
  assert.deepEqual(result.createdLabels, ["risk:auth"]);
  assert.deepEqual(result.added, ["feat", "risk:auth", "size:XS"]);
  assert.deepEqual(result.removed, ["fix", "size:XL"]);
  assert.ok(
    !calls.some(
      (c) =>
        c.method === "DELETE" &&
        c.url.includes(encodeURIComponent("needs:manual-qa")),
    ),
    "must never remove manual label needs:manual-qa",
  );
});
