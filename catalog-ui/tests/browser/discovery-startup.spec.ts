import type { Page, Request } from "@playwright/test";
import { test, expect, login, signOut } from "./fixtures";

const workspaceChunk = /\/assets\/DiscoveryWorkspace-[^/]+\.js$/;

function trackSearches(page: Page, basePath: string) {
  let count = 0;
  page.on("request", (request) => {
    if (
      request.method() === "POST" &&
      new URL(request.url()).pathname ===
        basePath + "/_catalog/api/v1/catalog/search"
    )
      count++;
  });
  return () => count;
}

async function holdWorkspaceChunk(page: Page) {
  let seeRequest!: (request: Request) => void;
  const requested = new Promise<Request>((resolve) => {
    seeRequest = resolve;
  });
  let release!: () => void;
  const released = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route(workspaceChunk, async (route) => {
    seeRequest(route.request());
    await released;
    await route.continue();
  });
  return { requested, release };
}

test("anonymous and denied Catalog routes load neither the workspace nor a Search", async ({
  page,
  catalog,
  network,
}) => {
  const searches = trackSearches(page, catalog.basePath);
  const workspaceRequests = () =>
    network.diagnostics().assets.filter((event) => event.asset === "discovery");
  await page.goto(catalog.origin + "/catalog");
  const signIn = page.locator('[data-login-alias="local-no-role"]');
  await expect(signIn).toBeVisible();
  expect(workspaceRequests()).toEqual([]);
  expect(searches()).toBe(0);

  await signIn.click();
  await expect(
    page.getByRole("heading", { name: "My access", exact: true }),
  ).toBeVisible();
  expect(workspaceRequests()).toEqual([]);
  expect(searches()).toBe(0);

  await signOut(page);
  await page.locator('[data-login-alias="local-reader"]').click();
  await expect(page.locator("article.resource-card")).toHaveCount(3);
  expect(workspaceRequests().some((event) => event.event === "finished")).toBe(
    true,
  );
  expect(searches()).toBe(1);
});

test("the Catalog preserves focus the user moved while the workspace was loading", async ({
  page,
  catalog,
}) => {
  const chunk = await holdWorkspaceChunk(page);
  try {
    await login(page, catalog);
    await chunk.requested;
    const main = page.getByRole("main");
    await expect(main).toBeFocused();
    await expect(main.getByRole("status")).toHaveText("Loading Catalog...");
    const account = page.getByTitle("Account", { exact: true });
    await account.focus();

    chunk.release();
    await expect(page.locator("article.resource-card")).toHaveCount(3);
    await expect(account).toBeFocused();
  } finally {
    chunk.release();
  }
});

test("subpath: switching tenants in another tab discards a pending Catalog workspace", async ({
  page,
  context,
  catalog,
}) => {
  const searches = trackSearches(page, catalog.basePath);
  const chunk = await holdWorkspaceChunk(page);
  try {
    await login(page, catalog);
    const held = await chunk.requested;
    const other = await context.newPage();
    await other.goto(catalog.origin + catalog.basePath + "/access");
    await expect(other.getByTitle("Account", { exact: true })).toBeVisible();
    await signOut(other);
    await other.locator('[data-login-alias="other-tenant-admin"]').click();
    await expect(other.getByTitle("Account", { exact: true })).toBeVisible();
    await expect(page.getByRole("alert")).toContainText(
      "Your session changed in another tab",
    );
    await expect(page.getByTitle("Account", { exact: true })).toHaveCount(0);

    const reply = page.waitForResponse(
      (response) => response.url() === held.url(),
    );
    chunk.release();
    const loaded = await reply;
    expect(loaded.status()).toBe(200);
    expect(await loaded.finished()).toBeNull();
    await page.unroute(workspaceChunk);
    await expect(page.locator("article.resource-card")).toHaveCount(0);
    expect(searches()).toBe(0);

    await page.locator('[data-login-alias="other-tenant-admin"]').click();
    await expect(
      page.getByRole("heading", { name: "No resources found", exact: true }),
    ).toBeVisible();
    expect(searches()).toBe(1);
    await expect(page.locator("article.resource-card")).toHaveCount(0);
  } finally {
    chunk.release();
  }
});
