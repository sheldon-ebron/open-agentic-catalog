// Explicit real-image qualification; ordinary UI tests remain independent of Docker.
import assert from "node:assert/strict";
import { test } from "node:test";
import { spawn, execFileSync } from "node:child_process";
import { once } from "node:events";
import { readdirSync } from "node:fs";
import { createInterface } from "node:readline";
import {
  mkdtemp,
  mkdir,
  readFile,
  readdir,
  rm,
  stat,
  writeFile,
} from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { runtimeEnvironment } from "../../scripts/browser-fixture.mjs";

const ui = fileURLToPath(new URL("../../", import.meta.url));
const root = resolve(ui, "..");
const docker = (...args) =>
  execFileSync("docker", args, {
    encoding: "utf8",
    timeout: 90000,
    stdio: ["ignore", "pipe", "pipe"],
  }).trim();
const rows = (value) => (value ? value.split("\n") : []);
const projectName = /^catalog-ui-packaged-[a-z0-9]{6}$/i;
function projectResources(name) {
  assert.match(name, projectName);
  const project = name.toLowerCase();
  const filter = "label=com.docker.compose.project=" + project;
  const tags = [
    "open-agentic-catalog",
    "open-agentic-catalog-ui",
    "open-agentic-catalog-fixture",
  ]
    .map((repo) => repo + ":" + project)
    .filter((tag) => docker("image", "ls", "--quiet", tag));
  return {
    containers: rows(docker("ps", "-aq", "--no-trunc", "--filter", filter)),
    networks: rows(docker("network", "ls", "-q", "--filter", filter)),
    volumes: rows(docker("volume", "ls", "-q", "--filter", filter)),
    tags,
  };
}
const emptyProject = { containers: [], networks: [], volumes: [], tags: [] };

async function createFixture(t, cause) {
  const parent = join(root, "output/playwright/ui-interruption");
  await mkdir(parent, { recursive: true });
  const output = await mkdtemp(join(parent, "run-"));
  const scratch = join(output, "scratch");
  await mkdir(scratch, { mode: 0o700 });
  const projects = new Set();
  const report = { cause, status: "failed", fallbackCleanup: "not_needed" };
  const fixture = { scratch, projects, report, sentinel: undefined };
  t.after(async () => {
    try {
      try {
        for (const name of await readdir(scratch))
          if (projectName.test(name)) projects.add(name);
        for (const name of projects) {
          const resources = projectResources(name);
          if (
            Object.values(resources).some((list) => list.length) ||
            (await readdir(scratch)).includes(name)
          ) {
            report.fallbackCleanup = "started";
            for (const id of resources.containers) docker("rm", "-f", "-v", id);
            for (const id of resources.networks) docker("network", "rm", id);
            for (const id of resources.volumes) docker("volume", "rm", id);
            for (const tag of resources.tags) docker("image", "rm", tag);
            await rm(join(scratch, name), { recursive: true, force: true });
            assert.deepEqual(projectResources(name), emptyProject);
            report.fallbackCleanup = "completed";
          }
        }
        await rm(scratch, { recursive: true, force: true });
      } catch (error) {
        report.fallbackCleanup = "failed";
        throw error;
      } finally {
        if (fixture.sentinel) {
          try {
            assert.equal(
              docker(
                "inspect",
                "--format",
                "{{.Id}} {{.State.Status}}",
                fixture.sentinel,
              ),
              fixture.sentinel + " created",
            );
            report.unrelatedContainer = "preserved";
          } finally {
            docker("rm", "-v", fixture.sentinel);
          }
        }
      }
      if (report.status === "passed")
        assert.equal(
          report.fallbackCleanup,
          ["DOWN_FAILURE", "HELD_VOLUME"].includes(cause)
            ? "completed"
            : "not_needed",
          "Only the two deliberate teardown failures should require fallback cleanup",
        );
    } catch (error) {
      report.status = "failed";
      throw error;
    } finally {
      await writeFile(
        join(output, "report.json"),
        JSON.stringify(report, null, 2) + "\n",
      );
      console.log("Owned interruption evidence: " + output);
    }
  });
  return fixture;
}

for (const cause of [
  "SIGTERM",
  "SIGINT",
  "UNHANDLED",
  "STEP_FAILURE",
  "BROWSER_CLOSE_FAILURE",
]) {
  test(
    `packaged ${cause} drains pending browser failures and removes its owned fixture`,
    { timeout: 300000 },
    async (t) => {
      const { scratch, projects, report } = await createFixture(t, cause);
      const preload = join(scratch, "preload.mjs");
      // Use a real Playwright waiter that cannot finish before browser closure.
      // This isolates the unhandled deferred-rejection path without faking API success.
      await writeFile(
        preload,
        `
import { chromium } from ${JSON.stringify(pathToFileURL(join(ui, "node_modules/playwright/index.mjs")).href)};
let notified = false;
const cause = ${JSON.stringify(cause)};
const launch = chromium.launch.bind(chromium);
chromium.launch = async (...args) => {
  const browser = await launch(...args);
  if (cause === "BROWSER_CLOSE_FAILURE") {
    const close = browser.close.bind(browser);
    browser.close = async () => {
      await close();
      throw new Error("SYNTHETIC_PRIVATE_BROWSER_CLOSE");
    };
  }
  const newContext = browser.newContext.bind(browser);
  browser.newContext = async (...options) => {
    const context = await newContext(...options);
    const newPage = context.newPage.bind(context);
    context.newPage = async (...pageOptions) => {
      const page = await newPage(...pageOptions);
      const wait = page.waitForResponse.bind(page);
      page.waitForResponse = (...waitOptions) => {
        const response = wait(...waitOptions);
        if (!notified) {
          notified = true;
          wait(() => false);
          console.log("owned-pending-browser-wait-ready");
          if (cause === "UNHANDLED") Promise.reject(new Error("synthetic owned task failure"));
          if (cause === "STEP_FAILURE" || cause === "BROWSER_CLOSE_FAILURE") {
            const failed = Promise.reject(new Error("synthetic owned step failure"));
            void failed.catch(() => {});
            return failed;
          }
        }
        return response;
      };
      return page;
    };
    return context;
  };
  return browser;
};
`,
      );
      const child = spawn(
        process.execPath,
        ["--import", preload, "scripts/packaged-test.mjs", "compose"],
        {
          cwd: ui,
          env: { ...runtimeEnvironment(), TMPDIR: scratch },
          stdio: ["ignore", "pipe", "pipe"],
        },
      );
      const closed = once(child, "close");
      let signaled = false;
      let observed = "";
      let browserCleanupFailure = false;
      let privateSentinel = false;
      let diagnosticFragment = "";
      child.stdout.on("data", (data) => {
        observed = (observed + data).slice(-8192);
        if (
          !signaled &&
          observed.includes("owned-pending-browser-wait-ready")
        ) {
          signaled = true;
          for (const name of readdirSync(scratch))
            if (projectName.test(name)) projects.add(name);
          if (cause.startsWith("SIG")) child.kill(cause);
        }
      });
      // Native fixture output can contain private inputs; it is not copied into reports.
      child.stderr.on("data", (data) => {
        const text = diagnosticFragment + data.toString();
        browserCleanupFailure ||= text.includes("Owned browser cleanup failed");
        privateSentinel ||= text.includes("SYNTHETIC_PRIVATE_BROWSER_CLOSE");
        // Only a short transient chunk-boundary fragment is kept; reports
        // retain booleans, never native stderr or private error messages.
        diagnosticFragment = text.slice(-64);
      });
      const graceful = setTimeout(() => child.kill("SIGTERM"), 210000);
      const force = setTimeout(() => child.kill("SIGKILL"), 240000);
      try {
        const [code, exitSignal] = await closed;
        report.exitCode = code;
        report.exitSignal = exitSignal;
        assert.equal(
          signaled,
          true,
          "The real pending-browser-wait control was not reached",
        );
        assert.equal(
          code,
          1,
          "An interrupted campaign must fail after its cleanup",
        );
        if (cause === "BROWSER_CLOSE_FAILURE")
          assert.equal(
            browserCleanupFailure,
            true,
            "Browser-close failure control did not reach mandatory cleanup",
          );
        assert.equal(
          privateSentinel,
          false,
          "Private browser-close exception escaped the safe failure projection",
        );
        assert.deepEqual(
          (await readdir(scratch)).filter((name) =>
            name.startsWith("catalog-ui-packaged-"),
          ),
          [],
          "The packaged supervisor left private fixture inputs",
        );
        assert.equal(
          projects.size,
          1,
          "The control must own one exact Compose project",
        );
        for (const name of projects)
          assert.deepEqual(projectResources(name), emptyProject);
        report.status = "passed";
      } finally {
        clearTimeout(graceful);
        clearTimeout(force);
        if (child.exitCode === null && child.signalCode === null) {
          child.kill("SIGKILL");
          await closed;
        }
      }
    },
  );
}

async function refuseComposeDown(scratch) {
  const bin = join(scratch, "bin");
  await mkdir(bin);
  // Only this child's Docker CLI sees the shim. The test and fallback keep
  // their original PATH and always talk to the real engine.
  await writeFile(
    join(bin, "docker"),
    `#!/bin/sh
PATH=$PACKAGED_TEST_DOCKER_PATH
export PATH
is_down() {
  while [ "$#" -gt 3 ]; do shift; done
  [ "$#" -eq 3 ] && [ "$1" = down ] && [ "$2" = --volumes ] && [ "$3" = --remove-orphans ]
}
if [ "$1" = compose ] && [ "$2" = --env-file ] && [ "$3" = /dev/null ] && [ "$4" = -p ] && [ -f "$TMPDIR/down-project" ] && [ "$5" = "$(cat "$TMPDIR/down-project")" ] && is_down "$@"; then
  printf '%s' "$5" > "$TMPDIR/down-refused"
  echo "SYNTHETIC_PRIVATE_DOWN" >&2
  exit 71
fi
exec docker "$@"
`,
    { mode: 0o700 },
  );
  return bin;
}

for (const [cause, description] of [
  ["DOWN_FAILURE", "an owned Compose down refusal"],
  ["HELD_VOLUME", "a held PostgreSQL volume after Compose down"],
]) {
  test(
    description + " fails an otherwise successful publisher journey",
    { timeout: 600000 },
    async (t) => {
      const fixture = await createFixture(t, cause);
      const { scratch, projects, report } = fixture;
      const env = { ...runtimeEnvironment(), TMPDIR: scratch };
      if (cause === "DOWN_FAILURE") {
        const bin = await refuseComposeDown(scratch);
        env.PACKAGED_TEST_DOCKER_PATH = env.PATH;
        env.PATH = bin + ":" + env.PATH;
      }
      const child = spawn(
        process.execPath,
        ["scripts/packaged-test.mjs", "compose", "--publisher-dns"],
        {
          cwd: ui,
          env,
          stdio: ["ignore", "pipe", "pipe"],
        },
      );
      const closed = once(child, "close");
      const graceful = setTimeout(() => child.kill("SIGTERM"), 520000);
      const force = setTimeout(() => child.kill("SIGKILL"), 550000);
      let name,
        holder,
        volume,
        cleanupAnnounced = false,
        journeyPassed = false,
        inspection = false,
        retained = false,
        privateText = false,
        browserCleaned = false;
      createInterface({ input: child.stderr }).on("line", (line) => {
        inspection ||=
          !!name &&
          line ===
            "Cleanup requires inspection of owned project " +
              name.toLowerCase();
        retained ||=
          !!name &&
          line ===
            "Private fixture inputs retained for inspection: " +
              join(scratch, name);
        privateText ||= line.includes("SYNTHETIC_PRIVATE_DOWN");
      });
      try {
        for await (const line of createInterface({ input: child.stdout })) {
          if (line === "Checking publisher-dns-disabled") {
            const names = (await readdir(scratch)).filter((n) =>
              projectName.test(n),
            );
            assert.equal(names.length, 1);
            [name] = names;
            projects.add(name);
            if (cause === "DOWN_FAILURE")
              await writeFile(
                join(scratch, "down-project"),
                name.toLowerCase(),
                { flag: "wx" },
              );
            const db = docker(
              "ps",
              "-q",
              "--filter",
              "label=com.docker.compose.project=" + name.toLowerCase(),
              "--filter",
              "label=com.docker.compose.service=postgres",
            );
            const image = docker("inspect", "--format", "{{.Image}}", db);
            if (cause === "HELD_VOLUME") {
              const mounts = JSON.parse(
                docker("inspect", "--format", "{{json .Mounts}}", db),
              );
              const data = mounts.filter(
                (m) =>
                  m.Type === "volume" &&
                  m.Destination === "/var/lib/postgresql",
              );
              assert.equal(data.length, 1);
              volume = data[0].Name;
              assert.equal(
                docker(
                  "volume",
                  "inspect",
                  "--format",
                  '{{index .Labels "com.docker.compose.project"}}',
                  volume,
                ),
                name.toLowerCase(),
              );
              // A stopped independent container holds the mount across a real down.
              holder = docker(
                "create",
                "--pull=never",
                "--network=none",
                "--mount",
                "type=volume,source=" +
                  volume +
                  ",target=/var/lib/postgresql,readonly",
                "--entrypoint",
                "/bin/true",
                image,
              );
            } else {
              fixture.sentinel = docker(
                "create",
                "--pull=never",
                "--network=none",
                "--entrypoint",
                "/bin/true",
                image,
              );
              assert.match(fixture.sentinel, /^[a-f0-9]{64}$/);
            }
          }
          cleanupAnnounced ||=
            line === "Owned infrastructure and private fixture cleanup passed";
          privateText ||= line.includes("SYNTHETIC_PRIVATE_DOWN");
          journeyPassed ||= line === "Packaged Publisher DNS workflow passed";
          browserCleaned ||= line === "Owned browser cleanup passed";
        }
        [report.exitCode, report.exitSignal] = await closed;
        assert.equal(journeyPassed, true);
        assert.equal(browserCleaned, true);
        assert.equal(report.exitCode, 1);
        assert.equal(report.exitSignal, null);
        assert.equal(cleanupAnnounced, false);
        assert.equal(inspection, true);
        assert.equal(retained, true);
        assert.equal(privateText, false);
        assert(
          (await stat(join(scratch, name, "fixture", "api.json"))).isFile(),
        );
        const remaining = projectResources(name);
        if (cause === "HELD_VOLUME") {
          assert.deepEqual(remaining.containers, []);
          assert.deepEqual(remaining.networks, []);
          assert.deepEqual(remaining.volumes, [volume]);
          assert.equal(
            docker("inspect", "--format", "{{.Id}} {{.State.Status}}", holder),
            holder + " created",
          );
        } else {
          assert.equal(
            await readFile(join(scratch, "down-refused"), "utf8"),
            name.toLowerCase(),
          );
          assert(remaining.containers.length > 0);
        }
        report.status = "passed";
      } finally {
        clearTimeout(graceful);
        clearTimeout(force);
        if (child.exitCode === null && child.signalCode === null) {
          child.kill("SIGKILL");
          await closed;
        }
        [report.exitCode, report.exitSignal] = await closed;
        if (holder) docker("rm", "-v", holder);
      }
    },
  );
}
