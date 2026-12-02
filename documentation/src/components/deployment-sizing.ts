// Fixed-duration, in-cluster measurements of the same authenticated lexical query.
export const searchProfiles = [
  { rate: 10, apis: 2, cpu: 1, gib: 1, minutes: 5, p99: '35.7 to 38.9', peakInFlight: '1' },
  { rate: 20, apis: 3, cpu: 1, gib: 1, minutes: 5, p99: '35.3 to 39.1', peakInFlight: '1 to 2' },
  { rate: 50, apis: 2, cpu: 2, gib: 2, minutes: 30, p99: 'about 35', peakInFlight: '3 to 4' },
] as const;

export function averageRate(clients: number, interval: number) {
  if (!Number.isSafeInteger(clients) || clients < 0 || !Number.isFinite(interval) || interval <= 0) return NaN;
  return clients / interval;
}

export function referenceProfile(rate: number, comparable: boolean) {
  if (!comparable || !Number.isFinite(rate) || rate <= 0) return undefined;
  return searchProfiles.find(profile => profile.rate >= rate);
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
