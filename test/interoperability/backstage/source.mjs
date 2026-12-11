import { readFileSync } from 'node:fs';
import { createServer } from 'node:https';

const mode = process.argv[2];
const replayModes = new Set([
  'plugin', 'duplicate', 'missing-registry', 'invalid-registry', 'invalid-resource', 'entry-limit', 'entry-url',
]);
const payload = replayModes.has(mode) ? publication(mode) : '{"entries":';
const oversized = mode === 'oversized' ? Buffer.alloc(16 * 1024 * 1024 + 1, 0x20) : undefined;
let reads = 0;
let rejected = 0;
let closed = 0;
let lastClosedMs;

function publication(replayMode) {
  const capture = readFileSync('/source/plugin.json');
  if (replayMode === 'plugin') return capture;
  const manifest = JSON.parse(capture);
  const registry = manifest.entries.find(entry => entry.metadata?.catalogReleaseId === 'registry:self');
  const resource = manifest.entries.find(entry => entry.type === 'application/agent-plugins+zip');
  switch (replayMode) {
    case 'duplicate':
      manifest.entries.push(resource);
      break;
    case 'missing-registry':
      manifest.entries = [resource];
      break;
    case 'invalid-registry': {
      const identifier = 'urn:air::registry:open-agentic-catalog';
      manifest.entries = [{ ...registry, identifier, '@id': identifier }];
      break;
    }
    case 'invalid-resource': {
      const identifier = 'urn:air:x';
      manifest.entries = [registry, { ...resource, identifier, '@id': identifier }];
      break;
    }
    case 'entry-limit':
      manifest.entries = [registry, ...Array.from({ length: 1_001 }, (_, index) => {
        const identifier = `${resource.identifier}-${index}`;
        return { ...resource, identifier, '@id': identifier };
      })];
      break;
    case 'entry-url': {
      const identifier = 'urn:air:catalog.example.com:backstage:entry-url-check';
      const url = new URL('/entry-probe', registry.url).href;
      manifest.entries = [registry, { ...resource, identifier, '@id': identifier, url }];
      break;
    }
  }
  return Buffer.from(JSON.stringify(manifest));
}

createServer({
  cert: readFileSync('/source-tls/server.pem'),
  key: readFileSync('/source-tls/server-key.pem'),
}, (request, response) => {
  if (request.url === '/healthz') return response.writeHead(200).end('ready');
  if (request.method === 'GET' && request.url === '/stats') {
    return response.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({ mode, reads, rejected, closed, lastClosedMs }));
  }
  if (request.method !== 'GET' || request.url !== '/.well-known/ard.json' || request.headers.authorization || request.headers.cookie || request.headers['proxy-authorization']) {
    rejected += 1;
    return response.writeHead(403).end();
  }
  reads += 1;
  if (mode === 'unavailable') return response.writeHead(503, { 'content-type': 'text/plain' }).end('Fixture unavailable');
  if (mode === 'redirect') return response.writeHead(302, { location: '/redirect-target' }).end();
  if (mode === 'oversized') {
    return response.writeHead(200, { 'content-type': 'application/json', 'transfer-encoding': 'chunked' }).end(oversized);
  }
  if (mode === 'stalled') {
    const started = performance.now();
    response.once('close', () => {
      closed += 1;
      lastClosedMs = Math.round(performance.now() - started);
    });
    return;
  }
  return response.writeHead(200, { 'content-type': 'application/json' }).end(payload);
}).listen(8443, '0.0.0.0');
