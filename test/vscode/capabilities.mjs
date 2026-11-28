import assert from "node:assert/strict";
const { Session, Browser, Opinions, connections, transport } = await import(
  process.env.CATALOG_VSCODE_LIB
);

/** Composed Catalog, real HTTP, real permission/lifecycle/idempotency owners. */
export async function qualifyCapabilities(origin) {
  const sessions = [];
  const connect = async (token, openTransport = transport) => {
    const data = new Map();
    const session = new Session(
      {
        get: async (k) => data.get(k),
        store: async (k, v) => data.set(k, v),
        delete: async (k) => data.delete(k),
      },
      "owned-capabilities",
      openTransport,
    );
    sessions.push(session);
    await session.select(
      connections([
        {
          id: "capabilities",
          label: "Owned capabilities",
          origin,
          mode: "control",
          auth: "manual",
          allowLoopbackHTTP: true,
        },
      ])[0],
    );
    await session.manual(token);
    await session.test();
    return session;
  };
  let browser;
  try {
    const session = await connect("reader"),
      admin = await connect("admin"),
      other = await connect("other");
    browser = new Browser(
      session,
      { get: () => undefined, update: async () => {} },
      "owned-capabilities",
    );
    assert.equal(
      (await browser.search({ agentProtocol: "JSONRPC" })).items.length,
      1,
    );
    assert.equal(
      (await browser.search({ agentProtocol: "jsonrpc" })).items.length,
      0,
    );
    assert.equal(
      (await browser.search({ text: "pdf tables" })).items.length,
      0,
    );
    const tools = await browser.search({
      text: "pdf tables",
      includeMcpTools: true,
    });
    assert.equal(tools.items.length, 1);
    assert.equal(tools.items[0].kind, "mcp_server");
    assert.equal(tools.items[0].toolMatch.tools[0].name, "extract_pdf_tables");
    const declared = await browser.select(tools.items[0].key);
    const declaration = declared.documents.findIndex(
      (doc) =>
        doc.mediaType === "application/vnd.open-agentic-catalog.mcp-tools+json",
    );
    assert.ok(declaration >= 0);
    assert.equal(
      JSON.parse(
        Buffer.from((await browser.document(declaration)).bytes).toString(),
      ).tools[0].name,
      "extract_pdf_tables",
    );
    const combined = await browser.search({
      origins: ["local", "indexed"],
      kinds: ["agent", "mcp_server"],
      tags: ["owned"],
      categories: ["tools"],
      limit: 1,
    });
    assert.equal(combined.items.length, 1);
    assert.ok(combined.next);
    const next = await browser.search(browser.state.query, true);
    assert.equal(next.items.length, 1);
    assert.notEqual(combined.items[0].key, next.items[0].key);
    const missing = await browser.search({
      origins: ["local", "indexed"],
      kinds: ["agent"],
      categories: ["tools", "missing"],
    });
    assert.equal(missing.items.length, 0);
    const page = await browser.search({ kind: "agent" });
    const detail = await browser.select(page.items[0].key);
    const opinions = new Opinions(session);
    let context = await opinions.rating(detail.item);
    const created = await opinions.submitRating(context, 4);
    let current = await opinions.get("ratings", created.id);
    assert.equal(current.value.consent, false);
    context = await opinions.rating(detail.item);
    await opinions.submitRating(context, 5, true);
    await assert.rejects(
      opinions.submitRating(context, 1),
      (error) => error.status === 412,
    );
    current = await opinions.get("ratings", created.id);
    assert.equal(current.value.score, 5);
    assert.equal(current.value.consent, true);
    const outsider = new Opinions(other);
    await assert.rejects(
      outsider.get("ratings", created.id),
      (error) => error.status === 404,
    );
    assert.ok(
      (await opinions.page("ratings")).items.some((v) => v.id === created.id),
    );
    await opinions.withdraw("ratings", current);
    context = await opinions.rating(detail.item);
    await opinions.submitRating(context, 3);
    current = await opinions.get("ratings", created.id);
    assert.equal(current.value.consent, false);
    await opinions.withdraw("ratings", current);
    const feedbackContext = await opinions.feedbackContext(detail.item);
    const submitted = await opinions.submitFeedback(
      feedbackContext,
      "documentation",
      "Private composed Catalog feedback",
    );
    current = await opinions.get("feedback", submitted.id);
    assert.equal(current.value.comment, "Private composed Catalog feedback");
    await verifyFeedbackRecovery(connect, session, feedbackContext, current);
    const adminRead = await admin.read(`/api/v1/feedback/${submitted.id}`);
    await admin.read(`/api/v1/feedback/${submitted.id}:address`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "Idempotency-Key": "vscode-feedback-response",
        "If-Match": adminRead.headers.get("etag"),
      },
      body: JSON.stringify({
        response: "Administrator response from owned fixture",
      }),
    });
    current = await opinions.get("feedback", submitted.id);
    assert.equal(current.value.state, "addressed");
    assert.equal(
      current.value.response,
      "Administrator response from owned fixture",
    );
    const recent = await opinions.page("feedback", undefined, true);
    assert.ok(
      recent.items.some(
        (item) =>
          item.id === submitted.id &&
          item.response === "Administrator response from owned fixture",
      ),
    );
    assert.ok(recent.items.every((item) => item.state === "addressed"));
    await assert.rejects(
      outsider.get("feedback", submitted.id),
      (error) => error.status === 404,
    );
    assert.ok(
      (await opinions.page("feedback")).items.some(
        (v) => v.id === submitted.id,
      ),
    );
    await opinions.submitFeedback({}, "suggestion", "Reopened feedback", {
      id: submitted.id,
      etag: current.etag,
    });
    const stale = current;
    current = await opinions.get("feedback", submitted.id);
    assert.equal(current.value.response, undefined);
    assert.equal(current.value.state, "open");
    await assert.rejects(
      opinions.withdraw("feedback", stale),
      (error) => error.status === 412,
    );
    await opinions.withdraw("feedback", current);
    current = await opinions.get("feedback", submitted.id);
    assert.equal(current.value.state, "withdrawn");
    assert.equal(current.value.comment, undefined);
    console.log(
      "Real composed Catalog: combined filters/paging/all-categories, rating sharing/edit/withdraw/concurrency, private feedback recovery after a later edit, administrator response/reopen/withdraw and cross-tenant denial passed",
    );
  } finally {
    browser?.dispose();
    for (const session of sessions) await session.dispose();
  }
}

async function verifyFeedbackRecovery(connect, reader, context, original) {
  const path = "/api/v1/feedback/" + original.value.id;
  const reads = new Opinions(reader);
  const other = await reads.submitFeedback(
    context,
    "other",
    "Keep this item unchanged",
  );
  const untouched = await reader.json("/api/v1/feedback/" + other.id);
  const attempts = [];
  const writer = new Opinions(
    await connect("reader", async (connection) => {
      const network = await transport(connection);
      return {
        ...network,
        fetch: async (request) => {
          if (request.method !== "PATCH") return network.fetch(request);
          const attempt = {
            method: request.method,
            url: request.url,
            body: await request.clone().text(),
            precondition: request.headers.get("if-match"),
            key: request.headers.get("idempotency-key"),
          };
          const reply = await network.fetch(request);
          attempts.push({
            attempt,
            status: reply.status,
            replay: reply.headers.get("idempotency-replayed"),
            etag: reply.headers.get("etag"),
          });
          if (attempts.length !== 1 || !reply.ok) return reply;
          const receipt = await reply.json();
          assert.equal(receipt.id, original.value.id);
          // Only the acknowledgement is changed. The Catalog has committed A.
          return new Response(JSON.stringify({ ...receipt, id: other.id }), {
            status: reply.status,
            headers: reply.headers,
          });
        },
      };
    }),
  );
  await assert.rejects(
    writer.submitFeedback({}, "suggestion", "Committed first edit", {
      id: original.value.id,
      etag: original.etag,
    }),
    { code: "invalid_response" },
  );
  assert.equal(writer.hasPending(), true);
  assert.equal(attempts.length, 1);
  const committed = await reads.get("feedback", original.value.id);
  assert.equal(committed.value.revision, original.value.revision + 1);
  assert.equal(committed.value.comment, "Committed first edit");
  await reads.submitFeedback({}, "other", "Later edit from another window", {
    id: original.value.id,
    etag: committed.etag,
  });
  const later = await reader.json(path);
  assert.equal(later.revision, committed.value.revision + 1);
  assert.equal(later.comment, "Later edit from another window");

  assert.deepEqual(await writer.recover(), {
    id: original.value.id,
    revision: committed.value.revision,
  });
  assert.equal(writer.hasPending(), false);
  assert.equal(attempts.length, 2);
  const [first, replay] = attempts;
  assert.equal(new URL(first.attempt.url).pathname, path);
  assert.equal(first.attempt.precondition, original.etag);
  assert.ok(first.attempt.key);
  assert.deepEqual(replay.attempt, first.attempt);
  assert.equal(replay.status, 200);
  assert.equal(replay.replay, "true");
  assert.equal(replay.etag, committed.etag);
  assert.deepEqual(await reader.json(path), later);
  assert.deepEqual(
    await reader.json("/api/v1/feedback/" + other.id),
    untouched,
  );
}
