#!/usr/bin/env node
//MISE description="Build and pack offline native release artifacts for the unified memoh client"
import { run } from "../../lib/run.mjs";

process.umask(0o077);
Object.assign(process.env, {
  GOWORK: "off",
  GOENV: "off",
  GOFLAGS: "",
  GOTOOLCHAIN: "local",
  GOPROXY: "off",
  GONOPROXY: "none",
  GOSUMDB: "off",
  GOVCS: "*:off",
  CGO_ENABLED: "0",
});
for (const key of ["GOOS", "GOARCH", "GOAMD64", "GOARM64", "GOEXPERIMENT"]) delete process.env[key];
await run(process.execPath, ["cli/release/scripts/pack.mjs", ...process.argv.slice(2)]);
