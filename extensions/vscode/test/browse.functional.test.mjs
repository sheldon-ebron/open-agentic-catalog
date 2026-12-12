import test from "node:test";
import { listenFixture } from "../../../test/vscode/listen.mjs";
import { fixtureWait } from "../../../test/vscode/wait.mjs";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { text as readText } from "node:stream/consumers";
import { createHash } from "node:crypto";
const { Browser, Session, connections, projection } = await import(
  process.env.CATALOG_VSCODE_LIB
);
const id = "00000000-0000-7000-8000-000000000001";
const identifier = "urn:air:owned.example:team:tool";
const png = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jQ1kAAAAASUVORK5CYII=",
  "base64",
);
test("real SDK exchanges preserve partial live evidence, exact indexed identity, artwork fences and safe failures", async (t) => {
  let mode = "indexed",
    badImage = false,
    badJSON = false,
    refused = false,
    membershipId = id;
  const seen = [];
  const descriptor = {
    schemaVersion: 1,
    icon: {
      url: "https://uncontacted.invalid/icon.png",
      alt: "Owned image",
      caption: "Owned caption",
      rights: { basis: "owned", attribution: "Owned fixture" },
    },
  };
  const result = () => ({
    id: `${mode}:one`,
    type: mode,
    identifier,
    versionPresent: true,
    version: "",
    kind: "mcp_server",
    displayName: "Owned <script>unsafe()</script>",
    description: "Owned peer metadata",
    tags: ["owned"],
    score: 30,
    ratings: { count: 2, average: 4.5 },
    ...(mode === "indexed"
      ? {
          indexed: {
            sourceIds: [id],
            sourceCount: 1,
            conflict: false,
            sameSourceConflict: false,
            presentationSourceId: id,
            presentationGeneration: 1,
          },
          artwork: { descriptor },
        }
      : {
          live: {
            sourceId: id,
            source: "https://uncontacted.invalid/registry",
            entry: {
              identifier,
              version: "",
              url: "https://uncontacted.invalid/card",
              type: "application/mcp-server-card+json",
            },
          },
        }),
  });
  const server = createServer(async (req, res) => {
    const body = await readText(req);
    const url = new URL(req.url, "http://127.0.0.1");
    seen.push({
      path: url.pathname,
      params: url.searchParams,
      body,
      auth: req.headers.authorization,
    });
    res.setHeader("content-type", "application/json");
    if (refused) {
      res.writeHead(403);
      res.end("{}");
      return;
    }
    if (url.pathname === "/api/v1/me") {
      res.end(
        JSON.stringify({
          tenantId: id,
          realmId: id,
          membershipId,
          subject: "reader",
          permissions: [],
          availablePermissions: ["resource.read", "federation.discover"],
        }),
      );
      return;
    }
    if (url.pathname === "/api/v1/capabilities") {
      res.end(
        JSON.stringify({
          resourceKinds: ["agent", "mcp_server", "skill", "plugin"],
        }),
      );
      return;
    }
    if (badJSON) {
      res.end('{"items":');
      return;
    }
    if (url.pathname === "/api/v1/catalog/search") {
      res.end(
        JSON.stringify({
          items: [result()],
          partial: mode === "live",
          durableTotal: mode === "indexed" ? 1 : 0,
          liveCount: mode === "live" ? 1 : 0,
          diagnostics:
            mode === "live" ? [{ status: "insufficient_evidence" }] : [],
        }),
      );
      return;
    }
    if (url.pathname === "/api/v1/catalog/indexed-record") {
      res.end(JSON.stringify(result()));
      return;
    }
    if (url.pathname === "/api/v1/catalog/explore") {
      res.end(JSON.stringify({ facets: {} }));
      return;
    }
    if (url.pathname === "/api/v1/artwork/read") {
      assert.deepEqual(JSON.parse(body), {
        origin: "indexed",
        target: {
          sourceId: id,
          presentationGeneration: 1,
          identifier,
          versionPresent: true,
          version: "",
          kind: "mcp_server",
        },
        slot: "icon",
      });
      res.setHeader("content-type", "image/png");
      res.setHeader(
        "content-digest",
        `sha-256=:${createHash("sha256").update(png).digest("base64")}:`,
      );
      res.end(badImage ? Buffer.from("not an image") : png);
      return;
    }
    res.writeHead(404);
    res.end("{}");
  });
  await listenFixture(server);
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });
  const session = new Session(
    {
      get: async () => undefined,
      store: async () => {},
      delete: async () => {},
    },
    "owned-host",
    async () => ({ fetch, close: async () => {} }),
  );
  const store = new Map(),
    browser = new Browser(
      session,
      {
        get: (k) => store.get(k),
        update: async (k, v) => {
          store.set(k, v);
        },
      },
      "owned-host",
    );
  t.after(async () => {
    browser.dispose();
    await session.dispose();
  });
  await session.select(
    connections([
      {
        id: "owned",
        label: "Owned",
        origin: `http://127.0.0.1:${server.address().port}`,
        allowLoopbackHTTP: true,
        mode: "control",
        auth: "manual",
      },
    ])[0],
  );
  await session.manual("owned-reader-token");
  const controlText = "é".repeat(250);
  for (const method of ["search", "explore"]) {
    await browser[method]({ text: controlText });
    const request = seen.at(-1);
    assert.equal(request.path, "/api/v1/catalog/" + method);
    const body = JSON.parse(request.body);
    assert.equal((method === "search" ? body : body.query).text, controlText);
    const before = seen.length;
    await assert.rejects(browser[method]({ text: controlText + "a" }), {
      code: "invalid_query",
    });
    assert.equal(seen.length, before);
  }
  const panel = () => projection(browser, "control", 1, "verified");
  await browser.search({ origin: "indexed" });
  await browser.select(browser.state.page.items[0].key);
  assert.deepEqual(panel().detail.artwork, [
    { index: 0, label: "Load icon from Catalog" },
  ]);
  assert.equal(panel().detail.item.sourceCount, 1);
  assert.equal(panel().detail.item.conflict, false);
  const image = await browser.image(0);
  assert.equal(image.value, `data:image/png;base64,${png.toString("base64")}`);
  assert.equal(image.alt, "Owned image");
  assert.equal(image.caption, "Owned caption · Owned fixture");
  await browser.explore({});
  assert.ok(seen.some((r) => r.path.endsWith("/explore")));
  assert.equal(
    browser.state.image,
    image,
    "ordinary HTTP reads retain artwork",
  );
  assert.equal(await browser.image(0), image);
  assert.equal(
    seen.filter((r) => r.path.endsWith("/artwork/read")).length,
    1,
    "repeated explicit loading must not download the same image again",
  );
  await browser.saveBookmark();
  await browser.reopen(0);
  assert.equal(browser.state.image, undefined, "reselection clears artwork");
  assert.equal(
    seen.find((r) => r.path.endsWith("indexed-record")).params.get("version"),
    "",
  );
  badImage = true;
  await assert.rejects(browser.image(0), /invalid_response/u);
  assert.equal(browser.state.detail, undefined);
  assert.equal(browser.state.image, undefined);
  badImage = false;
  mode = "live";
  const p = await browser.search({ origin: "live", text: "owned" });
  assert.equal(p.partial, true);
  assert.match(
    p.summary,
    /0 durable matches; 1 live results on this page; partial results/u,
  );
  assert.equal(panel().guidance.phase, "partial");
  assert.match(panel().summary, /insufficient_evidence/);
  await browser.select(p.items[0].key);
  assert.equal(
    browser.state.detail.documents[0].label,
    "Registry-declared entry (not original signed bytes)",
  );
  await assert.rejects(browser.saveBookmark(), /bookmark_unavailable/u);
  badJSON = true;
  await assert.rejects(
    browser.search({ origin: "live", text: "owned" }),
    /invalid_response/u,
  );
  assert.equal(browser.state.page, undefined);
  badJSON = false;
  refused = true;
  await assert.rejects(browser.search(), /access_refused/u);
  assert.deepEqual(panel().items, []);
  assert.equal(panel().detail, undefined);
  assert.equal(panel().image, undefined);
  assert.deepEqual(panel().guidance.actions, ["connect", "help"]);
  assert.match(panel().guidance.message, /account cannot/);
  assert.equal(browser.state.detail, undefined);
  refused = false;
  await browser.search();
  assert.equal(panel().guidance.phase, "partial");
  let invalidated = false;
  const listener = session.onChange(() => {
    invalidated = true;
  });
  t.after(() => listener.dispose());
  const guard = session.guard(session.connection());
  membershipId = "00000000-0000-7000-8000-000000000002";
  await assert.rejects(browser.search(), /identity_changed/u);
  assert.equal(invalidated, true);
  assert.throws(guard, /connection_changed/u);
  assert.equal(session.snapshot(), undefined);
  assert.equal(browser.state.page, undefined);
  assert.equal(browser.state.detail, undefined);
  const calls = seen.length;
  await assert.rejects(session.test(), /sign_in_required/u);
  assert.equal(seen.length, calls, "changed identity cannot reuse old tokens");
  assert.ok(seen.every((r) => r.auth === "Bearer owned-reader-token"));
  assert.ok(
    seen.every((r) => r.path.startsWith("/api/v1/")),
    "metadata URLs must never be contacted",
  );
});

test("actual HTTP browse cancellation and timeout stop at verification or API read and permit explicit retry", async (t) => {
  let hold,
    reached,
    release,
    failure = 0;
  const seen = [];
  const server = createServer(async (req, res) => {
    const path = new URL(req.url, "http://127.0.0.1").pathname;
    seen.push(path);
    if (path === "/api/v1/catalog/resources" && failure) {
      res.writeHead(failure, { "content-type": "application/json" });
      res.end("{}");
      return;
    }
    if (path === hold) {
      reached();
      await new Promise((resolve) => {
        release = resolve;
        res.on("close", resolve);
      });
      if (res.destroyed) return;
    }
    res.setHeader("content-type", "application/json");
    res.end(
      JSON.stringify(
        path === "/api/v1/me"
          ? {
              tenantId: id,
              realmId: id,
              membershipId: id,
              subject: "reader",
              permissions: [],
              availablePermissions: ["resource.read"],
            }
          : path === "/api/v1/capabilities"
            ? { resourceKinds: ["agent"] }
            : { items: [], total: 0, nextCursor: "owned-cursor" },
      ),
    );
  });
  await listenFixture(server);
  t.after(async () => {
    release?.();
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });
  const session = new Session(
    {
      get: async () => undefined,
      store: async () => {},
      delete: async () => {},
    },
    "owned",
    async () => ({ fetch, close: async () => {} }),
  );
  const browser = new Browser(
    session,
    { get: () => undefined, update: async () => {} },
    "owned",
  );
  t.after(async () => {
    browser.dispose();
    await session.dispose();
  });
  await session.select(
    connections([
      {
        id: "cancel",
        label: "Cancel",
        origin: `http://127.0.0.1:${server.address().port}`,
        allowLoopbackHTTP: true,
        mode: "control",
        auth: "manual",
        timeoutMs: 1000,
      },
    ])[0],
  );
  await session.manual("owned-reader");
  const order = [
    "/api/v1/me",
    "/api/v1/capabilities",
    "/api/v1/catalog/resources",
  ];
  for (const path of order) {
    hold = undefined;
    await browser.search();
    const count = seen.length;
    hold = path;
    const arrived = new Promise((resolve) => {
      reached = resolve;
    });
    const operation = browser.search(browser.state.query, true),
      pending = assert.rejects(operation, { code: "request_canceled" });
    try {
      await fixtureWait(arrived, "Catalog browse readiness", operation);
      browser.cancel();
      await pending;
    } finally {
      browser.cancel();
      release?.();
      await fixtureWait(
        Promise.allSettled([pending]),
        "Catalog browse operation cleanup",
      );
    }
    assert.equal(browser.state.busy, false);
    assert.equal(browser.state.canNext, true);
    assert.deepEqual(
      seen.slice(count),
      order.slice(0, order.indexOf(path) + 1),
    );
    assert.equal(session.cancellation().aborted, false);
    hold = undefined;
    release?.();
    await browser.search(browser.state.query, true);
    assert.equal(browser.state.page.items.length, 0);
  }
  failure = 503;
  await assert.rejects(browser.search(browser.state.query, true), {
    code: "service_unavailable",
  });
  assert.equal(browser.state.page, undefined);
  assert.equal(browser.state.canNext, true);
  failure = 0;
  await browser.search(browser.state.query, true);
  assert.equal(browser.state.page.items.length, 0);
  hold = "/api/v1/me";
  const timedOut = assert.rejects(browser.search(browser.state.query, true), {
    code: "deadline_exceeded",
  });
  await timedOut;
  assert.equal(browser.state.error, "deadline_exceeded");
  assert.equal(browser.state.canNext, true);
  hold = undefined;
  release?.();
  await browser.search(browser.state.query, true);
  assert.equal(browser.state.error, undefined);
});

test("real retained-document reads are lazy, preserve bytes and recheck access before artifact traffic", async (t) => {
  const localIdentifier = "https://uncontacted.invalid/local:e\u0301:🙂";
  const bytes = Buffer.from(
    JSON.stringify({
      $schema:
        "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json",
      name: "io.example/owned",
      description: "Café 😀",
      version: "1.0.0",
      remotes: [
        { type: "streamable-http", url: "https://uncontacted.invalid/mcp" },
      ],
    }) + "\n",
  );
  const artifact = createHash("sha256").update(bytes).digest("hex");
  const releasePath = `/api/v1/catalog/resources/${id}`;
  const artifactPath = `/api/v1/artifacts/${artifact}/content`;
  const summary = {
    resource: {
      id,
      namespaceId: id,
      kind: "mcp_server",
      canonicalIdentifier: localIdentifier,
    },
    version: { version: "1.0.0" },
    listingRevision: {
      id,
      publisherId: id,
      visibility: "private",
      displayName: "Owned",
      description: "Owned",
      tags: [],
    },
    release: { id, state: "published" },
  };
  const secondRelease = "00000000-0000-7000-8000-000000000002";
  const searchResult = (recordId, canonicalIdentifier) => ({
    id: `local:${recordId}`,
    type: "local",
    identifier: canonicalIdentifier,
    versionPresent: true,
    version: "1.0.0",
    kind: "mcp_server",
    displayName: "Owned",
    description: "Owned",
    tags: ["reports", "pdf"],
    score: 0,
    local: {
      resource: {
        ...summary.resource,
        id: recordId,
        canonicalIdentifier,
        tenantId: id,
      },
      version: { id: recordId, version: "1.0.0" },
      versionRevision: {
        id: recordId,
        contentSetDigest: `sha256:${artifact}`,
        evidenceSetId: recordId,
      },
      listing: { id: recordId, namespaceId: id },
      listingRevision: { id: recordId, visibility: "private" },
      release: {
        id: recordId,
        versionRevisionId: recordId,
        listingRevisionId: recordId,
        state: "published",
        activatedAt: "2026-11-09T00:00:00Z",
      },
      evidence: {
        id: recordId,
        digest: `sha256:${artifact}`,
        state: "complete",
        trust: { state: "not_assessed" },
        legalRights: { state: "not_assessed" },
      },
    },
  });
  let size = bytes.length,
    returned = bytes,
    denyRelease = false,
    nextCursor = "tools+/=",
    corruptNextMatch = false;
  const staleCursor = "stale+/=";
  const seen = [];
  const searches = [];
  const toolMatch = {
    representationId: id,
    contentDigest: "sha256:" + artifact,
    matchedToolCount: 4,
    truncated: true,
    tools: [
      {
        name: "extract_pdf_tables",
        description: "Extract PDF tables",
        descriptionTruncated: false,
      },
      { name: "pdf_tables_preview", descriptionTruncated: false },
      { name: "list_pdf_tables", descriptionTruncated: false },
    ],
  };
  const server = createServer(async (req, res) => {
    const path = new URL(req.url, "http://127.0.0.1").pathname;
    seen.push({ path, authorization: req.headers.authorization });
    if (path === artifactPath) {
      res.writeHead(200, {
        "content-type": "application/mcp-server-card+json",
      });
      const boundary = returned.indexOf(0xc3) + 1;
      res.write(returned.subarray(0, boundary));
      setImmediate(() => res.end(returned.subarray(boundary)));
      return;
    }
    res.setHeader("content-type", "application/json");
    if (path === "/api/v1/catalog/search" && req.method === "POST") {
      const query = JSON.parse(await readText(req));
      searches.push(query);
      if (query.cursor === staleCursor) {
        const requestId = "owned-search-400";
        res.writeHead(400, {
          "content-type": "application/problem+json",
          "x-request-id": requestId,
        });
        res.end(
          JSON.stringify({
            type: "https://catalog.example.com/problems/invalid-argument",
            title: "Invalid request",
            status: 400,
            detail: "private continuation detail",
            code: "INVALID_ARGUMENT",
            requestId,
          }),
        );
        return;
      }
      const result = query.cursor
        ? searchResult(secondRelease, "urn:air:owned.example:team:second")
        : searchResult(id, localIdentifier);
      const match =
        query.cursor && corruptNextMatch
          ? { ...toolMatch, truncated: false }
          : toolMatch;
      res.end(
        JSON.stringify({
          items: [
            query.includeMcpTools ? { ...result, toolMatch: match } : result,
          ],
          ...(query.includeMcpTools && !query.cursor ? { nextCursor } : {}),
          durableTotal: query.includeMcpTools ? 2 : 1,
          liveCount: 0,
          profile: query.includeMcpTools
            ? "core-mcp-tools-v1"
            : "core-lexical-v1",
          generation: `sha256:${artifact}`,
          tier: "core",
          partial: false,
          diagnostics: [],
        }),
      );
      return;
    }
    if (path === releasePath && denyRelease) {
      res.writeHead(403);
      res.end('{"detail":"private rejection must not become document bytes"}');
      return;
    }
    const value =
      path === "/api/v1/me"
        ? {
            tenantId: id,
            realmId: id,
            membershipId: id,
            subject: "reader",
            permissions: [],
            availablePermissions: ["resource.read"],
          }
        : path === "/api/v1/capabilities"
          ? { resourceKinds: ["mcp_server"] }
          : path === "/api/v1/catalog/resources"
            ? { items: [summary], total: 1 }
            : path === releasePath
              ? {
                  ...summary,
                  versionRevision: {
                    representations: [
                      {
                        mediaType: "application/mcp-server-card+json",
                        artifactId: artifact,
                        size,
                      },
                    ],
                  },
                }
              : undefined;
    if (value === undefined) res.writeHead(404);
    res.end(JSON.stringify(value ?? {}));
  });
  await listenFixture(server);
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });
  const session = new Session(
    {
      get: async () => undefined,
      store: async () => {},
      delete: async () => {},
    },
    "owned-document",
    async () => ({ fetch, close: async () => {} }),
  );
  const browser = new Browser(
    session,
    { get: () => undefined, update: async () => {} },
    "owned-document",
  );
  t.after(async () => {
    browser.dispose();
    await session.dispose();
  });
  await session.select(
    connections([
      {
        id: "document",
        label: "Document",
        origin: `http://127.0.0.1:${server.address().port}`,
        allowLoopbackHTTP: true,
        mode: "control",
        auth: "manual",
      },
    ])[0],
  );
  await session.manual("owned-document-token");
  const select = async () => {
    await browser.search();
    await browser.select(browser.state.page.items[0].key);
  };
  await browser.search();
  assert.equal(browser.state.page.items[0].identifier, localIdentifier);
  assert.equal(
    seen.filter(({ path }) => path === releasePath).length,
    0,
    "collection browsing is not a detail read",
  );
  await browser.search({ ...browser.state.query, text: "owned" });
  assert.equal(browser.state.page.items[0].identifier, localIdentifier);
  assert.equal(browser.state.page.items[0].origin, "local");
  assert.ok(seen.some(({ path }) => path === "/api/v1/catalog/search"));
  await browser.select(browser.state.page.items[0].key);
  assert.equal(browser.state.detail.item.identifier, localIdentifier);
  const copied = JSON.stringify({
    origin: "local",
    releaseId: id,
    identifier: localIdentifier,
    versionPresent: true,
    version: "1.0.0",
  });
  const beforeReference = seen.length;
  await browser.openReference(copied);
  assert.deepEqual(
    seen.slice(beforeReference).map(({ path }) => path),
    [
      "/api/v1/me",
      "/api/v1/capabilities",
      releasePath,
      "/api/v1/me",
      "/api/v1/capabilities",
      releasePath,
    ],
  );
  assert.equal(
    seen.filter(({ path }) => path === artifactPath).length,
    0,
    "selection must not fetch the retained bytes",
  );
  const before = seen.length;
  const document = await browser.document(0);
  assert.deepEqual(
    { ...document, bytes: Buffer.from(document.bytes) },
    {
      label: "application/mcp-server-card+json",
      bytes,
    },
  );
  assert.deepEqual(
    seen.slice(before).map(({ path }) => path),
    ["/api/v1/me", "/api/v1/capabilities", releasePath, artifactPath],
  );

  for (const mode of ["declared-size", "digest"]) {
    // The size control keeps the exact digest; the digest control keeps length.
    size = bytes.length + Number(mode === "declared-size");
    returned = Buffer.from(bytes);
    if (mode === "digest")
      returned[returned.indexOf(Buffer.from("Café"))] = 0x63;
    await select();
    await assert.rejects(
      browser.document(0),
      { code: "document_integrity_failed" },
      mode,
    );
    assert.equal(browser.state.detail, undefined, mode);
    assert.equal(browser.state.page, undefined, mode);
    assert.equal(browser.state.busy, false, mode);
  }
  size = bytes.length;
  returned = bytes;
  await select();
  denyRelease = true;
  const calls = seen.length;
  await assert.rejects(browser.document(0), { code: "access_refused" });
  assert.deepEqual(
    seen.slice(calls).map(({ path }) => path),
    ["/api/v1/me", "/api/v1/capabilities", releasePath],
  );
  assert.equal(browser.state.detail, undefined);
  denyRelease = false;
  await select();
  assert.deepEqual(
    Buffer.from((await browser.document(0)).bytes),
    bytes,
    "a fresh explicit read can recover",
  );
  await t.test(
    "a private tool-search continuation keeps all selected filters and drops inconsistent match evidence",
    async () => {
      corruptNextMatch = true;
      const filters = {
        text: "pdf tables",
        origins: ["local"],
        kinds: ["mcp_server"],
        tags: ["reports", "pdf"],
        categories: ["data", "tools"],
        namespace: id,
        visibility: "private",
        includeMcpTools: true,
        limit: 1,
      };
      const { namespace, ...criteria } = structuredClone(filters);
      const expected = { ...criteria, namespaceId: namespace };
      const before = searches.length;
      await browser.search(filters);
      const panel = () =>
        projection(browser, "control", 1, session.connectionState());
      assert.deepEqual(panel().items[0].toolMatch, toolMatch);
      assert.equal(panel().next, true);
      // A caller's edited form cannot change the already submitted continuation.
      filters.tags.pop();
      await assert.rejects(browser.search(filters, true), {
        code: "query_changed",
      });
      assert.equal(searches.length, before + 1);
      await assert.rejects(browser.search(browser.state.query, true), {
        code: "invalid_response",
      });
      assert.deepEqual(searches.slice(before), [
        expected,
        { ...expected, cursor: "tools+/=" },
      ]);
      assert.deepEqual(panel().items, []);
      assert.equal(panel().detail, undefined);
      assert.equal(panel().next, false);
      await assert.rejects(browser.search(browser.state.query, true), {
        code: "no_next_page",
      });
      assert.equal(searches.length, before + 2);
      await browser.search(browser.state.query);
      assert.deepEqual(searches.at(-1), expected);
      assert.deepEqual(panel().items[0].toolMatch, toolMatch);
      corruptNextMatch = false;
      const second = await browser.search(browser.state.query, true);
      assert.equal(
        second.items[0].identifier,
        "urn:air:owned.example:team:second",
      );
      assert.equal(panel().items[0].key, second.items[0].key);
      assert.deepEqual(panel().items[0].toolMatch, toolMatch);
      assert.equal(panel().next, false);
    },
  );
  await t.test(
    "a rejected private Search cursor clears the selection and requires an explicit restart",
    async () => {
      const filters = {
        text: "pdf tables",
        origins: ["local"],
        kinds: ["mcp_server"],
        tags: ["reports"],
        includeMcpTools: true,
        limit: 1,
      };
      const panel = () =>
        projection(browser, "control", 1, session.connectionState());
      const before = searches.length;
      nextCursor = staleCursor;
      const first = await browser.search(structuredClone(filters));
      await browser.select(first.items[0].key);
      assert.equal(panel().detail.identifier, localIdentifier);
      assert.equal(panel().next, true);

      const code = "query_or_continuation_changed";
      await assert.rejects(browser.search(browser.state.query, true), { code });
      assert.deepEqual(searches.slice(before), [
        filters,
        { ...filters, cursor: staleCursor },
      ]);
      assert.deepEqual(session.diagnostics(), {
        operation: "Catalog read",
        code,
        status: 400,
        requestId: "owned-search-400",
      });
      const failed = panel();
      assert.equal(failed.error, code);
      assert.deepEqual(failed.guidance.actions, ["restart"]);
      assert.deepEqual(failed.items, []);
      assert.equal(failed.detail, undefined);
      assert.equal(failed.next, false);
      const projected = JSON.stringify(failed);
      for (const value of [
        "private continuation detail",
        "INVALID_ARGUMENT",
        "owned-document-token",
        staleCursor,
      ])
        assert.equal(projected.includes(value), false);
      const calls = seen.length;
      await assert.rejects(browser.search(browser.state.query, true), {
        code: "no_next_page",
      });
      assert.equal(seen.length, calls);

      nextCursor = "fresh+/=";
      const restarted = await browser.search();
      assert.equal(restarted.items[0].identifier, localIdentifier);
      assert.equal(panel().error, undefined);
      assert.equal(panel().next, true);
      const last = await browser.search(browser.state.query, true);
      assert.equal(
        last.items[0].identifier,
        "urn:air:owned.example:team:second",
      );
      assert.equal(panel().next, false);
      assert.deepEqual(searches.slice(before + 2), [
        filters,
        { ...filters, cursor: "fresh+/=" },
      ]);
    },
  );
  assert.ok(
    seen.every(
      ({ authorization }) => authorization === "Bearer owned-document-token",
    ),
  );
});

async function publishedBrowser(t, handle) {
  const requests = [];
  const server = createServer(async (req, res) => {
    const raw = await readText(req);
    const request = {
      path: req.url,
      method: req.method,
      body: raw ? JSON.parse(raw) : undefined,
    };
    requests.push(request);
    res.setHeader("content-type", "application/json");
    if (req.url === "/.well-known/ard.json") {
      res.end(JSON.stringify({ entries: [] }));
    } else if (
      (req.method === "POST" &&
        ["/ard/v1/explore", "/ard/v1/search"].includes(req.url)) ||
      (req.method === "GET" && req.url.startsWith("/ard/v1/agents?"))
    ) {
      res.end(JSON.stringify(handle(request, res)));
    } else {
      res.writeHead(404);
      res.end("{}");
    }
  });
  await listenFixture(server);
  t.after(() => {
    server.closeAllConnections();
    return new Promise((done) => server.close(done));
  });
  const session = new Session(
    {
      get: async () => undefined,
      store: async () => {},
      delete: async () => {},
    },
    "owned-host",
    async () => ({ fetch, close: async () => {} }),
  );
  const browser = new Browser(
    session,
    { get: () => undefined, update: async () => {} },
    "owned-host",
  );
  t.after(async () => {
    browser.dispose();
    await session.dispose();
  });
  await session.select(
    connections([
      {
        id: "published",
        label: "Published",
        origin: `http://127.0.0.1:${server.address().port}`,
        allowLoopbackHTTP: true,
        mode: "published",
        auth: "anonymous",
      },
    ])[0],
  );
  return {
    browser,
    requests,
    publicationRequests: () =>
      requests.filter((r) => r.path !== "/.well-known/ard.json"),
  };
}

test("published Search clears partial guidance when only an unrelated timing description remains", async (t) => {
  // Search projection of the invoice Agent in the documented ARD manifest.
  const entry = {
    identifier: "urn:air:catalog.example.com:payments:invoice-resolution-agent",
    displayName: "Invoice resolution agent",
    type: "application/a2a-agent-card+json",
    version: "1.0.0",
    score: 90,
    source: "https://catalog.example.com/ard/v1/",
  };
  let timing;
  const { browser, publicationRequests } = await publishedBrowser(
    t,
    (_, res) => {
      res.setHeader("Server-Timing", timing);
      return { results: [entry] };
    },
  );
  const input = { text: "invoice", federation: "auto" };
  for (const [header, phase] of [
    ['federation;desc="partial";dur=12', "partial"],
    ['cache;desc="partial cache hit"', "loaded"],
  ]) {
    timing = header;
    const result = await browser.search(input);
    const panel = projection(browser, "published", 1, "anonymous");
    assert.equal(result.partial, phase === "partial");
    assert.equal(panel.guidance.phase, phase);
    assert.deepEqual(
      result.items.map((item) => item.identifier),
      [entry.identifier],
    );
    assert.deepEqual(
      panel.items.map((item) => item.name),
      [entry.displayName],
    );
  }
  const requests = publicationRequests();
  assert.equal(requests.length, 2);
  assert.deepEqual(requests[0], requests[1]);
  assert.equal(requests[0].method, "POST");
  assert.equal(requests[0].path, "/ard/v1/search");
  assert.equal(requests[0].body.query.text, "invoice");
  assert.equal(requests[0].body.federation, "auto");
});

test("published Search and Explore transmit the full Unicode text at the ARD limit", async (t) => {
  const { browser, requests, publicationRequests } = await publishedBrowser(
    t,
    ({ path }) =>
      path === "/ard/v1/search"
        ? { results: [] }
        : { resultType: "facets", facets: {} },
  );
  const text = "é🙂".repeat(250);
  for (const method of ["search", "explore"]) {
    await browser[method]({ text });
    const sent = publicationRequests().at(-1);
    assert.equal(sent.path, "/ard/v1/" + method);
    assert.equal(sent.body.query.text, text);
    const before = requests.length;
    await assert.rejects(browser[method]({ text: text + "a" }), {
      code: "invalid_query",
    });
    assert.equal(requests.length, before);
  }
  assert.equal(publicationRequests().length, 2);
});

test("published Explore counts the filtered local entries with blank search text", async (t) => {
  const entries = [{ tag: "tools" }, { tag: "research" }];
  const { browser, publicationRequests } = await publishedBrowser(
    t,
    ({ body }) => {
      const tag = body.query.filter?.tags;
      const count = entries.filter((e) => !tag || e.tag === tag).length;
      return {
        resultType: "facets",
        facets: { publisher: { buckets: [{ value: "owned.example", count }] } },
      };
    },
  );
  for (const [text, tag, count] of [
    ["", "", 2],
    ["", "tools", 1],
    ["   ", "research", 1],
    ["\u0085", "tools", 1],
  ]) {
    const facets = await browser.explore({ text, tag, federation: "auto" });
    assert.deepEqual(
      facets[0].buckets.map(({ value, count }) => [value, count]),
      [["owned.example", count]],
    );
    const body = publicationRequests().at(-1).body;
    assert.deepEqual(Object.keys(body).sort(), ["query", "resultType"]);
    assert.deepEqual(
      body.query,
      tag ? { text, filter: { tags: tag } } : { text },
    );
    assert.ok(
      body.resultType.facets.some((facet) => facet.field === "publisher"),
    );
  }
  assert.deepEqual(
    publicationRequests().map(({ method, path }) => [method, path]),
    Array(4).fill(["POST", "/ard/v1/explore"]),
  );
});

test("published Search retries the same POST continuation once on request and clears it after the last page", async (t) => {
  const token = "next+/=%/b";
  const first = "urn:air:owned.example:team:first",
    last = "urn:air:owned.example:team:last";
  const entry = (identifier) => ({
    identifier,
    type: "application/mcp-server-card+json",
    url: "https://owned.invalid/card",
  });
  let unavailable = true;
  const { browser, requests, publicationRequests } = await publishedBrowser(
    t,
    ({ body }, res) => {
      if (!body.pageToken) return { results: [entry(first)], pageToken: token };
      if (unavailable) {
        res.statusCode = 503;
        return {};
      }
      return { results: [entry(last)] };
    },
  );
  const input = {
    text: "tools",
    tag: "research",
    limit: 1,
    federation: "none",
  };
  const ids = (page) => page.items.map((item) => item.identifier);
  assert.deepEqual(ids(await browser.search(input)), [first]);
  assert.equal(browser.state.canNext, true);
  await assert.rejects(browser.search(input, true), {
    code: "service_unavailable",
  });
  assert.equal(browser.state.page, undefined);
  assert.equal(browser.state.canNext, true);
  assert.equal(publicationRequests().length, 2);
  unavailable = false;
  assert.deepEqual(ids(await browser.search(input, true)), [last]);
  assert.equal(browser.state.canNext, false);
  const base = {
    query: { text: "tools", filter: { tags: "research" } },
    pageSize: 1,
    federation: "none",
  };
  const expected = [
    base,
    { ...base, pageToken: token },
    { ...base, pageToken: token },
  ];
  assert.deepEqual(
    publicationRequests(),
    expected.map((body) => ({ method: "POST", path: "/ard/v1/search", body })),
  );
  const before = requests.length;
  await assert.rejects(browser.search(input, true), { code: "no_next_page" });
  assert.equal(requests.length, before);
});

test("anonymous publication detail keeps ratings on the exact version and offers native actions only for usable metadata", async (t) => {
  const ratingsKey =
    "https://github.com/open-agentic-catalog/open-agentic-catalog/schemas/ratings/v1#summary";
  const native = {
    $schema:
      "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json",
    name: "io.example/owned",
    description: "Owned",
    version: "1",
    remotes: [
      { type: "streamable-http", url: "https://uncontacted.invalid/mcp" },
    ],
  };
  const rated = {
    identifier,
    version: "1",
    type: "application/mcp-server-card+json",
    displayName: "Reviewed tools",
    source: "https://owned.invalid",
    score: 90,
    tags: ["owned"],
    metadata: { license: "MIT" },
    data: native,
    [ratingsKey]: {
      identifier,
      version: "1",
      versionPresent: true,
      reporter: "https://owned.invalid",
      count: 2,
      sum: 9,
      minimum: 1,
      maximum: 5,
    },
  };
  const legacy = {
    ...rated,
    version: "2",
    data: {
      ...native,
      remotes: [{ type: "sse", url: "https://uncontacted.invalid/sse" }],
    },
  };
  let refused = false;
  const { browser, publicationRequests } = await publishedBrowser(
    t,
    (_, res) => {
      if (refused) {
        res.statusCode = 403;
        return {};
      }
      return { results: [rated, legacy] };
    },
  );
  const panel = () => projection(browser, "published", 1, "anonymous");
  await browser.search({ text: "tools", federation: "none" });
  assert.deepEqual(
    panel().items.map(({ version, license, ratings }) => [
      version,
      license,
      ratings,
    ]),
    [
      ["1", "MIT", "Publisher-declared: 4.5 / 5 (2 ratings)"],
      ["2", "MIT", undefined],
    ],
  );
  for (const item of panel().items) {
    await browser.select(item.key);
    const detail = panel().detail;
    assert.equal(detail.bookmark, false);
    assert.equal(detail.identifier, identifier);
    const declaration = detail.documents.find(
      (d) => d.label === "Peer-declared inline metadata",
    );
    assert.ok(declaration.readable);
    if (item.version === "1") {
      assert.equal(declaration.action, "mcp");
      assert.match(declaration.notice, /Native VS Code/);
    } else {
      assert.equal(declaration.action, undefined);
      assert.match(declaration.reason, /Legacy SSE/);
    }
  }
  assert.equal(
    publicationRequests().length,
    1,
    "opening inline metadata uses the returned page",
  );
  refused = true;
  await assert.rejects(browser.search(), { code: "access_refused" });
  assert.deepEqual(panel().items, []);
  assert.equal(panel().detail, undefined);
  assert.match(panel().guidance.message, /publication refused/);
  refused = false;
  await browser.search();
  assert.equal(panel().guidance.phase, "loaded");
  assert.equal(publicationRequests().length, 3);
});

test("native handoff from page two of a published List replays the exact filtered GET and detects withdrawal", async (t) => {
  const token = "opaque/2+&=";
  const entry = (key) => ({
    identifier: "urn:air:owned.example:team:" + key,
    displayName: key,
    type: "application/mcp-server-card+json",
    data: {
      $schema:
        "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json",
      name: "io.example/" + key,
      version: "1.0.0",
      description: "Owned",
      remotes: [
        { type: "streamable-http", url: "https://uncontacted.invalid/mcp" },
      ],
    },
  });
  const pageOne = entry("first"),
    pageTwo = entry("second");
  let withdrawn = false;
  const { browser, publicationRequests } = await publishedBrowser(
    t,
    ({ path }) => {
      const query = new URL(path, "http://127.0.0.1").searchParams;
      if (!query.has("pageToken"))
        return { items: [pageOne], total: 2, pageToken: token };
      return {
        items: withdrawn ? [] : [pageTwo],
        total: withdrawn ? 1 : 2,
      };
    },
  );
  const filters = { kind: "mcp_server", publisher: "owned.example", limit: 1 };
  assert.equal(
    (await browser.search(filters)).items[0].identifier,
    pageOne.identifier,
  );
  assert.equal(
    (await browser.search(filters, true)).items[0].identifier,
    pageTwo.identifier,
  );
  await browser.select(browser.state.page.items[0].key);
  const read = browser.consumer(1);
  assert.deepEqual(
    JSON.parse(Buffer.from((await read()).bytes).toString()),
    pageTwo.data,
  );
  withdrawn = true;
  await assert.rejects(read(), { code: "selection_changed" });
  const requests = publicationRequests();
  assert.deepEqual(
    requests.map((r) => r.method),
    ["GET", "GET", "GET", "GET"],
  );
  const [first, second, ...replays] = requests.map(
    (r) => new URL(r.path, "http://127.0.0.1"),
  );
  assert.equal(first.pathname, "/ard/v1/agents");
  assert.equal(first.searchParams.get("pageSize"), "1");
  assert.equal(first.searchParams.get("pageToken"), null);
  const filter = first.searchParams.get("filter");
  assert.match(filter, /type = 'application\/mcp-server-card\+json,/);
  assert.ok(filter.endsWith(" AND publisherId = 'owned.example'"));
  assert.equal(second.searchParams.get("filter"), filter);
  assert.equal(second.searchParams.get("pageSize"), "1");
  assert.equal(second.searchParams.get("pageToken"), token);
  assert.ok(replays.every((r) => r.href === second.href));
});
