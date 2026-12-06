import assert from "node:assert/strict";
import childProcess, { execFileSync } from "node:child_process";
import fs from "node:fs";
import {
  mkdir,
  mkdtemp,
  readFile,
  readdir,
  rm,
  writeFile,
} from "node:fs/promises";
import { syncBuiltinESMExports } from "node:module";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { test } from "node:test";
import { qualifyRemote } from "./remote.mjs";
import { qualifyRunners } from "./runners.mjs";
import { systemExecutable } from "./system-executable.mjs";

test("Remote SSH refuses a missing client before allocating fixture resources", async (t) => {
  const parent = await mkdtemp(join(tmpdir(), "vscode-remote-preflight-"));
  t.after(() => rm(parent, { recursive: true, force: true }));
  const realpath = fs.realpathSync;
  t.mock.method(fs, "realpathSync", (path, ...args) => {
    if (path === "/usr/bin/ssh") {
      throw Object.assign(new Error("Missing fixture prerequisite"), {
        code: "ENOENT",
      });
    }
    return realpath(path, ...args);
  });
  syncBuiltinESMExports();
  try {
    await assert.rejects(
      qualifyRemote(parent, "", "", join(parent, "unused.vsix")),
      /requires a trusted executable at \/usr\/bin\/ssh$/u,
    );
    assert.deepEqual(await readdir(parent), []);
  } finally {
    t.mock.restoreAll();
    syncBuiltinESMExports();
  }
});

test("Docker runner leaves no work directory when the qualification report cannot be written", async (t) => {
  const parent = await mkdtemp(join(tmpdir(), "vscode-docker-report-"));
  t.after(() => rm(parent, { recursive: true, force: true }));
  const vsix = join(parent, "hash-input.vsix");
  await mkdir(join(parent, "runner-qualification.json"));
  await writeFile(vsix, "Only read for the fixture report digest");

  await assert.rejects(qualifyRunners(parent, "", vsix), { code: "EISDIR" });
  assert.deepEqual((await readdir(parent)).sort(), [
    "hash-input.vsix",
    "runner-qualification.json",
  ]);
});

for (const [phase, rejectPull] of [
  ["after an image is created", false],
  ["after the local registry pull fails", true],
]) {
  test(`Docker setup and cleanup use the same system CLI ${phase}`, async (t) => {
    const work = await mkdtemp(join(tmpdir(), "vscode-docker-cleanup-"));
    const originalPath = process.env.PATH;
    t.after(async () => {
      if (originalPath === undefined) delete process.env.PATH;
      else process.env.PATH = originalPath;
      await rm(work, { recursive: true, force: true });
    });
    const bin = join(work, "bin");
    const parent = join(work, "fixture");
    const config = join(work, "docker-config");
    const vsix = join(work, "hash-input.vsix");
    await Promise.all([mkdir(bin), mkdir(parent), mkdir(config)]);
    await writeFile(join(bin, "docker"), "#!/bin/sh\nexit 97\n", {
      mode: 0o700,
    });
    await writeFile(join(config, "config.json"), '{"auths":{}}');
    await writeFile(vsix, "Only read for the fixture report digest");
    process.env.PATH = [bin, originalPath].filter(Boolean).join(delimiter);

    const docker = systemExecutable("/usr/bin/docker");
    const environment = {
      ...process.env,
      DOCKER_CONFIG: config,
      DOCKER_HOST: "unix:///var/run/docker.sock",
      DOCKER_CONTEXT: "",
      DOCKER_TLS_VERIFY: "",
      DOCKER_CERT_PATH: "",
    };
    const matchingImages = (tag) =>
      execFileSync(
        docker,
        ["image", "ls", "-q", "--filter", `reference=${tag}`],
        {
          env: environment,
          encoding: "utf8",
          timeout: 10000,
        },
      ).trim();
    const interruption = new Error("Controlled failure after image creation");
    let ownedTag;
    const pull = rejectPull
      ? t.mock.method(
          childProcess,
          "execFile",
          (file, args, _options, callback) => {
            assert.equal(file, docker);
            assert.deepEqual(args.slice(0, 2), ["pull", "--quiet"]);
            assert.match(
              args[2],
              /^127\.0\.0\.1:\d+\/owned\/mcp@sha256:[a-f0-9]{64}$/u,
            );
            callback(new Error("Controlled pull failure"));
          },
        )
      : undefined;
    syncBuiltinESMExports();
    try {
      try {
        await assert.rejects(
          qualifyRunners(
            parent,
            "",
            vsix,
            process.env.CATALOG_VSCODE_UVX,
            process.env.CATALOG_VSCODE_GO,
            {
              afterImageBuild(tag) {
                ownedTag = tag;
                assert.ok(
                  matchingImages(tag),
                  "Docker created the owned image",
                );
                if (!rejectPull) throw interruption;
              },
            },
          ),
          rejectPull
            ? { message: "Owned Docker digest pull failed" }
            : (error) => error === interruption,
        );
        if (pull) assert.equal(pull.mock.callCount(), 1);
      } finally {
        t.mock.restoreAll();
        syncBuiltinESMExports();
      }
      assert.ok(ownedTag);
      assert.equal(matchingImages(ownedTag), "");
      assert.deepEqual(await readdir(parent), ["runner-qualification.json"]);
      const report = JSON.parse(
        await readFile(join(parent, "runner-qualification.json"), "utf8"),
      );
      assert.equal(report.status, "failed");
      assert.equal(report.cleanup, "passed");
    } finally {
      if (ownedTag && matchingImages(ownedTag))
        execFileSync(docker, ["image", "rm", ownedTag], {
          env: environment,
          timeout: 10000,
        });
    }
  });
}
