import { run } from "./run.mjs";
import { installWebDeps } from "./stack.mjs";

await installWebDeps();
await run("pnpm", ["run", "generate"]);
