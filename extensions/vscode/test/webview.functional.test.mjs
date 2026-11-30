import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { WebSocketServer } from "ws";
import { webview } from "../../../test/vscode/webview.cjs";

test("the debugger can observe its owned endpoint on a Fetch-reserved port", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "catalog-cdp-transport-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const path = "/devtools/browser/00000000-0000-4000-8000-000000000001";
  let server;
  for (const port of [1723, 1719, 1720, 10080]) {
    const candidate = new WebSocketServer({ host: "127.0.0.1", port, path });
    try {
      await once(candidate, "listening");
      server = candidate;
      break;
    } catch (error) {
      if (error.code !== "EADDRINUSE") throw error;
    }
  }
  assert.ok(server, "The fixture must own a Fetch-reserved loopback port");
  t.after(() => {
    for (const peer of server.clients) peer.terminate();
    return new Promise((done) => server.close(done));
  });
  let connections = 0;
  const commands = [];
  server.on("connection", (peer) => {
    connections++;
    peer.on("message", (raw) => {
      const { id, method } = JSON.parse(raw);
      commands.push(method);
      const result = method === "Target.getTargets" ? { targetInfos: [] } : {};
      peer.send(JSON.stringify({ id, result }));
    });
  });
  const port = server.address().port;
  await writeFile(join(directory, "DevToolsActivePort"), `${port}\n${path}\n`);
  const observer = await webview("observer", directory);
  await observer.finish();
  assert.equal(connections, 1);
  assert.equal(commands[0], "Target.setDiscoverTargets");
  assert.ok(commands.includes("Target.getTargets"));
  assert.equal(commands.at(-1), "Target.setAutoAttach");
});
