// Child processes for mise tasks. Arguments are passed as an array, never through a shell.
import { spawn } from "node:child_process";
import { constants } from "node:os";

async function start(command, args, stdout) {
  const child = spawn(command, args, { stdio: ["inherit", stdout, "inherit"] });
  // Keep the task alive until the child has handled the signal, as `exec` would.
  // A terminal already delivers Ctrl-C to the child, so forwarding it would interrupt twice.
  const forward = (signal) => {
    if (signal !== "SIGINT" || !process.stdin.isTTY) child.kill(signal);
  };
  process.on("SIGINT", forward).on("SIGTERM", forward);

  let output = "";
  child.stdout?.setEncoding("utf8").on("data", (chunk) => (output += chunk));
  const code = await new Promise((resolve) => {
    child.on("error", (err) => {
      console.error(err.code === "ENOENT" ? `${command}: command not found` : err.message);
      resolve(127);
    });
    child.on("close", (status, signal) => resolve(status ?? 128 + constants.signals[signal]));
  });

  process.off("SIGINT", forward).off("SIGTERM", forward);
  if (code !== 0) process.exit(code);
  return output;
}

/** Runs a command on the task's own stdio. Exits the task with the command's code if it fails. */
export async function run(command, args) {
  await start(command, args, "inherit");
}

/** Like `run`, but returns stdout. */
export function capture(command, args) {
  return start(command, args, "pipe");
}
