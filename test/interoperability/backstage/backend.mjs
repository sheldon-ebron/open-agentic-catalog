import { createRequire } from 'node:module';
import { createBackend } from '@backstage/backend-defaults';
import { coreServices, createBackendModule } from '@backstage/backend-plugin-api';
import { catalogProcessingExtensionPoint } from '@backstage/plugin-catalog-node';
import catalogPublication, { entityName } from './compiled/module.js';

const require = createRequire(import.meta.url);
const backend = createBackend();
for (const name of [
  '@backstage/plugin-catalog-backend',
  '@backstage/plugin-auth-backend',
  '@backstage/plugin-auth-backend-module-guest-provider',
  '@backstage/plugin-app-backend',
]) {
  backend.add(require(name).default);
}
backend.add(catalogPublication);
backend.add(createBackendModule({
  pluginId: 'catalog',
  moduleId: 'fixture-entities',
  register(env) {
    env.registerInit({
      deps: { config: coreServices.rootConfig, processing: catalogProcessingExtensionPoint },
      async init({ config, processing }) {
        const origin = config.getOptionalString('catalog.providers.openAgenticCatalog.origin');
        const annotations = {
          'backstage.io/managed-by-location': 'fixture:independent',
          'backstage.io/managed-by-origin-location': 'fixture:independent',
        };
        const entity = (kind, name, spec, namespace = 'default') => ({
          apiVersion: 'backstage.io/v1alpha1', kind, spec, metadata: { name, namespace, annotations },
        });
        const component = name => entity('Component', name, {
          type: 'service', lifecycle: 'experimental', owner: 'group:default/catalog-team',
        });
        const entries = [
          entity('Group', 'catalog-team', { type: 'team', children: [], members: ['catalog-reader'] }),
          entity('User', 'catalog-reader', { memberOf: ['catalog-team'] }),
          component('independent-component'),
        ];
        if (origin) {
          const name = entityName(origin, 'urn:air:catalog.example.com:peers-b:foreign-claim');
          const collision = component(name);
          collision.metadata.namespace = 'oac-example';
          entries.push(collision);
        }
        processing.addEntityProvider({
          getProviderName: () => 'fixture-entities',
          connect: connection => connection.applyMutation({ type: 'full', entities: entries.map(entry => ({ entity: entry })) }),
        });
      },
    });
  },
}));
await backend.start();
