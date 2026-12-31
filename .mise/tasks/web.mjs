#!/usr/bin/env node
//MISE description="Start the Memoh customer web portal Vite dev server (default http://localhost:3000, honors .worktree.env)"
import { startWeb } from "../lib/stack.mjs";

await startWeb(["."]);
