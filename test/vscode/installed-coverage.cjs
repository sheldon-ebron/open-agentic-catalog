// Only the coverage target sets the owned report directory.
const { writeFileSync } = require("node:fs");
const { join } = require("node:path");

exports.captureHost = (phase) => {
  const directory = process.env.CATALOG_VSCODE_COVERAGE_DIR;
  if (!directory) return;
  writeFileSync(
    join(directory, `host-${phase}.json`),
    JSON.stringify({
      id: `host-${phase}`,
      build: globalThis.__catalogVSCodeCoverageBuild,
      coverage: globalThis.__catalogVSCodeCoverage,
    }),
    { flag: "wx", mode: 0o600 },
  );
};

exports.rendererCoverage = (phase) => {
  const directory = process.env.CATALOG_VSCODE_COVERAGE_DIR;
  if (!directory || !phase) return undefined;
  const documents = new Map();
  let bad = false;
  return {
    binding: "__catalogVSCodeCoverageReport",
    receive(payload) {
      try {
        if (payload.length > 4 * 1024 * 1024)
          throw new Error("Coverage checkpoint exceeds bound");
        const { id, build, event, coverage } = JSON.parse(payload);
        if (!/^[0-9a-f-]{36}$/u.test(id) || !/^[0-9a-f]{64}$/u.test(build))
          throw new Error("Invalid webview coverage identity");
        if (event === "start") {
          if (!documents.has(id)) documents.set(id, null);
        } else if (event === "checkpoint" && documents.has(id)) {
          documents.set(id, { id: `${phase}-${id}`, build, coverage });
        } else throw new Error("Missing initial webview checkpoint");
      } catch {
        bad = true;
      }
    },
    finish() {
      if (bad || !documents.size || [...documents.values()].includes(null))
        throw new Error(
          `Incomplete installed webview coverage: ${phase} (${[...documents.values()].filter(Boolean).length}/${documents.size} documents)`,
        );
      writeFileSync(
        join(directory, `renderer-${phase}.json`),
        JSON.stringify([...documents.values()]),
        { flag: "wx", mode: 0o600 },
      );
    },
  };
};
