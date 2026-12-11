import assert from 'node:assert/strict';
import { test } from 'node:test';
import publicationModule, { entityName, projectManifest, PublicationProvider, readSettings } from './compiled/module.js';

const origin = 'https://publication.example.test:8443';
const settings = { id: 'example', origin, namespace: 'published', owner: 'group:default/catalog-team', frequencySeconds: 30, timeoutSeconds: 5 };
const registry = {
  displayName: 'Catalog Registry', identifier: 'urn:air:catalog.example.com:registry:open-agentic-catalog',
  type: 'application/ai-registry+json', url: `${origin}/ard/v1/`, metadata: { catalogReleaseId: 'registry:self' },
};
const entry = {
  identifier: 'urn:air:catalog.example.com:default:order-agent', displayName: 'Order Agent',
  description: 'Literal **stars** and https://metadata.example.test', type: 'application/a2a-agent-card+json',
  version: '1.0.0', url: 'https://artifact.example.test/entry',
};
const inventory = { entries: [registry, entry] };
const annotation = 'open-agentic-catalog.github.io';
const locationAnnotation = 'backstage.io/managed-by-location';
const context = 'https://agenticresourcediscovery.org/context/v1';
const artworkContext = 'https://github.com/open-agentic-catalog/open-agentic-catalog/schemas/artwork/v1#descriptor';
const dcterms = { dcterms: 'http://purl.org/dc/terms/' };

function subject(fetcher, { lookup = async refs => refs.map(() => undefined), timeoutSeconds = settings.timeoutSeconds } = {}) {
  const mutations = [];
  const reports = [];
  const requests = [];
  const provider = new PublicationProvider({ ...settings, timeoutSeconds }, {}, lookup, {
    warn: (...args) => reports.push(args), info: (...args) => reports.push(args),
  }, async request => {
    requests.push(request.url);
    assert.equal(request.method, 'GET');
    assert.equal(request.credentials, 'omit');
    assert.equal(request.redirect, 'manual');
    for (const header of ['authorization', 'cookie', 'proxy-authorization']) assert.equal(request.headers.has(header), false);
    return fetcher(request);
  });
  return { requests, mutations, reports, refresh: async (signal = new AbortController().signal) => {
    await provider.refresh({ applyMutation: async mutation => mutations.push(mutation) }, signal);
  } };
}

function configFor(settingsValue) {
  return { getOptionalConfig: () => settingsValue && {
    keys: () => Object.keys(settingsValue),
    getString: key => settingsValue[key],
    getNumber: key => settingsValue[key],
  } };
}

test('loads one optional provider and validates its configuration', () => {
  assert.equal(readSettings(configFor(undefined)), undefined);
  assert.deepEqual(readSettings(configFor({ ...settings, origin: 'https://PUBLICATION.example.test:443/' })), {
    ...settings, origin: 'https://publication.example.test',
  });
  for (const [frequencySeconds, timeoutSeconds] of [[1, 1], [86_400, 120]]) {
    const config = { ...settings, owner: 'user:default/reader', frequencySeconds, timeoutSeconds };
    assert.deepEqual(readSettings(configFor(config)), config);
  }
  for (const overrides of [
    { token: 'unexpected-setting' }, { origin: 'http://publication.example.test' },
    { origin: 'https://id@publication.example.test' }, { origin: 'https://:secret@publication.example.test' },
    { origin: 'https://@publication.example.test' }, { origin: 'https:publication.example.test' },
    { origin: `${origin}/other` }, { origin: `${origin}?parameter=1` }, { origin: `${origin}#fragment` },
    { origin: `${origin}/other/..` }, { origin: `${origin}/%2e` },
    { origin: ` ${origin}` }, { origin: `${origin}\\` }, { namespace: 'has a space' },
    { id: '-unstable' }, { owner: 'component:default/not-an-owner' },
    { frequencySeconds: 0 }, { frequencySeconds: 1.5 }, { frequencySeconds: 86_401 },
    { timeoutSeconds: 0 }, { timeoutSeconds: 1.5 }, { timeoutSeconds: 121 },
  ]) {
    assert.throws(() => readSettings(configFor({ ...settings, ...overrides })));
  }
});

test('accepts Backstage owner references and rejects invalid Group and User names or namespaces', () => {
  const ownerOf = owner => readSettings(configFor({ ...settings, owner })).owner;
  assert.equal(ownerOf('Group:team-1/Platform_Team'), 'group:team-1/platform_team');
  assert.equal(ownerOf('user:Reader.Smith'), 'user:default/reader.smith');
  for (const owner of [
    'group:default/my team', 'group:default/owner#bad', 'user:default/one/two', 'group:default/..',
    'group:bad_ns/team', 'user:-invalid/reader', 'group:default/' + 'a'.repeat(64),
  ]) {
    assert.throws(() => ownerOf(owner), /owner/i, owner);
  }
});

test('projects exact metadata and one stable Component across versions', async () => {
  const item = subject(() => Response.json(inventory));
  await item.refresh();
  assert.deepEqual(item.requests, [`${origin}/.well-known/ard.json`]);
  const [mutation] = item.mutations;
  assert.equal(item.mutations.length, 1);
  assert.deepEqual(item.reports, [['Catalog publication submitted', { count: 1 }]]);
  assert.equal(mutation.type, 'full');
  const [{ entity, locationKey }] = mutation.entities;
  assert.equal(mutation.entities.length, 1);
  assert.equal(entity.kind, 'Component');
  assert.equal(entity.metadata.namespace, 'published');
  assert.equal(entity.metadata.title, 'Order Agent');
  assert.equal(entity.spec.owner, settings.owner);
  assert.equal(entity.metadata.annotations[`${annotation}/identifier`], entry.identifier);
  assert.equal(entity.metadata.annotations[`${annotation}/version`], '1.0.0');
  assert.equal(entity.metadata.annotations[`${annotation}/source`], origin);
  assert.equal(entity.metadata.annotations[`${annotation}/format`], entry.type);
  assert.ok(entity.metadata.description.includes('\\*\\*stars\\*\\*'));
  assert.ok(entity.metadata.description.includes('` https://metadata.example.test `'));
  assert.ok(!JSON.stringify(entity).includes(entry.url));
  assert.equal(entity.metadata.annotations['backstage.io/managed-by-location'], locationKey);
  const [update] = projectManifest({ entries: [registry, { ...entry, version: '2.0.0' }] }, settings);
  assert.equal(update.entity.metadata.name, entity.metadata.name);
  assert.equal(update.entity.metadata.annotations[`${annotation}/version`], '2.0.0');
  assert.notEqual(entityName('https://another.example.test', entry.identifier), entity.metadata.name);
});

test('accepts producer limits, optional version and known offline contexts', () => {
  const rows = Array.from({ length: 1_000 }, (_, i) => ({
    ...entry, identifier: `${entry.identifier}-${i}`, version: undefined, description: '🌍'.repeat(4_000),
    '@context': [context, dcterms, { [artworkContext]: { '@type': '@json', '@id': artworkContext } }],
  }));
  const projected = projectManifest({ entries: [registry, ...rows] }, settings);
  assert.equal(projected.length, 1_000);
  assert.equal(projected[0].entity.metadata.annotations[`${annotation}/version`], undefined);
  assert.equal([...projected[0].entity.metadata.description].length, 4_000);
  assert.deepEqual(projectManifest({ entries: [{ ...registry, url: 'https://publication.example.test:443/ard/v1/' }] }, { ...settings, origin: 'https://publication.example.test' }), []);
});

test('a Registry-only publication clears the provider set', async () => {
  let lookups = 0;
  const item = subject(() => Response.json({ entries: [registry] }), { lookup: async () => { lookups++; return []; } });
  await item.refresh();
  assert.equal(lookups, 0);
  assert.deepEqual(item.mutations, [{ type: 'full', entities: [] }]);
});

test('projects inline entries and optional descriptions without retaining artifact contents', () => {
  const inline = { ...entry, '@id': entry.identifier, url: undefined, data: { privateFixtureField: true } };
  const [clean] = projectManifest({ '@context': context, entries: [registry, {
    ...inline, displayName: '  Order\nAgent  ', description: undefined,
  }] }, settings);
  assert.equal(clean.entity.metadata.title, 'Order Agent');
  assert.equal(clean.entity.metadata.description, undefined);
  assert.equal(clean.entity.metadata.annotations[`${annotation}/identifier`], entry.identifier);
  assert.equal(JSON.stringify(clean).includes('privateFixtureField'), false);

  const [formatted] = projectManifest({ entries: [registry, { ...inline, description: 'Use www.example.test or a`b@example.test' }] }, settings);
  assert.equal(formatted.entity.metadata.description, 'Use ` www.example.test ` or `` a`b@example.test ``');
});

test('refuses malformed envelope and unsupported context declarations', () => {
  for (const document of [null, [], { entries: {} }]) {
    assert.throws(() => projectManifest(document, settings), /Invalid ARD manifest envelope/);
  }
  for (const value of [
    [], ['https://unrelated.example.test/context'], [context, {}, {}, {}, {}],
    [context, null], [context, { ...dcterms, another: 'prefix' }], [context, dcterms, dcterms],
    [context, { dcterms: 'https://unrelated.example.test/' }], [context, { unknown: {} }],
    [context, { [artworkContext]: 'https://unrelated.example.test/' }],
    [context, { [artworkContext]: { '@id': artworkContext } }],
    [context, { [artworkContext]: { '@id': 'https://unrelated.example.test/', '@type': '@json' } }],
    [context, { [artworkContext]: { '@id': artworkContext, '@type': '@id' } }],
  ]) {
    assert.throws(() => projectManifest({ ...inventory, '@context': value }, settings), /Invalid ARD manifest envelope/);
  }
});

test('applies identity, artifact and display validation before projection', () => {
  const cases = [
    [/Invalid ARD entry identity or metadata/, [null, { ...entry, identifier: 17 }, { ...entry, identifier: 'urn:air:has space' },
      { ...entry, displayName: 'x'.repeat(161) }, { ...entry, displayName: '\u0000' }, { ...entry, type: ' ' }, { ...entry, type: 'type\ntext' }]],
    [/Invalid ARD artifact form/, [{ ...entry, url: undefined }, { ...entry, url: undefined, data: [] },
      { ...entry, url: 'http://artifact.example.test' }, { ...entry, url: undefined, data: null }]],
    [/Invalid Catalog version/, [{ ...entry, version: null }, { ...entry, version: 'v\n1' }]],
    [/Invalid Catalog description/, [{ ...entry, description: 'x'.repeat(4_001) }, { ...entry, description: '\ud800' }]],
  ];
  for (const [message, entries] of cases) {
    for (const invalid of entries) {
      assert.throws(() => projectManifest({ entries: [registry, invalid] }, settings), message);
    }
  }
});

test('preserves canonical AIR identifiers at the Catalog byte, publisher and segment limits', () => {
  const publisher = ('a'.repeat(63) + '.').repeat(3) + 'b'.repeat(61);
  const longest = 'urn:air:example.com:' + ('n'.repeat(64) + ':').repeat(7) + 'x'.repeat(37);
  assert.equal(longest.length, 512);
  assert.equal(publisher.length, 253);
  const identifiers = [
    'urn:air:example.com:Agent',
    'urn:air:a0-z9.example:Team_09:Agent-1.2',
    'urn:air:' + publisher + ':agent',
    longest,
  ];
  const entries = identifiers.map(identifier => ({ ...entry, identifier, '@id': identifier }));
  const rows = projectManifest({ entries: [registry, ...entries] }, settings);
  assert.deepEqual(rows.map(row => row.entity.metadata.annotations[annotation + '/identifier']), identifiers);

  for (const identifier of [
    longest + 'x', 'urn:air:' + publisher + 'b:agent', 'urn:air:' + 'a'.repeat(64) + '.com:agent',
    'other:air:example.com:agent', 'urn:air:example.com', 'urn:air:localhost:agent',
    'urn:air:127.0.0.1:agent', 'urn:air:-example.com:agent', 'urn:air:example-.com:agent',
    'urn:air:example..com:agent', 'urn:air:exam_ple.com:agent', 'urn:air:example.com:team::agent',
    'urn:air:example.com:.', 'urn:air:example.com:..:agent', 'urn:air:example.com:team/agent',
    'urn:air:example.com:agént', 'urn:air:example.com:' + 'a'.repeat(65),
  ]) {
    assert.throws(() => projectManifest({ entries: [registry, { ...entry, identifier }] }, settings),
      /Invalid ARD entry identity or metadata/, identifier);
  }
});

test('requires a Catalog Registry self-entry at the exact anonymous route', () => {
  for (const overrides of [
    { identifier: entry.identifier }, { url: undefined, data: {} }, { url: `${origin}/ard/v1` },
    { url: `${origin}/other/../ard/v1/` }, { url: `${origin}/ard/v1/%2e/` },
    { url: `${origin}/ard/v1/#fragment` },
    { url: 'https://@publication.example.test:8443/ard/v1/' },
    { url: 'https://reader@publication.example.test:8443/ard/v1/' },
    { url: 'https://:secret@publication.example.test:8443/ard/v1/' },
  ]) {
    assert.throws(() => projectManifest({ entries: [{ ...registry, ...overrides }] }, settings), /Invalid Catalog Registry self-entry/);
  }
});

for (const [label, document] of Object.entries({
  empty: { entries: [] }, missingRegistry: { entries: [entry] },
  duplicateRegistry: { entries: [registry, { ...registry, identifier: 'urn:air:other.example.com:registry:open-agentic-catalog' }] },
  duplicateResource: { entries: [registry, entry, { ...entry, version: '2.0.0' }] },
  invalidResource: { entries: [registry, entry, { ...entry, identifier: 'urn:air:x', '@id': 'urn:air:x' }] },
  emptyRegistryPublisher: { entries: [{ ...registry, identifier: 'urn:air::registry:open-agentic-catalog' }] },
  numericRegistryPublisher: { entries: [{ ...registry, identifier: 'urn:air:12.34:registry:open-agentic-catalog' }] },
  extraRegistryNamespace: { entries: [{ ...registry, identifier: 'urn:air:example.com:extra:registry:open-agentic-catalog' }] },
  differentIds: { entries: [registry, { ...entry, '@id': 'urn:air:different' }] },
  wrongContext: { entries: [registry, { ...entry, '@context': 'https://unrelated.example.test/context' }] },
  wrongRegistry: { entries: [{ ...registry, url: `${origin}/ard/v1/?secret=hidden` }] },
  wrongRegistryOrigin: { entries: [{ ...registry, url: 'https://wrong.example.test/ard/v1/' }] },
  wrongRegistryType: { entries: [{ ...registry, type: entry.type }] },
  unknownRegistry: { entries: [{ ...registry, metadata: {} }] },
  bothArtifactForms: { entries: [registry, { ...entry, data: {} }] },
  excessiveEntries: { entries: [registry, ...Array(1_001).fill(entry)] },
})) {
  test(`${label} refuses the entire manifest`, async () => {
    const item = subject(() => Response.json(document));
    await item.refresh();
    assert.equal(item.requests.length, 1);
    assert.deepEqual(item.mutations, []);
    assert.deepEqual(item.reports[0], ['Catalog publication refresh failed', { stage: 'projection', code: 'refresh_failed' }]);
  });
}

for (const status of [302, 404, 503]) {
  test(`HTTP ${status} preserves prior inventory`, async () => {
    const item = subject(() => new Response(null, { status, headers: { location: 'https://outside.example.test' } }));
    await item.refresh();
    assert.deepEqual(item.requests, [`${origin}/.well-known/ard.json`]);
    assert.deepEqual(item.mutations, []);
    assert.deepEqual(item.reports, [['Catalog publication refused', { httpStatus: status }]]);
  });
}

test('invalid UTF-8 and an over-budget response refuse before mutation', async () => {
  for (const [bytes, stage, code] of [[Uint8Array.of(0xff), 'projection', 'refresh_failed'],
    [new Uint8Array(16 * 1024 * 1024 + 1), 'request', 'response_too_large']]) {
    const item = subject(() => new Response(bytes));
    await item.refresh();
    assert.deepEqual(item.mutations, []);
    assert.deepEqual(item.reports, [['Catalog publication refresh failed', { stage, code }]]);
  }
});

test('visible keyless foreign claim and incomplete lookup submit no mutation', async () => {
  for (const lookup of [async () => [{ metadata: {} }], async () => []]) {
    const item = subject(() => Response.json(inventory), { lookup });
    await item.refresh();
    assert.deepEqual(item.mutations, []);
    assert.equal(item.reports[0][1].stage, 'ownership');
  }
});

test('cancelled lookup never submits', async () => {
  const controller = new AbortController();
  const lookup = async () => {
    controller.abort();
    return [undefined];
  };
  const item = subject(() => Response.json(inventory), { lookup });
  await item.refresh(controller.signal);
  assert.deepEqual(item.mutations, []);
  assert.deepEqual(item.reports, [['Catalog publication refresh failed', { stage: 'ownership', code: 'cancelled' }]]);
});

test('a request aborted in flight preserves the prior set', async () => {
  const controller = new AbortController();
  const item = subject(request => new Promise((_resolve, reject) => {
    request.signal.addEventListener('abort', () => reject(new Error('abort')), { once: true });
    controller.abort();
  }));
  await item.refresh(controller.signal);
  assert.deepEqual(item.requests, [`${origin}/.well-known/ard.json`]);
  assert.deepEqual(item.mutations, []);
  assert.deepEqual(item.reports, [['Catalog publication refresh failed', { stage: 'request', code: 'cancelled' }]]);
});

test('a timed-out publication request sends no mutation', async () => {
  let upstreamRequest;
  const item = subject(request => {
    upstreamRequest = request;
    // Keep the request alive until the fake transport observes cancellation.
    return new Promise((_resolve, reject) => {
      request.signal.addEventListener('abort', () => reject(request.signal.reason), { once: true });
    });
  }, { timeoutSeconds: 1 });
  await item.refresh();
  assert.equal(upstreamRequest?.signal.aborted, true);
  assert.deepEqual(item.requests, [`${origin}/.well-known/ard.json`]);
  assert.deepEqual(item.mutations, []);
  assert.deepEqual(item.reports, [['Catalog publication refresh failed', { stage: 'request', code: 'deadline_exceeded' }]]);
});

test('registers the opt-in task and uses Backstage service credentials for ownership lookups', async t => {
  // Inspect the pinned Backstage feature registration without starting a backend.
  const [registration] = publicationModule.getRegistrations();
  assert.equal(registration.pluginId, 'catalog');
  assert.equal(registration.moduleId, 'open-agentic-catalog');
  const ownedLocation = `open-agentic-catalog:example:${origin}`;
  const serviceCredentials = { principal: { type: 'service', subject: 'plugin:catalog' } };
  const schedules = [];
  const providers = [];
  const tasks = [];
  const mutations = [];
  const reports = [];
  const fetch = t.mock.method(globalThis, 'fetch', async request => {
    assert.equal(request.url, `${origin}/.well-known/ard.json`);
    assert.equal(request.headers.has('authorization'), false);
    return Response.json(inventory);
  });
  const services = {
    processing: { addEntityProvider: provider => providers.push(provider) },
    catalog: { getEntitiesByRefs: t.mock.fn(async (query, options) => {
      assert.deepEqual(query, { entityRefs: [`component:published/${entityName(origin, entry.identifier)}`] });
      assert.equal(options.credentials, serviceCredentials);
      return { items: [{ metadata: { annotations: { [locationAnnotation]: ownedLocation } } }] };
    }) },
    auth: { getOwnServiceCredentials: t.mock.fn(async () => serviceCredentials) },
    scheduler: { createScheduledTaskRunner: schedule => {
      schedules.push(schedule);
      return { run: async task => tasks.push(task) };
    } },
    logger: { warn: (...args) => reports.push(args), info: (...args) => reports.push(args) },
  };
  await registration.init.func({ ...services, config: configFor(undefined) });
  await assert.rejects(registration.init.func({
    ...services, config: configFor({ ...settings, owner: 'group:default/my team' }),
  }), /owner/i);
  assert.deepEqual(schedules, []);
  assert.deepEqual(providers, []);

  await registration.init.func({ ...services, config: configFor(settings) });
  assert.deepEqual(schedules, [{ scope: 'global', frequency: { seconds: 30 }, timeout: { seconds: 5 } }]);
  assert.equal(providers.length, 1);
  await providers[0].connect({ applyMutation: async mutation => mutations.push(mutation) });
  assert.equal(tasks.length, 1);
  assert.equal(tasks[0].id, 'open-agentic-catalog:example');
  assert.equal(fetch.mock.callCount(), 0);

  await tasks[0].fn(new AbortController().signal);
  assert.equal(fetch.mock.callCount(), 1);
  assert.equal(services.auth.getOwnServiceCredentials.mock.callCount(), 1);
  assert.equal(services.catalog.getEntitiesByRefs.mock.callCount(), 1);
  assert.equal(mutations.length, 1);
  assert.equal(mutations[0].entities[0].locationKey, ownedLocation);
  assert.deepEqual(reports, [['Catalog publication submitted', { count: 1 }]]);
});
