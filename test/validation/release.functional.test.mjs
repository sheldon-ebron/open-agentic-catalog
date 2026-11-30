// Run the release comparison against an independently tagged local contract.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { cp, mkdir, symlink, writeFile } from "node:fs/promises";
import path from "node:path";
import { test } from "node:test";
import { DIRECTORY, ROOT } from "./runner.mjs";
import { fixture, owned } from "./test-fixture.mjs";

test("release comparison uses the tagged contract and propagates the breaking result", async () => {
  await owned(async (root) => {
    const control = path.join(root, "api/openapi/control-v1.yaml");
    const checker = path.join(root, "test/compatibility");
    const validation = path.join(root, "test/validation");
    for (const dir of [path.dirname(control), checker, validation]) await mkdir(dir, { recursive: true });
    await cp(path.join(ROOT, "test/compatibility/check.py"), path.join(checker, "check.py"));
    for (const name of ["runner.mjs", "input.mjs", "process.mjs"]) await cp(path.join(DIRECTORY, name), path.join(validation, name));
    for (const name of ["redocly.yaml", "package.json", "package-lock.json", "tools", ".tools", "node_modules"]) {
      await symlink(path.join(DIRECTORY, name), path.join(validation, name));
    }
    const git = (...args) => execFileSync("git", ["-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
      "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.hooksPath=/dev/null", ...args], { encoding: "utf8" });
    const doc = fixture();
    await writeFile(control, JSON.stringify(doc));
    git("init", "-q"); git("add", "api"); git("commit", "-qm", "Released contract"); git("tag", "v1.0.0");
    const commit = git("rev-parse", "HEAD").trim();
    const policy = path.join(checker, "baseline.json");
    await writeFile(policy, JSON.stringify({ tag: "v1.0.0", commit }));
    const run = () => execFileSync("python3", ["-B", path.join(checker, "check.py"), "api"], {
      cwd: root, encoding: "utf8", stdio: "pipe", timeout: 90000,
    });
    doc.paths["/items"].get.description = "More detail";
    await writeFile(control, JSON.stringify(doc));
    assert.match(run(), /Passed api comparison/);
    doc.paths["/items"].parameters.push({ name: "required", in: "query", required: true, schema: { type: "string" } });
    await writeFile(control, JSON.stringify(doc));
    assert.throws(run, (error) => {
      assert.equal(error.status, 1);
      const report = error.stdout.trim().split("\n").map((line) => JSON.parse(line)).find(({ tool }) => tool === "oasdiff");
      assert.deepEqual(report?.changes.map(({ id }) => id), ["new-required-request-parameter"]);
      return true;
    });
    await writeFile(policy, JSON.stringify({ tag: "v1.0.0", commit: "0".repeat(40) }));
    assert.throws(run, (error) => error.status !== 0 && error.stderr.includes("points to"));
    git("tag", "-d", "v1.0.0");
    assert.throws(run, (error) => error.status !== 0 && error.stderr.includes("refs/tags/v1.0.0"));
  });
});
