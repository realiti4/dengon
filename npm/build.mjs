// Puts the npm packages together from the files of a release: one package
// per system that holds the program, and the package `dengon`, which starts
// the one that fits. Nothing is fetched at install time.
//
//   node npm/build.mjs <version> <folder with the release archives> <output folder>

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const [version, archives, out] = process.argv.slice(2);
if (!version || !archives || !out) {
  console.error("usage: node npm/build.mjs <version> <folder with the release archives> <output folder>");
  process.exit(2);
}
const here = path.dirname(fileURLToPath(import.meta.url));
const scope = "@realiti4";
const repository = { type: "git", url: "git+https://github.com/realiti4/dengon.git" };
// The name a release archive carries, and the names npm uses for the same system.
const systems = [
  { archive: "linux_amd64", os: "linux", cpu: "x64" },
  { archive: "linux_arm64", os: "linux", cpu: "arm64" },
  { archive: "darwin_amd64", os: "darwin", cpu: "x64" },
  { archive: "darwin_arm64", os: "darwin", cpu: "arm64" },
];

fs.rmSync(out, { recursive: true, force: true });
const optional = {};
for (const system of systems) {
  const name = `${scope}/dengon-${system.os}-${system.cpu}`;
  const dir = path.join(out, `dengon-${system.os}-${system.cpu}`);
  fs.mkdirSync(path.join(dir, "bin"), { recursive: true });
  const archive = path.join(archives, `dengon_${version}_${system.archive}.tar.gz`);
  execFileSync("tar", ["-xzf", archive, "-C", path.join(dir, "bin"), "dengon"]);
  fs.chmodSync(path.join(dir, "bin", "dengon"), 0o755);
  fs.copyFileSync(path.join(here, "..", "LICENSE"), path.join(dir, "LICENSE"));
  fs.writeFileSync(path.join(dir, "README.md"), `The Dengon program for ${system.os} on ${system.cpu}. Install \`dengon\`, which picks the right one.\n`);
  fs.writeFileSync(path.join(dir, "package.json"), JSON.stringify({
    name, version,
    description: `The Dengon program for ${system.os} on ${system.cpu}. Installed by the package dengon.`,
    license: "MIT", repository, homepage: "https://github.com/realiti4/dengon",
    os: [system.os], cpu: [system.cpu], files: ["bin"],
  }, null, 2) + "\n");
  optional[name] = version;
}

const launcher = path.join(out, "dengon");
fs.mkdirSync(path.join(launcher, "bin"), { recursive: true });
fs.copyFileSync(path.join(here, "launcher", "bin", "dengon.js"), path.join(launcher, "bin", "dengon.js"));
fs.chmodSync(path.join(launcher, "bin", "dengon.js"), 0o755);
fs.copyFileSync(path.join(here, "launcher", "README.md"), path.join(launcher, "README.md"));
fs.copyFileSync(path.join(here, "..", "LICENSE"), path.join(launcher, "LICENSE"));
fs.writeFileSync(path.join(launcher, "package.json"), JSON.stringify({
  name: "dengon", version,
  description: "Get a second opinion from another coding agent or hand work to another project, right from your chat. For Claude Code and Codex.",
  license: "MIT", repository, homepage: "https://github.com/realiti4/dengon",
  keywords: ["claude-code", "codex", "mcp", "coding-agents", "agent-communication"],
  bin: { dengon: "bin/dengon.js" }, files: ["bin"], engines: { node: ">=18" },
  optionalDependencies: optional,
}, null, 2) + "\n");
console.log(`built ${systems.length + 1} packages for ${version} in ${out}`);
