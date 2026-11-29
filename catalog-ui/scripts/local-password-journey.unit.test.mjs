import assert from "node:assert/strict";
import { writeFileSync } from "node:fs";
import { test } from "node:test";
import { mkdtemp, mkdir, readFile, readdir, rm, stat } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { localPasswordJourney } from "./local-password-journey.mjs";

for (const failure of ["engine", "build", "cleanup"]) {
  test(`password qualification ${failure} refusal preserves the safe cleanup outcome`, async (t) => {
    const root = await mkdtemp(join(tmpdir(), "catalog-password-unit-"));
    t.after(() => rm(root, { recursive: true, force: true }));
    const privateDirectory = join(root, "private");
    await mkdir(privateDirectory, { mode: 0o700 });
    const calls = [];
    let cleanupStarted = 0;
    const command = async (args) => {
      calls.push(args);
      if (
        args[0] === (failure === "engine" ? "python3" : "make") ||
        (failure === "cleanup" && args[0] === "docker")
      )
        throw new Error("private-failure-sentinel");
      return "";
    };
    await assert.rejects(
      localPasswordJourney({
        command,
        root,
        privateDirectory,
        image: "backend:owned-unit",
        uiImage: "ui:owned-unit",
        onBrowser() {
          assert.fail("A refused prerequisite must not launch a browser");
        },
        onCleanup() {
          cleanupStarted++;
        },
      }),
      /Local password workflow incomplete/,
    );
    assert.equal(cleanupStarted, 1);
    if (failure === "engine") assert.equal(calls.length, 1);
    else if (failure === "build")
      assert.deepEqual(
        calls.filter((args) => args[0] === "docker"),
        [
          ["docker", "image", "ls", "--quiet", "backend:owned-unit"],
          ["docker", "image", "ls", "--quiet", "ui:owned-unit"],
        ],
      );
    if (failure === "cleanup")
      assert((await stat(privateDirectory)).isDirectory());
    else await assert.rejects(stat(privateDirectory), { code: "ENOENT" });
    const output = join(root, "output/playwright/local-passwords");
    const directories = await readdir(output);
    assert.equal(directories.length, 1);
    const raw = await readFile(
      join(output, directories[0], "report.json"),
      "utf8",
    );
    assert(!raw.includes("private-failure-sentinel"));
    assert.deepEqual(JSON.parse(raw), {
      status: "failed",
      phase: "build",
      checks: [],
      cleanup: failure === "cleanup" ? "failed" : "passed",
    });
  });
}

for (const [startup, ownership] of [
  ["returned", "owned"],
  ["returned", "foreign tag"],
  ["interrupted", "owned"],
  ["interrupted", "foreign tag"],
  ["returned", "replaced project"],
]) {
  test(`password fixture cleanup after launcher ${startup} (${ownership})`, async (t) => {
    const root = await mkdtemp(join(tmpdir(), "catalog-password-unit-"));
    t.after(() => rm(root, { recursive: true, force: true }));
    const privateDirectory = join(root, "private");
    const directory = join(privateDirectory, "passwords");
    const envFile = join(directory, "compose.env");
    const composeFile = join(directory, "compose.single.json");
    const project = "catalog-docs-1234abcd";
    const frontend = "open-agentic-catalog-tutorial-tls:catalog-docs-1234abcd";
    const otherProject = "catalog-docs-0000abcd";
    const otherTag = "open-agentic-catalog-tutorial-tls:catalog-docs-0000abcd";
    const image = "backend:owned-unit",
      uiImage = "ui:owned-unit";
    const docker = [];
    function writeInputs(name, tag) {
      writeFileSync(
        envFile,
        `COMPOSE_PROJECT_NAME="${name}"\nCATALOG_TUTORIAL_FRONTEND_IMAGE="open-agentic-catalog-tutorial-tls:${name}"\n`,
        { mode: 0o600 },
      );
      writeFileSync(
        composeFile,
        JSON.stringify({
          name,
          services: { frontend: { image: tag } },
        }),
        { mode: 0o600 },
      );
    }
    const command = async (args) => {
      if (args.includes("local-auth-up")) {
        await mkdir(directory, { mode: 0o700, recursive: true });
        writeInputs(project, ownership === "foreign tag" ? otherTag : frontend);
        if (startup === "interrupted") throw new Error("Launcher interrupted");
        // A returned launcher has no accounts file, so the journey stops before login.
      }
      if (args[0] === "docker") {
        docker.push(args);
        if (args[1] === "image" && args[2] === "ls") return "fixture-image-id";
      }
      return "";
    };
    await assert.rejects(
      localPasswordJourney({
        command,
        root,
        privateDirectory,
        image,
        uiImage,
        onCleanup() {
          if (ownership === "replaced project")
            writeInputs(otherProject, otherTag);
        },
      }),
      /Local password workflow incomplete/,
    );
    const output = join(root, "output/playwright/local-passwords");
    const [run] = await readdir(output);
    const report = JSON.parse(
      await readFile(join(output, run, "report.json"), "utf8"),
    );
    assert.deepEqual(report, {
      status: "failed",
      phase: "launcher-startup",
      checks: [],
      cleanup: ownership === "owned" ? "passed" : "failed",
    });
    if (ownership !== "owned") {
      assert.deepEqual(docker, []);
      assert((await stat(composeFile)).isFile());
      return;
    }
    const filter = "label=com.docker.compose.project=" + project;
    assert.deepEqual(docker, [
      [
        "docker",
        "compose",
        "--project-name",
        project,
        "--env-file",
        envFile,
        "--file",
        composeFile,
        "down",
        "--volumes",
        "--remove-orphans",
      ],
      ["docker", "ps", "-aq", "--filter", filter],
      ["docker", "network", "ls", "-q", "--filter", filter],
      ["docker", "volume", "ls", "-q", "--filter", filter],
      ...[image, uiImage, frontend].flatMap((tag) => [
        ["docker", "image", "ls", "--quiet", tag],
        ["docker", "image", "rm", tag],
      ]),
    ]);
    await assert.rejects(stat(privateDirectory), { code: "ENOENT" });
  });
}
