// Fixed-duration, in-cluster measurements of the same authenticated lexical query.
export const searchProfiles = [
  { rate: 10, nodeCPU: 4, nodeGiB: 6, apis: 2, cpu: 1, gib: 1, minutes: 5, p99: '35.7 to 38.9', peakInFlight: '1' },
  { rate: 20, nodeCPU: 4, nodeGiB: 6, apis: 3, cpu: 1, gib: 1, minutes: 5, p99: '35.3 to 39.1', peakInFlight: '1 to 2' },
  { rate: 50, nodeCPU: 4, nodeGiB: 6, apis: 2, cpu: 2, gib: 2, minutes: 30, p99: 'about 35', peakInFlight: '3 to 4' },
  { rate: 100, nodeCPU: 8, nodeGiB: 12, apis: 3, cpu: 6, gib: 4, minutes: 30, p99: '35.5 to 35.9', peakInFlight: '43 to 65',
    observation: 'On the reference lexical search workload, every minute of both 30-minute runs averaged more than 100 correct searches/s. Confirm capacity with your own catalog and query mix.' },
] as const;

export function averageRate(clients: number, interval: number) {
  if (!Number.isSafeInteger(clients) || clients < 0 || !Number.isFinite(interval) || interval <= 0) return NaN;
  return clients / interval;
}

export function searchSizing(rate: number, comparable: boolean) {
  if (!comparable || !Number.isFinite(rate) || rate <= 0 || rate > Number.MAX_SAFE_INTEGER) return undefined;
  const measured = searchProfiles.find(profile => profile.rate >= rate);
  if (measured) return {kind: 'measured', profile: measured} as const;

  const profile = searchProfiles[searchProfiles.length - 1];
  const factor = rate / profile.rate;
  return {kind: 'estimate', profile, apis: Math.ceil(factor * profile.apis), cpu: Math.ceil(factor * profile.cpu)} as const;
}

export interface Role {
  desired: number;
  maximum: number;
  surge: number;
  terminating: number | null;
  pool: number;
}

export interface Writer {
  connections: number;
  superuser: number;
  reserved: number;
  clients: number;
  headroom: number;
}

function count(n: number) {
  return Number.isSafeInteger(n) && n >= 0;
}

export function connectionBudget(roles: Role[], writer: Writer) {
  for (const role of roles) {
    if (![role.desired, role.maximum, role.surge, role.pool].every(count) || role.pool === 0 ||
        role.maximum < role.desired || (role.terminating !== null && !count(role.terminating))) {
      throw new Error('Use whole Pod counts and positive effective pool caps. Each maximum must cover its desired replicas.');
    }
  }
  if (!Object.values(writer).every(count) || writer.connections === 0 ||
      writer.superuser + writer.reserved >= writer.connections) {
    throw new Error('Use whole connection counts. The writer needs at least one ordinary slot after both reserves.');
  }
  const ordinary = writer.connections - writer.superuser - writer.reserved;
  const runtime = roles.reduce((sum, role) => sum + role.desired * role.pool, 0);
  const other = writer.clients + writer.headroom;
  const steady = runtime + other;
  let rollout = other;
  let overlapKnown = true;
  for (const role of roles) {
    if (role.terminating === null) overlapKnown = false;
    rollout += (role.maximum + role.surge + (role.terminating ?? 0)) * role.pool;
  }
  if (!count(steady) || !count(rollout)) {
    throw new Error('These inputs exceed the range for exact connection counts.');
  }
  return {runtime, steady, rollout, overlapKnown, ordinary};
}
