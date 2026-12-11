import { createHash } from 'node:crypto';
import { isIP } from 'node:net';
import {
  coreServices,
  createBackendModule,
  type LoggerService,
  type RootConfigService,
  type SchedulerServiceTaskRunner,
} from '@backstage/backend-plugin-api';
import {
  ANNOTATION_LOCATION,
  ANNOTATION_ORIGIN_LOCATION,
  makeValidator,
  parseEntityRef,
  stringifyEntityRef,
  type ComponentEntity,
} from '@backstage/catalog-model';
import {
  catalogProcessingExtensionPoint,
  catalogServiceRef,
  type DeferredEntity,
  type EntityProviderConnection,
} from '@backstage/plugin-catalog-node';
import { createCatalogClient, SDKError } from '@open-agentic-catalog/client';

const manifestPath = '/.well-known/ard.json';
const context = 'https://agenticresourcediscovery.org/context/v1';
const registryMediaType = 'application/ai-registry+json';
const registryRelease = 'registry:self';
const dnsLabel = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/u;
const maxBytes = 16 * 1024 * 1024;
const maxEntries = 1_001;
const annotationPrefix = 'open-agentic-catalog.github.io';
const extraContexts = new Set([
  'https://github.com/open-agentic-catalog/open-agentic-catalog/schemas/artwork/v1#descriptor',
  'https://github.com/open-agentic-catalog/open-agentic-catalog/schemas/ratings/v1#summary',
]);

export interface ProviderSettings {
  id: string;
  origin: string;
  namespace: string;
  owner: string;
  frequencySeconds: number;
  timeoutSeconds: number;
}

function parseHTTPSAddress(value: string): { origin: string; path: string } | undefined {
  // Keep the supplied path so URL normalization cannot hide extra segments.
  const match = /^https:\/\/[^/?#@\\\p{C}\p{Z}]+(\/[^?#\\\p{C}\p{Z}]*)?$/iu.exec(value);
  if (!match) return undefined;
  return { origin: new URL(value).origin, path: match[1] ?? '' };
}

function originOf(value: string): string {
  const address = parseHTTPSAddress(value);
  if (!address || (address.path !== '' && address.path !== '/')) {
    throw new Error('Catalog publication requires an HTTPS origin');
  }
  return address.origin;
}

export function readSettings(config: RootConfigService): ProviderSettings | undefined {
  const scope = config.getOptionalConfig('catalog.providers.openAgenticCatalog');
  if (!scope) return undefined;
  const keys = new Set(['id', 'origin', 'namespace', 'owner', 'frequencySeconds', 'timeoutSeconds']);
  if (scope.keys().some(key => !keys.has(key))) {
    throw new Error('Unknown Open Agentic Catalog provider setting');
  }
  const id = scope.getString('id');
  const namespace = scope.getString('namespace');
  const owner = parseEntityRef(scope.getString('owner'));
  const origin = originOf(scope.getString('origin'));
  const frequencySeconds = scope.getNumber('frequencySeconds');
  const timeoutSeconds = scope.getNumber('timeoutSeconds');
  if (!dnsLabel.test(id) || !dnsLabel.test(namespace)) {
    throw new Error('Invalid Open Agentic Catalog provider ID or namespace');
  }
  const validator = makeValidator();
  if (!['group', 'user'].includes(owner.kind.toLowerCase()) ||
      !validator.isValidNamespace(owner.namespace.toLowerCase()) || !validator.isValidEntityName(owner.name)) {
    throw new Error('Invalid Open Agentic Catalog owner reference');
  }
  if (!Number.isInteger(frequencySeconds) || frequencySeconds < 1 || frequencySeconds > 86_400 ||
      !Number.isInteger(timeoutSeconds) || timeoutSeconds < 1 || timeoutSeconds > 120) {
    throw new Error('Invalid Open Agentic Catalog refresh schedule');
  }
  return { id, origin, namespace, owner: stringifyEntityRef(owner), frequencySeconds, timeoutSeconds };
}

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function boundedString(value: unknown, limit: number): value is string {
  return typeof value === 'string' && value.trim().length > 0 && [...value].length <= limit &&
    !/\p{Cs}/u.test(value);
}

function normalizedText(value: string): string {
  return value.replace(/\p{Cc}/gu, ' ').trim();
}

function codeSpan(value: string): string {
  const runs = value.match(/`+/gu) ?? [];
  const fence = '`'.repeat(1 + Math.max(0, ...runs.map(run => run.length)));
  return `${fence} ${value} ${fence}`;
}

function plainMarkdown(value: string): string {
  // Backstage's GFM renderer can autolink decoded text. Put link-like words
  // in code spans so descriptions remain literal without adding link targets.
  return normalizedText(value).split(/(\s+)/u).map(word =>
    /https?:\/\/|www\.|@/iu.test(word)
      ? codeSpan(word)
      : word.replace(/[!-/:-@[-`{-~]/gu, String.raw`\$&`),
  ).join('');
}

function supportedContext(value: unknown): boolean {
  if (value === context || value === undefined) return true;
  if (!Array.isArray(value) || value[0] !== context || value.length > 4) return false;
  const names = new Set<string>();
  return value.slice(1).every(extension => {
    if (!record(extension) || Object.keys(extension).length !== 1) return false;
    const [key, definition] = Object.entries(extension)[0];
    if (names.has(key)) return false;
    names.add(key);
    if (key === 'dcterms') return definition === 'http://purl.org/dc/terms/';
    return extraContexts.has(key) && record(definition) && Object.keys(definition).length === 2 &&
      definition['@id'] === key && definition['@type'] === '@json';
  });
}

// Catalog emits canonical AIR identifiers. Validate the entire identifier
// before using its exact spelling for a Component or a Registry-only refresh.
function airPublisher(identifier: string): string {
  if (identifier.length > 512 || !identifier.startsWith('urn:air:')) {
    throw new Error('Invalid ARD entry identity or metadata');
  }
  const [, , publisher, ...segments] = identifier.split(':');
  if (publisher.length > 253 || !publisher.includes('.') || isIP(publisher) ||
      !publisher.split('.').every(label => dnsLabel.test(label)) ||
      !segments.length || !segments.every(segment =>
        segment !== '.' && segment !== '..' && /^[a-zA-Z0-9_.-]{1,64}$/u.test(segment))) {
    throw new Error('Invalid ARD entry identity or metadata');
  }
  return publisher;
}

function registryURL(value: string, origin: string): boolean {
  const address = parseHTTPSAddress(value);
  return address?.origin === origin && address.path === '/ard/v1/';
}

export function entityName(origin: string, identifier: string): string {
  return 'oac-' + createHash('sha256').update(JSON.stringify([origin, identifier])).digest('hex').slice(0, 40);
}

export function projectManifest(source: unknown, settings: ProviderSettings): DeferredEntity[] {
  if (!record(source) || !Array.isArray(source.entries) || !source.entries.length ||
      source.entries.length > maxEntries || !supportedContext(source['@context'])) {
    throw new Error('Invalid ARD manifest envelope');
  }
  const { id, origin, namespace, owner } = settings;
  const locationKey = `open-agentic-catalog:${id}:${origin}`;
  const seen = new Set<string>();
  const entities: DeferredEntity[] = [];
  let registryCount = 0;
  for (const entry of source.entries as unknown[]) {
    if (!record(entry) || !supportedContext(entry['@context']) ||
        typeof entry.identifier !== 'string' ||
        (entry['@id'] !== undefined && entry['@id'] !== entry.identifier) || seen.has(entry.identifier) ||
        !boundedString(entry.displayName, 160) || !normalizedText(entry.displayName) ||
        !boundedString(entry.type, 255) || /\p{Cc}/u.test(entry.type)) {
      throw new Error('Invalid ARD entry identity or metadata');
    }
    const publisher = airPublisher(entry.identifier);
    seen.add(entry.identifier);
    if ((entry.data !== undefined) === (entry.url !== undefined) ||
        (entry.data !== undefined && !record(entry.data)) ||
        (entry.url !== undefined && (!boundedString(entry.url, 2_048) || new URL(entry.url).protocol !== 'https:'))) {
      throw new Error('Invalid ARD artifact form');
    }
    const self = record(entry.metadata) && entry.metadata.catalogReleaseId === registryRelease;
    if (self || entry.type === registryMediaType) {
      if (!self || entry.type !== registryMediaType || /^[0-9.]+$/u.test(publisher) ||
          entry.identifier !== `urn:air:${publisher}:registry:open-agentic-catalog` ||
          typeof entry.url !== 'string' || !registryURL(entry.url, origin)) {
        throw new Error('Invalid Catalog Registry self-entry');
      }
      registryCount += 1;
      continue;
    }
    const annotations: Record<string, string> = {
      [ANNOTATION_LOCATION]: locationKey,
      [ANNOTATION_ORIGIN_LOCATION]: locationKey,
      [`${annotationPrefix}/identifier`]: entry.identifier,
      [`${annotationPrefix}/source`]: origin,
      [`${annotationPrefix}/format`]: entry.type,
    };
    if (entry.version !== undefined) {
      if (!boundedString(entry.version, 128) || /\p{Cc}/u.test(entry.version)) {
        throw new Error('Invalid Catalog version');
      }
      annotations[`${annotationPrefix}/version`] = entry.version;
    }
    if (entry.description !== undefined && !boundedString(entry.description, 4_000)) {
      throw new Error('Invalid Catalog description');
    }
    const entity: ComponentEntity = {
      apiVersion: 'backstage.io/v1alpha1',
      kind: 'Component',
      metadata: {
        namespace,
        name: entityName(origin, entry.identifier),
        title: normalizedText(entry.displayName),
        ...(typeof entry.description === 'string' && { description: plainMarkdown(entry.description) }),
        annotations,
      },
      spec: { type: 'agentic-resource', lifecycle: 'catalog-observed', owner },
    };
    entities.push({ entity, locationKey });
  }
  if (registryCount !== 1) throw new Error('Expected exactly one Catalog Registry self-entry');
  return entities;
}

type Lookup = (refs: string[]) => Promise<({ metadata: { annotations?: Record<string, string> } } | undefined | null)[]>;

export class PublicationProvider {
  private readonly client;

  constructor(
    private readonly settings: ProviderSettings,
    private readonly task: SchedulerServiceTaskRunner,
    private readonly lookup: Lookup,
    private readonly logger: Pick<LoggerService, 'info' | 'warn'>,
    fetcher?: typeof fetch,
  ) {
    this.client = createCatalogClient({
      origin: settings.origin,
      timeoutMs: settings.timeoutSeconds * 1_000,
      responseBytes: maxBytes,
    }, fetcher);
  }

  getProviderName(): string {
    return `open-agentic-catalog:${this.settings.id}`;
  }

  async connect(connection: EntityProviderConnection): Promise<void> {
    await this.task.run({ id: this.getProviderName(), fn: signal => this.refresh(connection, signal) });
  }

  async refresh(connection: EntityProviderConnection, signal: AbortSignal): Promise<void> {
    let stage = 'request';
    try {
      const response = await this.client.raw(manifestPath, { signal, headers: { accept: 'application/json' } });
      if (response.status !== 200) {
        this.logger.warn('Catalog publication refused', { httpStatus: response.status });
        return;
      }
      stage = 'projection';
      const document: unknown = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(response.bytes));
      const entities = projectManifest(document, this.settings);
      signal.throwIfAborted();
      if (entities.length) {
        stage = 'ownership';
        const existing = await this.lookup(entities.map(({ entity }) => stringifyEntityRef(entity)));
        if (existing.length !== entities.length) throw new Error('Incomplete Backstage ownership lookup');
        if (existing.some((item, index) => item && item.metadata.annotations?.[ANNOTATION_LOCATION] !== entities[index].locationKey)) {
          this.logger.warn('Catalog publication conflict', { stage });
          return;
        }
      }
      signal.throwIfAborted();
      stage = 'submission';
      await connection.applyMutation({ type: 'full', entities });
      this.logger.info('Catalog publication submitted', { count: entities.length });
    } catch (error) {
      const fallbackCode = signal.aborted ? 'cancelled' : 'refresh_failed';
      const code = error instanceof SDKError ? error.code : fallbackCode;
      this.logger.warn('Catalog publication refresh failed', { stage, code });
    }
  }
}

export default createBackendModule({
  pluginId: 'catalog',
  moduleId: 'open-agentic-catalog',
  register(env) {
    env.registerInit({
      deps: {
        processing: catalogProcessingExtensionPoint,
        catalog: catalogServiceRef,
        auth: coreServices.auth,
        scheduler: coreServices.scheduler,
        config: coreServices.rootConfig,
        logger: coreServices.logger,
      },
      async init({ processing, catalog, auth, scheduler, config, logger }) {
        const settings = readSettings(config);
        if (!settings) return;
        const task = scheduler.createScheduledTaskRunner({
          scope: 'global',
          frequency: { seconds: settings.frequencySeconds },
          timeout: { seconds: settings.timeoutSeconds },
        });
        processing.addEntityProvider(new PublicationProvider(settings, task, async entityRefs => {
          const credentials = await auth.getOwnServiceCredentials();
          return (await catalog.getEntitiesByRefs({ entityRefs }, { credentials })).items;
        }, logger));
      },
    });
  },
});
