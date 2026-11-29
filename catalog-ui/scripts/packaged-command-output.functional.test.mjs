import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { test } from "node:test";
import { captureCommandOutput } from "./packaged-command-output.mjs";

test("split UTF-8 survives a live stderr announcement and the child's JSON reply", async (t) => {
  const child = spawn(
    process.execPath,
    [
      "-e",
      `
    const character = Buffer.from("\\u20ac");
    process.stdout.write(Buffer.concat([Buffer.from('{"title":"'), character.subarray(0,1)]));
    process.stderr.write(Buffer.concat([Buffer.from('Open page '), character.subarray(0,2)]));
    require("node:readline").createInterface({input:process.stdin}).on("line", reply => {
      if (reply === "continue") process.stderr.write(Buffer.concat([character.subarray(2), Buffer.from("\\n")]));
      else if (reply === "opened") process.stdout.write(Buffer.concat([character.subarray(1), Buffer.from('"}')]));
      else process.exitCode = 2;
    });`,
    ],
    { stdio: ["pipe", "pipe", "pipe"], timeout: 5000 },
  );
  t.after(() => child.kill());
  const closed = once(child, "close");
  const firstReads = Promise.all([
    once(child.stdout, "data"),
    once(child.stderr, "data"),
  ]);
  let announcement;
  const result = captureCommandOutput(
    child,
    () => child.kill(),
    (text) => {
      if (text.endsWith("\n")) {
        announcement = text;
        child.stdin.end("opened\n");
      }
    },
  );
  // The child cannot send either suffix until both incomplete characters have
  // actually arrived. Pipe coalescing cannot turn this into a one-chunk test.
  await Promise.race([
    firstReads,
    closed.then(() => {
      throw new Error("Child closed before initial output");
    }),
  ]);
  child.stdin.write("continue\n");
  assert.deepEqual(await closed, [0, null]);
  assert.equal(announcement, "Open page \u20ac\n");
  assert.deepEqual(JSON.parse(result.stdout), { title: "\u20ac" });
  assert.equal(result.exceeded, false);
});
