import assert from 'node:assert/strict';
import test from 'node:test';
import {averageRate, connectionBudget, searchSizing} from '../src/components/deployment-sizing.ts';

const role = {desired:2, maximum:2, pool:8, surge:1, terminating:1};
const writer = {connections:200, superuser:3, reserved:0, clients:4, headroom:10};

test('active clients and their search interval give the mean request rate', () => {
  assert.equal(averageRate(600, 30), 20);
  assert.equal(averageRate(1, 2), 0.5);
  assert.equal(averageRate(0, 30), 0);
  assert.equal(averageRate(3, 0.5), 6);
  for (const clients of [-1, 0.5, NaN, Number.MAX_SAFE_INTEGER + 1]) {
    assert.ok(Number.isNaN(averageRate(clients, 30)));
  }
  for (const interval of [-1, 0, NaN, Infinity]) {
    assert.ok(Number.isNaN(averageRate(1, interval)));
  }
});

test('demand selects the smallest comparable measured configuration that meets the rate', () => {
  for (const [target, rate, apis, cpu, gib, minutes] of [
    [0.5, 10, 2, 1, 1, 5], [10, 10, 2, 1, 1, 5], [10.01, 20, 3, 1, 1, 5],
    [20, 20, 3, 1, 1, 5], [20.01, 50, 2, 2, 2, 30], [50, 50, 2, 2, 2, 30],
    [50.01, 100, 3, 6, 4, 30], [100, 100, 3, 6, 4, 30],
  ]) {
    const sizing = searchSizing(target, true);
    assert.equal(sizing.kind, 'measured');
    const {profile} = sizing;
    assert.deepEqual([profile.rate, profile.apis, profile.cpu, profile.gib, profile.minutes], [rate, apis, cpu, gib, minutes]);
  }
  for (const target of [0, -1, Number.MAX_SAFE_INTEGER + 1, Infinity, NaN]) assert.equal(searchSizing(target, true), undefined);
  assert.equal(searchSizing(10, false), undefined);
});

test('above the highest measurement, scale API replicas and writer CPU as a load-test estimate', () => {
  for (const [rate, apis, cpu] of [[100.01, 4, 7], [125, 4, 8], [150, 5, 9], [200, 6, 12]]) {
    const sizing = searchSizing(rate, true);
    assert.equal(sizing.kind, 'estimate');
    assert.equal(sizing.profile.rate, 100);
    assert.deepEqual([sizing.apis, sizing.cpu], [apis, cpu]);
  }
  assert.equal(searchSizing(150, false), undefined);
});

test('direct writer budgets include reserves and both roles at their own rollout maximum', () => {
  assert.deepEqual(connectionBudget([role, role], writer), {runtime:32, steady:46, rollout:78, overlapKnown:true, ordinary:197});
  const api = {...role, maximum:5, surge:2, terminating:3, pool:6};
  const worker = {...role, desired:1, maximum:3, pool:4};
  const result = connectionBudget([api, worker], {...writer, connections:103, reserved:7});
  assert.deepEqual(result, {runtime:16, steady:30, rollout:94, overlapKnown:true, ordinary:93});
});

test('unknown overlap preserves the budget for every known pool and explicit zero bounds the rollout', () => {
  const api = {...role, maximum:30, terminating:null};
  for (const roles of [[api, role], [role, api]]) {
    assert.deepEqual(connectionBudget(roles, writer),
      {runtime:32, steady:46, rollout:294, overlapKnown:false, ordinary:197});
  }
  assert.deepEqual(connectionBudget([{...role, terminating:0}, role], writer),
    {runtime:32, steady:46, rollout:70, overlapKnown:true, ordinary:197});
});

test('invalid inputs cannot produce a reassuring connection total', () => {
  for (const change of [{desired:3}, {pool:0}, {maximum:NaN}, {terminating:-1}, {surge:1.2}]) {
    assert.throws(() => connectionBudget([{...role,...change}], writer), /Pod counts/);
  }
  for (const change of [{connections:0}, {reserved:198}, {headroom:-1}, {clients:NaN}]) {
    assert.throws(() => connectionBudget([role], {...writer,...change}), /connection counts/);
  }
});

test('PostgreSQL requires at least one ordinary slot after both classes of reserves', () => {
  const drained = {...role, desired:0, maximum:0, terminating:0, surge:0};
  const smallWriter = {connections:5, superuser:3, reserved:1, clients:1, headroom:0};
  assert.deepEqual(connectionBudget([drained], smallWriter),
    {ordinary:1, runtime:0, steady:1, rollout:1, overlapKnown:true});
  assert.throws(() => connectionBudget([drained], {...smallWriter, reserved:2}), /ordinary slot/);
});

test('exact integer budgets reject overflow even when only the rollout exceeds the limit', () => {
  const maximum = Number.MAX_SAFE_INTEGER;
  const api = {desired:1, maximum, pool:1, surge:0, terminating:null};
  const bigWriter = {connections:maximum, superuser:0, reserved:0, clients:0, headroom:0};
  assert.deepEqual(connectionBudget([api], bigWriter),
    {runtime:1, steady:1, rollout:maximum, overlapKnown:false, ordinary:maximum});
  assert.throws(() => connectionBudget([{...api, surge:1}], bigWriter), /exact connection counts/);
  assert.throws(() => connectionBudget([role], {...writer, clients:maximum}), /exact connection counts/);
});
