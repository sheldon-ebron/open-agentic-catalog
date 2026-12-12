import test from "node:test";
import assert from "node:assert/strict";
import fs, { mkdtemp, readFile, rm } from "node:fs/promises";
import { syncBuiltinESMExports } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { listenFixture } from "../../../test/vscode/listen.mjs";
import {
  fixturePoll,
  fixtureWait as registryEvent,
} from "../../../test/vscode/wait.mjs";
const { packageProcess } = await import(process.env.CATALOG_VSCODE_LIB);
test("a package tool may finish with its temporary entries gone while the disk monitor still checks the remaining tree", async (t) => {
  const work = await mkdtemp(join(tmpdir(), "oac-package-scan-"));
  const signalFile = join(work, "scan-started");
  const file = join(work, "fetch.lock");
  const directory = join(work, "incoming");
  const child =
    'const fs = require("node:fs"); const done = () => { if (fs.existsSync("scan-started")) process.exit(0); }; setInterval(done, 20); done();';
  const run = () =>
    packageProcess(
      process.execPath,
      ["-e", child],
      work,
      {},
      AbortSignal.timeout(10000),
    );
  const list = fs.readdir;
  // Force the same interleaving as Git renaming a lock or removing a temporary directory.
  const hook = t.mock.method(fs, "readdir", async (path, options) => {
    const entries = await list(path, options);
    if (path === work && entries.some((entry) => entry.name === "fetch.lock")) {
      await fs.unlink(file);
      await fs.rmdir(directory);
      await fs.writeFile(signalFile, "");
      // Visit fetch.lock and incoming before checking zz-oversized on every filesystem.
      entries.sort((a, b) => a.name.localeCompare(b.name, "en"));
    }
    return entries;
  });
  syncBuiltinESMExports();
  try {
    const start = async () => {
      await fs.mkdir(directory);
      await fs.writeFile(file, "");
      return run();
    };
    await start();
    await fs.unlink(signalFile);
    // A disappearing entry must not end the scan before a persistent oversized sibling.
    const oversized = join(work, "zz-oversized");
    await fs.writeFile(oversized, "");
    await fs.truncate(oversized, 96 * 1024 ** 2 + 1);
    await assert.rejects(start(), { code: "package_disk_limit" });
  } finally {
    hook.mock.restore();
    syncBuiltinESMExports();
    await rm(work, { recursive: true, force: true });
  }
});

test("real child process uses literal arguments, bounds output and cancels without raw stderr", async (t) => {
  const work = await mkdtemp(join(tmpdir(), "oac-package-process-"));
  const rootRecord = join(work, "owned-parent.json"),
    childRecord = join(work, "owned-child.json"),
    heartbeat = join(work, "owned-heartbeat"),
    ownedPids = new Set();
  let groupCancellation, groupRejection;
  const remember = async (path) => {
    try {
      const record = JSON.parse(await readFile(path, "utf8"));
      for (const pid of Object.values(record)) {
        assert.ok(Number.isInteger(pid) && pid > 1 && pid !== process.pid);
        ownedPids.add(pid);
      }
      return record;
    } catch (error) {
      if (error.code === "ENOENT") return undefined;
      throw error;
    }
  };
  t.after(async () => {
    // Readiness records belong only to these children. Never kill by process name.
    await remember(rootRecord);
    await remember(childRecord);
    groupCancellation?.abort();
    for (const pid of ownedPids)
      try {
        process.kill(pid, "SIGKILL");
      } catch (error) {
        if (error.code !== "ESRCH") throw error;
      }
    if (groupRejection)
      await registryEvent(
        Promise.allSettled([groupRejection]),
        "process-tree cleanup",
      );
    await rm(work, { recursive: true, force: true });
  });
  const run = (code, signal = AbortSignal.timeout(10000), limit = 1000) =>
    packageProcess(
      process.execPath,
      ["-e", code, "--", "$(do-not-run);literal"],
      work,
      {},
      signal,
      limit,
    );
  assert.equal(
    (await run("process.stdout.write(process.argv[1])")).toString(),
    "$(do-not-run);literal",
  );
  await assert.rejects(
    run("process.stderr.write('secret dependency error');process.exit(1)"),
    (e) =>
      e.code === "package_acquisition_failed" && !e.message.includes("secret"),
  );
  await assert.rejects(
    run("process.stdout.write('x'.repeat(10000))", undefined, 16),
    { code: "package_output_limit" },
  );
  await assert.rejects(
    run("setInterval(()=>{},100)", AbortSignal.timeout(100)),
    { code: "package_cancelled" },
  );
  await assert.rejects(
    packageProcess(
      "/no-such-owned-tool",
      [],
      work,
      {},
      AbortSignal.timeout(1000),
    ),
    { code: "package_tool_unavailable" },
  );
  await assert.rejects(run("process.stderr.write('x'.repeat(70000))"), {
    code: "package_output_limit",
  });
  await assert.rejects(
    run("process.stdout.write('not run')", AbortSignal.abort()),
    { code: "package_cancelled" },
  );
  const grandchild = `
const fs=require('node:fs');
fs.writeFileSync(${JSON.stringify(childRecord)},JSON.stringify({child:process.pid}),{mode:0o600});
const timer=setInterval(()=>fs.appendFileSync(${JSON.stringify(heartbeat)},'.'),20);
setTimeout(()=>{clearInterval(timer);process.exit(0)},15000);
`,
    parent = `
const fs=require('node:fs');
const {spawn}=require('node:child_process');
const child=spawn(process.execPath,['-e',${JSON.stringify(grandchild)}],{stdio:'ignore'});
fs.writeFileSync(${JSON.stringify(rootRecord)},JSON.stringify({parent:process.pid,child:child.pid}),{mode:0o600});
setInterval(()=>{},100);
`;
  groupCancellation = new AbortController();
  groupRejection = assert.rejects(run(parent, groupCancellation.signal), {
    code: "package_cancelled",
  });
  // Retain any assertion failure for the awaited result while readiness is held.
  void groupRejection.catch(() => {});
  const parentReady = await fixturePoll(
      () => remember(rootRecord),
      "package parent readiness",
    ),
    childReady = await fixturePoll(
      () => remember(childRecord),
      "package descendant readiness",
    );
  assert.equal(parentReady.child, childReady.child);
  await fixturePoll(async () => {
    try {
      return (await readFile(heartbeat)).length > 0;
    } catch (error) {
      if (error.code === "ENOENT") return false;
      throw error;
    }
  }, "package descendant heartbeat");
  groupCancellation.abort();
  await groupRejection;
  for (const pid of [parentReady.parent, childReady.child])
    await fixturePoll(async () => {
      try {
        process.kill(pid, 0);
        // A simultaneously killed orphan can remain a zombie until host init
        // reaps it. It cannot execute or write; it is not a live descendant.
        if (process.platform === "linux") {
          const state = await readFile(`/proc/${pid}/stat`, "utf8");
          return state.slice(state.lastIndexOf(")") + 2).startsWith("Z ");
        }
        return false;
      } catch (error) {
        if (["ESRCH", "ENOENT"].includes(error.code)) return true;
        throw error;
      }
    }, "package process-tree termination");
  const stoppedHeartbeat = await readFile(heartbeat);
  await new Promise((resolve) => setTimeout(resolve, 60));
  assert.deepEqual(await readFile(heartbeat), stoppedHeartbeat);
  // A real running child cannot keep an unsafe link in its acquisition tree.
  await assert.rejects(
    run(
      "require('node:fs').symlinkSync('/not-owned', 'unsafe-link');setInterval(()=>{},100)",
    ),
    { code: "package_disk_limit" },
  );
});

// The private client and the anonymous ORAS process share the same loopback registry.
async function localRegistry(
  t,
  mediaType = "application/agent-skills+zip",
  anonymous = false,
) {
  const { createServer, get } = await import("node:https");
  const { readFile } = await import("node:fs/promises");
  const { execFileSync } = await import("node:child_process");
  const { gzipSync } = await import("node:zlib");
  const { files, zip, tar, hash, representation } =
    await import("./package-fixtures.mjs");
  const { skillPlan, acquirePackage } = await import(
    process.env.CATALOG_VSCODE_LIB
  );
  const directory = await mkdtemp(join(tmpdir(), "oac-private-oci-")),
    servers = [];
  t.after(async () => {
    await Promise.all(
      servers.map(
        (server) =>
          new Promise((done) => {
            server.closeAllConnections();
            server.close(done);
          }),
      ),
    );
    await rm(directory, { recursive: true, force: true });
  });
  execFileSync(
    "openssl",
    [
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-days",
      "1",
      "-subj",
      "/CN=localhost",
      "-addext",
      "subjectAltName=IP:127.0.0.1",
      "-keyout",
      join(directory, "key"),
      "-out",
      join(directory, "cert"),
    ],
    { stdio: "ignore", timeout: 15000 },
  );
  const tls = {
      key: await readFile(join(directory, "key")),
      cert: await readFile(join(directory, "cert")),
    },
    entries = files(),
    archive =
      mediaType === "application/agent-skills+gzip"
        ? gzipSync(tar(entries))
        : zip(entries),
    input = representation(entries, mediaType),
    seen = [],
    foreign = [],
    basic =
      "Basic " +
      Buffer.from("registry-reader:source-secret").toString("base64");
  const state = {
    token: "valid",
    issuedToken: "registry.token",
    challenge: "valid",
    blob: "valid",
    repeat: false,
  };
  const start = async (handler) => {
    const server = createServer(tls, handler);
    servers.push(server);
    await listenFixture(server);
    return `https://127.0.0.1:${server.address().port}`;
  };
  const foreignOrigin = await start((req, res) => {
    foreign.push({ path: req.url, headers: req.headers });
    res.end('{"token":"must-not-be-read"}');
  });
  // Prove that this exact target is reachable with the same trust input before
  // using zero contacts as evidence of a credential-origin or redirect fence.
  const probeAbort = new AbortController(),
    probeTimer = setTimeout(() => probeAbort.abort(), 3000);
  try {
    const probe = await new Promise((done, fail) => {
      const request = get(
        foreignOrigin + "/token",
        {
          ca: tls.cert,
          rejectUnauthorized: true,
          agent: false,
          signal: probeAbort.signal,
        },
        (response) => {
          const chunks = [];
          response.on("data", (chunk) => chunks.push(chunk));
          response.on("error", fail);
          response.on("end", () =>
            done({
              status: response.statusCode,
              bytes: Buffer.concat(chunks).toString("utf8"),
            }),
          );
        },
      );
      request.on("error", fail);
    });
    assert.deepEqual(probe, {
      status: 200,
      bytes: '{"token":"must-not-be-read"}',
    });
    assert.equal(foreign.length, 1);
    assert.equal(foreign[0].path, "/token");
    assert.equal(foreign[0].headers.authorization, undefined);
    assert.equal(foreign[0].headers.cookie, undefined);
    foreign.length = 0;
  } finally {
    clearTimeout(probeTimer);
    probeAbort.abort();
  }
  let origin, manifest;
  const began = Promise.withResolvers(),
    disconnected = Promise.withResolvers();
  origin = await start((req, res) => {
    const url = new URL(req.url, origin);
    seen.push({
      path: url.pathname,
      method: req.method,
      query: Object.fromEntries(url.searchParams),
      queryCount: url.searchParams.size,
      headers: req.headers,
    });
    if (url.pathname === "/token") {
      if (state.token === "redirect") {
        res.writeHead(302, { location: foreignOrigin + "/token" });
        res.end();
        return;
      }
      res.setHeader("content-type", "application/json");
      res.end(
        JSON.stringify({
          token:
            state.token === "invalid"
              ? "contains a space"
              : state.token === "oversize"
                ? "x".repeat(8193)
                : state.issuedToken,
        }),
      );
      return;
    }
    if (
      !anonymous &&
      (req.headers.authorization !== `Bearer ${state.issuedToken}` ||
        state.repeat)
    ) {
      const realm =
        state.challenge === "foreign"
          ? foreignOrigin + "/token"
          : origin + "/token";
      res.writeHead(401, {
        "www-authenticate":
          state.challenge === "malformed"
            ? 'Basic realm="owned"'
            : `bEaReR realm="${realm}",service="Owned-Registry",scope="repository:${state.challenge === "scope" ? "other/repository" : "skills/owned"}:pull"`,
      });
      res.end("owned challenge");
      return;
    }
    if (url.pathname.startsWith("/v2/skills/owned/manifests/")) {
      res.setHeader(
        "content-type",
        "application/vnd.oci.image.manifest.v1+json",
      );
      res.setHeader("docker-content-digest", hash(manifest));
      res.setHeader("content-length", manifest.length);
      res.end(manifest);
    } else if (url.pathname === "/v2/skills/owned/blobs/" + hash("{}")) {
      res.writeHead(200, {
        "content-type": "application/vnd.oci.empty.v1+json",
        "docker-content-digest": hash("{}"),
        "content-length": 2,
      });
      res.end("{}");
    } else if (url.pathname === "/v2/skills/owned/blobs/" + hash(archive)) {
      res.setHeader("content-type", mediaType);
      if (state.blob === "valid") {
        res.setHeader("docker-content-digest", hash(archive));
        res.setHeader("content-length", archive.length);
      }
      if (state.blob === "pending") {
        res.once("close", disconnected.resolve);
        res.write(archive.subarray(0, 2));
        began.resolve();
      } else
        res.end(
          state.blob === "wrong"
            ? Buffer.alloc(archive.length)
            : state.blob === "large"
              ? Buffer.alloc(archive.length + 1)
              : archive,
        );
    } else {
      res.writeHead(404);
      res.end();
    }
  });
  const layer = {
    mediaType,
    digest: hash(archive),
    size: archive.length,
  };
  const document = () => ({
    schemaVersion: 2,
    mediaType: "application/vnd.oci.image.manifest.v1+json",
    config: {
      mediaType: "application/vnd.oci.empty.v1+json",
      digest: hash("{}"),
      size: 2,
    },
    layers: [{ ...layer }],
  });
  const acquire = async (
    value = document(),
    signal = AbortSignal.timeout(10000),
    corrupt = false,
  ) => {
    const exact = Buffer.from(JSON.stringify(value));
    manifest = corrupt
      ? Buffer.from(
          JSON.stringify({
            ...value,
            annotations: {
              "org.opencontainers.image.description": "changed bytes",
            },
          }),
        )
      : exact;
    input.handoff.oci.reference = `${new URL(origin).host}/skills/owned@${hash(exact)}`;
    const plan = skillPlan(input, hash("owned registry account"));
    if (anonymous) {
      const work = await mkdtemp(join(directory, "oras-"));
      try {
        return await acquirePackage(
          plan,
          plan.sources.find((s) => s.type === "oci"),
          work,
          {
            orasPath: process.env.CATALOG_VSCODE_ORAS,
            timeoutMs: 10000,
            caFile: join(directory, "cert"),
          },
          signal,
        );
      } finally {
        await rm(work, { force: true, recursive: true });
      }
    }
    return acquirePackage(
      plan,
      plan.sources.find((source) => source.type === "oci"),
      directory,
      { timeoutMs: 10000, caFile: join(directory, "cert") },
      signal,
      {
        type: "oci",
        origin,
        scheme: "basic",
        username: "registry-reader",
        token: "source-secret",
      },
    );
  };
  const expectContent = (content) =>
    assert.deepEqual(
      [...content].sort(),
      entries
        .map((entry) => [
          entry.path,
          { bytes: entry.bytes, executable: entry.executable },
        ])
        .sort(),
    );
  const counts = () => ({
    manifests: seen.filter((r) => r.path.includes("/manifests/")).length,
    tokens: seen.filter((r) => r.path === "/token").length,
    blobs: seen.filter((r) => r.path.includes("/blobs/")).length,
  });
  return {
    acquire,
    inventory: input.package.files,
    expectContent,
    document,
    manifestPath: `/v2/skills/owned/manifests/${hash(Buffer.from(JSON.stringify(document())))}`,
    layer,
    archive,
    origin,
    basic,
    state,
    seen,
    foreign,
    counts,
    began,
    disconnected,
  };
}

test("anonymous ORAS pulls the one matching Skill layer and refuses ambiguous or size-mismatched layers before downloading a blob", async (t) => {
  const f = await localRegistry(t, "application/agent-skills+zip", true);
  const manifest = f.document();
  const unrelated = manifest.config;
  manifest.layers.unshift(unrelated);
  f.expectContent(await f.acquire(manifest));
  const blobs = () =>
    f.seen.filter((r) => r.path.includes("/blobs/") && r.method === "GET");
  assert.equal(blobs().length, 1);
  assert.equal(blobs()[0].path, "/v2/skills/owned/blobs/" + f.layer.digest);
  for (const [layers, code] of [
    [[unrelated], "ambiguous_package_layer"],
    [[f.layer, f.layer], "ambiguous_package_layer"],
    [[{ ...f.layer, size: f.layer.size + 1 }], "package_integrity_failed"],
  ]) {
    const before = f.seen.length;
    await assert.rejects(f.acquire({ ...manifest, layers }), { code });
    const calls = f.seen.slice(before);
    assert.ok(
      calls.some((r) => r.method === "GET" && r.path.includes("/manifests/")),
    );
    assert.ok(calls.every((r) => !r.path.includes("/blobs/")));
  }
  assert.ok(
    f.seen.every(
      (r) =>
        r.headers.authorization === undefined && r.headers.cookie === undefined,
    ),
  );
  assert.equal(f.counts().tokens, 0);
});

function expectPrivatePull(f, start) {
  const requests = f.seen.slice(start);
  assert.deepEqual(
    requests.map((request) => request.path),
    [
      f.manifestPath,
      "/token",
      f.manifestPath,
      `/v2/skills/owned/blobs/${f.layer.digest}`,
    ],
  );
  assert.ok(requests.every((request) => request.method === "GET"));
  assert.ok(requests.every((request) => !request.headers.cookie));
  const bearer = `Bearer ${f.state.issuedToken}`;
  const expected = [f.basic, f.basic, bearer, bearer];
  assert.ok(
    requests.every(
      (request, i) => request.headers.authorization === expected[i],
    ),
    "Only the selected credential and the token issued for this pull may be used",
  );
  assert.deepEqual(requests[1].query, {
    scope: "repository:skills/owned:pull",
    service: "Owned-Registry",
  });
  assert.equal(requests[1].queryCount, 2);
  assert.equal(
    requests[0].headers.accept,
    "application/vnd.oci.image.manifest.v1+json",
  );
  assert.equal(requests[3].headers.accept, "application/agent-skills+zip");
}

test("real private OCI authentication binds one token exchange to the selected origin and repository", async (t) => {
  const f = await localRegistry(t);
  f.expectContent(await f.acquire());
  assert.deepEqual(f.counts(), { manifests: 2, tokens: 1, blobs: 1 });
  expectPrivatePull(f, 0);
  for (const [field, value, code, delta] of [
    [
      "challenge",
      "malformed",
      "unsupported_oci_authentication",
      { manifests: 1, tokens: 0, blobs: 0 },
    ],
    [
      "challenge",
      "foreign",
      "package_credential_origin_mismatch",
      { manifests: 1, tokens: 0, blobs: 0 },
    ],
    [
      "challenge",
      "scope",
      "package_credential_origin_mismatch",
      { manifests: 1, tokens: 0, blobs: 0 },
    ],
    [
      "token",
      "redirect",
      "package_archive_unavailable",
      { manifests: 1, tokens: 1, blobs: 0 },
    ],
    [
      "token",
      "invalid",
      "invalid_package_credentials",
      { manifests: 1, tokens: 1, blobs: 0 },
    ],
    [
      "token",
      "oversize",
      "invalid_package_credentials",
      { manifests: 1, tokens: 1, blobs: 0 },
    ],
    [
      "repeat",
      true,
      "package_archive_unavailable",
      { manifests: 2, tokens: 1, blobs: 0 },
    ],
  ]) {
    const prior = f.state[field],
      before = f.counts();
    f.state[field] = value;
    try {
      await assert.rejects(f.acquire(), { code });
      const after = f.counts();
      assert.deepEqual(
        Object.fromEntries(
          Object.keys(after).map((key) => [key, after[key] - before[key]]),
        ),
        delta,
      );
      assert.deepEqual(
        f.foreign,
        [],
        "No credential or token reaches another origin, including redirects",
      );
    } finally {
      f.state[field] = prior;
    }
  }
  assert.ok(f.seen.every((request) => !request.headers.cookie));
  f.expectContent(await f.acquire());
});

test("private OCI gzip Skill verifies the retrieved layer and individual file contents", async (t) => {
  const mediaType = "application/agent-skills+gzip";
  const f = await localRegistry(t, mediaType);
  const blobPath = "/v2/skills/owned/blobs/" + f.layer.digest;
  const blobReads = () =>
    f.seen.filter(
      (r) =>
        r.method === "GET" &&
        r.path === blobPath &&
        r.headers.accept === mediaType,
    );
  f.expectContent(await f.acquire());
  assert.equal(blobReads().length, 1);
  const file = f.inventory.find((entry) => entry.executable);
  assert.ok(file);
  const original = file.digest;
  file.digest = f.layer.digest;
  await assert.rejects(f.acquire(), { code: "package_integrity_failed" });
  assert.equal(
    blobReads().length,
    2,
    "the corrupt file declaration was checked against the downloaded layer",
  );
  file.digest = original;
  f.expectContent(await f.acquire());
  assert.equal(blobReads().length, 3);
});

test("real private OCI acquisition verifies exact manifest and layer evidence and closes a cancelled blob", async (t) => {
  const f = await localRegistry(t);
  f.expectContent(await f.acquire());
  for (const [value, corrupt, code] of [
    [f.document(), true, "package_integrity_failed"],
    [{ ...f.document(), schemaVersion: 3 }, false, "unsupported_oci_manifest"],
    [
      { ...f.document(), layers: [f.layer, f.layer] },
      false,
      "ambiguous_package_layer",
    ],
    [
      { ...f.document(), layers: [{ ...f.layer, size: f.layer.size + 1 }] },
      false,
      "package_integrity_failed",
    ],
    [
      {
        ...f.document(),
        layers: [{ ...f.layer, digest: "sha256:" + "a".repeat(64) }],
      },
      false,
      "package_integrity_failed",
    ],
    [
      {
        ...f.document(),
        layers: [{ ...f.layer, urls: [f.origin + "/must-not-follow"] }],
      },
      false,
      "package_integrity_failed",
    ],
  ]) {
    const before = f.counts();
    await assert.rejects(f.acquire(value, undefined, corrupt), { code });
    const after = f.counts();
    assert.equal(after.manifests - before.manifests, 2);
    assert.equal(after.tokens - before.tokens, 1);
    assert.equal(
      after.blobs,
      before.blobs,
      "Refused manifest evidence must not authorize a blob request",
    );
  }
  for (const [mode, code] of [
    ["wrong", "package_integrity_failed"],
    ["large", "package_size_limit"],
  ]) {
    f.state.blob = mode;
    const before = f.counts();
    await assert.rejects(f.acquire(), { code });
    assert.equal(f.counts().blobs, before.blobs + 1);
  }
  f.state.blob = "pending";
  const beforeCancel = f.seen.length,
    controller = new AbortController(),
    operation = f.acquire(undefined, controller.signal),
    rejected = assert.rejects(operation, { code: "package_cancelled" });
  try {
    await registryEvent(f.began.promise, "blob readiness", operation);
    controller.abort();
    await rejected;
    await registryEvent(f.disconnected.promise, "blob disconnect");
  } finally {
    controller.abort();
    await registryEvent(
      Promise.allSettled([rejected]),
      "package operation cleanup",
    );
  }
  expectPrivatePull(f, beforeCancel);
  // An old bearer must not authorize recovery, even at the same registry.
  const beforeRetry = f.seen.length;
  f.state.issuedToken = "registry.retry";
  f.state.blob = "valid";
  f.expectContent(await f.acquire());
  expectPrivatePull(f, beforeRetry);
  assert.deepEqual(f.foreign, []);
});

test("real HTTPS Plugin download verifies private trust, identity and streaming limits without credentials", async (t) => {
  const { gzipPluginFixture } = await import("./plugin-fixtures.mjs");
  const { createServer } = await import("node:https");
  const { readFile } = await import("node:fs/promises");
  const { execFileSync } = await import("node:child_process");
  const { zip, hash } = await import("./package-fixtures.mjs");
  const {
    pluginPlan,
    acquireArchive,
    acquirePackage,
    transport,
    PackageCredentials,
    credentialAccess,
    packageHash,
  } = await import(process.env.CATALOG_VSCODE_LIB);
  const directory = await mkdtemp(join(tmpdir(), "oac-plugin-tls-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  execFileSync(
    "openssl",
    [
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-days",
      "1",
      "-subj",
      "/CN=localhost",
      "-addext",
      "subjectAltName=IP:127.0.0.1",
      "-keyout",
      join(directory, "key"),
      "-out",
      join(directory, "cert"),
    ],
    { stdio: "ignore", timeout: 15000 },
  );
  const bytes = Buffer.from(
    JSON.stringify({
      $schema: "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",
      name: "owned.tools",
    }),
  );
  const archive = zip([{ path: "plugin.json", bytes, executable: false }]);
  let mode = "valid",
    expectedAuthorization;
  const seen = [],
    pending = Promise.withResolvers(),
    disconnected = Promise.withResolvers();
  const server = createServer(
    {
      key: await readFile(join(directory, "key")),
      cert: await readFile(join(directory, "cert")),
    },
    (req, res) => {
      seen.push({ method: req.method, path: req.url, headers: req.headers });
      if (
        expectedAuthorization &&
        req.headers.authorization !== expectedAuthorization
      ) {
        res.writeHead(401);
        res.end();
        return;
      }
      if (req.url === "/plugin.tar.gz") {
        res.setHeader("content-type", "application/gzip");
        res.end(gzipPlugin.archive);
        return;
      }
      res.setHeader("content-type", "application/zip");
      if (mode === "redirect") {
        res.writeHead(302, { location: "/must-not-follow" });
        res.end();
      } else if (mode === "pending") {
        res.on("close", disconnected.resolve);
        res.write(archive.subarray(0, 2));
        pending.resolve();
      } else if (mode === "large") res.end(Buffer.alloc(archive.length + 1));
      else if (mode === "wrong") res.end(Buffer.alloc(archive.length));
      else if (mode === "outage") {
        res.writeHead(503);
        res.end("upstream-secret");
      } else res.end(archive);
    },
  );
  await listenFixture(server);
  t.after(
    () =>
      new Promise((resolve) => {
        server.closeAllConnections();
        server.close(resolve);
      }),
  );
  const url = `https://127.0.0.1:${server.address().port}/plugin.zip`,
    tools = { timeoutMs: 10000, caFile: join(directory, "cert") };
  const gzipPlugin = gzipPluginFixture(new URL("/plugin.tar.gz", url).href);
  const plan = pluginPlan(
    {
      validationState: "valid",
      profileId: "agent-plugins-1.0.0-1fc1b627",
      mediaType: "application/agent-plugins+zip",
      contentDigest: hash(archive),
      size: archive.length,
      url,
      plugin: {
        rootDirectory: "",
        expandedSize: bytes.length,
        files: [
          {
            path: "plugin.json",
            size: bytes.length,
            digest: hash(bytes),
            executable: false,
          },
        ],
        documents: [{ path: "plugin.json", content: bytes.toString() }],
      },
    },
    hash("identity"),
  );
  const acquire = (settings = tools, signal = AbortSignal.timeout(10000)) =>
    acquireArchive(plan, url, settings, signal);
  assert.equal(
    (await acquire()).get("owned.tools/plugin.json").bytes.toString(),
    bytes.toString(),
  );
  // Reproduce Fetch refusal independently of TLS availability and archive bytes.
  // This host's ephemeral range includes Fetch-reserved ports.
  let blockedCalls = 0,
    blockedConnections = 0;
  const blocked = createServer(
    {
      key: await readFile(join(directory, "key")),
      cert: await readFile(join(directory, "cert")),
    },
    (_, response) => {
      blockedCalls++;
      response.setHeader("content-type", "application/zip");
      response.end(archive);
    },
  );
  blocked.on("connection", () => blockedConnections++);
  t.after(
    () =>
      new Promise((done) => {
        blocked.closeAllConnections();
        blocked.close(done);
      }),
  );
  let blockedPort;
  for (const port of [
    6000, 6566, 6665, 6666, 6667, 6668, 6669, 6679, 6697, 10080,
  ]) {
    try {
      await new Promise((done, fail) => {
        const failed = (error) => {
          blocked.off("error", failed);
          fail(error);
        };
        blocked.once("error", failed);
        blocked.listen(port, "127.0.0.1", () => {
          blocked.off("error", failed);
          done();
        });
      });
      blockedPort = port;
      break;
    } catch (error) {
      if (error.code !== "EADDRINUSE") throw error;
    }
  }
  assert.ok(
    blockedPort,
    "An owned Fetch-reserved port is required for calibration",
  );
  const blockedURL = `https://127.0.0.1:${blockedPort}/plugin.zip`;
  const { get } = await import("node:https");
  const ca = await readFile(join(directory, "cert"));
  const direct = await new Promise((done, fail) => {
    const request = get(
      blockedURL,
      { ca, agent: false, rejectUnauthorized: true },
      (response) => {
        const chunks = [];
        response.on("data", (chunk) => chunks.push(chunk));
        response.on("error", fail);
        response.on("end", () =>
          done({ status: response.statusCode, bytes: Buffer.concat(chunks) }),
        );
      },
    );
    request.on("error", fail);
    request.setTimeout(5000, () =>
      request.destroy(new Error("Owned TLS control deadline")),
    );
  });
  assert.equal(direct.status, 200);
  assert.deepEqual(
    direct.bytes,
    archive,
    "The same TLS listener serves the exact archive to a direct client",
  );
  assert.equal(blockedCalls, 1);
  assert.equal(blockedConnections, 1);
  let refusal;
  await assert.rejects(
    acquireArchive(
      plan,
      blockedURL,
      tools,
      AbortSignal.timeout(10000),
      async (connection) => {
        const client = await transport(connection);
        return {
          ...client,
          async fetch(...args) {
            try {
              return await client.fetch(...args);
            } catch (error) {
              refusal = error;
              throw error;
            }
          },
        };
      },
    ),
    { code: "package_archive_unavailable" },
  );
  assert.equal(refusal?.cause?.message, "bad port");
  assert.equal(
    blockedConnections,
    1,
    "Fetch-reserved port refusal precedes any additional TCP connection",
  );
  assert.equal(
    blockedCalls,
    1,
    "Fetch-reserved port refusal precedes any additional HTTP request",
  );
  await assert.rejects(acquire({ timeoutMs: 1000 }), {
    code: "package_archive_unavailable",
  });
  for (mode of ["redirect", "large", "wrong", "outage"])
    await assert.rejects(acquire());
  mode = "pending";
  const beforeCancel = seen.length,
    cancelled = new AbortController(),
    operation = acquire(tools, cancelled.signal),
    rejected = assert.rejects(operation, { code: "package_cancelled" });
  try {
    await registryEvent(pending.promise, "Plugin archive readiness", operation);
    cancelled.abort();
    await rejected;
    await registryEvent(disconnected.promise, "Plugin archive response close");
  } finally {
    cancelled.abort();
    await registryEvent(
      Promise.allSettled([rejected]),
      "package operation cleanup",
    );
  }
  assert.equal(seen.length, beforeCancel + 1, "Cancellation must not retry");
  mode = "valid";
  const recovered = await acquire();
  assert.equal(seen.length, beforeCancel + 2, "Recovery requires one new GET");
  assert.equal(recovered.size, 1);
  assert.deepEqual(recovered.get("owned.tools/plugin.json")?.bytes, bytes);
  assert.ok(
    seen.every(
      (r) =>
        r.method === "GET" &&
        r.path === "/plugin.zip" &&
        !r.headers.authorization &&
        !r.headers.cookie,
    ),
    "Anonymous Plugin downloads must use the selected path without credentials",
  );
  const beforeGzip = seen.length;
  const gzipContent = await acquirePackage(
    gzipPlugin.plan,
    gzipPlugin.plan.sources[0],
    directory,
    tools,
  );
  assert.equal(seen.length, beforeGzip + 1);
  const gzipRequest = seen[beforeGzip];
  assert.equal(gzipRequest.method, "GET");
  assert.equal(gzipRequest.path, "/plugin.tar.gz");
  assert.equal(gzipRequest.headers.authorization, undefined);
  assert.equal(gzipRequest.headers.cookie, undefined);
  assert.equal(gzipContent.size, gzipPlugin.entries.length);
  for (const entry of gzipPlugin.entries)
    assert.deepEqual(
      gzipContent.get("owned.tools/" + entry.path)?.bytes,
      entry.bytes,
    );
  const secrets = new Map([["unrelated", "preserve"]]);
  const secretPort = {
    get: async (key) => secrets.get(key),
    store: async (key, value) => secrets.set(key, value),
    delete: async (key) => secrets.delete(key),
    keys: async () => [...secrets.keys()],
  };
  const writer = new PackageCredentials(
    secretPort,
    credentialAccess(directory),
  );
  const reader = new PackageCredentials(
    secretPort,
    credentialAccess(directory),
  );
  const account = packageHash("owned package account").slice(7);
  const source = plan.sources[0];
  const download = async (signal) =>
    acquireArchive(
      plan,
      url,
      tools,
      signal ?? AbortSignal.timeout(10000),
      undefined,
      await reader.get(account, source),
    );
  for (const credential of [
    {
      type: "https",
      origin: new URL(url).origin,
      scheme: "basic",
      username: "owned",
      token: "private-password",
    },
    {
      type: "https",
      origin: new URL(url).origin,
      scheme: "bearer",
      token: "private.token",
    },
  ]) {
    expectedAuthorization =
      credential.scheme === "basic"
        ? "Basic " + Buffer.from("owned:private-password").toString("base64")
        : "Bearer private.token";
    await assert.rejects(acquire(), { code: "package_archive_unavailable" });
    await writer.save(account, credential);
    assert.equal(
      await reader.get(packageHash("another account").slice(7), source),
      undefined,
    );
    assert.deepEqual(
      (await download()).get("owned.tools/plugin.json").bytes,
      bytes,
    );
    assert.equal(seen.at(-1).headers.authorization, expectedAuthorization);
    const count = seen.length;
    mode = "redirect";
    await assert.rejects(download(), { code: "package_archive_unavailable" });
    assert.equal(
      seen.length,
      count + 1,
      "Credential-bearing redirects are refused, including same-origin redirects",
    );
    assert.equal(seen.at(-1).path, "/plugin.zip");
    mode = "valid";
    await assert.rejects(
      acquireArchive(plan, url, tools, AbortSignal.timeout(10000), undefined, {
        ...credential,
        origin: "https://another.invalid",
      }),
      { code: "package_credential_origin_mismatch" },
    );
    assert.equal(
      seen.length,
      count + 1,
      "Wrong-origin credentials are refused before HTTP",
    );
    await assert.rejects(download(AbortSignal.abort()), {
      code: "package_cancelled",
    });
    assert.equal(
      seen.length,
      count + 1,
      "A pre-cancelled download must not send a credential-bearing request",
    );
    await writer.forget(account, "https", credential.origin);
    await assert.rejects(download(), { code: "package_archive_unavailable" });
    assert.equal(seen.at(-1).headers.authorization, undefined);
    assert.deepEqual([...secrets], [["unrelated", "preserve"]]);
  }
  await t.test(
    "offline recovery after an uncertain credential save allows a clean authenticated download",
    async () => {
      const credential = {
        type: "https",
        scheme: "bearer",
        origin: new URL(url).origin,
        token: "recovered.token",
      };
      expectedAuthorization = "Bearer recovered.token";
      const interrupted = new PackageCredentials(
        {
          ...secretPort,
          store: async (key, value) => {
            await secretPort.store(key, value);
            throw new Error("secret storage did not acknowledge the write");
          },
        },
        credentialAccess(directory),
      );
      const before = seen.length;
      await assert.rejects(
        interrupted.save(account, credential),
        /did not acknowledge/,
      );
      await assert.rejects(writer.save(account, credential), {
        code: "credential_in_use",
      });
      assert.deepEqual(await reader.forgetAll(() => false, true), {
        deleted: 1,
        remaining: 0,
        failed: 0,
      });
      assert.equal(seen.length, before, "credential recovery is offline");
      assert.deepEqual([...secrets], [["unrelated", "preserve"]]);
      await assert.rejects(download(), { code: "package_archive_unavailable" });
      assert.equal(seen.at(-1).headers.authorization, undefined);
      await writer.save(account, credential);
      assert.deepEqual(
        (await download()).get("owned.tools/plugin.json").bytes,
        bytes,
      );
      assert.equal(seen.at(-1).headers.authorization, expectedAuthorization);
    },
  );
});
