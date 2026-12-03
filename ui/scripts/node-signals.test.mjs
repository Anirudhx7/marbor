// Run with: npm test. The demo node fixtures carry static `signals` arrays
// (the real server computes them); this checks each fixture's array against
// the documented signal rules so the demo's chips and counts stay honest.
//
// The fixture arrays live in .ts files with extensionless imports Node cannot
// load, so the array literal is sliced out of the source text and evaluated.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL, fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const read = (rel) => fs.readFileSync(path.join(here, '..', rel), 'utf8').replace(/\r\n/g, '\n');

const CANONICAL = ['healthy', 'degraded', 'draining', 'down', 'agent', 'warm', 'pressure'];

// The documented rules, in canonical order.
function expectedSignals(n) {
  const out = [];
  if (n.health === 'healthy' && !n.draining && !n.headlessWorker) out.push('healthy');
  if (n.health === 'degraded' && !n.draining && !n.headlessWorker) out.push('degraded');
  if (n.draining) out.push('draining');
  if (n.health === 'down' && !n.headlessWorker) out.push('down');
  if (n.agentPresent) out.push('agent');
  if ((n.loadedModels ?? []).length > 0) out.push('warm');
  if (n.vramSource !== 'none' && n.vramTotalMB > 0 && n.vramUsedMB / n.vramTotalMB >= 0.9) out.push('pressure');
  return out;
}

// Size constants the fixture literals reference (declared above the array).
const prelude = (src) => (src.match(/^const (?:GB|GiB|STEADY_PATTERN) = .*;$|^function (?:steadySeries|upDownSeries)\([\s\S]*?^}$/gm) ?? []).join('\n');

async function evalArray(literal, name, src = '') {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'marbor-signals-'));
  const file = path.join(dir, `${name}.ts`);
  fs.writeFileSync(file, `${prelude(src)}\nexport const nodes = ${literal};\n`);
  try {
    return (await import(pathToFileURL(file).href)).nodes;
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

function sliceArray(src, startMarker, endMarker) {
  const start = src.indexOf(startMarker);
  assert.ok(start >= 0, `marker not found: ${startMarker}`);
  const open = src.indexOf('[', start + startMarker.length - 1);
  const end = src.indexOf(endMarker, open);
  assert.ok(end > open, `end marker not found: ${endMarker}`);
  return src.slice(open, end + endMarker.length);
}

const fixtures = {
  'mockData.ts mockGPUNodes': async () => {
    const src = read('src/lib/mockData.ts');
    return evalArray(sliceArray(src, 'export const mockGPUNodes: GPUNode[] = [', '\n];'), 'mock', src);
  },
};

for (const [label, load] of Object.entries(fixtures)) {
  test(`${label}: every node's signals match the documented rules`, async () => {
    const nodes = await load();
    assert.ok(nodes.length > 0, 'no fixtures found');
    for (const n of nodes) {
      assert.ok(Array.isArray(n.signals), `${n.name} has no signals array`);
      assert.deepEqual(n.signals, expectedSignals(n), `${n.name} signals`);
      for (const id of n.signals) assert.ok(CANONICAL.includes(id), `${n.name}: unknown signal ${id}`);
    }
  });
}

async function loadWithDemoSignals() {
  const src = read('src/lib/mockData.ts');
  const start = src.indexOf('export function withDemoSignals');
  assert.ok(start >= 0, 'withDemoSignals not found');
  const end = src.indexOf('\n}\n', start) + 3;
  const fnSrc = src.slice(start, end).replace('GPUNode', 'any').replace('GPUNode', 'any');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'marbor-signals-'));
  const file = path.join(dir, 'fn.ts');
  fs.writeFileSync(file, fnSrc);
  try {
    return (await import(pathToFileURL(file).href)).withDemoSignals;
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

const base = { health: 'healthy', draining: false, agentPresent: false, loadedModels: [], vramSource: 'nvidia', vramTotalMB: 10000, vramUsedMB: 1000, signals: [] };

test('withDemoSignals (the demo-only recompute after a local action) agrees with every fixture', async () => {
  const withDemoSignals = await loadWithDemoSignals();
  const nodes = await fixtures['mockData.ts mockGPUNodes']();
  for (const n of nodes) {
    assert.deepEqual(withDemoSignals({ ...n, signals: [] }).signals, n.signals, n.name);
  }
});

test('withDemoSignals: drain then undrain restores healthy', async () => {
  const f = await loadWithDemoSignals();
  assert.deepEqual(f(base).signals, ['healthy']);
  assert.deepEqual(f({ ...base, draining: true }).signals, ['draining']);
  assert.deepEqual(f(f({ ...base, draining: true })).signals, ['draining']);
  assert.deepEqual(f({ ...base, draining: false }).signals, ['healthy']);
});

test('withDemoSignals: agent toggling adds and removes agent', async () => {
  const f = await loadWithDemoSignals();
  assert.deepEqual(f({ ...base, agentPresent: true }).signals, ['healthy', 'agent']);
  assert.deepEqual(f({ ...base, agentPresent: false }).signals, ['healthy']);
});

test('withDemoSignals: unloading the last model removes warm', async () => {
  const f = await loadWithDemoSignals();
  const warm = { ...base, loadedModels: [{ name: 'm' }] };
  assert.deepEqual(f(warm).signals, ['healthy', 'warm']);
  assert.deepEqual(f({ ...warm, loadedModels: [] }).signals, ['healthy']);
});

test('withDemoSignals: pressure starts at exactly 90% of VRAM', async () => {
  const f = await loadWithDemoSignals();
  assert.ok(f({ ...base, vramUsedMB: 9000 }).signals.includes('pressure'), 'exactly 0.9');
  assert.ok(!f({ ...base, vramUsedMB: 8999 }).signals.includes('pressure'), 'just below 0.9');
});

test('withDemoSignals: unknown VRAM never shows pressure', async () => {
  const f = await loadWithDemoSignals();
  assert.ok(!f({ ...base, vramSource: 'none', vramUsedMB: 10000 }).signals.includes('pressure'), 'vramSource none');
  assert.ok(!f({ ...base, vramTotalMB: 0, vramUsedMB: 500 }).signals.includes('pressure'), 'zero total');
});

test('withDemoSignals: a headless worker matches none of healthy, degraded or down', async () => {
  const f = await loadWithDemoSignals();
  for (const health of ['healthy', 'degraded', 'down']) {
    assert.deepEqual(f({ ...base, health, headlessWorker: true }).signals, [], health);
  }
  assert.deepEqual(f({ ...base, health: 'down', headlessWorker: true, draining: true }).signals, ['draining']);
});

test('withDemoSignals: an unprobed node matches none of healthy, degraded or down', async () => {
  const f = await loadWithDemoSignals();
  assert.deepEqual(f({ ...base, health: 'unknown' }).signals, []);
});

test('the demo fleet carries a headless worker and a real down node', async () => {
  const nodes = await fixtures['mockData.ts mockGPUNodes']();
  const worker = nodes.find((n) => n.name === 'gpu-node-08');
  assert.equal(worker.headlessWorker, true);
  assert.equal(worker.health, 'down');
  assert.deepEqual(worker.signals, []);
  assert.ok(nodes.some((n) => n.health === 'down' && !n.headlessWorker && n.signals.includes('down')), 'no real down node left in the demo');
});

test('the demo worker has no health history to show and the model catalog agrees with every node fixture', async () => {
  const nodes = await fixtures['mockData.ts mockGPUNodes']();
  const worker = nodes.find((n) => n.name === 'gpu-node-08');
  assert.ok(worker.healthHistory.every((v) => v === 0), 'worker health history is not the zero series');
  const src = read('src/lib/mockData.ts');
  const entries = [...src.matchAll(/\{ name: '(gpu-node-\d+)', healthy: (true|false),/g)];
  assert.ok(entries.length > 0, 'no catalog node literals found');
  const catalogStart = src.indexOf('export const mockModelCatalog:');
  const catalog = src.slice(catalogStart, src.indexOf('export const mockCloudProviders', catalogStart));
  const all = [...catalog.matchAll(/\{ name: 'gpu-node-\d+',/g)];
  assert.equal(entries.length, all.length, 'a catalog node literal has a shape the health check does not read');
  for (const [, name, healthy] of entries) {
    const node = nodes.find((n) => n.name === name);
    assert.ok(node, `${name} is not a demo node`);
    assert.equal(healthy === 'true', node.health === 'healthy', `catalog says ${name} healthy=${healthy} but the node is ${node.health}`);
  }
});
