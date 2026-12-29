import { execFileSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const serverRoot = path.join(repoRoot, "src", "server");
const licensesRoot = path.join(serverRoot, "licenses");
const goLicensesRoot = path.join(licensesRoot, "go");
const reportPath = path.join(serverRoot, "GO_THIRD_PARTY_NOTICES.md");
const csvPath = path.join(licensesRoot, "go-dependencies.csv");
const ignoredPackages = [
  "youtube-downloader",
  "github.com/dop251/goja/ftoa",
  // go-licenses cannot resolve module metadata through this local replacement.
  // Keep its tracked upstream MIT license in the generated report below.
  "github.com/kkdai/youtube/v2",
];
const youtubeUpstream = readFileSync(path.join(serverRoot, "third_party", "youtube", "UPSTREAM.md"), "utf8");
const youtubeVersionMatch = youtubeUpstream.match(/Source:\s*github\.com\/kkdai\/youtube\/v2,\s*(v\d+\.\d+\.\d+)/);
if (!youtubeVersionMatch) {
  throw new Error("Could not determine github.com/kkdai/youtube/v2 version from third_party/youtube/UPSTREAM.md");
}
const youtubeVersion = youtubeVersionMatch[1];
const cacheDirectory = mkdtempSync(path.join(os.tmpdir(), "yt-dl-go-go-licenses-cache-"));
const outputsDirectory = mkdtempSync(path.join(os.tmpdir(), "yt-dl-go-go-licenses-output-"));
process.on("exit", () => {
  rmSync(cacheDirectory, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  // go-licenses preserves read-only module-cache source files. Windows needs
  // that attribute cleared before Node can remove these owned temporary copies.
  if (process.platform === "win32" && existsSync(outputsDirectory)) clearTemporaryReadOnlyFiles(outputsDirectory);
  rmSync(outputsDirectory, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
});

function clearTemporaryReadOnlyFiles(directory) {
  for (const entry of readdirSync(directory, { withFileTypes: true })) {
    const filename = path.join(directory, entry.name);
    if (entry.isDirectory()) clearTemporaryReadOnlyFiles(filename);
    else if (entry.isFile()) chmodSync(filename, 0o600);
  }
}

function run(command, args, options = {}, target = {}) {
  return execFileSync(command, args, {
    cwd: serverRoot,
    encoding: "utf8",
    maxBuffer: 64 * 1024 * 1024,
    env: { ...process.env, GOCACHE: cacheDirectory, ...target },
    ...options,
  });
}

function collectFiles(directory, prefix = "", result = new Map()) {
  for (const name of readdirSync(directory)) {
    const absolutePath = path.join(directory, name);
    const relativePath = path.join(prefix, name);
    if (statSync(absolutePath).isDirectory()) collectFiles(absolutePath, relativePath, result);
    else result.set(relativePath, absolutePath);
  }
  return result;
}

function parseCsvLine(line) {
  const fields = [];
  let value = "";
  let quoted = false;
  for (let index = 0; index < line.length; index += 1) {
    const character = line[index];
    if (character === '"') {
      if (quoted && line[index + 1] === '"') {
        value += '"';
        index += 1;
      } else {
        quoted = !quoted;
      }
    } else if (character === "," && !quoted) {
      fields.push(value);
      value = "";
    } else {
      value += character;
    }
  }
  fields.push(value);
  return fields;
}

const targets = [
  ["linux", "amd64"],
  ["windows", "amd64"],
  ["darwin", "arm64"],
];
const rowByPackage = new Map();
const savedFiles = new Map();
for (const [goos, goarch] of targets) {
  const target = { GOOS: goos, GOARCH: goarch, CGO_ENABLED: "0" };
  const standardLibraryPackages = run("go", ["list", "std"], {}, target)
    .trim().split(/\r?\n/).filter(Boolean);
  const ignoreArgs = [...ignoredPackages, ...standardLibraryPackages]
    .flatMap(value => ["--ignore", value]);
  run("go-licenses", ["check", "./...", "--disallowed_types=forbidden,unknown", ...ignoreArgs], {
    stdio: ["ignore", "ignore", "inherit"],
  }, target);
  const csv = run("go-licenses", ["report", "./...", ...ignoreArgs], {}, target);
  for (const row of csv.trim().split(/\r?\n/).filter(Boolean).map(parseCsvLine)) {
    rowByPackage.set(row[0], row);
  }
  const targetOutput = path.join(outputsDirectory, `${goos}-${goarch}`);
  run("go-licenses", ["save", "./...", `--save_path=${targetOutput}`, "--force", ...ignoreArgs], {
    stdio: ["ignore", "ignore", "inherit"],
  }, target);
  for (const [relativePath, absolutePath] of collectFiles(targetOutput)) {
    const contents = readFileSync(absolutePath);
    const previous = savedFiles.get(relativePath);
    if (previous && !previous.equals(contents)) {
      throw new Error(`Conflicting generated license file across Go targets: ${relativePath}`);
    }
    if (!previous) savedFiles.set(relativePath, contents);
  }
}
rowByPackage.set("github.com/kkdai/youtube/v2", ["github.com/kkdai/youtube/v2", `https://pkg.go.dev/github.com/kkdai/youtube/v2@${youtubeVersion}`, "MIT"]);
savedFiles.set(
  path.join("github.com", "kkdai", "youtube", "v2", "LICENSE"),
  readFileSync(path.join(serverRoot, "third_party", "youtube", "LICENSE")),
);
const rows = [...rowByPackage.values()];
if (rows.length === 0) throw new Error("go-licenses returned no dependency report");
if (rows.some(row => !row[0] || !row[2] || /\bunknown\b/i.test(row[2]))) {
  const unknown = rows.filter(row => !row[0] || !row[2] || /\bunknown\b/i.test(row[2]));
  throw new Error(`Unknown Go dependency license(s): ${JSON.stringify(unknown)}`);
}

rmSync(goLicensesRoot, { recursive: true, force: true });
mkdirSync(goLicensesRoot, { recursive: true });
for (const [relativePath, contents] of savedFiles) {
  const destination = path.join(goLicensesRoot, relativePath);
  mkdirSync(path.dirname(destination), { recursive: true });
  writeFileSync(destination, contents);
}

const modules = run("go", ["list", "-m", "-f", "{{.Path}}\t{{.Version}}", "all"])
  .trim()
  .split(/\r?\n/)
  .map(line => line.split("\t"))
  .filter(([modulePath, version]) => modulePath && version)
  .sort(([a], [b]) => b.length - a.length);
const versionFor = packagePath => modules.find(([modulePath]) => packagePath === modulePath || packagePath.startsWith(`${modulePath}/`))?.[1] || "unknown";
const moduleFor = packagePath => modules.find(([modulePath]) => packagePath === modulePath || packagePath.startsWith(`${modulePath}/`))?.[0] || packagePath;

const standardLicenseDirectory = path.join(goLicensesRoot, "Go-Standard-Library");
mkdirSync(standardLicenseDirectory, { recursive: true });
copyFileSync(path.join(repoRoot, "scripts", "go-runtime-LICENSE.txt"), path.join(standardLicenseDirectory, "LICENSE"));

const gojaRoot = run("go", ["list", "-m", "-f", "{{.Dir}}", "github.com/dop251/goja"]).trim();
const gojaLicenseDirectory = path.join(goLicensesRoot, "github.com", "dop251", "goja");
const ftoaLicenseDirectory = path.join(gojaLicenseDirectory, "ftoa");
const v8LicenseDirectory = path.join(ftoaLicenseDirectory, "internal", "fast");
mkdirSync(v8LicenseDirectory, { recursive: true });
copyFileSync(path.join(gojaRoot, "ftoa", "LICENSE_LUCENE"), path.join(ftoaLicenseDirectory, "LICENSE_LUCENE"));
copyFileSync(path.join(gojaRoot, "ftoa", "internal", "fast", "LICENSE_V8"), path.join(v8LicenseDirectory, "LICENSE_V8"));

const compare = (a, b) => a < b ? -1 : a > b ? 1 : 0;
const sortedRows = rows.sort((a, b) => compare(a[0], b[0]));
const csvRows = sortedRows.map(([packagePath, , licenseName]) => {
  const version = versionFor(packagePath);
  return [packagePath, `https://pkg.go.dev/${packagePath}@${version}`, licenseName];
});
writeFileSync(csvPath, `${csvRows.map(row => row.map(field => `"${String(field).replaceAll('"', '""')}"`).join(",")).join("\n")}\n`, "utf8");

const markdownRows = sortedRows.map(([packagePath, , licenseName]) => {
  const modulePath = moduleFor(packagePath);
  const version = versionFor(packagePath);
  const source = `[source](https://pkg.go.dev/${packagePath}@${version})`;
  const licenseFiles = `[license files](licenses/go/${modulePath})`;
  return `| \`${packagePath}\` | \`${version}\` | ${licenseName} | ${source} | ${licenseFiles} |`;
});
const goModuleVersion = run("go", ["list", "-m", "-f", "{{.GoVersion}}"])
  .trim().split(".").slice(0, 2).join(".");
markdownRows.push(
  "| `github.com/dop251/goja/ftoa` (Lucent-derived implementation) | goja module version | Lucent license | [source](https://github.com/dop251/goja) | [text](licenses/go/github.com/dop251/goja/ftoa/LICENSE_LUCENE) |",
  "| `github.com/dop251/goja/ftoa/internal/fast` (V8-derived implementation) | goja module version | BSD-3-Clause | [source](https://github.com/dop251/goja) | [text](licenses/go/github.com/dop251/goja/ftoa/internal/fast/LICENSE_V8) |",
  `| Go standard library and runtime | \`${goModuleVersion}.x\` | BSD-style | [source and license](https://go.dev/LICENSE) | [text](licenses/go/Go-Standard-Library/LICENSE) |`,
);

writeFileSync(reportPath, [
  "# Go third-party notices",
  "",
  "Generated from the Go packages used by supported release targets with `go-licenses`. The CSV companion preserves package paths and license classifications; redistributed license texts and the LGPL component's source are under `licenses/go/`.",
  "",
  `The kkdai/youtube ${youtubeVersion} entry includes a local MIT-licensed compatibility patch. See [patch provenance and changes](third_party/youtube/UPSTREAM.md); the original license is retained with the source.`,
  "",
  "| Package | Version | License | Source | Included text/source |",
  "| --- | --- | --- | --- | --- |",
  ...markdownRows,
  "",
].join("\n"), "utf8");
console.log(`Generated Go notices for ${sortedRows.length + 3} packages, including the Go runtime and goja embedded notices.`);
