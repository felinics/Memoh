import assert from "node:assert/strict";
import test from "node:test";

import {
  COMMENT_MARKER,
  deduplicateAndSortFindings,
  formatGitHubAnnotation,
  normalizeFindingPath,
  parseArgs,
  parseBufBreakingJsonOutput,
  renderCommentBody,
  renderStepSummary,
  runAllScopes,
  runBufBreakingScope,
  syncPullRequestComment,
} from "./proto-breaking.mjs";

const BASE_SHA = "e987526f6ce11658e3cd512abbe2e2dd33f21ee4";
const HEAD_SHA = "632ed04c7f89e5f40306c379cb38c8bd9b5b394f";

test("parseArgs validates commit SHAs and scopes and rejects injection", () => {
  const defaults = parseArgs(["--base", BASE_SHA, "--head", HEAD_SHA]);
  assert.equal(defaults.baseSha, BASE_SHA);
  assert.equal(defaults.headSha, HEAD_SHA);
  assert.equal(defaults.failOnBreaking, false);
  assert.deepEqual(defaults.scopes, [{ name: "oss", dir: "." }]);

  const custom = parseArgs([
    "--base",
    BASE_SHA,
    "--scope",
    "oss:.",
    "--fail-on-breaking",
  ]);
  assert.equal(custom.failOnBreaking, true);
  assert.deepEqual(custom.scopes, [{ name: "oss", dir: "." }]);

  assert.throws(
    () => parseArgs(["--base", `${BASE_SHA},subdir=evil`]),
    /Invalid or missing --base/,
  );
  assert.throws(
    () => parseArgs(["--base", BASE_SHA, "--scope", "bad:../escape"]),
    /Invalid scope directory/,
  );
  assert.throws(
    () => parseArgs(["--base", BASE_SHA, "--unknown"]),
    /Unknown argument/,
  );
});

test("normalizeFindingPath cleans relative paths", () => {
  assert.equal(
    normalizeFindingPath("./api/proto/memoh/iam/v1/user.proto", "."),
    "api/proto/memoh/iam/v1/user.proto",
  );
  assert.equal(
    normalizeFindingPath("api/proto/memoh/iam/v1/user.proto", "sub"),
    "sub/api/proto/memoh/iam/v1/user.proto",
  );
});

test("runAllScopes parses buf breaking JSON and fails on non-100 exits", () => {
  const raw = JSON.stringify({
    path: "api/proto/memoh/iam/v1/user.proto",
    start_line: 12,
    start_column: 3,
    type: "FIELD_NO_DELETE",
    message: 'Previously present field "2" with name "foo" on message "User" was deleted.',
  });

  const findings = runAllScopes({
    baseSha: BASE_SHA,
    scopes: [{ name: "oss", dir: "." }],
    execImpl: () => {
      const err = new Error("breaking");
      err.status = 100;
      err.stdout = `${raw}\n`;
      err.stderr = "";
      throw err;
    },
  });

  assert.equal(findings.length, 1);
  assert.equal(findings[0].path, "api/proto/memoh/iam/v1/user.proto");
  assert.equal(findings[0].type, "FIELD_NO_DELETE");

  assert.throws(
    () =>
      runBufBreakingScope({ name: "oss", dir: "." }, BASE_SHA, {
        execImpl: () => {
          const err = new Error("git ref missing");
          err.status = 1;
          err.stderr = "fatal: bad revision";
          throw err;
        },
      }),
    /exit=1/,
  );

  assert.throws(
    () => parseBufBreakingJsonOutput("not-json\n", { name: "oss", dir: "." }),
    /Failed to parse buf breaking JSON/,
  );
});

test("formatGitHubAnnotation escapes special characters and respects blocking mode", () => {
  const finding = {
    scope: "oss",
    path: "api/proto/a,b:c.proto",
    startLine: 18,
    startColumn: 2,
    type: "FIELD_NO_DELETE",
    message: "line1\n100% broken",
  };
  assert.equal(
    formatGitHubAnnotation(finding),
    "::warning file=api/proto/a%2Cb%3Ac.proto,line=18,col=2,title=Protobuf breaking (FIELD_NO_DELETE)::line1%0A100%25 broken",
  );
  assert.equal(
    formatGitHubAnnotation(finding, { failOnBreaking: true }),
    "::error file=api/proto/a%2Cb%3Ac.proto,line=18,col=2,title=Protobuf breaking (FIELD_NO_DELETE)::line1%0A100%25 broken",
  );
});

test("renderCommentBody and renderStepSummary produce pure English output with blob links", () => {
  const findings = deduplicateAndSortFindings([
    {
      scope: "oss",
      path: "api/proto/memoh/iam/v1/user.proto",
      startLine: 12,
      startColumn: 1,
      type: "FIELD_NO_DELETE",
      message: 'Previously present field "2" | "foo" was deleted.',
    },
  ]);

  const body = renderCommentBody({
    findings,
    baseSha: BASE_SHA,
    headSha: HEAD_SHA,
    repository: "felinics/memoh",
  });
  assert.ok(body.startsWith(`${COMMENT_MARKER}\n`));
  assert.match(body, /Protobuf Breaking Contract Changes \(1 found\)/);
  assert.match(
    body,
    /https:\/\/github\.com\/felinics\/memoh\/blob\/632ed04c7f89e5f40306c379cb38c8bd9b5b394f\/api\/proto\/memoh\/iam\/v1\/user\.proto#L12/,
  );
  assert.match(body, /\\\| "foo"/);

  const cleanSummary = renderStepSummary({
    findings: [],
    baseSha: BASE_SHA,
    headSha: HEAD_SHA,
  });
  assert.match(cleanSummary, /No breaking changes detected/);
  assert.ok(!cleanSummary.includes(COMMENT_MARKER));
});

test("syncPullRequestComment creates, updates idempotently, ignores human comments, and deletes stale bot comments", async () => {
  const comments = [
    {
      id: 1,
      user: { type: "User" },
      body: `${COMMENT_MARKER}\nhuman quoted marker`,
    },
  ];
  let nextId = 100;

  const fakeFetch = async (url, init = {}) => {
    const method = init.method || "GET";
    const parsedUrl = new URL(url);

    if (method === "GET" && parsedUrl.pathname.endsWith("/issues/7/comments")) {
      return {
        ok: true,
        status: 200,
        text: async () => JSON.stringify(comments),
      };
    }
    if (method === "POST" && parsedUrl.pathname.endsWith("/issues/7/comments")) {
      const payload = JSON.parse(init.body);
      const created = { id: nextId++, user: { type: "Bot" }, body: payload.body };
      comments.push(created);
      return { ok: true, status: 201, text: async () => JSON.stringify(created) };
    }
    if (method === "PATCH") {
      const id = Number(parsedUrl.pathname.split("/").pop());
      const payload = JSON.parse(init.body);
      const target = comments.find((c) => c.id === id);
      target.body = payload.body;
      return { ok: true, status: 200, text: async () => JSON.stringify(target) };
    }
    if (method === "DELETE") {
      const id = Number(parsedUrl.pathname.split("/").pop());
      const idx = comments.findIndex((c) => c.id === id);
      if (idx >= 0) comments.splice(idx, 1);
      return { ok: true, status: 204, text: async () => "" };
    }
    throw new Error(`Unexpected request: ${method} ${url}`);
  };

  const firstBody = `${COMMENT_MARKER}\nfinding v1`;
  assert.deepEqual(
    await syncPullRequestComment({
      token: "tok",
      repository: "felinics/memoh",
      prNumber: "7",
      body: firstBody,
      fetchImpl: fakeFetch,
    }),
    { action: "created", commentIds: [100] },
  );

  assert.deepEqual(
    await syncPullRequestComment({
      token: "tok",
      repository: "felinics/memoh",
      prNumber: "7",
      body: firstBody,
      fetchImpl: fakeFetch,
    }),
    { action: "unchanged", commentIds: [100] },
  );

  const secondBody = `${COMMENT_MARKER}\nfinding v2`;
  assert.deepEqual(
    await syncPullRequestComment({
      token: "tok",
      repository: "felinics/memoh",
      prNumber: "7",
      body: secondBody,
      fetchImpl: fakeFetch,
    }),
    { action: "updated", commentIds: [100] },
  );

  assert.deepEqual(
    await syncPullRequestComment({
      token: "tok",
      repository: "felinics/memoh",
      prNumber: "7",
      body: null,
      fetchImpl: fakeFetch,
    }),
    { action: "deleted", commentIds: [100] },
  );
  assert.equal(comments.length, 1);
  assert.equal(comments[0].id, 1);
});
