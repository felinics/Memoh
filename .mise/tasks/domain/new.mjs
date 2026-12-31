#!/usr/bin/env node
//MISE description="Scaffold a new domain and Protobuf contract from server/domains/_template (NAME=<domain> [PREFIX=<prefix>])"
import { fail, run } from "../../lib/run.mjs";

const { NAME: name, PREFIX: prefix } = process.env;
if (!name) fail("Usage: NAME=<domain> [PREFIX=<prefix>] mise run domain:new");
await run("go", ["run", "./server/tools/scaffold", "-name", name, ...(prefix ? ["-prefix", prefix] : [])]);
await run("buf", ["generate"]);
