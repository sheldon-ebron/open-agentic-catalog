import assert from "node:assert/strict";
import { test } from "node:test";
import {
  composeCompletionLine,
  requiredComposeCompletion,
  requireComposeJourneys,
} from "./packaged-completion.mjs";

test("both distinct mounts and publisher DNS must finish", () => {
  requireComposeJourneys(["", "/browser"], true);
  for (const mounts of [
    [""],
    ["", ""],
    ["/browser", "/browser"],
    ["", "/browser", ""],
  ])
    assert.throws(() => requireComposeJourneys(mounts, true), /completion/);
  assert.throws(
    () => requireComposeJourneys(["", "/browser"], false),
    /completion/,
  );
});

test("only a complete line from the selected child's stdout qualifies", () => {
  const file = "/fixture/packaged-test.mjs";
  const completion = requiredComposeCompletion(file);
  const send = (message, type = "test:stdout", from = file) =>
    completion.observe({ type, data: { file: from, message } });
  send(composeCompletionLine + "\n", "test:stderr");
  send(composeCompletionLine + "\n", "test:stdout", "/other/runner.mjs");
  send(
    "prefix" +
      composeCompletionLine +
      "\n" +
      composeCompletionLine +
      "-extra\n",
  );
  send(composeCompletionLine.slice(0, 10));
  send(composeCompletionLine.slice(10));
  assert.throws(() => completion.finish(), /completion/);
  send("\n");
  completion.finish();
  send(composeCompletionLine + "\n");
  assert.throws(() => completion.finish(), /duplicate/i);
});
