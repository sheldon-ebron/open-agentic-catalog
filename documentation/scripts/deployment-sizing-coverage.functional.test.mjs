import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';

test('coverage:sizing requires completed units and full coverage of the selected calculator', t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'catalog-sizing-coverage-'));
  t.after(() => fs.rmSync(root, {recursive:true, force:true}));
  const repo = new URL('../../', import.meta.url);
  for (const name of ['documentation/package.json', 'documentation/scripts/deployment-sizing-coverage.mjs',
    'catalog-ui/scripts/native-test-completion.mjs']) {
    const target = path.join(root, name);
    fs.mkdirSync(path.dirname(target), {recursive:true});
    fs.copyFileSync(new URL(name, repo), target);
  }
  const docs = path.join(root, 'documentation');
  const source = path.join(docs, 'src/components/deployment-sizing.ts');
  fs.mkdirSync(path.dirname(source), {recursive:true});
  const suite = path.join(docs, 'scripts/deployment-sizing.unit.test.mjs');
  const passing = "import test from 'node:test';\nimport assert from 'node:assert/strict';\n" +
    "import {rate} from '../src/components/deployment-sizing.ts';\ntest('measured input', () => assert.equal(rate, 20));\n";

  function run(expectedStatus, diagnostic) {
    const env = {...process.env, NODE_OPTIONS:'', npm_config_update_notifier:'false'};
    delete env.NODE_TEST_CONTEXT; // Start an independent runner outside the enclosing test worker.
    const result = spawnSync('npm', ['--silent', 'run', 'coverage:sizing'], {
      cwd:docs, encoding:'utf8', timeout:30_000, env,
    });
    assert.ifError(result.error);
    const output = result.stdout + result.stderr;
    assert.equal(result.status, expectedStatus, output);
    assert.match(output, diagnostic);
  }

  fs.writeFileSync(source, 'export const rate: number = 20;\n');
  fs.writeFileSync(suite, passing);
  run(0, /deployment-sizing\.ts/);
  fs.writeFileSync(suite, "import test from 'node:test';\ntest('unrelated unit', () => {});\n");
  run(1, /Missing native coverage for the selected source/);
  fs.writeFileSync(suite, passing + "test.skip('required unit', () => {});\n");
  run(1, /Required native tests failed, skipped or did not complete/);
  fs.writeFileSync(suite, passing);
  fs.appendFileSync(source, 'export function untested() { return 50; }\n');
  run(1, /function coverage does not meet threshold of 100%/);
});
