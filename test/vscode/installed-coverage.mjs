// Instrument original sources in the private desktop VSIX and report validated hits.
import { createHash } from "node:crypto";
import { readFile, stat, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { join, resolve } from "node:path";
import { reconcileCoverage } from "../../catalog-ui/scripts/e2e-coverage.mjs";

const require = createRequire(
  new URL("../../catalog-ui/package.json", import.meta.url),
);
const { createInstrumenter } = require("istanbul-lib-instrument");
const { createContext } = require("istanbul-lib-report");
const reports = require("istanbul-reports");

const hostPhases = [
  "consent",
  "capabilities",
  "official",
  "empty",
  "multi",
  "restricted",
];
const rendererPhases = ["consent", "capabilities", "official"];
const media = [
  "extensions/vscode/media/a2a.js",
  "extensions/vscode/media/catalog.js",
];
const comparePaths = (left, right) => left.localeCompare(right, "en");

// The observer installs the binding before resuming the frame. Record startup,
// observer polls and native unloads so disposed frames keep their latest hits.
function rendererCheckpoint() {
  if (globalThis.__catalogVSCodeCoverageFlush) {
    globalThis.__catalogVSCodeCoverageFlush();
    return;
  }
  const id = crypto.randomUUID();
  const build = globalThis.__catalogVSCodeCoverageBuild;
  let previous;
  const flush = () => {
    const report = globalThis.__catalogVSCodeCoverageReport;
    if (typeof report !== "function") return;
    const coverage = Object.fromEntries(
      Object.entries(globalThis.__catalogVSCodeCoverage).map(
        ([path, { s, f, b }]) => [path, { s, f, b }],
      ),
    );
    const payload = JSON.stringify({
      event: "checkpoint",
      id,
      build,
      coverage,
    });
    if (payload === previous) return;
    if (!previous) report(JSON.stringify({ event: "start", id, build }));
    report(payload);
    previous = payload;
  };
  globalThis.__catalogVSCodeCoverageFlush = flush;
  globalThis.addEventListener("beforeunload", flush);
  globalThis.addEventListener("pagehide", flush);
  flush();
}

export async function instrumentInstalled(
  root,
  destination,
  manifestPath,
  hostFiles,
) {
  const host = hostFiles.map((name) => `extensions/vscode/src/${name}.ts`);
  if (!manifestPath || !host.length)
    throw new Error("Missing installed coverage inputs");
  const sources = {};
  const inventory = {};
  const transformed = new Map();
  const hash = createHash("sha256");
  for (const path of [...host, ...media].sort(comparePaths)) {
    const bytes = await readFile(join(root, path));
    sources[path] = bytes.toString("utf8");
    hash.update(path).update("\0").update(bytes).update("\0");
  }
  const build = hash.digest("hex");
  for (const [path, source] of Object.entries(sources)) {
    const renderer = path.endsWith(".js");
    const instrumenter = createInstrumenter({
      esModules: !renderer,
      coverageVariable: "__catalogVSCodeCoverage",
      coverageGlobalScope: "globalThis",
      coverageGlobalScopeFunc: false,
      parserPlugins: renderer ? [] : ["typescript"],
      compact: false,
    });
    let code = instrumenter.instrumentSync(source, path);
    code += `\n;globalThis.__catalogVSCodeCoverageBuild = ${JSON.stringify(build)};\n`;
    inventory[path] = instrumenter.lastFileCoverage();
    if (renderer) {
      code += `;(${rendererCheckpoint.toString()})();\n`;
      await writeFile(join(destination, "media", path.split("/").at(-1)), code);
    } else transformed.set(join(root, path), code);
  }
  await writeFile(manifestPath, JSON.stringify({ build, sources, inventory }), {
    flag: "wx",
  });
  return transformed;
}

async function readCoverage(path) {
  if ((await stat(path)).size > 16 * 1024 * 1024)
    throw new Error("Installed coverage input exceeds bound");
  return JSON.parse(await readFile(path, "utf8"));
}

export async function reportInstalled(root, manifestPath, output) {
  const manifest = await readCoverage(manifestPath);
  const hash = createHash("sha256");
  for (const name of Object.keys(manifest.inventory).sort(comparePaths)) {
    const source = await readFile(join(root, name), "utf8");
    if (source !== manifest.sources[name])
      throw new Error("Installed coverage source changed");
    hash.update(name).update("\0").update(source).update("\0");
  }
  if (hash.digest("hex") !== manifest.build)
    throw new Error("Installed coverage build changed");

  const documents = [];
  const phases = {};
  for (const phase of hostPhases) {
    const host = await readCoverage(join(output, `host-${phase}.json`));
    requireHits([host], "extensions/vscode/src/");
    documents.push(host);
    phases[phase] = { host: true };
  }
  for (const phase of rendererPhases) {
    const renderers = await readCoverage(
      join(output, `renderer-${phase}.json`),
    );
    requireHits(renderers, "extensions/vscode/media/");
    for (const document of renderers) {
      document.coverage = Object.fromEntries(
        Object.entries(document.coverage).map(([path, { s, f, b }]) => [
          path,
          { ...manifest.inventory[path], s, f, b },
        ]),
      );
      documents.push(document);
    }
    phases[phase].rendererDocuments = renderers.length;
  }
  const map = reconcileCoverage(manifest, documents);
  for (const name of ["extensions/vscode/src/extension.ts", ...media]) {
    if (map.fileCoverageFor(name).toSummary().lines.covered === 0)
      throw new Error(`Missing installed editor coverage for ${name}`);
  }
  reports
    .create("lcovonly", { projectRoot: root })
    .execute(createContext({ dir: output, coverageMap: map }));
  await writeFile(
    join(output, "summary.json"),
    JSON.stringify(
      {
        build: manifest.build,
        phases,
        files: map.files(),
        totals: map.getCoverageSummary().toJSON(),
      },
      null,
      2,
    ) + "\n",
    { flag: "wx" },
  );
}

function requireHits(documents, prefix) {
  if (
    !documents.length ||
    documents.some(
      ({ coverage }) =>
        !Object.keys(coverage).length ||
        Object.keys(coverage).some((name) => !name.startsWith(prefix)) ||
        !Object.values(coverage).some((file) =>
          Object.values(file.s).some((hits) => hits > 0),
        ),
    )
  )
    throw new Error(`Missing or misplaced installed coverage: ${prefix}`);
}

if (resolve(process.argv[1] ?? "") === resolve(import.meta.filename)) {
  const [inventory, output] = process.argv.slice(2);
  await reportInstalled(
    resolve(import.meta.dirname, "../.."),
    inventory,
    output,
  );
}
