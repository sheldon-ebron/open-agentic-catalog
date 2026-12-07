import { expect } from "@playwright/test";

const low = 2 * 1024 * 1024;
const high = 3 * 1024 * 1024;

/** Use real browser POSTs and independently configured packaged UI/API processes. */
export async function inputLimitJourney({
  page,
  origin,
  archive,
  smallArchive,
  blockedArchive,
  configure,
  verifyCounts,
  backendVersionRequests,
  namespaceId,
  phase,
}) {
  let staleHost = false;
  let staleAPI = false;
  let settings;
  // Only the advisory reads are overridden. Actual commands traverse both servers.
  await page.route(`${origin}/runtime.json`, async (route) => {
    if (!staleHost) return route.continue();
    await route.fulfill({ json: { ...settings.host, requestBytes: high } });
  });
  await page.route(`${origin}/_catalog/api/v1/capabilities`, async (route) => {
    if (!staleAPI) return route.continue();
    await route.fulfill({
      json: {
        ...settings.api,
        limits: { ...settings.api.limits, requestBodyBytes: high },
      },
    });
  });

  let resources = 0;
  let versions = 0;
  const resourceRoute = "/_catalog/api/v1/resources";
  const versionRoute = /\/_catalog\/api\/v1\/resources\/[0-9a-f-]+\/versions$/;
  page.on("request", (request) => {
    if (request.method() !== "POST") return;
    const path = new URL(request.url()).pathname;
    if (path.endsWith(resourceRoute)) resources++;
    if (versionRoute.test(path)) versions++;
  });
  const button = (name) => page.getByRole("button", { name, exact: true });
  const upload = page.getByLabel("Skill archive", { exact: true });
  const submit = button("Save content draft");
  const confirm = () =>
    page
      .getByRole("dialog")
      .getByRole("button", { name: "Confirm", exact: true });
  const replyTo = (matches) =>
    page.waitForResponse(
      (r) =>
        r.request().method() === "POST" && matches(new URL(r.url()).pathname),
    );
  const identifier = (name) =>
    `urn:air:catalog.example.com:input-limits:package-${name}`;

  async function prepare(name, file) {
    // The known-limit case intentionally leaves an unsaved draft behind.
    const discard = async (dialog) => {
      expect(dialog.type()).toBe("beforeunload");
      await dialog.accept();
    };
    if (name === "host") page.once("dialog", discard);
    try {
      await page.goto(`${origin}/resources/new`);
    } finally {
      page.off("dialog", discard);
    }
    const login = page.locator('[data-login-alias="local-contributor"]');
    const namespace = page.getByRole("combobox", {
      name: "Namespace",
      exact: true,
    });
    await expect(login.or(namespace).first()).toBeVisible();
    if (await login.isVisible()) {
      await login.click();
      await expect(page.getByTitle("Account", { exact: true })).toBeVisible();
      if (page.url() !== `${origin}/resources/new`)
        await page.goto(`${origin}/resources/new`);
    }
    await expect(namespace).toBeVisible();
    await namespace.selectOption(namespaceId);
    await page
      .getByRole("textbox", { name: "Canonical resource identifier" })
      .fill(identifier(name));
    await page
      .getByRole("combobox", { name: "Kind", exact: true })
      .selectOption("skill");
    await button("Next: Content").click();
    await page
      .getByRole("textbox", { name: "Version label", exact: true })
      .fill("1.0.0");
    await page
      .getByRole("combobox", { name: "Content source", exact: true })
      .selectOption("package");
    await upload.setInputFiles(file);
    await expect(
      page.getByText("Reading package...", { exact: true }),
    ).toHaveCount(0);
    await page.getByLabel("Include OCI handoff", { exact: true }).check();
    await page
      .getByRole("textbox", { name: "OCI digest reference", exact: true })
      .fill(`registry.example.com/limit-skill@sha256:${"a".repeat(64)}`);
  }

  phase("known-skill-request-limit");
  settings = await configure({ hostBytes: low, apiBytes: low });
  await prepare("known", archive);
  await submit.click();
  await expect(page.getByRole("alert")).toContainText(
    /Version request is .* bytes.*limit is .* bytes/,
  );
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(upload).toHaveValue(/skill-limit\.zip$/);
  expect([resources, versions]).toEqual([0, 0]);
  expect(await verifyCounts(identifier("known"))).toEqual([0, 0, 0, 0]);

  for (const boundary of ["host", "api"]) {
    phase(`late-${boundary}-skill-request-limit`);
    staleHost = boundary === "host";
    staleAPI = boundary === "api";
    settings = await configure({
      hostBytes: staleHost ? low : high,
      apiBytes: staleAPI ? low : high,
    });
    await prepare(boundary, archive);
    await submit.click();
    await expect(confirm()).toBeVisible();
    const before = await backendVersionRequests();
    const originalResources = resources;
    const created = replyTo((path) => path.endsWith(resourceRoute));
    const rejected = replyTo((path) => versionRoute.test(path));
    await confirm().click();
    expect((await created).status()).toBe(201);
    const refusal = await rejected;
    const encoded = refusal.request().postDataBuffer();
    expect(encoded.length).toBeGreaterThan(low);
    expect(encoded.length).toBeLessThan(high);
    expect(
      JSON.parse(encoded.toString("utf8")).representations[0].handoff,
    ).toHaveProperty("oci.reference");
    expect(refusal.status()).toBe(staleHost ? 413 : 400);
    expect((await refusal.json()).code).toBe(
      staleHost ? "request_too_large" : "INVALID_ARGUMENT",
    );
    await expect(page.getByRole("dialog")).toContainText(
      "Resource saved. The Version was refused.",
    );
    await expect.poll(backendVersionRequests).toBe(before + (staleAPI ? 1 : 0));
    expect(await verifyCounts(identifier(boundary))).toEqual([1, 0, 0, 0]);

    await button("Back to form").click();
    await expect(upload).toHaveValue(/skill-limit\.zip$/);
    if (staleHost) {
      settings = await configure({ hostBytes: high, apiBytes: high });
      staleHost = false;
      await button("Refresh request limits").click();
      await expect(button("Refresh request limits")).toBeEnabled();
    } else {
      await upload.setInputFiles(smallArchive);
      await expect(
        page.getByText("Reading package...", { exact: true }),
      ).toHaveCount(0);
    }
    await submit.click();
    await expect(confirm()).toBeVisible();
    const accepted = replyTo((path) => versionRoute.test(path));
    await confirm().click();
    const success = await accepted;
    expect(success.status()).toBe(201);
    const result = await success.json();
    expect(result.evidence.state).toBe("complete");
    expect(result.revision.representations[0].package).toMatchObject({
      structureState: "passed",
      fileCount: 2,
    });
    expect(result.revision.representations[0].handoff).toHaveProperty(
      "oci.reference",
    );
    await expect(
      page.getByRole("heading", { name: "Draft saved", exact: true }),
    ).toBeVisible();
    expect(resources).toBe(originalResources + 1);
    expect(await verifyCounts(identifier(boundary))).toEqual([1, 1, 1, 1]);
  }
  phase("skill-native-description-limit");
  staleAPI = false;
  settings = await configure({ hostBytes: high, apiBytes: high });
  await prepare("blocked", blockedArchive);
  await submit.click();
  await expect(confirm()).toBeVisible();
  const blockedReply = replyTo((path) => versionRoute.test(path));
  await confirm().click();
  const blocked = await blockedReply;
  expect(blocked.status()).toBe(201);
  const { evidence, revision, version } = await blocked.json();
  expect(evidence.state).toBe("blocked");
  expect(evidence.findings).toContainEqual(
    expect.objectContaining({ code: "SKILL_DESCRIPTION_INVALID" }),
  );
  expect(revision.representations[0].package).toBeTruthy();
  await expect(
    page.getByRole("heading", {
      name: "Draft saved, corrections needed",
      exact: true,
    }),
  ).toBeVisible();
  expect(await verifyCounts(identifier("blocked"))).toEqual([1, 1, 1, 1]);
  expect(versions).toBe(5);

  phase("correct-skill-archive-revision");
  const originalResources = resources;
  const originalETag = await blocked.headerValue("etag");
  expect(originalETag).toBeTruthy();
  await button("Correct this draft").click();
  const label = page.getByRole("textbox", {
    name: "Version label",
    exact: true,
  });
  await expect(label).toHaveValue(version.version);
  await expect(label).toHaveAttribute("readonly", "");
  await upload.setInputFiles(archive);
  await expect(
    page.getByText("Reading package...", { exact: true }),
  ).toHaveCount(0);
  await button("Save corrected draft").click();
  await expect(confirm()).toBeVisible();
  const correctionPath = new URL(
    `${origin}/_catalog/api/v1/resource-versions/${version.id}/revisions`,
  ).pathname;
  const correctionReply = replyTo((path) => path === correctionPath);
  await confirm().click();
  const corrected = await correctionReply;
  expect(corrected.status()).toBe(201);
  expect(await corrected.request().headerValue("if-match")).toBe(originalETag);
  const encoded = corrected.request().postDataBuffer();
  expect(encoded.length).toBeGreaterThan(low);
  expect(encoded.length).toBeLessThan(high);
  const body = JSON.parse(encoded.toString("utf8"));
  expect(body).not.toHaveProperty("version");
  expect(body.representations[0].handoff).toEqual(
    revision.representations[0].handoff,
  );

  const saved = await corrected.json();
  expect(saved.version.id).toBe(version.id);
  expect(saved.version.candidateRevisionId).toBe(saved.revision.id);
  expect(saved.revision.id).not.toBe(revision.id);
  expect(saved.revision.revisionNumber).toBe(revision.revisionNumber + 1);
  expect(saved.evidence.state).toBe("complete");
  await expect(
    page.getByRole("heading", { name: "Draft saved", exact: true }),
  ).toBeVisible();
  const historical = await page.evaluate(async (url) => {
    const reply = await fetch(url, { headers: { "X-Catalog-Request": "1" } });
    if (!reply.ok)
      throw new Error("Blocked Skill revision history is unavailable");
    const { revision, evidence } = await reply.json();
    return {
      revisionId: revision.id,
      evidenceId: evidence.id,
      state: evidence.state,
    };
  }, `${origin}/_catalog/api/v1/version-revisions/${revision.id}`);
  expect(historical).toEqual({
    revisionId: revision.id,
    evidenceId: evidence.id,
    state: "blocked",
  });
  expect([resources, versions]).toEqual([originalResources, 5]);
  expect(await verifyCounts(identifier("blocked"))).toEqual([1, 1, 1, 2]);
}
