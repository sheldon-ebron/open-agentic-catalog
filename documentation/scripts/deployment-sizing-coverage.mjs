import {fileURLToPath} from 'node:url';
import {runRequiredTests} from '../../catalog-ui/scripts/native-test-completion.mjs';

const suite = fileURLToPath(new URL('./deployment-sizing.unit.test.mjs', import.meta.url));
const source = fileURLToPath(new URL('../src/components/deployment-sizing.ts', import.meta.url));

await runRequiredTests([suite], {
  coverageSource: source,
  lineCoverage: 100,
  branchCoverage: 100,
  functionCoverage: 100,
});
