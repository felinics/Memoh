// Child processes and temporary files for mise tasks. Arguments are passed as an array, never through a shell.
import { spawn, spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { constants, tmpdir } from "node:os";
import { join } from "node:path";

const children = new Set();

// Keep the task alive until its children have handled the signal, as `exec` would.
function forward(signal) {
  // A terminal already delivers Ctrl-C to the children, so forwarding it would interrupt twice.
  if (signal === "SIGINT" && process.stdin.isTTY) return;
  for (const child of children) child.kill(signal);
}

/**
 * Runs a command and returns its exit code and, with `capture`, its stdout.
 * `log` is a file descriptor that receives stdout and stderr. `input` is written to stdin.
 */
export async function attempt(command, args, { capture = false, log = "inherit", input, env, cwd } = {}) {
  const child = spawn(command, args, {
    cwd,
    env: { ...process.env, ...env },
    stdio: [input === undefined ? "inherit" : "pipe", capture ? "pipe" : log, log],
  });
  if (children.size === 0) process.on("SIGINT", forward).on("SIGTERM", forward);
  children.add(child);

  let output = "";
  child.stdout?.setEncoding("utf8").on("data", (chunk) => (output += chunk));
  child.stdin?.on("error", () => {}).end(input);
  const code = await new Promise((resolve) => {
    child.on("error", (err) => {
      console.error(err.code === "ENOENT" ? `${command}: command not found` : err.message);
      resolve(127);
    });
    child.on("close", (status, signal) => resolve(status ?? 128 + constants.signals[signal]));
  });

  children.delete(child);
  if (children.size === 0) process.off("SIGINT", forward).off("SIGTERM", forward);
  return { code, output };
}

/** Runs a command on the task's own stdio. Exits the task with the command's code if it fails. */
export async function run(command, args, options) {
  const { code, output } = await attempt(command, args, options);
  if (code !== 0) process.exit(code);
  return output;
}

/** Like `run`, but returns stdout. */
export function capture(command, args, options) {
  return run(command, args, { ...options, capture: true });
}

export const hasCommand = (command) => !spawnSync(command, ["--version"], { stdio: "ignore" }).error;

/** Prints an error and exits the task. */
export function fail(message) {
  console.error(message);
  process.exit(1);
}

/** Returns a new temporary directory, or the given one, and removes it when the task exits. */
export function tempDir(dir = mkdtempSync(join(tmpdir(), "mise-task-"))) {
  process.on("exit", () => rmSync(dir, { recursive: true, force: true, maxRetries: 3 }));
  return dir;
}
