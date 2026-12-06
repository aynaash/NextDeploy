// @ts-check
// Runs after `npm install` / `npm ci` at the repo root.
//
// 1. Fence node_modules off from Go. Some npm packages ship Go sources (flatted
//    has golang/pkg/flatted), and `go build/test/lint ./...` does not skip
//    node_modules. A go.mod inside it makes it a separate module, so ./... in
//    the NextDeploy module never sees it.
// 2. Refuse an outdated Node loudly (engine-strict already fails installs; this
//    also catches `npm ci --engine-strict=false` and explains what to do).
import { writeFileSync } from "node:fs";
import { checkNode } from "./check-node.mjs";

writeFileSync(new URL("../../node_modules/go.mod", import.meta.url), "// Fences node_modules off from the NextDeploy Go module.\nmodule nextdeploy.invalid/node_modules\n");
process.exitCode = checkNode(process.versions.node, (s) => process.stderr.write(s));
