import assert from "node:assert/strict";
import { test } from "node:test";
import { PassThrough } from "node:stream";
import { finished } from "node:stream/promises";
import {
  captureCommandOutput,
  parseComposePS,
} from "./packaged-command-output.mjs";

test("Compose ps preserves every row in JSON arrays and newline-delimited output", () => {
  const api = { Service: "api", State: "running" };
  const worker = { Service: "worker", State: "exited" };
  const expected = [api, worker];
  assert.deepEqual(parseComposePS(JSON.stringify(expected)), expected);
  assert.deepEqual(parseComposePS(JSON.stringify(expected, null, 2)), expected);
  assert.deepEqual(
    parseComposePS(`${JSON.stringify(api)}\r\n${JSON.stringify(worker)}\r\n`),
    expected,
  );
  assert.deepEqual(parseComposePS(JSON.stringify(api)), [api]);
  assert.deepEqual(parseComposePS("\n"), []);
  assert.deepEqual(parseComposePS("[]"), []);
  assert.throws(() => parseComposePS(`${JSON.stringify(api)}\n{`), SyntaxError);
});

test("stdout and live stderr preserve independent split UTF-8 characters", async () => {
  const stdout = new PassThrough(),
    stderr = new PassThrough();
  const diagnostics = [];
  const result = captureCommandOutput({ stdout, stderr }, assert.fail, (text) =>
    diagnostics.push(text),
  );
  const value = Buffer.from("\u20ac");
  stdout.write(value.subarray(0, 1));
  stderr.write(value.subarray(0, 2));
  stdout.write(value.subarray(1));
  stderr.write(value.subarray(2));
  assert.deepEqual(diagnostics, ["\u20ac"]);
  stdout.end(Buffer.from([0xc3]));
  stderr.end(" done");
  await Promise.all([finished(stdout), finished(stderr)]);
  assert.deepEqual(result, {
    stdout: "\u20ac\ufffd",
    stderr: "\u20ac done",
    exceeded: false,
  });
  assert.deepEqual(diagnostics, ["\u20ac", "\u20ac done"]);
});

test("stdout and stderr share the exact raw byte budget", () => {
  const stdout = new PassThrough(),
    stderr = new PassThrough();
  let stopped = 0;
  const result = captureCommandOutput({ stdout, stderr }, () => stopped++);
  stdout.write(Buffer.alloc((8 << 20) - 3, 0x61));
  stderr.write(Buffer.from("\u20ac"));
  assert.equal(stopped, 0);
  assert.equal(result.exceeded, false);
  assert.equal(result.stdout.length, (8 << 20) - 3);
  assert.equal(result.stderr, "\u20ac");
  stderr.write(Buffer.from("x"));
  stdout.end("y");
  stderr.end();
  assert.equal(stopped, 1);
  assert.equal(result.exceeded, true);
  assert.equal(result.stderr, "\u20ac");
  assert.equal(result.stdout.length, (8 << 20) - 3);
});
