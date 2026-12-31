import { spawnSync } from "node:child_process";

const tools =
  process.platform === "win32"
    ? [["clip"]]
    : [["pbcopy"], ["wl-copy"], ["xclip", "-selection", "clipboard"], ["xsel", "--clipboard", "--input"]];

/** Copies text with the first clipboard tool that works. Returns false if there is none. */
export function copyToClipboard(text) {
  // wl-copy and xclip stay in the background, so their stdout must not be a pipe.
  return tools.some(
    ([command, ...args]) => spawnSync(command, args, { input: text, stdio: ["pipe", "ignore", "inherit"] }).status === 0,
  );
}

/** Prints a one-time code: alone with RAW=1, otherwise with details and a clipboard copy unless NO_CLIP=1. */
export function printCode(label, code, details) {
  if (process.env.RAW === "1") {
    console.log(code);
    return;
  }
  const copied = process.env.NO_CLIP !== "1" && copyToClipboard(code) ? " · copied to clipboard" : "";
  console.log(`${label}: ${code}  (${details}${copied})`);
}
