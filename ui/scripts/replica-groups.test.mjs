// Run with: npm test. Pure-logic tests for replica group helpers; the module
// only has type imports so Node can load it directly.
import test from 'node:test';
import assert from 'node:assert/strict';
import { confirmedChip, mentionsNode, outsideDeclarers, pruneDismissedReady, reasonToShow } from '../src/lib/replicaGroups.ts';

test('mentionsNode matches whole node names only', () => {
  assert.equal(mentionsNode('node "gpu-node-10" declares it', 'gpu-node-1'), false);
  assert.equal(mentionsNode('node "gpu-node-1" declares it', 'gpu-node-1'), true);
  assert.equal(mentionsNode('gpu-node-10 and gpu-node-1.', 'gpu-node-1'), true);
  assert.equal(mentionsNode('', 'a'), false);
});

test('outsideDeclarers does not match a node whose name is a prefix of a mentioned one', () => {
  const s = { members: ['a', 'b'], declared: [] };
  const nodes = [{ name: 'gpu-node-1' }, { name: 'gpu-node-10' }];
  assert.deepEqual(outsideDeclarers(s, nodes, 'gpu-node-10 declares a'), ['gpu-node-10']);
});

test('pruneDismissedReady drops fingerprints that no longer exist', () => {
  assert.deepEqual(pruneDismissedReady(['a', 'b', 'c'], ['b', 'c', 'd']), ['b', 'c']);
  assert.deepEqual(pruneDismissedReady(['a'], []), []);
});

test('reasonToShow hides the reason only when missing[] already explains it', () => {
  assert.equal(reasonToShow({ reason: 'r', missing: [] }), 'r');
  assert.equal(reasonToShow({ reason: 'r', missing: ['x'] }), '');
  assert.equal(reasonToShow({ reason: '', missing: [] }), '');
});

test('confirmedChip ignores a worker whose probe is failing', () => {
  const head = { name: 'h', health: 'healthy' };
  const worker = { name: 'w', health: 'down', headlessWorker: true };
  assert.equal(confirmedChip({ resolved: true, nodes: [head, worker] }).label, 'Healthy');
  assert.equal(confirmedChip({ resolved: true, nodes: [{ ...head, health: 'down' }, worker] }).label, 'Down');
  assert.equal(confirmedChip({ resolved: true, nodes: [head, { ...worker, headlessWorker: false }] }).label, 'Down');
});

test('confirmedChip keeps a real degraded member and treats an all-workers group as healthy', () => {
  const worker = { name: 'w', health: 'down', headlessWorker: true };
  assert.equal(confirmedChip({ resolved: true, nodes: [{ name: 'h', health: 'degraded' }, worker] }).label, 'Degraded');
  assert.equal(confirmedChip({ resolved: true, nodes: [worker] }).label, 'Healthy');
});

test('confirmedChip never calls an unprobed member Healthy, and never hides a worse one', () => {
  const head = { name: 'h', health: 'healthy' };
  const unknown = { name: 'u', health: 'unknown' };
  assert.equal(confirmedChip({ resolved: true, nodes: [head, unknown] }).label, 'Unknown');
  assert.equal(confirmedChip({ resolved: true, nodes: [head, unknown] }).tone, 'muted');
  assert.equal(confirmedChip({ resolved: true, nodes: [{ ...head, health: 'degraded' }, unknown] }).label, 'Degraded');
  assert.equal(confirmedChip({ resolved: true, nodes: [{ ...head, health: 'down' }, unknown] }).label, 'Down');
  assert.equal(confirmedChip({ resolved: true, nodes: [head, { ...unknown, headlessWorker: true }] }).label, 'Healthy');
});

test('confirmedChip shows Unknown, muted, when the only non-worker member is unknown', () => {
  const worker = { name: 'w', health: 'down', headlessWorker: true };
  const chip = confirmedChip({ resolved: true, nodes: [{ name: 'u', health: 'unknown' }, worker] });
  assert.equal(chip.label, 'Unknown');
  assert.equal(chip.tone, 'muted');
});
