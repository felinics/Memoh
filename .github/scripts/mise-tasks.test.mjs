import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";

const mise = join(import.meta.dirname, "../../.mise");
const runModule = pathToFileURL(join(mise, "lib/run.mjs")).href;
const posixOnly = { skip: process.platform === "win32" && "needs POSIX signals and scripts" };

function start(args, env = {}) {
  return spawn(process.execPath, args, { env: { ...process.env, ...env }, stdio: ["ignore", "pipe", "pipe"] });
}

async function finish(child) {
  let stdout = "";
  let stderr = "";
  child.stdout.setEncoding("utf8").on("data", (chunk) => (stdout += chunk));
  child.stderr.setEncoding("utf8").on("data", (chunk) => (stderr += chunk));
  const [code] = await once(child, "close");
  return { code, stdout, stderr };
}

const task = (name, args, env) => finish(start([join(mise, "tasks", name), ...args], env));
const script = (body) => ["--input-type=module", "-e", `import { run, capture } from "${runModule}";\n${body}`];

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
  const bin = mkdtempSync(join(tmpdir(), "mise-tasks-"));
  t.after(() => rmSync(bin, { recursive: true, force: true }));
  for (const name of ["pbcopy", "wl-copy", "xclip", "xsel"]) {
    writeFileSync(join(bin, name), "#!/bin/sh\nexit 1\n");
    chmodSync(join(bin, name), 0o755);
  }
  const clipboard = pathToFileURL(join(mise, "lib/clipboard.mjs")).href;
  const body = `import { printCode } from "${clipboard}"; printCode("TOTP", "123456", "valid 9s");`;
  const env = { PATH: `${bin}${delimiter}${process.env.PATH}`, RAW: "", NO_CLIP: "" };
  const res = await finish(start(["--input-type=module", "-e", body], env));
  assert.equal(res.stdout, "TOTP: 123456  (valid 9s)\n");
});
