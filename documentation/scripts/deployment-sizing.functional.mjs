// Exercise the built manual under its own base, or a separately owned loopback UI.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import {project, root} from './site.mjs';
import {manifestName} from './bundle.mjs';

test('size a deployment through the rendered manual', {timeout:90_000}, async t => {
  let base;
  if (process.env.DOCS_SIZING_TEST_URL) {
    base = new URL(process.env.DOCS_SIZING_TEST_URL);
    assert.ok(base.protocol === 'http:' && base.hostname === '127.0.0.1' && base.pathname.endsWith('/') &&
      !base.username && !base.password && !base.search && !base.hash, 'Select an owned loopback HTTP manual base.');
  } else {
    const manifest = JSON.parse(fs.readFileSync(path.join(project, 'dist', manifestName), 'utf8'));
    const {preview} = await import('astro');
    const server = await preview({root:project, base:manifest.base, server:{host:'127.0.0.1', port:0}});
    t.after(() => server.stop());
    base = new URL(manifest.base, 'http://127.0.0.1:' + server.port);
  }
  process.env.PLAYWRIGHT_BROWSERS_PATH = path.join(root, '.tools/documentation-pdf');
  const {chromium} = await import('playwright');
  const browser = await chromium.launch();
  t.after(() => browser.close());
  const target = new URL('operations/plan-deployment/', base).href;
  const page = await browser.newPage({viewport:{width:375, height:800}, colorScheme:'dark'});
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('console', m => { if (m.type() === 'error') errors.push(m.text()); });
  page.on('requestfailed', req => errors.push('Failed request ' + req.url()));
  await page.route('**/*', route => {
    if (new URL(route.request().url()).origin === base.origin) return route.continue();
    errors.push('Unexpected request outside the manual');
    return route.abort();
  });
  assert.equal((await page.goto(target)).status(), 200);
  const widget = page.locator('catalog-deployment-sizing');
  const demand = widget.locator('[data-demand]');
  const budget = widget.locator('[data-budget]');
  await budget.waitFor();
  assert.match(await budget.innerText(), /Steady runtime pools: 32\. Steady budget: 46 slots.*Rollout: 78 slots \(119 slots left\)/);
  assert.match(await demand.innerText(), /Measured reference: 50 searches\/s with 2 APIs/);

  await widget.getByLabel('Demand input').focus();
  await page.keyboard.press('End');
  await page.keyboard.press('Tab');
  assert.equal(await page.locator(':focus').getAttribute('name'), 'active');
  assert.match(await demand.innerText(), /Sustained demand: 20 searches\/s\. Measured reference: 20/);
  await widget.getByLabel('Peak searches/s (optional)').fill('10');
  assert.match(await demand.innerText(), /Peak demand must equal or exceed/);
  await widget.getByLabel('Peak searches/s (optional)').fill('60');
  assert.match(await demand.innerText(), /Peak demand: 60 searches\/s/);
  await widget.getByLabel('Expected workload').selectOption('other');
  assert.match(await demand.innerText(), /Benchmark your query mix/);
  await widget.getByLabel('Expected workload').selectOption('reference');
  await widget.getByLabel('Demand input').selectOption('rate');
  await widget.getByLabel('Peak searches/s (optional)').fill('');
  await widget.getByLabel('Target sustained searches/s').fill('100');
  assert.match(await demand.innerText(), /For 100 searches\/s, start with 3 API replicas and a PostgreSQL writer with 6 vCPUs and 4 GiB of memory/);
  assert.match(await demand.innerText(), /every minute of both 30-minute runs averaged more than 100 correct searches\/s/);
  assert.match(await demand.innerText(), /Confirm capacity with your own catalog and query mix/);
  await widget.getByLabel('Target sustained searches/s').fill('150');
  assert.match(await demand.innerText(), /Unverified estimate above 100 observed searches\/s: try 5 API replicas and 9 writer vCPUs/);
  assert.match(await demand.innerText(), /assumes linear scaling/);
  await widget.getByLabel('Demand input').selectOption('clients');
  await widget.getByRole('spinbutton', {name:'Active clients', exact:true}).fill('4500');
  assert.match(await demand.innerText(), /Sustained demand: 150 searches\/s.*Unverified estimate.*5 API replicas and 9 writer vCPUs/);
  await widget.getByLabel('Expected workload').selectOption('other');
  assert.doesNotMatch(await demand.innerText(), /Measured reference|writer vCPUs/);
  assert.match(await demand.innerText(), /Benchmark your query mix/);
  assert.match(await budget.innerText(), /Steady runtime pools: 32/);

  const api = widget.getByRole('group', {name:'API pools', exact:true});
  await api.getByLabel('Maximum replicas').fill('3');
  assert.match(await budget.innerText(), /Rollout: 86 slots/);
  await widget.getByLabel('PostgreSQL connection limit').fill('89');
  assert.match(await budget.innerText(), /Rollout: 86 slots \(exact fit, zero slots left\)/);
  await widget.getByLabel('PostgreSQL connection limit').fill('88');
  assert.match(await budget.innerText(), /short by 1 slot\)/);
  await api.getByLabel('Overlapping terminating Pods').fill('');
  assert.match(await budget.innerText(), /Steady budget: 46 slots.*at least 78 slots\. The upper bound is unknown/);
  await widget.getByLabel('PostgreSQL connection limit').fill('200');
  await api.getByLabel('Maximum replicas').fill('30');
  assert.match(await budget.innerText(), /at least 294 slots \(already short by 97 slots\)\. The upper bound is unknown/);
  await api.getByLabel('Effective connections per process').fill('0');
  assert.doesNotMatch(await budget.innerText(), /Steady budget:/);
  assert.match(await budget.innerText(), /positive effective pool caps/);
  await api.getByLabel('Effective connections per process').fill('8');
  assert.match(await budget.innerText(), /already short by 97 slots/);
  await widget.getByLabel('Additional reserved slots').fill('197');
  assert.match(await budget.innerText(), /at least one ordinary slot/);
  assert.doesNotMatch(await budget.innerText(), /Steady budget:/);
  await widget.getByLabel('Additional reserved slots').fill('196');
  assert.match(await budget.innerText(), /Ordinary slots: 1\./);
  assert.ok(await widget.evaluate(el => el.scrollWidth <= el.clientWidth + 1), 'Worksheet fits a narrow reading column');
  const fallback = await browser.newPage({javaScriptEnabled:false, colorScheme:'light'});
  assert.equal((await fallback.goto(target)).status(), 200);
  assert.equal(await fallback.locator('catalog-deployment-sizing input:visible').count(), 0);
  assert.equal(await fallback.getByText('78 of 197 ordinary slots', {exact:true}).isVisible(), true);
  const profiles = fallback.getByRole('table', {name:/Measured sustained/});
  assert.equal(await profiles.getByRole('columnheader', {name:'Peak searches in flight'}).isVisible(), true);
  assert.equal(await profiles.getByRole('rowheader', {name:'100 (observed)'}).isVisible(), true);
  assert.deepEqual(await profiles.getByRole('row').last().getByRole('cell').allTextContents(),
    ['3', '6 vCPU / 4 GiB', '8 vCPU / 12 GiB', '30 min', '35.5 to 35.9 ms', '43 to 65']);
  assert.deepEqual(errors, []);
});
