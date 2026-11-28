#!/usr/bin/env node
"use strict";

// Starts the Dengon program that was installed for this system. The program
// itself comes in a package of its own for each system, and npm installs the
// one that fits.

const { spawnSync } = require("node:child_process");
const fs = require("node:fs");

const supported = ["linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64"];
const system = `${process.platform}-${process.arch}`;

function program() {
  if (!supported.includes(system)) {
    return null;
  }
  try {
    return require.resolve(`@realiti4/dengon-${system}/bin/dengon`);
  } catch {
    return null;
  }
}

const file = program();
if (!file) {
  const why = supported.includes(system)
    ? `The package for this system (@realiti4/dengon-${system}) is not installed. It is an optional dependency: install again without --omit=optional and without --no-optional.`
    : `There is no Dengon package for this system (${system}). Packages exist for: ${supported.join(", ")}.`;
  console.error(`dengon: ${why}\nThe program can also be downloaded from https://github.com/realiti4/dengon/releases`);
  process.exit(1);
}

try {
  fs.chmodSync(file, 0o755);
} catch {
  // Not ours to change, for example in a read-only store. It is run as it is.
}

const result = spawnSync(file, process.argv.slice(2), { stdio: "inherit" });
if (result.error) {
  console.error(`dengon: could not start ${file}: ${result.error.message}`);
  process.exit(1);
}
process.exit(result.status === null ? 1 : result.status);
