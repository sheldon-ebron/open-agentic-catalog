import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import {
  authoredPluginDocuments,
  packAuthoredPlugin,
} from "./authoring-archive.mjs";

async function archiveFixture(t) {
  const directory = await mkdtemp(join(tmpdir(), "authored-plugin-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  return (documents, bytes) =>
    packAuthoredPlugin(directory, documents, async (_command, args) => {
      if (!bytes) assert.fail("Invalid documents reached the archive runner");
      const [input, output] = args.slice(-2);
      assert.equal(dirname(input), directory);
      assert.equal(dirname(output), directory);
      assert.deepEqual(JSON.parse(await readFile(input, "utf8")), documents);
      await writeFile(output, bytes, { flag: "wx" });
    });
}

test("Plugin packaging measures the document limit in UTF-8 bytes", async (t) => {
  const pack = await archiveFixture(t);
  const documents = structuredClone(authoredPluginDocuments);
  const skill = documents.find((item) => item.path.endsWith("SKILL.md"));
  const room = 16384 - Buffer.byteLength(skill.content);
  skill.content += "é".repeat(Math.floor(room / 2)) + "x".repeat(room % 2);
  assert.equal(Buffer.byteLength(skill.content), 16384);
  const archive = Buffer.from("inert archive");
  assert.deepEqual(await pack(documents, archive), archive);

  skill.content += "x";
  assert.ok(skill.content.length < 16384);
  await assert.rejects(pack(documents), /Invalid owned Plugin/);
});

test("Plugin packaging returns the exact archive bytes up to 64 KiB", async (t) => {
  const pack = await archiveFixture(t);
  const archive = Buffer.alloc(65536, 0xab);
  assert.deepEqual(await pack(authoredPluginDocuments, archive), archive);
  await assert.rejects(
    pack(authoredPluginDocuments, Buffer.alloc(65537, 0xab)),
    /archive exceeds its fixture bound/,
  );
});

test("Plugin download packaging rejects extra, missing, duplicate, oversized and unsafe paths before tools or files", async () => {
  for (const documents of [
    null,
    [],
    authoredPluginDocuments.slice(1),
    [...authoredPluginDocuments, authoredPluginDocuments[0]],
    authoredPluginDocuments.map((item, index) =>
      index === 0 ? { ...item, path: "../plugin.json" } : item,
    ),
    authoredPluginDocuments.map((item, index) =>
      index === 0 ? { ...item, content: "x".repeat(16385) } : item,
    ),
  ]) {
    await assert.rejects(
      packAuthoredPlugin("/must-not-write", documents, () =>
        assert.fail("must not execute a tool"),
      ),
      /Invalid owned/,
    );
  }
});
