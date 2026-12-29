import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const generatedPaths = [
  "src/server/THIRD_PARTY_NOTICES.md",
  "src/server/GO_THIRD_PARTY_NOTICES.md",
  "src/server/NPM_THIRD_PARTY_NOTICES.md",
  "src/server/licenses",
];

for (const generator of ["generate-go-notices.mjs", "generate-npm-notices.mjs"]) {
  execFileSync(process.execPath, [path.join(repoRoot, "scripts", generator)], {
    cwd: repoRoot,
    stdio: "inherit",
  });
}

// Generators recreate files. On Windows this can leave stat-only changes in
// porcelain status even when Git's normalized contents are identical to HEAD.
const trackedChanges = execFileSync("git", ["diff", "--name-only", "HEAD", "--", ...generatedPaths], {
  cwd: repoRoot,
  encoding: "utf8",
});
const untrackedChanges = execFileSync("git", ["ls-files", "--others", "--exclude-standard", "--", ...generatedPaths], {
  cwd: repoRoot,
  encoding: "utf8",
});
const changed = trackedChanges + untrackedChanges;
if (changed.trim()) {
  process.stderr.write("Third-party notice files are out of date. Regenerate them with `npm run licenses:generate:go` and `npm run licenses:generate`.\n");
  process.stderr.write(changed);
  // Include a focused diff so CI logs show exactly how generated notice metadata drifted.
  const noticeDiff = execFileSync("git", ["diff", "HEAD", "--", "src/server/NPM_THIRD_PARTY_NOTICES.md"], {
    cwd: repoRoot,
    encoding: "utf8",
  });
  if (noticeDiff.trim()) process.stderr.write(noticeDiff);
  process.exitCode = 1;
}

// Keep the LGPL relinking guide pinned to the Go module version recorded in go.mod.
const goMod = readFileSync(path.join(repoRoot, "src/server/go.mod"), "utf8");
const goAacVersion = goMod.match(/^\s*github\.com\/tphakala\/go-aac\s+(v\S+)/m)?.[1];
const lgplGuide = readFileSync(path.join(repoRoot, "src/server/LGPL_RELINKING.md"), "utf8");
const documentedGoAacVersion = lgplGuide.match(/github\.com\/tphakala\/go-aac`\s+(v\d+\.\d+\.\d+)/)?.[1];
if (!goAacVersion || documentedGoAacVersion !== goAacVersion) {
  process.stderr.write(
    `LGPL_RELINKING.md must reference github.com/tphakala/go-aac ${goAacVersion || "(version missing from go.mod)"}; found ${documentedGoAacVersion || "nothing"}.\n`,
  );
  process.exitCode = 1;
}
