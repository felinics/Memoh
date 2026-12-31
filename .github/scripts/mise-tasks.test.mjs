import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";

const mise = join(import.meta.dirname, "../../.mise");
const runModule = pathToFileURL(join(mise, "lib/run.mjs")).href;
const posixOnly = { skip: process.platform === "win32" && "needs POSIX signals and scripts" };

function start(args, env = {}, cwd = undefined) {
  return spawn(process.execPath, args, { cwd, env: { ...process.env, ...env }, stdio: ["ignore", "pipe", "pipe"] });
}

async function finish(child) {
  let stdout = "";
  let stderr = "";
  child.stdout.setEncoding("utf8").on("data", (chunk) => (stdout += chunk));
  child.stderr.setEncoding("utf8").on("data", (chunk) => (stderr += chunk));
  const [code] = await once(child, "close");
  return { code, stdout, stderr };
}

const task = (name, args, env, cwd) => finish(start([join(mise, "tasks", name), ...args], env, cwd));
const script = (body) => ["--input-type=module", "-e", `import { run, capture } from "${runModule}";\n${body}`];

function tempDir(t) {
  const dir = mkdtempSync(join(tmpdir(), "mise-tasks-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

/** Returns a PATH on which the named commands run the given shell scripts. */
function fakeCommands(t, scripts) {
  const bin = tempDir(t);
  for (const [name, body] of Object.entries(scripts)) {
    writeFileSync(join(bin, name), `#!/bin/sh\n${body}\n`, { mode: 0o755 });
  }
  return `${bin}${delimiter}${process.env.PATH}`;
}

test("run passes arguments unchanged and continues after success", async () => {
  const args = ["a b", 'say "hi"', "$HOME", "%PATH%", "", "c&d"];
  const print = "console.log(JSON.stringify(process.argv.slice(1)))";
  const res = await finish(
    start(script(`await run(process.execPath, ["-e", ${JSON.stringify(print)}, "--", ...${JSON.stringify(args)}]);
      console.log("done");`)),
  );
  assert.equal(res.stdout, `${JSON.stringify(args)}\ndone\n`);
  assert.equal(res.code, 0);
});

test("run and capture exit with the code of a failed command", async () => {
  for (const fn of ["run", "capture"]) {
    const res = await finish(
      start(script(`await ${fn}(process.execPath, ["-e", "process.exit(7)"]); console.log("unreachable");`)),
    );
    assert.deepEqual([res.code, res.stdout], [7, ""]);
  }
});

test("capture returns stdout", async () => {
  const res = await finish(
    start(script(`const out = await capture(process.execPath, ["-e", "console.log('x')"]); console.log([out]);`)),
  );
  assert.equal(res.stdout, "[ 'x\\n' ]\n");
});

test("a missing command exits with 127", async () => {
  const res = await finish(start(script(`await run("memoh-no-such-command", []);`)));
  assert.equal(res.code, 127);
  assert.match(res.stderr, /memoh-no-such-command: command not found/);
});

test("signals reach the child and the task waits for it", posixOnly, async () => {
  const body = `process.on("SIGTERM", () => setTimeout(() => process.exit(9), 50)); console.log("ready"); setInterval(() => {}, 1000);`;
  const child = start(script(`await run(process.execPath, ["-e", ${JSON.stringify(body)}]);`));
  child.stdout.once("data", () => child.kill("SIGTERM"));
  assert.equal((await finish(child)).code, 9);
});

test("db:query rejects missing SQL and unknown roles", async () => {
  assert.equal((await task("db/query.mjs", [], { SQL: "" })).code, 1);
  const res = await task("db/query.mjs", [], { SQL: "SELECT 1", ROLE: "toString" });
  assert.equal(res.code, 1);
  assert.match(res.stderr, /^db:query: unsupported ROLE 'toString'/);
});

test("dev:otp finds the latest code for a recipient", async (t) => {
  const messages = [
    { ID: "1", To: [{ Address: "other@example.com" }], Subject: "Code 111111" },
    { ID: "2", To: [{ Address: "User@example.com" }], Subject: "Sign in" },
  ];
  const server = createServer((req, res) => {
    const detail = { Subject: "Sign in", HTML: "<b>222222</b>" };
    res.end(JSON.stringify(req.url.startsWith("/api/v1/messages") ? { messages } : detail));
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const env = { DEV_MAILPIT_HTTP_PORT: String(server.address().port), EMAIL: "" };

  const raw = await task("dev/otp.mjs", ["user@example.com"], { ...env, RAW: "1" });
  assert.deepEqual([raw.code, raw.stdout], [0, "222222\n"]);
  const full = await task("dev/otp.mjs", ["user@example.com"], { ...env, RAW: "", NO_CLIP: "1" });
  assert.equal(full.stdout, "Email OTP: 222222  (to: user@example.com · Sign in)\n");
  const none = await task("dev/otp.mjs", ["nobody@example.com"], env);
  assert.equal(none.code, 1);
  assert.match(none.stderr, /no 6-digit OTP email found in Mailpit for nobody@example.com/);
});

test("a failing clipboard tool does not hide the code", posixOnly, async (t) => {
  const PATH = fakeCommands(t, { pbcopy: "exit 1", "wl-copy": "exit 1", xclip: "exit 1", xsel: "exit 1" });
  const clipboard = pathToFileURL(join(mise, "lib/clipboard.mjs")).href;
  const body = `import { printCode } from "${clipboard}"; printCode("TOTP", "123456", "valid 9s");`;
  const env = { PATH, RAW: "", NO_CLIP: "" };
  const res = await finish(start(["--input-type=module", "-e", body], env));
  assert.equal(res.stdout, "TOTP: 123456  (valid 9s)\n");
});

test("a failing test run keeps its exit code and removes the test stack", posixOnly, async (t) => {
  const log = join(tempDir(t), "log");
  const PATH = fakeCommands(t, {
    go: '[ "$1" != test ] || { echo "$MEMOH_TEST_REDIS_ADDR" >>"$LOG"; exit 4; }',
    docker: 'echo "$3 $6" >>"$LOG"; [ "$6" != port ] || echo 0.0.0.0:4321',
  });
  const env = { PATH, LOG: log, MEMOH_REQUIRE_INTEGRATION: "" };
  for (const key of Object.keys(process.env)) if (key.startsWith("MEMOH_TEST_")) env[key] = "";
  assert.equal((await task("test.mjs", [], env)).code, 4);

  const lines = readFileSync(log, "utf8").trim().split("\n");
  const project = lines[0].split(" ")[0];
  assert.match(project, /^memoh-test-\d+-\d+$/);
  assert.equal(lines[0], `${project} up`);
  assert.deepEqual(lines.slice(-2), ["127.0.0.1:4321", `${project} down`]);
});

test("migration:new never reuses a version and rejects invalid names", async (t) => {
  const cwd = tempDir(t);
  const dir = join(cwd, "server/db/migrations");
  mkdirSync(dir, { recursive: true });
  for (const name of ["add_a", "add_b"]) {
    assert.equal((await task("migration/new.mjs", [name], {}, cwd)).code, 0);
  }
  const files = readdirSync(dir);
  assert.equal(new Set(files.map((file) => file.slice(0, 14))).size, 2);
  assert.match(readFileSync(join(dir, files[0]), "utf8"), /^-- \+goose Up\nSET lock_timeout/);
  for (const args of [["Bad-Name"], [], ["a", "b"]]) {
    assert.equal((await task("migration/new.mjs", args, {}, cwd)).code, 1);
  }
});

test("migration:squawk lints only the Up section and keeps line numbers", posixOnly, async (t) => {
  const cwd = tempDir(t);
  writeFileSync(join(cwd, "1.sql"), "-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;\n");
  const PATH = fakeCommands(t, { squawk: 'echo "$5"; cat; exit 1' });
  const res = await task("migration/squawk.mjs", [cwd], { PATH });
  assert.deepEqual([res.code, res.stdout], [1, "--no-assume-in-transaction\n\n\nSELECT 1;\n\n\n"]);
});

test("worktree:env keeps its slot on a rerun and SLOT selects another", async (t) => {
  const cwd = tempDir(t);
  const generate = async (slot) => {
    const res = await task("worktree/env.mjs", [], { SLOT: slot }, cwd);
    return { code: res.code, text: readFileSync(join(cwd, ".worktree.env"), "utf8") };
  };
  const first = await generate("");
  assert.match(first.text, /^COMPOSE_PROJECT_NAME=memoh-wt-mise-tasks-.+-[0-9a-f]{8}-s([1-9]|1\d|2\d)$/m);
  assert.deepEqual(await generate(""), first);
  const third = await generate("3");
  assert.match(third.text, /-s3$/m);
  assert.match(third.text, /^DEV_PG_PORT=16032$/m);
  assert.match(third.text, /^MEMOH_DB__DSN=postgres:\/\/role_app_tenant:app_tenant_dev@127\.0\.0\.1:16032\/memoh\?/m);
  assert.deepEqual(await generate("30"), { code: 1, text: third.text });
});

test("cksum matches the POSIX utility", async () => {
  const { cksum } = await import("../../.mise/lib/worktree-env.mjs");
  assert.deepEqual([cksum(""), cksum("123456789")], [4294967295, 930766865]);
});

test("seed restarts Mock OIDC only when its configuration changes", posixOnly, async (t) => {
  const cwd = tempDir(t);
  const log = join(cwd, "log");
  mkdirSync(join(cwd, "deploy/dev/mock-oidc"), { recursive: true });
  const PATH = fakeCommands(t, {
    go: 'echo "$*" >>"$LOG"; echo fixed >deploy/dev/mock-oidc/config.local.yaml',
    docker: 'echo "docker $4" >>"$LOG"; [ "$4" != ps ] || echo id',
  });
  const env = { PATH, LOG: log, CONFIG: "c.yaml", SCALE: "2", EXTRA_USERS: "5" };
  for (const expected of [["docker ps", "docker restart"], []]) {
    assert.equal((await task("seed.mjs", ["-x"], env, cwd)).code, 0);
    const [seed, ...docker] = readFileSync(log, "utf8").trim().split("\n");
    assert.match(seed, /^run \.\/server\/cmd\/seed -config c\.yaml .*-scale=2 -extra-users=5 .*-x$/);
    assert.deepEqual(docker, expected);
    rmSync(log);
  }
});
