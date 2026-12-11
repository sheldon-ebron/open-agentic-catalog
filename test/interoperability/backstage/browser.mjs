import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';

const { chromium } = createRequire(resolve('sdk/typescript/package.json'))('playwright');
const { origin, components, absent } = JSON.parse(readFileSync(0, 'utf8'));
assert.equal(new URL(origin).hostname, '127.0.0.1');
const browser = await chromium.launch();
try {
  const context = await browser.newContext({ serviceWorkers: 'block' });
  const external = new Set();
  await context.route('**/*', route => {
    const requestOrigin = new URL(route.request().url()).origin;
    if (requestOrigin === origin) return route.continue();
    external.add(requestOrigin);
    return route.abort();
  });
  const page = await context.newPage();
  await page.goto(origin);
  const enter = page.getByRole('button', { name: /^(enter|sign in(?: as guest)?)$/i }).first();
  const first = page.getByRole('link', { name: components[0].title, exact: true });
  await first.or(enter).waitFor({ timeout: 45_000 });
  if (await enter.isVisible()) await enter.click();
  for (const component of components) {
    await page.getByRole('link', { name: component.title, exact: true }).waitFor({ timeout: 25_000 });
  }
  for (const title of absent) assert.equal(await page.getByText(title, { exact: true }).count(), 0);
  for (const [index, component] of components.entries()) {
    if (index > 0) await page.goBack();
    await page.getByRole('link', { name: component.title, exact: true }).click();
    const description = page.locator('p').filter({ hasText: component.description }).first();
    await description.waitFor({ timeout: 15_000 });
    assert.equal(await description.textContent(), component.description);
    assert.equal(await page.locator('a[href^="https://metadata.invalid/"]').count(), 0);
    await page.getByText(/catalog-team/i).first().waitFor({ timeout: 15_000 });
  }
  assert.deepEqual([...external], []);
  console.log(JSON.stringify({ titles: components.map(component => component.title), detailsChecked: components.length, externalRequests: external.size }));
} finally {
  await browser.close();
}
