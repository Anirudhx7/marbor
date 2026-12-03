import { BackupFileInfo, BackupListResponse, NodeSignalId, GPUNode, APIKey, Settings, Savings, CloudProvider, ModelCatalog, RequestEntry, Analytics, ModelCatalogResponse, CatalogNodeEntry, ModelConfig, BenchmarkRun, SpillCounterRow, RoutingDecision, ModelAlias, QuantRecommendation } from '../types';
import type { SystemInfo, ReplicaSuggestionsResponse, SoleReplicaImpact, AuditPage, AuditPageEntry } from './api';

const GB = 1024;
const GiB = 1024 * 1024 * 1024;

// Dashboard Setup Checklist demo: 4/5 (node, agent, key, model done, request pending) -
// Dashboard.tsx demo override forces hasRequest=false so /demo/ shows the checklist
// for screenshots instead of a hidden completed state. No new backend behavior.

// mockRuntimeLogLinesFor is the static sample shown by the "View Logs" panel
// in demo mode - plausible, not a real capture, matching how other
// demo surfaces show static representative data rather than a live call.
export function mockRuntimeLogLinesFor(node: GPUNode): string[] {
  // Built from the node itself so the sample names this node's own GPU, memory
  // and resident model rather than one fixed machine.
  const gpuName = node.gpuModel.replace(/\s+\d+\s*GB$/i, '');
  const total = (node.vramTotalMB / 1024).toFixed(1);
  const model = node.loadedModels?.[0]?.name ?? 'llama3.3:8b';
  return [
    `Aug 01 00:12:03 ${node.name} systemd[1]: Started Ollama Service.`,
    'time=2026-08-01T00:12:03.114Z level=INFO source=routes.go:1288 msg="Listening on 127.0.0.1:11434 (version 0.6.5)"',
    `time=2026-08-01T00:12:03.201Z level=INFO source=gpu.go:217 msg="detected GPU" library=cuda variant=v12 compute=8.9 driver=12.4 name="${gpuName}" total="${total} GiB"`,
    `time=2026-08-01T00:14:41.882Z level=INFO source=server.go:113 msg="model loaded" model=${model} duration=8.9s`,
    `time=2026-08-01T00:22:07.005Z level=INFO source=sched.go:406 msg="model unloaded due to idle timeout" model=${model}`,
  ];
}

// Sample health history for the static demo. Fixed data, identical on every
// load: a repeating swing pattern that ends on base + swing/2 (mid-range, so
// no node ends on a dip; the node card shows this last value as its latest
// percentage) and never rises above base + swing.
const STEADY_PATTERN = [0.3, 0.7, 0.1, 0.9, 0.5, 0.2, 0.8, 0.4, 0.6, 0.0];
function steadySeries(base: number, swing: number): number[] {
  return Array.from({ length: 60 }, (_, i) =>
    i === 59 ? base + swing / 2 : base + STEADY_PATTERN[i % STEADY_PATTERN.length] * swing,
  );
}

// Fixed 0/1 up-down sample, same on every load: four 0s then a 1, repeated,
// so the last value is 1 (what the node card shows).
function upDownSeries(): number[] {
  return Array.from({ length: 60 }, (_, i) => (i % 5 === 4 ? 1 : 0));
}

// withDemoSignals recomputes a demo node's signals after a local demo action
// (drain, enable agent, unload a model, edit) changes the fields they depend
// on. The static demo has no server to re-poll; real nodes always carry the
// server's own signals and never go through this.
export function withDemoSignals(n: GPUNode): GPUNode {
  const signals: NodeSignalId[] = [];
  // A headless worker (a replica worker whose probe is failing) matches none
  // of healthy, degraded or down, whatever its raw health.
  if (n.health === 'healthy' && !n.draining && !n.headlessWorker) signals.push('healthy');
  if (n.health === 'degraded' && !n.draining && !n.headlessWorker) signals.push('degraded');
  if (n.draining) signals.push('draining');
  if (n.health === 'down' && !n.headlessWorker) signals.push('down');
  if (n.agentPresent) signals.push('agent');
  if ((n.loadedModels ?? []).length > 0) signals.push('warm');
  if (n.vramSource !== 'none' && n.vramTotalMB > 0 && n.vramUsedMB / n.vramTotalMB >= 0.9) signals.push('pressure');
  return { ...n, signals };
}

// Each node's static `signals` mirror what the server computes (see the
// node signal rules in internal/admin); ui/scripts/node-signals.test.mjs checks
// them against the node's own fields so the demo's chips stay honest.
export const mockGPUNodes: GPUNode[] = [
  {
    id: 'node-1',
    name: 'gpu-node-01',
    host: '10.0.0.11',
    gpuModel: 'NVIDIA A100 80GB',
    port: 11434,
    runtime: 'ollama',
    warmupSupported: true,
    // Demo parity for keep-warm notices: the resident copy's digest differs
    // from the fleet's reference copy of the same model (warn-only, still
    // kept warm).
    warmupWarnings: { 'llama3.3:8b': "digest drift: resident copy (9f8a1c) differs from the fleet's reference digest (3b7e0a) for this model; still being kept warm" },
    vramTotalMB: 80 * GB,
    vramUsedMB: Math.round(67.2 * GB),
    vramSource: 'nvidia',
    powerDrawW: 312,
    cpuPercent: 34,
    temperature: 72,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm'],
    drainedGraceSeconds: 0,
    activeConns: 3,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '14d 6h',
    // Names match the Models page catalog (mockModelCatalog derives each model's
    // warm state from these lists), so Dashboard and Models count the same fleet.
    loadedModels: [
      { name: 'llama3.3:8b', sizeVram: Math.round(16.2 * GiB), gpuPercent: 100, contextLength: 8192 },
      // Partly on CPU: shows the "on GPU" badge and the loaded context.
      { name: 'gemma2:9b', sizeVram: Math.round(14.1 * GiB), gpuPercent: 62, contextLength: 4096 },
      // Warm here so the cold-load list in mockSoleReplicaImpact (which is
      // computed from a node's loaded models) lists models this node holds.
      { name: 'deepseek-r1:7b', sizeVram: Math.round(9.5 * GiB), gpuPercent: 100, contextLength: 32768 },
      { name: 'nomic-embed-text', sizeVram: Math.round(0.6 * GiB), gpuPercent: 100, contextLength: 8192 },
    ],
    healthHistory: steadySeries(95, 5),
    coldStarts: 2,
    tokensTotal: 245000,
    avgLatencyMs: 120,
    warmHitRatio: 0.98,
    // marbor agent installed on this node (demo parity - all demo nodes run
    // the agent so the fleet view shows full telemetry everywhere). This is
    // the demo's one multi-GPU node, showing the full marbor agent Protocol
    // v1 envelope (agentGpus array, host capacity/identity, runtime
    // version/status, node_id).
    agentPresent: true,
    agentVersion: '0.25.0',
    fanPercent: 62,
    ramUsedMB: Math.round(41.5 * GB),
    diskFreeGB: 812.4,
    agentCapabilities: ['status', 'models.pull', 'models.list', 'models.delete', 'models.unload', 'runtime.health_check'],
    localModels: [
      { name: 'llama3.2:latest', sizeBytes: Math.round(2.2 * GiB), source: 'ollama-tags' },
      { name: 'qwen2.5:14b', sizeBytes: Math.round(4.8 * GiB), source: 'ollama-tags' },
      { name: 'mistral:7b', sizeBytes: Math.round(4.1 * GiB), source: 'ollama-tags' },
    ],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'ollama',
    agentNodeId: 'a1b2c3d4-5e6f-4a1b-8c2d-000000000001',
    agentGpuCount: 2,
    agentGpus: [
      { index: 0, vendor: 'nvidia', corePercent: 78, temperatureC: 72, fanPercent: 62, powerWatts: 312, vramUsedMB: Math.round(67.2 * GB), vramTotalMB: 80 * GB },
      { index: 1, vendor: 'nvidia', corePercent: 15, temperatureC: 48, fanPercent: 40, powerWatts: 95, vramUsedMB: Math.round(8 * GB), vramTotalMB: 80 * GB },
    ],
    driverVersion: '535.183.01',
    cudaVersion: '12.2',
    ramTotalMB: 128 * GB,
    diskTotalGB: 2000,
    hostname: 'gpu-node-01',
    uptimeSeconds: 14 * 86400 + 6 * 3600,
    runtimeVersion: '0.6.5',
    runtimeStatus: 'up',
    // Demo parity for the "SUPPRESSED" badge (GPUNodes.tsx) and the Warmup
    // page's per-model suppression line - a scheduled unload took this
    // keep-warm model cold, and it stays that way until an explicit warmup
    // re-arms it, distinct from a warmupErrors failure.
    warmupState: [
      { model: 'gemma2:9b', state: 'suppressed', reason: 'scheduled_unload', since: new Date(Date.now() - 3 * 60 * 60 * 1000).toISOString() },
    ],
  },
  {
    id: 'node-2',
    name: 'gpu-node-02',
    // Same host as node-1 (10.0.0.11) on purpose - demonstrates the
    // multi-runtime-per-host marbor agent fix: one physical box running both
    // Ollama (:11434, node-1) and vLLM (:8000, here), sharing one agent
    // process/enrollment, both showing agentPresent: true.
    host: '10.0.0.11',
    gpuModel: 'NVIDIA A100 80GB',
    port: 8000,
    runtime: 'vllm',
    warmupSupported: false,
    // Deployment topology demo: declared 2-GPU TP=2 deployment (1 deployment x 2 GPUs atomically)
    gpuIndices: [0, 1],
    parallelismType: 'tp',
    parallelismWidth: 2,
    effectiveRequiredGPUs: 2,
    // Auto-discovered deployment demo: auto-discovered TP=8 on same host via ps (Adopt flow)
    detectedParallelismType: 'tp',
    detectedParallelismWidth: 8,
    detectedGPUGroup: [0, 1, 2, 3, 4, 5, 6, 7],
    detectedSource: 'ps',
    detectedRuntime: 'vllm',
    detectedEffectiveRequiredGPUs: 8,
    // Confirmed by the GPU process list, but the declared values still win.
    detectedGPUScope: { indices: [0, 1, 2, 3, 4, 5, 6, 7], raw: '0,1,2,3,4,5,6,7', source: 'environ:CUDA_VISIBLE_DEVICES', crossChecked: true },
    detectedDrivesPlacement: false,
    mismatchWarning: 'declared 2 GPUs vs detected 8 GPUs',
    // Operator-declared VRAM override demo: vLLM doesn't
    // expose per-model size via its API, so without this the scheduler can't
    // reserve headroom or predictively warm this model on this node.
    vramOverrides: { 'llama3.3:8b': 16384 },
    vramTotalMB: 80 * GB,
    vramUsedMB: Math.round(70.4 * GB),
    vramSource: 'nvidia',
    powerDrawW: 274,
    cpuPercent: 41,
    temperature: 68,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm'],
    drainedGraceSeconds: 0,
    activeConns: 1,
    prewarmDisabled: false,
    pendingPrewarmMB: 8192,
    uptime: '12d 14h',
    loadedModels: [
      { name: 'llama3.3:8b', sizeVram: Math.round(16.2 * GiB), gpuPercent: 100, contextLength: 8192 },
      { name: 'mistral:7b', sizeVram: Math.round(14.8 * GiB), gpuPercent: 100, contextLength: 8192 },
      // No context reported (an older Ollama build): nothing is shown for it.
      { name: 'qwen2.5:14b', sizeVram: Math.round(9.6 * GiB), gpuPercent: 100 },
      { name: 'qwen2.5-coder:14b', sizeVram: Math.round(26.5 * GiB), gpuPercent: 100, contextLength: 32768 },
    ],
    healthHistory: steadySeries(92, 8),
    coldStarts: 0,
    tokensTotal: 890000,
    avgLatencyMs: 85,
    warmHitRatio: 1.00,
    fanPercent: 55,
    ramUsedMB: Math.round(28.3 * GB),
    diskFreeGB: 1204.7,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'vllm',
    // Engine-native telemetry demo: vLLM exposes all three metrics
    // natively, unlike Ollama (node-1, above - no fields at all, no
    // Prometheus endpoint) and TGI (node-3, below - partial coverage only).
    engineRunningRequests: 3,
    engineWaitingRequests: 1,
    engineKvCacheUsagePercent: 42,
    // Rate derived from two polls of vLLM's raw prefix-cache counters -
    // plausible static demo value, vLLM V1 only (see types/index.ts).
    enginePrefixCacheHitRatePercent: 71,
  },
  {
    id: 'node-3',
    name: 'gpu-node-03',
    host: '10.0.0.13',
    gpuModel: 'NVIDIA RTX 4090 24GB',
    // Declared-vs-detected GPU gap demo example: this node is declared to GPU 0 only (shares
    // its host with another runtime pinned to a different GPU).
    gpuIndices: [0],
    // TLS pinning demo example: this node has been migrated to HTTPS and has a
    // pinned marbor agent certificate fingerprint - the healthy/normal case.
    scheme: 'https',
    tlsFingerprint: 'SHA256:' + 'a1b2c3d4e5f6'.repeat(6).slice(0, 64),
    port: 8080,
    runtime: 'tgi',
    warmupSupported: false,
    vramTotalMB: 24 * GB,
    // Fleet Capacity / Fleet Health demo example: this node sits at ~95%
    // used (weights + KV cache on a full TGI box) so the dashboard's
    // "VRAM pressure" alert badge has a live example.
    vramUsedMB: Math.round(22.8 * GB),
    vramSource: 'nvidia',
    powerDrawW: 185,
    cpuPercent: 27,
    temperature: 78,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm', 'pressure'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: true,
    pendingPrewarmMB: 0,
    uptime: '8d 2h',
    // Everything resident here has to fit this 24 GB card, with room left for
    // the KV cache the 22.8 GB used figure includes.
    loadedModels: [
      { name: 'qwen3:8b', sizeVram: Math.round(5.2 * GiB) },
      { name: 'gemma4:12b', sizeVram: Math.round(7.8 * GiB) },
    ],
    healthHistory: steadySeries(88, 10),
    coldStarts: 5,
    tokensTotal: 1250000,
    avgLatencyMs: 210,
    warmHitRatio: 0.88,
    fanPercent: 71,
    ramUsedMB: Math.round(16.8 * GB),
    diskFreeGB: 340.2,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'tgi',
    // Engine-native telemetry demo: TGI exposes running/waiting
    // counts but no KV-cache-utilization equivalent - engineKvCacheUsagePercent
    // deliberately absent here (never fabricated), not just left at 0.
    engineRunningRequests: 2,
    engineWaitingRequests: 0,
    // Demo parity for the GPU Nodes "WARMUP FAILED"/"UNLOAD FAILED" badges
    // (see NodeCard in GPUNodes.tsx) - a model repeatedly failing its
    // keep-warm ping, and a separate scheduled unload that failed against
    // this node, both diagnosable from the dashboard instead of only ever
    // appearing in the marbor's own logs.
    warmupErrors: { 'mistral:7b': 'node gpu-node-03 unhealthy' },
    unloadErrors: { 'codellama:13b': 'agent unreachable: dial tcp: connect: connection refused' },
  },
  {
    id: 'node-4',
    name: 'gpu-node-04',
    host: '10.0.0.14',
    gpuModel: 'NVIDIA RTX 3090 24GB',
    // TLS mismatch demo example: this node's agent presented a certificate that no
    // longer matches its pinned fingerprint (e.g. after an unannounced
    // "agent service regen-cert") - demonstrates the distinct TLS MISMATCH
    // badge (NodeCard, GPUNodes.tsx) separately from generic unreachability.
    scheme: 'https',
    tlsFingerprint: 'SHA256:' + 'f0e1d2c3b4a5'.repeat(6).slice(0, 64),
    tlsFingerprintMismatch: true,
    port: 8080,
    runtime: 'llamacpp',
    warmupSupported: false,
    // GPU-list-only detection demo: no parallelism flag was found, and the GPU
    // process list shows the runtime on GPU 1 but the runtime's environment
    // was not read, so it stays unconfirmed and Adopt offers just the GPU list.
    detectedGPUScope: { indices: [1], source: 'nvidia-compute-apps', crossChecked: false, note: 'observed from the GPU process list; not confirmed against the runtime environment' },
    detectedDrivesPlacement: false,
    detectedSource: 'ps',
    detectedRuntime: 'llamacpp',
    vramTotalMB: 24 * GB,
    vramUsedMB: Math.round(4.2 * GB),
    vramSource: 'nvidia',
    powerDrawW: 92,
    cpuPercent: 18,
    temperature: 45,
    health: 'degraded',
    draining: true,
    signals: ['draining', 'agent', 'warm'],
    drainedReason: 'manual',
    drainedGraceSeconds: 0,
    activeConns: 2,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '3d 8h',
    loadedModels: [
      { name: 'phi3:medium', sizeVram: Math.round(4.2 * GiB) },
    ],
    healthHistory: steadySeries(70, 25),
    coldStarts: 12,
    tokensTotal: 12000,
    avgLatencyMs: 450,
    warmHitRatio: 0.55,
    fanPercent: 89,
    ramUsedMB: Math.round(9.6 * GB),
    diskFreeGB: 78.9,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'llamacpp',
  },
  {
    id: 'node-5',
    name: 'gpu-node-05',
    host: '10.0.0.15',
    gpuModel: 'Apple M3 Max 128GB',
    port: 8080,
    runtime: 'mlx',
    warmupSupported: false,
    // Auto-discovered deployment demo: detected only, no declared - shows Adopt from zero typing.
    // Apple Silicon has one logical GPU, so there is no GPU scope to detect: only the
    // parallelism flag was found, and it stays informational until adopted.
    detectedParallelismType: 'tp',
    detectedParallelismWidth: 2,
    detectedSource: 'ps',
    detectedRuntime: 'mlx',
    detectedEffectiveRequiredGPUs: 2,
    detectedDrivesPlacement: false,
    vramTotalMB: 128 * GB,
    vramUsedMB: Math.round(22.4 * GB),
    vramSource: 'declared',
    powerDrawW: 0,
    cpuPercent: 22,
    temperature: null,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '5d 19h',
    loadedModels: [
      { name: 'nomic-embed-text', sizeVram: Math.round(0.6 * GiB) },
    ],
    healthHistory: steadySeries(96, 4),
    coldStarts: 1,
    tokensTotal: 58000,
    avgLatencyMs: 96,
    warmHitRatio: 0.97,
    fanPercent: null,
    ramUsedMB: Math.round(38.6 * GB),
    diskFreeGB: 512.5,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'darwin',
    agentArchitecture: 'arm64',
    agentGpuVendor: 'apple',
    agentRuntime: 'mlx',
  },
  {
    id: 'node-6',
    name: 'gpu-node-06',
    host: '10.0.0.16',
    gpuModel: 'NVIDIA RTX 3090 24GB',
    port: 11434,
    runtime: 'llamacpp',
    warmupSupported: false,
    // Runtime misclassification demo: this node was actually configured runtime: auto and is a
    // real MLX host - auto-detect unavoidably guessed llamacpp (MLX's
    // /v1/models is byte-for-byte identical to llama.cpp's), and /health
    // then 404s forever since mlx_lm.server has no such route. Shows the
    // POSSIBLE MLX NODE badge (NodeCard, GPUNodes.tsx) that replaces silent,
    // unexplained permanent unhealthiness.
    runtimeMismatchHint: 'auto-detected as llama.cpp, but /health returned 404 (no such route) - this is the exact signature of an MLX (mlx_lm.server) node, which cannot be auto-detected and must be set manually via runtime: mlx',
    // Capacity was declared at add time, so it still counts toward the Fleet
    // Capacity card's cluster total; usage reads zero because the node is
    // down and its last live reading was cleared (no stale figures).
    vramTotalMB: 24 * GB,
    vramUsedMB: 0,
    vramSource: 'declared',
    powerDrawW: 0,
    temperature: null,
    health: 'down',
    draining: false,
    signals: ['down'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: 'N/A',
    loadedModels: [],
    healthHistory: upDownSeries(),
    // Fleet Health demo example of the "agent stale" badge: an agent IS
    // enrolled for this host but stopped answering - distinct from a node
    // that simply runs agentless by choice (agentStale stays false there).
    agentPresent: false,
    agentStale: true,
  },
  // Multi-host replica demo pair: gpu-node-07 and
  // gpu-node-08 declare each other as a valid 2-host TP replica, showing
  // the "Worker (non-schedulable)" badge + "Part of replica" head-link on
  // the worker, and the resolved schedulingRole on the head (no badge -
  // its card is what workers link to). gpu-node-08's host agent has stopped
  // answering, so the head is healthy but used only as a last resort and
  // names the silent member (replicaBlockedBy), matching the routing
  // explain example below where gpu-node-07 is skipped for that reason.
  {
    id: 'node-7',
    name: 'gpu-node-07',
    host: '10.0.0.17',
    gpuModel: 'NVIDIA H100 80GB',
    port: 8000,
    runtime: 'vllm',
    warmupSupported: false,
    replicaPeers: { members: ['gpu-node-07', 'gpu-node-08'], head: 'gpu-node-07' },
    schedulingRole: 'head',
    replicaHead: 'gpu-node-07',
    replicaBlockedBy: 'gpu-node-08',
    parallelismType: 'tp',
    parallelismWidth: 8,
    effectiveRequiredGPUs: 8,
    vramTotalMB: 80 * GB,
    vramUsedMB: Math.round(61.0 * GB),
    vramSource: 'nvidia',
    powerDrawW: 340,
    cpuPercent: 38,
    temperature: 70,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm'],
    drainedGraceSeconds: 0,
    activeConns: 2,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '3d 2h',
    loadedModels: [
      { name: 'meta-llama/Llama-3.1-405B-Instruct', sizeVram: Math.round(61.0 * GiB) },
    ],
    healthHistory: steadySeries(97, 3),
    coldStarts: 0,
    tokensTotal: 412000,
    avgLatencyMs: 210,
    warmHitRatio: 1.0,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'vllm',
  },
  {
    id: 'node-8',
    name: 'gpu-node-08',
    host: '10.0.0.18',
    gpuModel: 'NVIDIA H100 80GB',
    port: 8000,
    runtime: 'vllm',
    warmupSupported: false,
    warmupWarnings: { 'meta-llama/Llama-3.1-405B-Instruct': "not warmed: this node is a replica worker; keep-warm is managed on its head gpu-node-07. Clear this node's stored keep-warm config (Warmup page 'Clear stale config', or: marbor nodes warmup set gpu-node-08 --enabled=false --models \"\") and add the model on gpu-node-07 instead." },
    replicaPeers: { members: ['gpu-node-07', 'gpu-node-08'], head: 'gpu-node-07' },
    schedulingRole: 'worker',
    replicaHead: 'gpu-node-07',
    parallelismType: 'tp',
    parallelismWidth: 8,
    effectiveRequiredGPUs: 8,
    vramTotalMB: 80 * GB,
    vramUsedMB: Math.round(58.4 * GB),
    vramSource: 'nvidia',
    powerDrawW: 318,
    cpuPercent: 35,
    temperature: 69,
    // A headless worker has no serving endpoint of its own, so its health
    // probe fails by design: raw health is down, the dashboard shows it as a
    // muted worker and matches no health signal.
    health: 'down',
    headlessWorker: true,
    draining: false,
    signals: [],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '3d 2h',
    // A worker never serves a routable endpoint of its own - no loadedModels
    // list is meaningful here, matching real TP/PP deployments where only
    // the head process binds the OpenAI-compatible port.
    loadedModels: [],
    // Probe has been failing the whole window; the card shows `-` for a
    // headless worker rather than this series.
    healthHistory: Array(60).fill(0),
    coldStarts: 0,
    tokensTotal: 0,
    avgLatencyMs: 0,
    warmHitRatio: 0,
    // Enrolled agent that stopped answering (same shape as gpu-node-06):
    // the figures above are last-known, not live.
    agentPresent: false,
    agentStale: true,
  },
  // Unresolved-replica demo pair: gpu-node-09 declares gpu-node-10 as a
  // member, but gpu-node-10 has a conflicting declaration (different head) -
  // the fleet-wide closure can't agree, so both resolve "unresolved" until
  // an operator reconciles the two declarations. Shows the destructive-red
  // "Unresolved replica" badge, distinct from the worker's informational one.
  {
    id: 'node-9',
    name: 'gpu-node-09',
    host: '10.0.0.19',
    gpuModel: 'AMD Instinct MI300X 192GB',
    port: 8000,
    runtime: 'vllm',
    warmupSupported: false,
    warmupWarnings: { 'meta-llama/Llama-3.3-70B-Instruct': 'not warmed: node has an unresolved replica declaration - reconcile replica_peers' },
    replicaPeers: { members: ['gpu-node-09', 'gpu-node-10'], head: 'gpu-node-09' },
    schedulingRole: 'unresolved',
    vramTotalMB: 192 * GB,
    vramUsedMB: Math.round(140.0 * GB),
    vramSource: 'agent',
    powerDrawW: 380,
    cpuPercent: 44,
    temperature: 74,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '9h 12m',
    loadedModels: [],
    healthHistory: steadySeries(96, 4),
    coldStarts: 0,
    tokensTotal: 0,
    avgLatencyMs: 0,
    warmHitRatio: 0,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'amd',
    agentRuntime: 'vllm',
  },
  {
    id: 'node-10',
    name: 'gpu-node-10',
    host: '10.0.0.20',
    gpuModel: 'AMD Instinct MI300X 192GB',
    port: 8000,
    runtime: 'vllm',
    warmupSupported: false,
    // Conflicting head - gpu-node-09 says the head is itself, this node
    // says the head is itself too. Two members, two different agreed
    // heads: validateComponent rejects the whole component, both nodes
    // resolve RoleUnresolved.
    replicaPeers: { members: ['gpu-node-09', 'gpu-node-10'], head: 'gpu-node-10' },
    schedulingRole: 'unresolved',
    vramTotalMB: 192 * GB,
    vramUsedMB: Math.round(63.5 * GB),
    vramSource: 'agent',
    powerDrawW: 90,
    cpuPercent: 6,
    temperature: 52,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent', 'warm'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '9h 12m',
    // An independent warm copy of the 405B model, unrelated to the gpu-node-07 and
    // gpu-node-08 shard pair (the Models page's mixed-shape demo).
    loadedModels: [
      { name: 'meta-llama/Llama-3.1-405B-Instruct', sizeVram: Math.round(61.0 * GiB) },
    ],
    healthHistory: steadySeries(96, 4),
    coldStarts: 0,
    tokensTotal: 0,
    avgLatencyMs: 0,
    warmHitRatio: 0,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'amd',
    agentRuntime: 'vllm',
  },
  // Cold standby Ollama node: healthy, nothing loaded. It is the only other
  // Ollama node, so it is the cold-load peer in the drain impact demo for
  // gpu-node-01 (a model that is warm only there could be loaded here on demand).
  {
    id: 'node-11',
    name: 'gpu-node-11',
    host: '10.0.0.21',
    gpuModel: 'NVIDIA RTX 4090 24GB',
    port: 11434,
    runtime: 'ollama',
    warmupSupported: true,
    vramTotalMB: 24 * GB,
    vramUsedMB: Math.round(0.4 * GB),
    vramSource: 'nvidia',
    powerDrawW: 28,
    cpuPercent: 3,
    temperature: 38,
    health: 'healthy',
    draining: false,
    signals: ['healthy', 'agent'],
    drainedGraceSeconds: 0,
    activeConns: 0,
    prewarmDisabled: false,
    pendingPrewarmMB: 0,
    uptime: '21d 3h',
    loadedModels: [],
    healthHistory: steadySeries(97, 3),
    coldStarts: 0,
    tokensTotal: 0,
    avgLatencyMs: 0,
    warmHitRatio: 0,
    agentPresent: true,
    agentVersion: '0.25.0',
    agentCapabilities: ['status'],
    agentPlatform: 'linux',
    agentArchitecture: 'amd64',
    agentGpuVendor: 'nvidia',
    agentRuntime: 'ollama',
  },
];

// Nodes the server counts in fleet totals: every node except a replica worker
// whose probe is failing, which is counted apart as a worker.
const DEMO_COUNTED_NODES = mockGPUNodes.filter(n => !n.headlessWorker).length;

// SoleReplicaImpact mirrors the Admin API sole-replica response: the models
// that stop being served anywhere if the node is drained or its runtime is
// restarted, the models only an Ollama peer could load on demand, and places
// where replica data could not be verified. Demo values follow mockGPUNodes
// above, the data the Nodes page shows: gpu-node-01 holds llama3.3:8b, gemma2:9b,
// deepseek-r1:7b and nomic-embed-text warm; gpu-node-03 runs TGI and holds
// qwen2.5-coder:14b warm, which an Ollama node cannot confirm, so gpu-node-01
// shows a model-level unknown line for it; gpu-node-01 also lists four
// cold-load models, enough to show the collapsed form.
export const mockSoleReplicaImpact: Record<string, SoleReplicaImpact> = {
  'gpu-node-01': {
    models: [],
    cold_load_only: [
      { model: 'llama3.3:8b', runtime: 'ollama', peers: ['gpu-node-11'] },
      { model: 'gemma2:9b', runtime: 'ollama', peers: ['gpu-node-11'] },
      { model: 'deepseek-r1:7b', runtime: 'ollama', peers: ['gpu-node-11'] },
      { model: 'nomic-embed-text', runtime: 'ollama', peers: ['gpu-node-11'] },
    ],
    unknown: [{ node: 'gpu-node-03', model: 'qwen2.5-coder:14b', reason: 'model is loaded there but only reachable through the OpenAI-compatible API' }],
  },
  'gpu-node-02': { models: [{ model: 'llama3.3:8b', runtime: 'vllm' }], cold_load_only: [], unknown: [] },
  'gpu-node-05': { models: [{ model: 'nomic-embed-text', runtime: 'mlx' }], cold_load_only: [], unknown: [] },
  'gpu-node-06': { models: [], cold_load_only: [], unknown: [{ node: 'gpu-node-06', reason: 'node is not healthy, so which models it holds cannot be confirmed' }] },
  'gpu-node-07': { models: [{ model: 'meta-llama/Llama-3.1-405B-Instruct', runtime: 'vllm' }], cold_load_only: [], unknown: [] },
};

// Audit-log details for a node action, read from the node's own record so an
// entry never contradicts the fleet (runtime, service unit, VRAM, address).
const RUNTIME_SERVICE_UNIT: Record<string, string> = {
  ollama: 'ollama.service',
  vllm: 'vllm.service',
  tgi: 'tgi.service',
  llamacpp: 'llama-server.service',
  mlx: 'mlx-server.service',
};
export function auditAddNodeDetails(nodeName: string): string {
  const n = mockGPUNodes.find(x => x.name === nodeName);
  if (!n) return '';
  return `URL: ${n.scheme ?? 'http'}://${n.host}:${n.port}, Runtime: ${n.runtime}, VRAM: ${n.vramTotalMB}MB`;
}
export function auditRuntimeUnitDetails(nodeName: string): string {
  const n = mockGPUNodes.find(x => x.name === nodeName);
  return `Driver: systemd, Identifier: ${RUNTIME_SERVICE_UNIT[n?.runtime ?? 'ollama'] ?? 'ollama.service'}`;
}

export const mockAPIKeys: APIKey[] = [
  {
    id: 'key-1',
    name: 'Engineering Team',
    key: 'sk-eng-7a3f-b7c2-d4e5-f8g9',
    created: '2026-01-15',
    requestsToday: 3124,
    requestsThisMonth: 142380,
    tokensThisMonth: 284760000,
    estimatedCostUsd: 1423.80,
    rateLimit: 10000,
    dailyUsdCap: 50,
    monthlyUsdCap: 1000,
    status: 'active',
    allowedModels: ['all'],
    expiresAt: null,
  },
  {
    id: 'key-2',
    name: 'Data Platform',
    key: 'sk-data-9h2i-j4k5-l6m7-n8o9',
    created: '2026-02-01',
    requestsToday: 1287,
    requestsThisMonth: 89450,
    tokensThisMonth: 178900000,
    estimatedCostUsd: 894.50,
    rateLimit: 5000,
    dailyUsdCap: 40,
    monthlyUsdCap: 750,
    status: 'active',
    allowedModels: ['qwen2.5:14b', 'llama3.3:70b', 'deepseek-r1:7b'],
    expiresAt: null,
    localOnly: true,
  },
  {
    id: 'key-3',
    name: 'Support Bot',
    key: 'sk-sup-1p2q-r3s4-t5u6-v7w8',
    created: '2026-02-14',
    requestsToday: 892,
    requestsThisMonth: 62340,
    tokensThisMonth: 62340000,
    estimatedCostUsd: 311.70,
    rateLimit: 3000,
    dailyUsdCap: 15,
    monthlyUsdCap: 350,
    status: 'active',
    allowedModels: ['llama3.3:8b', 'deepseek-r1:7b'],
    expiresAt: null,
    allowLocalDegradation: true,
  },
  {
    id: 'key-4',
    name: 'CI/CD Pipeline',
    key: 'sk-ci-8x9y-z1a2-b3c4-d5e6',
    created: '2026-01-20',
    requestsToday: 412,
    requestsThisMonth: 28160,
    tokensThisMonth: 28160000,
    estimatedCostUsd: 140.80,
    rateLimit: 2000,
    dailyUsdCap: 0,
    monthlyUsdCap: 200,
    status: 'active',
    allowedModels: ['qwen2.5-coder:14b', 'llama3.3:8b'],
    expiresAt: null,
  },
  {
    id: 'key-5',
    name: 'Legal & Compliance',
    key: 'sk-leg-4f5g-h6i7-j8k9-l0m1',
    created: '2026-03-01',
    requestsToday: 234,
    requestsThisMonth: 15840,
    tokensThisMonth: 15840000,
    estimatedCostUsd: 79.20,
    rateLimit: 1000,
    dailyUsdCap: 5,
    monthlyUsdCap: 100,
    status: 'active',
    allowedModels: ['qwen2.5:14b', 'llama3.3:8b'],
    expiresAt: null,
  },
  {
    id: 'key-6',
    name: 'Soak Test',
    key: 'sk-soak-2k3l-m4n5-o6p7-q8r9',
    created: '2026-03-10',
    requestsToday: 0,
    requestsThisMonth: 4397,
    tokensThisMonth: 4397000,
    estimatedCostUsd: 21.99,
    rateLimit: 0,
    dailyUsdCap: 0,
    monthlyUsdCap: 0,
    status: 'active',
    allowedModels: ['llama3.3:8b'],
    expiresAt: null,
  },
];

export const defaultSettings: Settings = {
  proxyPort: 11434,
  liteLLMEnabled: false,
  liteLLMEndpoint: 'http://localhost:4000',
  liteLLMApiKey: '',
  pollingInterval: 2000,
  prometheusEnabled: true,
  prometheusPort: 9090,
  prometheusBindAddress: '127.0.0.1:9090',
  logLevel: 'info',
  timezone: 'Local',
  cloudDailyUsdCap: 25,
  cloudMonthlyUsdCap: 500,
  cloudSoftBudgetPct: 0.8,
  hideDemoBanner: false,
  hideBudgetBanner: false,
  huggingFaceToken: '',
  allowManagementEndpoints: false,

  adminBindAddress: ':8080',
  adminCorsOrigin: '',
  proxyAccessLog: true,
  proxyTrustProxyHeaders: false,

  routingFallback: 'least-connections',
  routingUpstreamTimeoutMs: 120000,
  routingMaxRetries: 2,
  routingSessionAffinity: false,
  routingSessionAffinityTtl: '10m',
  routingNvidiaPollIntervalMs: 30000,
  routingQueueMaxDepth: 100,
  routingQueueTimeoutMs: 30000,
  routingHealthFailureThreshold: 3,
  routingHealthSuccessThreshold: 2,
  routingOverflowSlaMs: 0,
  routingMaxInFlightPerNode: 0,
  thermalWatchdogEnabled: false,
  thermalWatchdogMaxTempCelsius: 0,
  thermalWatchdogConsecutiveBreaches: 3,
  routingPrefixLocalityEnabled: false,
  routingPrefixLocalityWeight: 10,

  dockerEnabled: false,
  dockerSocket: '',
  dockerPollIntervalMs: 30000,

  auditEnabled: false,
  auditRetentionDays: 30,
  systemAuditRetentionDays: 0,
  webhookEnabled: false,
  webhookUrl: '',
  webhookSecret: '',
  savingsReferenceCostPer1k: 0.002,

  warmupEnabled: false,
  warmupIntervalMs: 300000,
  warmupKeepAlive: '10m',

  contextWindows: {},

  localDegradationChains: {
    'llama3.1:70b': ['llama3.1:8b'],
  },

  backupEnabled: true,
  backupIntervalHours: 24,
  backupRetentionCount: 7,
  backupTargetDir: '/backups',
  // Matches the newest file in mockBackupResponse (backupMock.ts): three hours old.
  backupLastAt: new Date(Date.now() - 3 * 60 * 60 * 1000).toISOString(),
  backupLastError: '',
};

export const mockSavings: Savings = {
  local_requests: 328547,
  cloud_requests: 13920,
  cloud_spent_usd: 248.63,
  saved_usd: 4724.18,
  total_requests: 342467,
  since: new Date(Date.now() - 2 * 24 * 60 * 60 * 1000).toISOString(),
};

// Fleet-level figures (node count, healthy count, per-model warm count) are
// derived from mockGPUNodes and each model's own node list, never typed twice,
// so the Models header, the model cards and the GPU nodes page cannot drift.
export const mockModelCatalog: ModelCatalog = (() => {
  const models: ModelCatalog['models'] = [
    {
      name: 'llama3.3:8b',
      size_vram: Math.round(16.2 * 1024 * 1024 * 1024),
      size_disk: Math.round(4.7 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      // Demo parity for the digest-mismatch warning: these two nodes
      // deliberately report different digests for the same model name, as if
      // the tag was re-pulled with different content mid-rollout.
      digest_mismatch: true,
      drift_details: '3b7e0a vs 9f8a1c',
      nodes: [
        { name: 'gpu-node-01', healthy: true, digest: 'sha256:9f8a1c2d47e0b6f3a5d9c8e1b2f4a7d6', warm: true, vram_bytes: Math.round(16.2 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-02', healthy: true, digest: 'sha256:3b7e0a91c4d8f2a6b0e5d7c3f9a1b8e4', warm: true, vram_bytes: Math.round(16.2 * 1024 * 1024 * 1024), runtime: 'ollama' },
      ],
    },
    {
      name: 'mistral:7b',
      size_vram: Math.round(14.8 * 1024 * 1024 * 1024),
      size_disk: Math.round(4.1 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-02', healthy: true, warm: true, vram_bytes: Math.round(14.8 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-03', healthy: true, warm: true, vram_bytes: Math.round(14.8 * 1024 * 1024 * 1024), runtime: 'vllm' },
      ],
    },
    {
      name: 'llama3.3:70b',
      size_vram: Math.round(40.2 * 1024 * 1024 * 1024),
      size_disk: Math.round(42.5 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-01', healthy: true, warm: true, vram_bytes: Math.round(40.2 * 1024 * 1024 * 1024), runtime: 'ollama' },
      ],
    },
    {
      name: 'qwen2.5-coder:14b',
      size_vram: Math.round(26.5 * 1024 * 1024 * 1024),
      size_disk: Math.round(9.0 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      digest_mismatch: true,
      drift_details: 'a1b2c3 vs d4e5f6',
      nodes: [
        { name: 'gpu-node-02', healthy: true, digest: 'sha256:a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6', warm: true, vram_bytes: Math.round(26.5 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-03', healthy: true, digest: 'sha256:d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0', warm: true, vram_bytes: Math.round(26.5 * 1024 * 1024 * 1024), runtime: 'ollama' },
      ],
    },
    {
      name: 'gemma2:9b',
      size_vram: Math.round(14.1 * 1024 * 1024 * 1024),
      size_disk: Math.round(5.4 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-01', healthy: true, warm: true, vram_bytes: Math.round(14.1 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-02', healthy: true, warm: true, vram_bytes: Math.round(14.1 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-03', healthy: true, warm: true, vram_bytes: Math.round(14.1 * 1024 * 1024 * 1024), runtime: 'tgi' },
      ],
    },
    {
      name: 'phi3:medium',
      size_vram: Math.round(4.2 * 1024 * 1024 * 1024),
      size_disk: Math.round(7.9 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-04', healthy: false, warm: false, runtime: 'llamacpp' },
        { name: 'gpu-node-06', healthy: false, warm: false, runtime: 'ollama' },
      ],
    },
    {
      name: 'deepseek-r1:7b',
      size_vram: Math.round(9.5 * 1024 * 1024 * 1024),
      size_disk: Math.round(4.7 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-01', healthy: true, warm: true, vram_bytes: Math.round(9.5 * 1024 * 1024 * 1024), runtime: 'llamacpp' },
      ],
    },
    {
      name: 'nomic-embed-text',
      size_vram: Math.round(0.6 * 1024 * 1024 * 1024),
      size_disk: Math.round(0.27 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      family: 'bert',
      nodes: [
        { name: 'gpu-node-02', healthy: true, warm: true, vram_bytes: Math.round(0.6 * 1024 * 1024 * 1024), runtime: 'ollama' },
        { name: 'gpu-node-05', healthy: true, warm: true, vram_bytes: Math.round(0.6 * 1024 * 1024 * 1024), runtime: 'mlx' },
      ],
    },
    {
      // Demo parity for the replica-aware Models page: one model sharded
      // TP=8 across the gpu-node-07/gpu-node-08 replica pair above (warm on
      // both members by design - a single instance, zero duplication waste
      // for that group) PLUS a separate, genuinely wasteful independent
      // warm copy on gpu-node-10 unrelated to the shard. This mixed shape
      // exercises the fleet-wide "also warm elsewhere" fact the Models page
      // must not hide behind the shard-scoped ratio (see CHANGELOG).
      name: 'meta-llama/Llama-3.1-405B-Instruct',
      size_vram: Math.round(61.0 * 1024 * 1024 * 1024),
      size_disk: Math.round(230.0 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      family: 'llama',
      nodes: [
        { name: 'gpu-node-07', healthy: true, warm: true, vram_bytes: Math.round(61.0 * 1024 * 1024 * 1024), runtime: 'vllm' },
        { name: 'gpu-node-08', healthy: false, warm: true, vram_bytes: Math.round(58.4 * 1024 * 1024 * 1024), runtime: 'vllm' },
        { name: 'gpu-node-10', healthy: true, warm: true, vram_bytes: Math.round(61.0 * 1024 * 1024 * 1024), runtime: 'vllm' },
      ],
    },
    {
      name: 'qwen2.5:14b',
      size_vram: Math.round(9.6 * 1024 * 1024 * 1024),
      size_disk: Math.round(4.8 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [{ name: 'gpu-node-02', healthy: true, warm: false, runtime: 'ollama' }],
    },
    {
      name: 'qwen3:8b',
      size_vram: Math.round(5.2 * 1024 * 1024 * 1024),
      size_disk: Math.round(4.5 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [
        { name: 'gpu-node-03', healthy: true, warm: false, runtime: 'vllm' },
        { name: 'gpu-node-04', healthy: false, warm: false, runtime: 'llamacpp' },
      ],
    },
    {
      name: 'gemma4:12b',
      size_vram: Math.round(7.8 * 1024 * 1024 * 1024),
      size_disk: Math.round(6.8 * 1024 * 1024 * 1024),
      warm_count: 0, // derived from nodes[].warm below
      total_nodes: DEMO_COUNTED_NODES,
      nodes: [{ name: 'gpu-node-03', healthy: true, warm: false, runtime: 'vllm' }],
    },
  
  ].map(m => {
    // Warm state comes from what each node actually has loaded, so Models,
    // GPU Nodes and the Dashboard count the same fleet. A replica worker serves
    // nothing itself: it is warm when its head holds the model.
    const loadedOn = (node: GPUNode) => {
      const own = (node.loadedModels ?? []).find(l => l.name === m.name);
      if (own) return own;
      const head = node.replicaHead ? mockGPUNodes.find(n => n.name === node.replicaHead) : undefined;
      return head ? (head.loadedModels ?? []).find(l => l.name === m.name) : undefined;
    };
    const nodes: NonNullable<ModelCatalog['models'][number]['nodes']> = (m.nodes ?? []).map(entry => {
      const node = mockGPUNodes.find(n => n.name === entry.name);
      if (!node) return entry;
      const warm = loadedOn(node) !== undefined;
      return { ...entry, warm, healthy: node.health === 'healthy', runtime: node.runtime };
    });
    // A node that has the model loaded always appears in its resident list.
    for (const node of mockGPUNodes) {
      if (nodes.some(e => e.name === node.name)) continue;
      const loaded = (node.loadedModels ?? []).find(l => l.name === m.name);
      if (!loaded) continue;
      nodes.push({ name: node.name, healthy: node.health === 'healthy', warm: true, vram_bytes: loaded.sizeVram, runtime: node.runtime });
    }
    // The total is the sum over warm copies, never a stored figure.
    const total_vram_bytes = nodes.filter(n => n.warm).reduce((sum, n) => sum + (n.vram_bytes ?? m.size_vram), 0);
    return { ...m, nodes, warm_count: nodes.filter(n => n.warm).length, total_vram_bytes };
  });
  return {
    total_models: models.length,
    total_nodes: DEMO_COUNTED_NODES,
    healthy_nodes: mockGPUNodes.filter(n => n.health === 'healthy' && !n.headlessWorker).length,
    models,
  };
})();

// Demo-only fleet state for models pulled during this visit. A simulated pull
// used to report success while the model never showed up anywhere; this keeps
// the demo consistent with itself. In memory only: a reload resets it, like
// every other demo change.
interface MockPull { node: string; model: string; sizeBytes: number }
let mockPulls: readonly MockPull[] = [];

export function recordMockPull(node: string, model: string, sizeBytes: number): void {
  if (mockPulls.some(p => p.node === node && p.model === model)) return;
  // A model the seed fleet already has on that node (on disk or loaded) is not
  // new there: pulling it again changes nothing, so it keeps its seeded state
  // and is not labelled as pulled in the demo.
  const seeded = mockGPUNodes.find(n => n.name === node);
  if (seeded && ((seeded.localModels ?? []).some(m => m.name === model) || (seeded.loadedModels ?? []).some(m => m.name === model))) return;
  mockPulls = [...mockPulls, { node, model, sizeBytes }];
}

export function isMockPulledModel(name: string): boolean {
  return mockPulls.some(p => p.model === name);
}

// getMockModelCatalog is the seed catalog plus the models pulled this visit.
// A pulled model is on disk on its node but not loaded, so it is never warm.
export function getMockModelCatalog(): ModelCatalog {
  if (mockPulls.length === 0) return mockModelCatalog;
  const models = mockModelCatalog.models.map(m => ({ ...m, nodes: [...(m.nodes ?? [])] }));
  for (const pull of mockPulls) {
    const node = mockGPUNodes.find(n => n.name === pull.node);
    const entry = { name: pull.node, healthy: node ? node.health === 'healthy' : true, warm: false, runtime: node?.runtime };
    const existing = models.find(m => m.name === pull.model);
    if (existing) {
      if (!existing.nodes.some(n => n.name === pull.node)) existing.nodes.push(entry);
    } else {
      models.push({
        name: pull.model,
        size_vram: 0,
        size_disk: pull.sizeBytes,
        warm_count: 0,
        total_nodes: DEMO_COUNTED_NODES,
        nodes: [entry],
      });
    }
  }
  return { ...mockModelCatalog, total_models: models.length, models };
}

export const mockCloudProviders: CloudProvider[] = [
  {
    name: 'openai-gpt4o',
    provider: 'openai',
    base_url: 'https://api.openai.com/v1',
    default_model: 'gpt-4o',
    cost_per_1k_tokens: 0.005,
    enabled: true,
    priority: 10,
  },
  {
    name: 'anthropic-claude',
    provider: 'anthropic',
    base_url: 'https://api.anthropic.com/v1',
    default_model: 'claude-3-5-sonnet-20241022',
    cost_per_1k_tokens: 0.003,
    enabled: false,
    priority: 5,
  },
];

// start of audit paging mock (the block through the end marker below is
// evaluated standalone by scripts/audit-paging.test.mjs)
const now = Date.now();
const mins = (n: number) => new Date(now - n * 60000).toISOString();
const secs = (n: number) => new Date(now - n * 1000).toISOString();

export const mockRequests: RequestEntry[] = [
  { id: 'req-a1b2c3d4e5f6', time: secs(8),   key_name: 'Engineering Team',  model: 'deepseek-r1:7b',  node: 'gpu-node-01', status: 200, latency_ms: 42,   cloud: false, routingReason: 'score_based', prefillMs: 9 },
  { id: 'req-b2c3d4e5f6a1', time: secs(22),  key_name: 'Engineering Team',  model: 'llama3.3:8b',     node: 'gpu-node-02', status: 200, latency_ms: 38,   cloud: false, routingReason: 'session_affinity', prefillMs: 6 },
  { id: 'req-c3d4e5f6a1b2', time: secs(38),  key_name: 'Data Platform',     model: 'qwen2.5:14b',     node: 'gpu-node-02', status: 200, latency_ms: 74,   cloud: false, routingReason: 'pinned_warm', prefillMs: 14 },
  { id: 'req-d4e5f6a1b2c3', time: secs(51),  key_name: 'Engineering Team',  model: 'gpt-4o',           node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 312,  cloud: true, routingReason: 'no_node_serves_model', queueWaitMs: 0, cloudMs: 306 },
  { id: 'req-0a1b2c3d4e5f', time: secs(53),  key_name: 'Data Platform',     model: 'llama3.3:70b',     node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 1840, cloud: true, routingReason: 'saturated_sla_expired', queueWaitMs: 1500, cloudMs: 335 },
  { id: 'req-1b2c3d4e5f0a', time: secs(54),  key_name: 'Support Bot',       model: 'qwen2.5:14b',      node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 4310, cloud: true, routingReason: 'queue_timeout_cloud', queueWaitMs: 4000, cloudMs: 298 },
  { id: 'req-2c3d4e5f0a1b', time: secs(55),  key_name: 'CI/CD Pipeline',    model: 'qwen2.5-coder:14b', node: 'cloud:openai-gpt4o',           status: 200, latency_ms: 352,  cloud: true, routingReason: 'queue_full_cloud', queueWaitMs: 2, cloudMs: 347 },
  { id: 'req-3d4e5f0a1b2c', time: secs(56), key_name: 'Engineering Team',  model: 'deepseek-r1:7b',   node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 689,  cloud: true, routingReason: 'all_nodes_unavailable', queueWaitMs: 0, cloudMs: 684 },
  { id: 'req-4e5f0a1b2c3d', time: secs(57), key_name: 'Data Platform',     model: 'llama3.3:8b',      node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 910,  cloud: true, routingReason: 'local_upstream_failed', queueWaitMs: 410, cloudMs: 492 },
  { id: 'req-5f0a1b2c3d4e', time: secs(58), key_name: 'Local-only Batch',  model: 'llama3.3:70b',     node: 'none',        status: 503, latency_ms: 4,    cloud: false, routingReason: 'local_only_blocked', queueWaitMs: 2 },
  { id: 'req-6a1b2c3d4e5f', time: secs(59), key_name: 'Engineering Team',  model: 'llama3.3:70b',     node: 'cloud:openai-gpt4o',            status: 200, latency_ms: 1210, cloud: true, routingReason: 'cloud_only_policy', queueWaitMs: 0, cloudMs: 1205 },
  { id: 'req-7b2c3d4e5f6a', time: secs(59), key_name: 'Data Platform',     model: 'deepseek-r1:70b',  node: 'none',        status: 503, latency_ms: 3,    cloud: false, routingReason: 'cloud_only_policy', queueWaitMs: 0 },
  { id: 'req-8c3d4e5f6a7b', time: secs(59.5), key_name: 'Support Bot',       model: 'llama3.3:8b',      node: 'none',        status: 503, latency_ms: 2,    cloud: false, routingReason: 'cloud_only_list_unreadable', queueWaitMs: 0 },
  { id: 'req-9d4e5f6a7b8c', time: secs(59.5), key_name: 'Local-only Batch',  model: 'llama3.3:70b',     node: 'none',        status: 503, latency_ms: 2,    cloud: false, routingReason: 'local_only_blocked', queueWaitMs: 0 },
  { id: 'req-e5f6a1b2c3d4', time: mins(1),   key_name: 'CI/CD Pipeline',    model: 'qwen2.5-coder:14b',   node: 'gpu-node-01', status: 200, latency_ms: 29,   cloud: false },
  { id: 'req-f6a1b2c3d4e5', time: mins(2),   key_name: 'Engineering Team',  model: 'qwen3:8b',         node: 'gpu-node-03', status: 200, latency_ms: 67,   cloud: false, routingReason: 'score_based' },
  { id: 'req-a7b8c9d0e1f2', time: mins(3),   key_name: 'Data Platform',     model: 'llama3.3:8b',     node: 'gpu-node-01', status: 200, latency_ms: 183,  cloud: false },
  { id: 'req-b8c9d0e1f2a7', time: mins(5),   key_name: 'Support Bot',       model: 'deepseek-r1:7b',  node: 'gpu-node-02', status: 200, latency_ms: 55,   cloud: false },
  { id: 'req-c9d0e1f2a7b8', time: mins(6),   key_name: 'Engineering Team',  model: 'claude-sonnet-4', node: 'cloud:anthropic-claude',            status: 200, latency_ms: 521,  cloud: true  },
  { id: 'req-d0e1f2a7b8c9', time: mins(8),   key_name: 'CI/CD Pipeline',    model: 'qwen2.5-coder:14b',   node: 'gpu-node-01', status: 200, latency_ms: 24,   cloud: false },
  { id: 'req-e1f2a7b8c9d0', time: mins(10),  key_name: 'Data Platform',     model: 'qwen2.5:14b',     node: 'gpu-node-02', status: 200, latency_ms: 81,   cloud: false },
  { id: 'req-f2a7b8c9d0e1', time: mins(11),  key_name: 'Support Bot',       model: 'llama3.3:8b',     node: 'gpu-node-03', status: 200, latency_ms: 44,   cloud: false },
  { id: 'req-a3b8c9d0e1f2', time: mins(13),  key_name: 'Engineering Team',  model: 'qwen3:8b',         node: 'gpu-node-04', status: 429, latency_ms: 3,    cloud: false },
  { id: 'req-b4c9d0e1f2a3', time: mins(15),  key_name: 'Data Platform',     model: 'llama3.3:70b',    node: 'gpu-node-01', status: 500, latency_ms: 1104, cloud: false },
  { id: 'req-c5d0e1f2a3b4', time: mins(17),  key_name: 'Engineering Team',  model: 'gemma4:12b',      node: 'gpu-node-03', status: 200, latency_ms: 91,   cloud: false },
  { id: 'req-d6e1f2a3b4c5', time: mins(19),  key_name: 'Support Bot',       model: 'mistral:7b',      node: 'gpu-node-04', status: 200, latency_ms: 47,   cloud: false },
];

// filterMockRequests simulates the /admin/audit server-side filter params
// against the static demo request list, so the Requests page filter toolbar
// behaves the same in demo mode as it does against the real audit_log.
export interface MockRequestFilters {
  model?: string;
  key?: string;
  node?: string;
  status?: 'success' | 'client_error' | 'server_error';
  cloud?: boolean;
  since?: string; // ISO string
  until?: string; // ISO string
}

function matchesStatusCategory(status: number, category: 'success' | 'client_error' | 'server_error'): boolean {
  if (category === 'success') return status >= 200 && status < 300;
  if (category === 'client_error') return status >= 400 && status < 500;
  return status >= 500 && status < 600;
}

// mockRequestMatcher builds the filter predicate shared by filterMockRequests
// and pageMockRequests, so the paged demo data answers the same filters.
function mockRequestMatcher(filters: MockRequestFilters): (e: RequestEntry) => boolean {
  const sinceMs = filters.since ? new Date(filters.since).getTime() : null;
  const untilMs = filters.until ? new Date(filters.until).getTime() : null;
  return (e) => {
    if (filters.model && !e.model.toLowerCase().includes(filters.model.toLowerCase())) return false;
    if (filters.key && !(e.key_name ?? '').toLowerCase().includes(filters.key.toLowerCase())) return false;
    if (filters.node && !(e.node ?? '').toLowerCase().includes(filters.node.toLowerCase())) return false;
    if (filters.status && !matchesStatusCategory(e.status, filters.status)) return false;
    if (filters.cloud !== undefined && e.cloud !== filters.cloud) return false;
    if (sinceMs !== null && new Date(e.time).getTime() < sinceMs) return false;
    if (untilMs !== null && new Date(e.time).getTime() >= untilMs) return false;
    return true;
  };
}

export function filterMockRequests(filters: MockRequestFilters): RequestEntry[] {
  return mockRequests.filter(mockRequestMatcher(filters));
}

// Demo-parity data for cursor paging on GET /admin/audit. The first rows are
// the static mockRequests above; older rows are generated by cycling their
// shapes so every key, model, node and status filter hits more than one page.
// Each row carries a numeric auditId (unique, strictly descending), the demo
// stand-in for the server's row id used as before_id / after_id.
export type MockAuditRow = AuditPageEntry;

// Enough rows that the default page of 100 has several pages behind it and a
// filtered view (an error status, one key) still spans more than one page.
const MOCK_AUDIT_ROW_COUNT = 600;
const MOCK_AUDIT_TOP_ID = 7345;

// Generated rows vary their status on a fixed pattern (about 1 in 9 a client
// error, 1 in 13 a server error) so status filters have real matches deep in
// the log instead of only on the handful of hand-written rows.
function mockGeneratedStatus(i: number, base: number): number {
  if (i % 13 === 5) return 500;
  if (i % 9 === 4) return 429;
  return base;
}

export const mockAuditRows: MockAuditRow[] = Array.from({ length: MOCK_AUDIT_ROW_COUNT }, (_, i) => {
  const auditId = MOCK_AUDIT_TOP_ID - i;
  if (i < mockRequests.length) return { ...mockRequests[i], auditId };
  const base = mockRequests[i % mockRequests.length];
  return {
    ...base,
    id: `req-demo-${auditId}`,
    time: mins(20 + (i - mockRequests.length) * 3),
    status: mockGeneratedStatus(i, base.status),
    latency_ms: base.latency_ms + (i % 7),
    auditId,
  };
});

export interface MockPageOptions {
  limit?: number;
  beforeId?: number;
  afterId?: number;
}

export type MockAuditPage = Omit<AuditPage, 'truncated'>;

// pageMockRequests simulates GET /admin/audit with limit, before_id and
// after_id: newest-first, limit clamped to 1..1000, and next/prev cursors
// present only when a matching older/newer row really exists.
export function pageMockRequests(filters: MockRequestFilters, opts: MockPageOptions = {}): MockAuditPage {
  const limit = Math.min(1000, Math.max(1, opts.limit ?? 100));
  const matches = mockAuditRows.filter(mockRequestMatcher(filters));
  let entries: MockAuditRow[];
  if (opts.afterId !== undefined) {
    const newer = matches.filter((r) => r.auditId > (opts.afterId as number));
    entries = newer.slice(Math.max(0, newer.length - limit));
  } else if (opts.beforeId !== undefined) {
    entries = matches.filter((r) => r.auditId < (opts.beforeId as number)).slice(0, limit);
  } else {
    entries = matches.slice(0, limit);
  }
  if (entries.length === 0) return { entries };
  const first = entries[0].auditId;
  const last = entries[entries.length - 1].auditId;
  const page: MockAuditPage = { entries };
  if (matches.some((r) => r.auditId < last)) page.nextBeforeId = last;
  if (matches.some((r) => r.auditId > first)) page.prevAfterId = first;
  return page;
}
// end of audit paging mock

// mockRoutingDecisions is the demo-parity data for the Requests page's
// per-row "explain" panel, keyed by request id. Component values are chosen
// to sum exactly to score, matching the real invariant the live endpoint
// guarantees (sum(components) === score).
const mockRoutingDecisions: Record<string, RoutingDecision> = {
  'req-a1b2c3d4e5f6': {
    node: 'gpu-node-01',
    reason: 'score_based',
    detail: 'score_based on node gpu-node-01',
    score: 78.5,
    components: [
      { name: 'warm_model_resident', raw: 1, weight: 50, value: 50, phase: 'locality' },
      { name: 'free_vram_headroom', raw: 0.4, weight: 20, value: 8, phase: 'locality' },
      { name: 'inverse_queue_depth', raw: 1, weight: 15, value: 15, phase: 'predicted_performance' },
      { name: 'node_health', raw: 1, weight: 10, value: 10, phase: 'reliability' },
      { name: 'success_rate', raw: 1, weight: 5, value: 5, phase: 'reliability' },
      { name: 'cooldown_penalty', raw: 0, weight: -50, value: 0, phase: 'reliability' },
      { name: 'stale_telemetry_penalty', raw: 0, weight: -50, value: -9.5, phase: 'reliability' },
    ],
    excluded: [
      { node: 'gpu-node-04', reason: 'unhealthy' },
      { node: 'gpu-node-05', reason: 'over_capacity' },
    ],
  },
  'req-b2c3d4e5f6a1': {
    node: 'gpu-node-02',
    reason: 'session_affinity',
    detail: 'sticky to node gpu-node-02',
  },
  'req-c3d4e5f6a1b2': {
    node: 'gpu-node-02',
    reason: 'pinned_warm',
    detail: 'pinned+warm on node gpu-node-02',
  },
  'req-d4e5f6a1b2c3': {
    node: 'cloud:openai',
    reason: 'no_node_serves_model',
    detail: 'No local node serves this model, so it went to cloud without queueing.',
    noRoute: 'no_node_serves_model',
  },
  'req-0a1b2c3d4e5f': {
    node: 'cloud:openai',
    reason: 'saturated_sla_expired',
    detail: 'Local nodes were busy for longer than the overflow SLA, so it went to cloud.',
    noRoute: 'at_capacity_healthy',
    excluded: [
      { node: 'gpu-node-01', reason: 'over_capacity' },
      { node: 'gpu-node-02', reason: 'over_capacity' },
    ],
  },
  'req-1b2c3d4e5f0a': {
    node: 'cloud:openai',
    reason: 'queue_timeout_cloud',
    detail: 'No local node became free within the queue timeout, so it went to cloud.',
    noRoute: 'at_capacity_healthy',
    excluded: [{ node: 'gpu-node-02', reason: 'over_capacity' }],
  },
  'req-2c3d4e5f0a1b': {
    node: 'cloud:openai',
    reason: 'queue_full_cloud',
    detail: 'The local queue was full or disabled, so it went to cloud.',
    noRoute: 'at_capacity_healthy',
    excluded: [{ node: 'gpu-node-01', reason: 'over_capacity' }],
  },
  'req-3d4e5f0a1b2c': {
    node: 'cloud:openai',
    reason: 'all_nodes_unavailable',
    detail: 'Every local node that could serve this model was down or draining, so it went to cloud without queueing.',
    noRoute: 'all_nodes_unavailable',
    excluded: [
      { node: 'gpu-node-02', reason: 'unhealthy' },
      { node: 'gpu-node-04', reason: 'draining' },
    ],
  },
  'req-4e5f0a1b2c3d': {
    node: 'cloud:openai',
    reason: 'local_upstream_failed',
    detail: 'The local node failed this request, so it went to cloud.',
    excluded: [{ node: 'gpu-node-03', reason: 'unhealthy' }],
  },
  'req-5f0a1b2c3d4e': {
    node: 'none',
    reason: 'local_only_blocked',
    detail: 'This key is local_only and no local node could serve the request, so it was refused and never sent to cloud.',
    noRoute: 'at_capacity_healthy',
    excluded: [{ node: 'gpu-node-01', reason: 'over_capacity' }],
  },
  'req-6a1b2c3d4e5f': {
    node: 'cloud:openai',
    reason: 'cloud_only_policy',
    detail: 'This model is on the cloud-only list, so local routing was skipped.',
  },
  'req-7b2c3d4e5f6a': {
    node: 'none',
    reason: 'cloud_only_policy',
    detail: 'The model is on the cloud-only list and the cloud spend cap is reached, so the request was refused and never run on a local node.',
  },
  'req-8c3d4e5f6a7b': {
    node: 'none',
    reason: 'cloud_only_list_unreadable',
    detail: 'The stored cloud-only models list could not be read, so this request was refused instead of risking a cloud-only model running on a local node.',
  },
  'req-9d4e5f6a7b8c': {
    node: 'none',
    reason: 'local_only_blocked',
    detail: 'The model is on the cloud-only list and this key is local_only, so the request was refused and never sent to cloud or a local node.',
  },
  'req-f6a1b2c3d4e5': {
    node: 'gpu-node-03',
    reason: 'score_based',
    detail: 'score_based on node gpu-node-03 (session affinity existed but target node unhealthy/draining/expired) (retry attempt 2 after node gpu-node-01 failed)',
    affinityLost: true,
    score: 62,
    components: [
      { name: 'warm_model_resident', raw: 1, weight: 50, value: 50, phase: 'locality' },
      { name: 'free_vram_headroom', raw: 0.3, weight: 20, value: 6, phase: 'locality' },
      { name: 'inverse_queue_depth', raw: 0.2, weight: 15, value: 3, phase: 'predicted_performance' },
      { name: 'node_health', raw: 0.2, weight: 10, value: 2, phase: 'reliability' },
      { name: 'success_rate', raw: 0.2, weight: 5, value: 1, phase: 'reliability' },
      { name: 'cooldown_penalty', raw: 0, weight: -50, value: 0, phase: 'reliability' },
      { name: 'stale_telemetry_penalty', raw: 0, weight: -50, value: 0, phase: 'reliability' },
    ],
    excluded: [
      { node: 'gpu-node-01', reason: 'unhealthy' },
      { node: 'gpu-node-04', reason: 'draining' },
      { node: 'gpu-node-06', reason: 'ineligible_model' },
      { node: 'gpu-node-07', reason: 'replica_member_unreachable' },
      { node: 'gpu-node-08', reason: 'replica_worker' },
      { node: 'gpu-node-09', reason: 'replica_unresolved' },
      { node: 'gpu-node-10', reason: 'replica_unresolved' },
    ],
  },
};

// mockExplainForRequest simulates GET /admin/requests/{id}/explain for the
// static demo build - returns undefined for any request without a canned
// decision (mirrors the live 404 for requests predating this feature).
export function mockExplainForRequest(id: string): RoutingDecision | undefined {
  return mockRoutingDecisions[id];
}

function makeHourKey(hoursAgo: number): string {
  const d = new Date(Date.now() - hoursAgo * 3600000);
  const y = d.getUTCFullYear();
  const mo = String(d.getUTCMonth() + 1).padStart(2, '0');
  const day = String(d.getUTCDate()).padStart(2, '0');
  const h = String(d.getUTCHours()).padStart(2, '0');
  return `${y}-${mo}-${day}T${h}`;
}

// Deterministic hourly pattern: 80-person engineering org with 8-model fleet, clear work-day peaks
// 24 entries, index 0 = 23h ago, index 23 = current hour
// Cloud overflow only during peak hours when all 5 local nodes are saturated
const _hourlyLocal = [51, 43, 38, 42, 56, 74, 119, 194, 300, 420, 481, 458, 385, 266, 329, 427, 448, 385, 266, 180, 150, 117, 126, 105];
const _hourlyCloud = [ 1,  0,  0,  1,  0,  1,   2,   6,  10,  16,  19,  17,  12,   8,  11,  18,  21,  13,   8,   6,   4,   2,   4,  2];

// Deterministic generation rates (tokens/sec) per hour; hours 2 and 3 are quiet
// with no generation timing recorded (duration 0, rate 0 = unmeasured).
const _hourlyTps =   [52.4, 48.1,  0,  0, 55.2, 57.9, 61.3, 58.6, 49.7, 44.2, 42.8, 46.5, 51.0, 54.3, 56.8, 53.1, 47.9, 45.6, 50.2, 59.4, 62.7, 64.1, 60.5, 56.2];
const _hourlyGenMs = [310000, 262000, 0, 0, 340000, 365000, 488000, 702000, 905000, 1010000, 1140000, 1080000, 880000, 640000, 760000, 925000, 990000, 870000, 640000, 470000, 390000, 310000, 335000, 280000];

export const mockAnalytics: Analytics = {
  local_requests: mockSavings.local_requests,
  cloud_requests: mockSavings.cloud_requests,
  total_saved_usd: mockSavings.saved_usd,
  total_spent_usd: mockSavings.cloud_spent_usd,
  // Relative on purpose so the demo always shows a recent restart.
  since: mockSavings.since,
  hourly: Array.from({ length: 24 }, (_, i) => ({
    hour: makeHourKey(23 - i),
    local: _hourlyLocal[i],
    cloud: _hourlyCloud[i],
    saved_usd: parseFloat((_hourlyLocal[i] * 0.01).toFixed(4)),
    spent_usd: parseFloat((_hourlyCloud[i] * 0.01).toFixed(4)),
    ...(_hourlyGenMs[i] > 0
      ? { tokens: Math.round(_hourlyTps[i] * (_hourlyGenMs[i] / 1000)), gen_duration_ms: _hourlyGenMs[i], tokens_per_sec: _hourlyTps[i] }
      : { tokens: 0, gen_duration_ms: 0, tokens_per_sec: 0 }),
  })),
  by_model: [
    { model: 'deepseek-r1:7b',    local: 3660, cloud: 120, saved_usd: 36.60 },
    { model: 'llama3.3:8b',       local: 2610, cloud:  84, saved_usd: 26.10 },
    { model: 'qwen3:8b',          local: 1864, cloud:  64, saved_usd: 18.64 },
    { model: 'qwen2.5:14b',       local: 1040, cloud:  36, saved_usd: 10.40 },
    { model: 'llama3.3:70b',      local:  430, cloud:  16, saved_usd: 12.90 },
    { model: 'qwen2.5-coder:14b', local:  296, cloud:  12, saved_usd:  2.96 },
    { model: 'gemma4:12b',        local:  624, cloud:  24, saved_usd:  6.24 },
    { model: 'mistral:7b',        local:  406, cloud:  16, saved_usd:  4.06 },
  ],
};

// Mock spill_counters rows: one local_only key ("Data Platform")
// showing its policy actively blocking spill attempts, plus normal
// local/cloud rows for a key without the policy set.
export const mockSpillCounters: SpillCounterRow[] = [
  { key_name: 'Engineering Team', served_by: 'local', requests: 5312 },
  { key_name: 'Engineering Team', served_by: 'openai-gpt4o', requests: 142 },
  { key_name: 'Data Platform', served_by: 'local', requests: 3890 },
  { key_name: 'Data Platform', served_by: 'blocked', requests: 27 },
];

// Mock system info: single RTX 4090 node, 64 GB RAM, 24 cores
export const mockSystemInfo: SystemInfo = {
  cpu_cores: 24,
  os: 'linux',
  arch: 'x86_64',
  ram_total_mb: 65536,
  ram_free_mb: 40960,
  gpus: [
    {
      name: 'NVIDIA RTX 4090',
      url: 'http://localhost:11434',
      vram_total_mb: 24576,
      vram_free_mb: 10240,
      vram_source: 'nvidia-smi',
      temperature_c: 58,
      power_draw_w: 210,
      healthy: true,
    },
  ],
};

// Mock ModelCatalogResponse for ModelAdvisor demo mode
// Demo node: NVIDIA RTX 4090 24GB, 10240MB free (14336MB in use - llama3.3:8b + deepseek-r1:7b loaded)
// Fit logic: green = fits free VRAM (<10240MB), yellow = fits total VRAM (needs eviction, <24576MB), red = too large
const mockModelCatalogBase: ModelCatalogResponse = {
  catalog: [
    {
      name: 'deepseek-r1:7b',
      display_name: 'DeepSeek R1 7B',
      description: 'DeepSeek\'s open reasoning model with chain-of-thought. Rivals GPT-4o on benchmarks at zero API cost.',
      param_count: '7B',
      categories: ['reasoning', 'chat', 'coding'],
      popular: true,
      rank: 1,
      variants: [
        { tag: 'deepseek-r1:7b', quantization: 'Q4_K_M', vram_est_mb: 5000, size_mb: 4200, recommended: true },
        { tag: 'deepseek-r1:7b-q2_k', quantization: 'Q2_K', vram_est_mb: 3100, size_mb: 2600, recommended: false },
        { tag: 'deepseek-r1:7b-fp16', quantization: 'F16', vram_est_mb: 14400, size_mb: 14000, recommended: false },
      ],
    },
    {
      name: 'llama3.3:8b',
      display_name: 'Llama 3.3 8B',
      description: 'Meta\'s flagship small model. Most-pulled model on Ollama with 116M downloads. Excellent general-purpose workhorse.',
      param_count: '8B',
      categories: ['chat', 'coding', 'general'],
      popular: true,
      rank: 2,
      variants: [
        { tag: 'llama3.3:8b', quantization: 'Q4_K_M', vram_est_mb: 5500, size_mb: 4700, recommended: true },
        { tag: 'llama3.3:8b-q2_k', quantization: 'Q2_K', vram_est_mb: 3400, size_mb: 2900, recommended: false },
        { tag: 'llama3.3:8b-fp16', quantization: 'F16', vram_est_mb: 16000, size_mb: 15500, recommended: false },
      ],
    },
    {
      name: 'qwen3:8b',
      display_name: 'Qwen3 8B',
      description: 'Alibaba\'s latest Qwen3 with hybrid thinking mode. Switch between fast answers and deep reasoning in the same model.',
      param_count: '8B',
      categories: ['chat', 'reasoning', 'coding'],
      popular: true,
      rank: 3,
      variants: [
        { tag: 'qwen3:8b', quantization: 'Q4_K_M', vram_est_mb: 5200, size_mb: 4500, recommended: true },
        { tag: 'qwen3:8b-q2_k', quantization: 'Q2_K', vram_est_mb: 3200, size_mb: 2700, recommended: false },
        { tag: 'qwen3:8b-fp16', quantization: 'F16', vram_est_mb: 16384, size_mb: 15800, recommended: false },
      ],
    },
    {
      name: 'gemma4:12b',
      display_name: 'Gemma 4 12B',
      description: 'Google\'s newest Gemma 4 with vision, tool use, and reasoning. 14.8M pulls and growing fast - released weeks ago.',
      param_count: '12B',
      categories: ['chat', 'vision', 'reasoning'],
      popular: true,
      rank: 4,
      variants: [
        { tag: 'gemma4:12b', quantization: 'Q4_K_M', vram_est_mb: 7800, size_mb: 6800, recommended: true },
        { tag: 'gemma4:12b-fp16', quantization: 'F16', vram_est_mb: 24000, size_mb: 23500, recommended: false },
      ],
    },
    {
      name: 'llama3.2:3b',
      display_name: 'Llama 3.2 3B',
      description: 'Meta\'s compact Llama 3.2. Best choice for edge deployments and low-VRAM GPUs.',
      param_count: '3B',
      categories: ['chat', 'general'],
      popular: true,
      rank: 5,
      variants: [
        { tag: 'llama3.2:3b', quantization: 'Q4_K_M', vram_est_mb: 2200, size_mb: 1800, recommended: true },
        { tag: 'llama3.2:3b-fp16', quantization: 'F16', vram_est_mb: 6400, size_mb: 6200, recommended: false },
      ],
    },
    {
      name: 'qwen2.5:14b',
      display_name: 'Qwen 2.5 14B',
      description: 'Qwen 2.5 14B with 128K context window and strong multilingual support. Popular for enterprise workloads.',
      param_count: '14B',
      categories: ['chat', 'coding'],
      popular: true,
      rank: 6,
      variants: [
        { tag: 'qwen2.5:14b', quantization: 'Q4_K_M', vram_est_mb: 9000, size_mb: 7800, recommended: true },
        { tag: 'qwen2.5:14b-fp16', quantization: 'F16', vram_est_mb: 28000, size_mb: 27500, recommended: false },
      ],
    },
    {
      name: 'mistral:7b',
      display_name: 'Mistral 7B',
      description: 'Fast and capable 7B from Mistral AI. 30M pulls and battle-tested in production.',
      param_count: '7B',
      categories: ['chat', 'coding', 'general'],
      popular: true,
      rank: 7,
      variants: [
        { tag: 'mistral:7b', quantization: 'Q4_K_M', vram_est_mb: 4800, size_mb: 4100, recommended: true },
        { tag: 'mistral:7b-fp16', quantization: 'F16', vram_est_mb: 14400, size_mb: 14000, recommended: false },
      ],
    },
    {
      name: 'gemma2:9b',
      display_name: 'Gemma 2 9B',
      description: 'Google\'s Gemma 2 9B, strong at instruction following and structured output.',
      param_count: '9B',
      categories: ['chat', 'general'],
      popular: false,
      rank: 8,
      variants: [
        { tag: 'gemma2:9b', quantization: 'Q4_K_M', vram_est_mb: 6200, size_mb: 5400, recommended: true },
        { tag: 'gemma2:9b-fp16', quantization: 'F16', vram_est_mb: 18000, size_mb: 17500, recommended: false },
      ],
    },
    {
      name: 'deepseek-r1:32b',
      display_name: 'DeepSeek R1 32B',
      description: 'Large R1 distill. Strong math and reasoning on a single big GPU.',
      param_count: '32B',
      categories: ['reasoning'],
      popular: false,
      rank: 9,
      variants: [
        { tag: 'deepseek-r1:32b', quantization: 'Q4_K_M', vram_est_mb: 21504, size_mb: 19800, recommended: true },
      ],
    },
    {
      name: 'llama3.3:70b',
      display_name: 'Llama 3.3 70B',
      description: 'Latest 70B Llama. Needs datacenter-class VRAM.',
      param_count: '70B',
      categories: ['chat', 'reasoning'],
      popular: false,
      rank: 10,
      variants: [
        { tag: 'llama3.3:70b', quantization: 'Q4_K_M', vram_est_mb: 40960, size_mb: 42000, recommended: true },
        { tag: 'llama3.3:70b-q2_k', quantization: 'Q2_K', vram_est_mb: 27500, size_mb: 26000, recommended: false },
      ],
    },
    {
      name: 'deepseek-r1:70b',
      display_name: 'DeepSeek R1 70B',
      description: 'Largest R1 distill. Frontier-class reasoning, needs datacenter-class VRAM.',
      param_count: '70B',
      categories: ['reasoning'],
      popular: false,
      rank: 11,
      variants: [
        { tag: 'deepseek-r1:70b', quantization: 'Q4_K_M', vram_est_mb: 43000, size_mb: 42000, recommended: true },
      ],
    },
  ],
  nodes: [
    {
      name: 'gpu-node-01',
      url: 'http://localhost:11434',
      runtime: 'ollama',
      vram_free_bytes: 10 * 1024 * 1024 * 1024,
      vram_total_bytes: 24 * 1024 * 1024 * 1024,
      vram_used_bytes: 14 * 1024 * 1024 * 1024,
      vram_source: 'nvidia-smi',
      disk_free_gb: 420,
      disk_total_gb: 2000,
      disk_known: true,
      models: [],
    },
    {
      name: 'gpu-node-02',
      url: 'http://10.0.1.20:8000',
      runtime: 'vllm',
      vram_free_bytes: 40 * 1024 * 1024 * 1024,
      vram_total_bytes: 80 * 1024 * 1024 * 1024,
      vram_used_bytes: 40 * 1024 * 1024 * 1024,
      vram_source: 'declared',
      disk_free_gb: 1200,
      disk_total_gb: 4000,
      disk_known: true,
      capabilities: ['status', 'models.pull', 'models.list', 'runtime.health_check'],
      // Declared-vs-detected GPU gap: a "declared" whole-node total with no per-device
      // breakdown - the demo's example of the disclosure banner.
      gpu_count_unknown: true,
      models: [],
    },
    {
      name: 'gpu-node-03',
      url: 'http://10.0.1.21:8080',
      runtime: 'tgi',
      vram_free_bytes: 18 * 1024 * 1024 * 1024,
      vram_total_bytes: 24 * 1024 * 1024 * 1024,
      vram_used_bytes: 6 * 1024 * 1024 * 1024,
      vram_source: 'declared',
      disk_free_gb: 15,
      disk_total_gb: 2000,
      disk_known: true,
      capabilities: ['status', 'models.pull', 'models.list', 'runtime.health_check'],
      gpu_count_unknown: true,
      models: [],
    },
    {
      name: 'gpu-node-04',
      url: 'http://10.0.1.22:8080',
      runtime: 'llamacpp',
      vram_free_bytes: 40 * 1024 * 1024 * 1024,
      vram_total_bytes: 48 * 1024 * 1024 * 1024,
      vram_used_bytes: 8 * 1024 * 1024 * 1024,
      vram_source: 'declared',
      disk_free_gb: 0,
      disk_total_gb: 0,
      disk_known: false,
      capabilities: ['status', 'models.pull', 'models.list', 'runtime.health_check'],
      // Two local GPUs - llama.cpp shards a model across both, so the fit
      // verdict is sized against their combined 48GB, not one card's 24GB.
      gpu_count: 2,
      vram_fit_basis: 'combined',
      models: [],
    },
    {
      name: 'gpu-node-05',
      url: 'http://10.0.1.23:8080',
      runtime: 'mlx',
      vram_free_bytes: 105 * 1024 * 1024 * 1024,
      vram_total_bytes: 128 * 1024 * 1024 * 1024,
      vram_used_bytes: 23 * 1024 * 1024 * 1024,
      vram_source: 'declared',
      disk_free_gb: 900,
      disk_total_gb: 2000,
      disk_known: true,
      capabilities: ['status', 'models.pull', 'models.list', 'runtime.health_check'],
      models: [],
    },
  ],
};

interface PickCandidate {
  tag: string; quantization: string; vram_est_mb: number; size_mb: number;
  fit: string; disk_fit: string; recommended?: boolean;
}

// pickQuant mirrors the server's pick rule so demo data never stores a pick:
// catalog-recommended variant if it fits comfortably, else the largest that
// fits comfortably, else the recommended / largest tight one, else a reason.
export function pickQuant(cands: PickCandidate[]): QuantRecommendation {
  const usable = (c: PickCandidate, fit: string) =>
    c.fit === fit && c.disk_fit !== 'insufficient' && c.vram_est_mb > 0;
  const none = (reason: QuantRecommendation['reason'], closest_tag?: string): QuantRecommendation =>
    ({ picked: false, tag: '', quantization: '', vram_est_mb: 0, size_mb: 0, fit: 'unknown', tight: false, reason, closest_tag });
  if (cands.length === 0) return none('no_variants');
  for (const fit of ['green', 'yellow'] as const) {
    const pool = cands.filter(c => usable(c, fit));
    const best = pool.find(c => c.recommended) ?? pool.reduce<PickCandidate | undefined>((a, c) => (!a || c.vram_est_mb > a.vram_est_mb ? c : a), undefined);
    if (best) {
      return { picked: true, tag: best.tag, quantization: best.quantization, vram_est_mb: best.vram_est_mb, size_mb: best.size_mb, fit, tight: fit === 'yellow' };
    }
  }
  if (cands.every(c => c.fit === 'incompatible')) return none('incompatible_runtime');
  if (cands.some(c => (c.fit === 'green' || c.fit === 'yellow') && c.vram_est_mb > 0) &&
      cands.filter(c => (c.fit === 'green' || c.fit === 'yellow') && c.vram_est_mb > 0).every(c => c.disk_fit === 'insufficient')) {
    return none('disk_insufficient');
  }
  const red = cands.filter(c => c.fit === 'red' && c.vram_est_mb > 0);
  if (cands.some(c => c.fit === 'red')) {
    return none('too_large', red.reduce<PickCandidate | undefined>((a, c) => (!a || c.vram_est_mb < a.vram_est_mb ? c : a), undefined)?.tag);
  }
  return none('vram_unknown');
}

// Demo nodes get per-model fit derived from their own VRAM/disk/runtime, the
// same way the server classifies it (total VRAM, 85% comfortable margin), so
// the demo list always agrees with the pick rule above.
const MOCK_DOWNLOADED: Record<string, string[]> = { 'gpu-node-01': ['llama3.3:8b', 'deepseek-r1:7b'] };

// Hugging Face equivalents a vLLM or TGI node offers instead of the Ollama
// variants: one full-precision repo per mapped model, size in MiB typed from
// the repo (0 = not curated yet, shown as "-"). Mirrors the server's static
// table for the demo's models; qwen3:8b stands in for a model added to the
// table before its size is known. Fit uses the server rule: the largest single
// GPU, safetensors weights x1.2 plus an 8192-token context at 0.2 MiB per token.
// Keep in sync with the server table (internal/admin/catalog_hf.go): same repos,
// sizes, dtype and fit rule.
const MOCK_HF_REPOS: Record<string, { repo: string; size_mb: number; quantization: string }> = {
  'deepseek-r1:7b': { repo: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-7B', size_mb: 14525, quantization: 'BF16' },
  'qwen2.5:14b': { repo: 'Qwen/Qwen2.5-14B-Instruct', size_mb: 28171, quantization: 'BF16' },
  'deepseek-r1:32b': { repo: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-32B', size_mb: 62492, quantization: 'BF16' },
  'deepseek-r1:70b': { repo: 'deepseek-ai/DeepSeek-R1-Distill-Llama-70B', size_mb: 134570, quantization: 'BF16' },
  'qwen3:8b': { repo: 'Qwen/Qwen3-8B', size_mb: 0, quantization: 'BF16' },
};

function mockNodeModels(base: ModelCatalogResponse, node: ModelCatalogResponse['nodes'][number]) {
  const total = node.vram_total_bytes / (1024 * 1024);
  const downloadOnly = node.runtime === 'vllm' || node.runtime === 'tgi';
  return base.catalog.map(cm => {
    const hf = downloadOnly ? MOCK_HF_REPOS[cm.name] : undefined;
    const source = hf
      ? [{ tag: hf.repo, quantization: hf.quantization, size_mb: hf.size_mb, recommended: true,
          vram_est_mb: hf.size_mb > 0 ? Math.floor(hf.size_mb * 1.2 + 8192 * 0.2) : 0 }]
      : cm.variants;
    const variants = source.map(v => {
      // A size of 0 is unknown: never classified, or it would read as a green 0.
      const fit = hf ? (v.size_mb === 0 ? 'unknown' : v.vram_est_mb <= total * 0.85 ? 'green' : v.vram_est_mb <= total ? 'yellow' : 'red')
        : node.runtime && node.runtime !== 'ollama' ? 'incompatible'
        : v.vram_est_mb <= total * 0.85 ? 'green' : v.vram_est_mb <= total ? 'yellow' : 'red';
      // A Hugging Face row with no curated size has no number to compare: unknown, never ok.
      const disk_fit = !node.disk_known || (hf && v.size_mb === 0) ? 'unknown' : v.size_mb / 1024 > node.disk_free_gb ? 'insufficient' : 'ok';
      return { ...v, fit, disk_fit } as typeof v & { fit: any; disk_fit: any };
    });
    return {
      ...cm,
      variants,
      downloaded: (MOCK_DOWNLOADED[node.name] ?? []).includes(cm.name),
      recommendation: pickQuant(variants),
    };
  });
}

export const mockModelCatalogResponse: ModelCatalogResponse = {
  ...mockModelCatalogBase,
  // The advisor lists exactly the fleet: one entry per mockGPUNodes record, so
  // the node count here always matches the GPU nodes page. Nodes with a
  // hand-tuned entry above keep its URL, disk and capability fields; the rest
  // get a plain entry. GPU model, runtime and VRAM figures always come from
  // the shared node record.
  nodes: mockGPUNodes.map(rec => {
    const tuned = mockModelCatalogBase.nodes.find(b => b.name === rec.name);
    const base: CatalogNodeEntry = tuned ?? {
      name: rec.name,
      url: `http://${rec.host}:11434`,
      vram_free_bytes: 0,
      vram_total_bytes: 0,
      vram_source: rec.vramSource === "nvidia" ? "nvidia-smi" : rec.vramSource === "none" ? "unknown" : rec.vramSource,
      disk_free_gb: 1000,
      disk_total_gb: 2000,
      disk_known: true,
      models: [],
    };
    const n: CatalogNodeEntry = {
      ...base,
      runtime: rec.runtime,
      vram_total_bytes: rec.vramTotalMB * 1024 * 1024,
      vram_used_bytes: rec.vramUsedMB * 1024 * 1024,
      vram_free_bytes: Math.max(0, rec.vramTotalMB - rec.vramUsedMB) * 1024 * 1024,
    };
    return { ...n, models: mockNodeModels(mockModelCatalogBase, n) };
  }),
};


// What a vLLM, TGI or MLX node browses instead of GGUF repos: the same model
// families as the GGUF list, as full-precision safetensors repos. Each repo is a
// single variant (the server loads the whole repo as one unit), sized in MiB from
// the repo's BF16 weights. The four repos in MOCK_HF_REPOS take their size from
// there so the "What fits" table and this list never disagree. Spread on purpose
// across a 24 GB node: fits, tight, too large, a model whose declared context is
// below the slider's range, and one repo that does not fit the node's disk.
interface SafetensorsRepo {
  id: string; downloads: number; likes: number; tags: string[]; lastModified: string;
  pipeline_tag: string; size_mb: number;
  // Declared max context from the repo's config.json (derived), or absent (estimated).
  declared_max_context?: number;
  // Demo-only: a node disk reading small enough to show the No Disk Space state.
  disk_free_gb?: number;
}

const repoSize = (repo: string) => Object.values(MOCK_HF_REPOS).find(r => r.repo === repo)?.size_mb ?? 0;

const MOCK_SAFETENSORS_REPOS: SafetensorsRepo[] = [
  { id: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-7B', downloads: 410000, likes: 2100, tags: ['text-generation', 'safetensors', 'deepseek', 'reasoning'], lastModified: '2026-06-18T09:15:00Z', pipeline_tag: 'text-generation', size_mb: repoSize('deepseek-ai/DeepSeek-R1-Distill-Qwen-7B'), declared_max_context: 131072 },
  { id: 'deepseek-ai/DeepSeek-R1-Distill-Llama-8B', downloads: 362000, likes: 2140, tags: ['text-generation', 'safetensors', 'deepseek', 'reasoning'], lastModified: '2026-06-19T07:45:00Z', pipeline_tag: 'text-generation', size_mb: 15316, declared_max_context: 131072 },
  { id: 'meta-llama/Llama-3.2-3B-Instruct', downloads: 1450000, likes: 1620, tags: ['text-generation', 'safetensors', 'llama-3.2', 'conversational'], lastModified: '2026-06-15T18:30:00Z', pipeline_tag: 'text-generation', size_mb: 6131, declared_max_context: 131072 },
  { id: 'meta-llama/Llama-3.2-1B-Instruct', downloads: 980000, likes: 1180, tags: ['text-generation', 'safetensors', 'llama-3.2', 'conversational'], lastModified: '2026-06-14T12:00:00Z', pipeline_tag: 'text-generation', size_mb: 2357, declared_max_context: 131072 },
  { id: 'Qwen/Qwen2.5-Coder-7B-Instruct', downloads: 520000, likes: 1205, tags: ['text-generation', 'safetensors', 'qwen', 'coding'], lastModified: '2026-06-16T10:20:00Z', pipeline_tag: 'text-generation', size_mb: 14500, declared_max_context: 32768 },
  { id: 'mistralai/Mistral-7B-Instruct-v0.3', downloads: 489000, likes: 1420, tags: ['text-generation', 'safetensors', 'mistral', 'general'], lastModified: '2026-06-08T08:30:00Z', pipeline_tag: 'text-generation', size_mb: 13825, declared_max_context: 32768 },
  { id: 'google/gemma-2-9b-it', downloads: 275000, likes: 930, tags: ['text-generation', 'safetensors', 'gemma', 'instruction'], lastModified: '2026-06-10T16:45:00Z', pipeline_tag: 'text-generation', size_mb: 17622, declared_max_context: 8192 },
  { id: 'google/gemma-2-2b-it', downloads: 310400, likes: 720, tags: ['text-generation', 'safetensors', 'gemma', 'edge'], lastModified: '2026-06-12T11:15:00Z', pipeline_tag: 'text-generation', size_mb: 4988, declared_max_context: 8192 },
  { id: 'microsoft/Phi-3.5-mini-instruct', downloads: 254100, likes: 812, tags: ['text-generation', 'safetensors', 'phi-3.5', 'lightweight'], lastModified: '2026-06-11T14:50:00Z', pipeline_tag: 'text-generation', size_mb: 7286, declared_max_context: 131072 },
  { id: 'Qwen/Qwen2.5-14B-Instruct', downloads: 348000, likes: 1790, tags: ['text-generation', 'safetensors', 'qwen', 'general'], lastModified: '2026-06-17T13:05:00Z', pipeline_tag: 'text-generation', size_mb: repoSize('Qwen/Qwen2.5-14B-Instruct'), declared_max_context: 32768 },
  { id: 'meta-llama/Llama-3.2-11B-Vision-Instruct', downloads: 167200, likes: 1098, tags: ['image-text-to-text', 'safetensors', 'llama-3.2', 'vision'], lastModified: '2026-06-17T15:20:00Z', pipeline_tag: 'image-text-to-text', size_mb: 20300, declared_max_context: 131072, disk_free_gb: 16 },
  { id: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-32B', downloads: 286000, likes: 1480, tags: ['text-generation', 'safetensors', 'deepseek', 'reasoning'], lastModified: '2026-06-18T11:40:00Z', pipeline_tag: 'text-generation', size_mb: repoSize('deepseek-ai/DeepSeek-R1-Distill-Qwen-32B') },
  { id: 'deepseek-ai/DeepSeek-R1-Distill-Llama-70B', downloads: 224000, likes: 1170, tags: ['text-generation', 'safetensors', 'deepseek', 'reasoning'], lastModified: '2026-06-18T12:10:00Z', pipeline_tag: 'text-generation', size_mb: repoSize('deepseek-ai/DeepSeek-R1-Distill-Llama-70B') },
];

export const mockHFSafetensorsModels = MOCK_SAFETENSORS_REPOS.map(
  ({ size_mb: _s, declared_max_context: _c, disk_free_gb: _d, ...model }) => model,
);

// The repo-details shape for a safetensors repo: one variant; vram_est_mb and fit
// are placeholders the panel recomputes from the slider and the node's GPU memory.
export function mockSafetensorsDetails(repoId: string) {
  const repo = MOCK_SAFETENSORS_REPOS.find(r => r.id === repoId);
  if (!repo) return undefined;
  return {
    id: repo.id,
    downloads: repo.downloads,
    likes: repo.likes,
    tags: repo.tags,
    last_modified: repo.lastModified,
    disk_free_gb: repo.disk_free_gb,
    variants: [{
      tag: repo.id, quantization: 'BF16', size_mb: repo.size_mb, vram_est_mb: 0, fit: 'unknown',
      recommended: true, downloaded: false,
      context_feasibility: repo.declared_max_context
        ? { confidence: 'derived', requested_ctx: 8192, declared_max_context: repo.declared_max_context, exceeds_declared_max: false }
        : { confidence: 'estimated', requested_ctx: 8192 },
    }],
  };
}

export const mockFavorites = [
  'bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF',
  'Qwen/Qwen2.5-Coder-7B-Instruct-GGUF',
];

// The demo's favourites for this page load. The Advisor is remounted on every
// visit, so the stars live here rather than in component state; a reload
// resets them like the rest of the demo data.
export const demoFavoriteIds = new Set<string>(mockFavorites);

export const mockHFModels = [
  {
    id: 'bartowski/Llama-3.2-3B-Instruct-GGUF',
    downloads: 124530,
    likes: 843,
    tags: ['text-generation', 'gguf', 'llama-3.2', 'conversational'],
    lastModified: '2026-06-15T18:30:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'bartowski/Llama-3.2-1B-Instruct-GGUF',
    downloads: 98450,
    likes: 612,
    tags: ['text-generation', 'gguf', 'llama-3.2', 'conversational'],
    lastModified: '2026-06-14T12:00:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF',
    downloads: 245000,
    likes: 1845,
    tags: ['text-generation', 'gguf', 'deepseek', 'reasoning'],
    lastModified: '2026-06-18T09:15:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'google/gemma-2-9b-it-GGUF',
    downloads: 75400,
    likes: 530,
    tags: ['text-generation', 'gguf', 'gemma', 'instruction'],
    lastModified: '2026-06-10T16:45:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'Qwen/Qwen2.5-Coder-7B-Instruct-GGUF',
    downloads: 145200,
    likes: 1205,
    tags: ['text-generation', 'gguf', 'qwen', 'coding'],
    lastModified: '2026-06-16T10:20:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'bartowski/Phi-3.5-mini-instruct-GGUF',
    downloads: 54100,
    likes: 412,
    tags: ['text-generation', 'gguf', 'phi-3.5', 'lightweight'],
    lastModified: '2026-06-11T14:50:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'bartowski/Mistral-7B-Instruct-v0.3-GGUF',
    downloads: 189000,
    likes: 1420,
    tags: ['text-generation', 'gguf', 'mistral', 'general'],
    lastModified: '2026-06-08T08:30:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'google/gemma-2-2b-it-GGUF',
    downloads: 110400,
    likes: 720,
    tags: ['text-generation', 'gguf', 'gemma', 'edge'],
    lastModified: '2026-06-12T11:15:00Z',
    pipeline_tag: 'text-generation'
  },
  {
    id: 'bartowski/Llama-3.2-11B-Vision-Instruct-GGUF',
    downloads: 67200,
    likes: 498,
    tags: ['image-text-to-text', 'gguf', 'llama-3.2', 'vision'],
    lastModified: '2026-06-17T15:20:00Z',
    pipeline_tag: 'image-text-to-text'
  },
  {
    id: 'bartowski/DeepSeek-R1-Distill-Llama-8B-GGUF',
    downloads: 320000,
    likes: 2140,
    tags: ['text-generation', 'gguf', 'deepseek', 'reasoning'],
    lastModified: '2026-06-19T07:45:00Z',
    pipeline_tag: 'text-generation'
  }
];

export const mockBenchmarkRuns: BenchmarkRun[] = [
  {
    id: 3, node: 'gpu-node-01', model: 'deepseek-r1:7b', n: 10,
    cold_p50_ms: 3840, cold_min_ms: 3510, cold_max_ms: 4220, cold_p95_ms: 4180, cold_p99_ms: 4220,
    warm_p50_ms: 112, warm_min_ms: 98, warm_max_ms: 141, warm_p95_ms: 138, warm_p99_ms: 141,
    cold_tpot_p50_ms: 28.4, warm_tpot_p50_ms: 19.1,
    speedup_x: 34.3,
    created_at: '2026-07-18T14:22:00Z',
  },
  {
    id: 2, node: 'gpu-node-03', model: 'qwen2.5-coder:14b', n: 10,
    cold_p50_ms: 5210, cold_min_ms: 4890, cold_max_ms: 5640, cold_p95_ms: 5590, cold_p99_ms: 5640,
    warm_p50_ms: 158, warm_min_ms: 130, warm_max_ms: 202, warm_p95_ms: 196, warm_p99_ms: 202,
    cold_tpot_p50_ms: 34.2, warm_tpot_p50_ms: 22.7,
    speedup_x: 33.0,
    created_at: '2026-07-16T09:05:00Z',
  },
  {
    id: 1, node: 'gpu-node-01', model: 'llama3.3:8b', n: 10,
    cold_p50_ms: 3120, cold_min_ms: 2900, cold_max_ms: 3480, cold_p95_ms: 3440, cold_p99_ms: 3480,
    warm_p50_ms: 96, warm_min_ms: 84, warm_max_ms: 120, warm_p95_ms: 117, warm_p99_ms: 120,
    // Demonstrates the honest-absence case: this run's responses were too
    // short (fewer than 2 output tokens per sample) to derive a real TPOT.
    cold_tpot_p50_ms: null, warm_tpot_p50_ms: null,
    speedup_x: 32.5,
    created_at: '2026-07-14T11:47:00Z',
  },
];

// Benchmark runs finished during this visit, newest first, shown ahead of the
// seeded history so a completed run lands in History.
let mockBenchmarkDone: readonly BenchmarkRun[] = [];

export function recordMockBenchmark(run: BenchmarkRun): void {
  const nextId = Math.max(0, ...mockBenchmarkRuns.map(r => r.id), ...mockBenchmarkDone.map(r => r.id)) + 1;
  mockBenchmarkDone = [{ ...run, id: nextId }, ...mockBenchmarkDone];
}

export function getMockBenchmarkRuns(): BenchmarkRun[] {
  return [...mockBenchmarkDone, ...mockBenchmarkRuns];
}

export const mockHFRepoDetails: Record<string, any> = {
  'bartowski/Llama-3.2-3B-Instruct-GGUF': {
    id: 'bartowski/Llama-3.2-3B-Instruct-GGUF',
    downloads: 124530,
    likes: 843,
    tags: ['text-generation', 'gguf', 'llama-3.2', 'conversational'],
    last_modified: '2026-06-15T18:30:00Z',
    variants: [
      // context_feasibility demonstrates the Derived path (this variant is
      // shown as already downloaded, so a demo /api/show-equivalent fact set
      // is plausible) - the other repos below are left without this field to
      // keep this demo-data change scoped to demonstrating the feature, not
      // rewriting every mock entry (the field is optional; ContextFeasibilityNote
      // renders nothing when it's absent).
      { tag: 'hf.co/bartowski/Llama-3.2-3B-Instruct-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 2800, size_mb: 2020, recommended: true, fit: 'green', downloaded: false,
        context_feasibility: { confidence: 'derived', requested_ctx: 8192, declared_max_context: 131072, exceeds_declared_max: false } },
      { tag: 'hf.co/bartowski/Llama-3.2-3B-Instruct-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 4200, size_mb: 3200, recommended: false, fit: 'green', downloaded: false,
        context_feasibility: { confidence: 'derived', requested_ctx: 8192, declared_max_context: 131072, exceeds_declared_max: false } },
      { tag: 'hf.co/bartowski/Llama-3.2-3B-Instruct-GGUF:F16', quantization: 'F16', vram_est_mb: 7500, size_mb: 6100, recommended: false, fit: 'yellow', downloaded: false,
        context_feasibility: { confidence: 'derived', requested_ctx: 32768, declared_max_context: 131072, exceeds_declared_max: false, kv_cache_est_mb: 512, limiting_factor: 'kv_cache', recommended_ctx: 16384 } }
    ]
  },
  'bartowski/Llama-3.2-1B-Instruct-GGUF': {
    id: 'bartowski/Llama-3.2-1B-Instruct-GGUF',
    downloads: 98450,
    likes: 612,
    tags: ['text-generation', 'gguf', 'llama-3.2', 'conversational'],
    last_modified: '2026-06-14T12:00:00Z',
    variants: [
      { tag: 'hf.co/bartowski/Llama-3.2-1B-Instruct-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 1300, size_mb: 1100, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/Llama-3.2-1B-Instruct-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 2100, size_mb: 1800, recommended: false, fit: 'green', downloaded: false }
    ]
  },
  'bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF': {
    id: 'bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF',
    downloads: 245000,
    likes: 1845,
    tags: ['text-generation', 'gguf', 'deepseek', 'reasoning'],
    last_modified: '2026-06-18T09:15:00Z',
    // Deliberately small for demo parity: demonstrates the hard-block
    // "No Disk Space" state on the Q8_0 variant (~8.3GB needed, 6GB free).
    disk_free_gb: 6,
    disk_total_gb: 500,
    disk_known: true,
    variants: [
      { tag: 'hf.co/bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 6200, size_mb: 4900, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/DeepSeek-R1-Distill-Qwen-8B-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 9500, size_mb: 8500, recommended: false, fit: 'yellow', downloaded: false }
    ]
  },
  'google/gemma-2-9b-it-GGUF': {
    id: 'google/gemma-2-9b-it-GGUF',
    downloads: 75400,
    likes: 530,
    tags: ['text-generation', 'gguf', 'gemma', 'instruction'],
    last_modified: '2026-06-10T16:45:00Z',
    variants: [
      // context_feasibility here demonstrates the Estimated fallback (no
      // config.json / not downloaded to any Ollama node) - contrast with the
      // Derived example above.
      { tag: 'hf.co/google/gemma-2-9b-it-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 7000, size_mb: 5800, recommended: true, fit: 'green', downloaded: false,
        context_feasibility: { confidence: 'estimated', requested_ctx: 8192 } },
      { tag: 'hf.co/google/gemma-2-9b-it-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 11000, size_mb: 9600, recommended: false, fit: 'yellow', downloaded: false,
        context_feasibility: { confidence: 'estimated', requested_ctx: 8192 } }
    ]
  },
  'Qwen/Qwen2.5-Coder-7B-Instruct-GGUF': {
    id: 'Qwen/Qwen2.5-Coder-7B-Instruct-GGUF',
    downloads: 145200,
    likes: 1205,
    tags: ['text-generation', 'gguf', 'qwen', 'coding'],
    last_modified: '2026-06-16T10:20:00Z',
    variants: [
      { tag: 'hf.co/Qwen/Qwen2.5-Coder-7B-Instruct-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 5200, size_mb: 4700, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/Qwen/Qwen2.5-Coder-7B-Instruct-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 8800, size_mb: 7900, recommended: false, fit: 'green', downloaded: false }
    ]
  },
  'bartowski/Phi-3.5-mini-instruct-GGUF': {
    id: 'bartowski/Phi-3.5-mini-instruct-GGUF',
    downloads: 54100,
    likes: 412,
    tags: ['text-generation', 'gguf', 'phi-3.5', 'lightweight'],
    last_modified: '2026-06-11T14:50:00Z',
    variants: [
      { tag: 'hf.co/bartowski/Phi-3.5-mini-instruct-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 2900, size_mb: 2200, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/Phi-3.5-mini-instruct-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 4500, size_mb: 3800, recommended: false, fit: 'green', downloaded: false }
    ]
  },
  'bartowski/Mistral-7B-Instruct-v0.3-GGUF': {
    id: 'bartowski/Mistral-7B-Instruct-v0.3-GGUF',
    downloads: 189000,
    likes: 1420,
    tags: ['text-generation', 'gguf', 'mistral', 'general'],
    last_modified: '2026-06-08T08:30:00Z',
    variants: [
      { tag: 'hf.co/bartowski/Mistral-7B-Instruct-v0.3-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 5100, size_mb: 4400, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/Mistral-7B-Instruct-v0.3-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 8500, size_mb: 7600, recommended: false, fit: 'green', downloaded: false }
    ]
  },
  'google/gemma-2-2b-it-GGUF': {
    id: 'google/gemma-2-2b-it-GGUF',
    downloads: 110400,
    likes: 720,
    tags: ['text-generation', 'gguf', 'gemma', 'edge'],
    last_modified: '2026-06-12T11:15:00Z',
    variants: [
      { tag: 'hf.co/google/gemma-2-2b-it-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 1800, size_mb: 1600, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/google/gemma-2-2b-it-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 3000, size_mb: 2700, recommended: false, fit: 'green', downloaded: false }
    ]
  },
  'bartowski/Llama-3.2-11B-Vision-Instruct-GGUF': {
    id: 'bartowski/Llama-3.2-11B-Vision-Instruct-GGUF',
    downloads: 67200,
    likes: 498,
    tags: ['image-text-to-text', 'gguf', 'llama-3.2', 'vision'],
    last_modified: '2026-06-17T15:20:00Z',
    variants: [
      { tag: 'hf.co/bartowski/Llama-3.2-11B-Vision-Instruct-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 7800, size_mb: 6900, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/Llama-3.2-11B-Vision-Instruct-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 12500, size_mb: 11400, recommended: false, fit: 'yellow', downloaded: false }
    ]
  },
  'bartowski/DeepSeek-R1-Distill-Llama-8B-GGUF': {
    id: 'bartowski/DeepSeek-R1-Distill-Llama-8B-GGUF',
    downloads: 320000,
    likes: 2140,
    tags: ['text-generation', 'gguf', 'deepseek', 'reasoning'],
    last_modified: '2026-06-19T07:45:00Z',
    variants: [
      { tag: 'hf.co/bartowski/DeepSeek-R1-Distill-Llama-8B-GGUF:Q4_K_M', quantization: 'Q4_K_M', vram_est_mb: 6100, size_mb: 4900, recommended: true, fit: 'green', downloaded: false },
      { tag: 'hf.co/bartowski/DeepSeek-R1-Distill-Llama-8B-GGUF:Q8_0', quantization: 'Q8_0', vram_est_mb: 9800, size_mb: 8500, recommended: false, fit: 'green', downloaded: false }
    ]
  }
};

// --- Model configuration overrides (demo) ---
// Plausible static profiles: a realistic MIX of some fields set, most left
// unconfigured - an all-fields-filled profile would look fabricated.
// Keyed by (model, node) - the same model name can carry a different
// profile per node/runtime it's resident on (see mockGPUNodes/mockModelCatalog
// above: gpu-node-01=ollama, gpu-node-02=vllm, gpu-node-03=tgi, gpu-node-04=llamacpp,
// gpu-node-05=mlx).
const mockModelConfigSeed: ModelConfig[] = [
  {
    model: 'llama3.3:8b',
    node: 'gpu-node-01',
    num_ctx: 4096,
    num_gpu: 999,
    repeat_penalty: 1.15,
    rpm: 120,
    system: 'You are a careful reasoning assistant. Think step by step before answering.',
  },
  // mistral:7b is resident on both a vLLM node and a TGI node - two separate
  // profiles, since load-time/engine params only ever apply on Ollama and
  // the two OpenAI-compatible runtimes support different extra fields.
  {
    model: 'mistral:7b',
    node: 'gpu-node-02',
    temperature: 0.7,
    top_p: 0.9,
    top_k: 40,
    ignore_eos: false,
    rpm: 200,
  },
  {
    model: 'mistral:7b',
    node: 'gpu-node-03',
    temperature: 0.65,
    max_tokens: 2048,
  },
  // phi3:medium is resident on gpu-node-04 (llama.cpp) - exercises the
  // llama.cpp-only sampling extras (mirostat, DRY).
  {
    model: 'phi3:medium',
    node: 'gpu-node-04',
    temperature: 0.7,
    mirostat: 2,
    mirostat_tau: 5,
    dry_multiplier: 0.8,
    dry_base: 1.75,
  },
];

function modelConfigKey(model: string, node: string): string {
  return `${model}@@${node}`;
}

// Mutable in-memory demo store so the config modal behaves realistically
// (save/reset) within a session; resets on reload, same lifecycle as
// api.ts's demoUsers roster.
let demoModelConfigs: Map<string, ModelConfig> | null = null;
function demoModelConfigStore(): Map<string, ModelConfig> {
  if (!demoModelConfigs) {
    demoModelConfigs = new Map(mockModelConfigSeed.map(c => [modelConfigKey(c.model, c.node), c]));
  }
  return demoModelConfigs;
}

export function getMockModelConfig(model: string, node: string): ModelConfig | null {
  return demoModelConfigStore().get(modelConfigKey(model, node)) ?? null;
}

export function setMockModelConfig(cfg: ModelConfig): ModelConfig {
  demoModelConfigStore().set(modelConfigKey(cfg.model, cfg.node), cfg);
  return cfg;
}

export function deleteMockModelConfig(model: string, node: string): void {
  demoModelConfigStore().delete(modelConfigKey(model, node));
}

// --- Model config capabilities (demo) ---
// Mirrors internal/store/model_config_capabilities.go's SupportedFieldsFor
// table so the offline/demo build filters fields the same way the real API
// does. Hardcoded here deliberately - this is the demo/offline path, not the
// real API contract (the live build always calls fetchModelConfigCapabilities).
const OPENAI_COMPAT_BASE_FIELDS = [
  'temperature', 'top_p', 'max_tokens', 'seed', 'stop',
  'presence_penalty', 'frequency_penalty', 'response_format',
];
// mlx_lm.server's documented /v1/chat/completions schema (SERVER.md) has no
// seed or response_format equivalent - excluded from its base set below.
const MLX_BASE_FIELDS = OPENAI_COMPAT_BASE_FIELDS.filter(
  (f) => f !== 'seed' && f !== 'response_format'
);
// Ollama-only, verified against Ollama's current api/types.go
// Options/Runner structs - flash_attention, offload_kv_cache_to_gpu,
// rope_frequency_base/scale, use_mlock, and tensor_parallelism removed:
// none are real per-request params in current Ollama.
const OLLAMA_LOAD_TIME_FIELDS = [
  'num_ctx', 'num_gpu', 'main_gpu', 'num_batch', 'num_thread', 'use_mmap', 'draft_num_predict', 'ttl',
];
// mirostat*/tfs_z removed: not in Ollama's current Options struct (tfs_z was
// removed from llama.cpp itself too, hence its ModelConfig field is gone
// entirely). mirostat* remain valid for llama.cpp only, listed below.
const OLLAMA_INFERENCE_FIELDS = [
  'top_k', 'min_p', 'typical_p', 'num_keep', 'repeat_penalty', 'repeat_last_n',
];

export function getMockModelConfigCapabilities(): Record<string, string[]> {
  // system is supported on every runtime: injectModelDefaults prepends it as
  // a leading system-role message on chat-shaped OpenAI-compatible requests.
  // template stays Ollama-only - it's Ollama's own model-file
  // prompt-templating mechanism, with no OpenAI-compatible equivalent.
  return {
    ollama: [...OPENAI_COMPAT_BASE_FIELDS, ...OLLAMA_LOAD_TIME_FIELDS, ...OLLAMA_INFERENCE_FIELDS, 'system', 'template', 'rpm', 'tpm'],
    vllm: [
      ...OPENAI_COMPAT_BASE_FIELDS,
      'top_k', 'min_p', 'repetition_penalty',
      'length_penalty', 'stop_token_ids', 'include_stop_str_in_output',
      'ignore_eos', 'min_tokens', 'skip_special_tokens', 'truncate_prompt_tokens',
      'system', 'rpm', 'tpm',
    ],
    tgi: [...OPENAI_COMPAT_BASE_FIELDS, 'system', 'rpm', 'tpm'],
    mlx: [
      ...MLX_BASE_FIELDS,
      'top_k', 'min_p', 'repetition_penalty', 'logit_bias',
      'system', 'rpm', 'tpm',
    ],
    llamacpp: [
      ...OPENAI_COMPAT_BASE_FIELDS,
      'repeat_penalty', 'repeat_last_n', 'typical_p', 'mirostat', 'mirostat_tau', 'mirostat_eta',
      'num_keep', 'logit_bias', 'n_probs', 'min_keep',
      'dry_multiplier', 'dry_base', 'dry_allowed_length', 'dry_penalty_last_n',
      'xtc_probability', 'xtc_threshold', 'ignore_eos',
      'system', 'rpm', 'tpm',
    ],
  };
}

// Demo parity for Activity unified feed: the live Activity page fetches
// via ui/src/lib/api.ts fetchSystemAudit DEMO + fetchPredictiveDecisions DEMO
// and merges client-side. This static slice is kept here as the honest
// source-of-truth snapshot for docs and for any future direct mock import,
// never rendered as measurements in production.
export const mockActivityEntries = [
  { time: new Date(Date.now() - 2 * 60_000).toISOString(), username: 'admin', action: 'drain_node', target: 'gpu-node-04', details: 'Drained: manual', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 5 * 60_000).toISOString(), username: 'dana.rao', action: 'unload_model', target: 'gpu-node-01', details: 'Model: gemma2:9b', source_ip: '192.168.1.12' },
  { time: new Date(Date.now() - 9 * 60_000).toISOString(), username: 'admin', action: 'runtime_restart', target: 'gpu-node-02', details: auditRuntimeUnitDetails('gpu-node-02'), source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 15 * 60_000).toISOString(), username: 'admin', action: 'add_node', target: 'gpu-node-07', details: auditAddNodeDetails('gpu-node-07'), source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 18 * 60_000).toISOString(), username: 'admin', action: 'enable_marbor_agent', target: '10.0.0.13', details: 'Port: 9200, Scheme: https', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 28 * 60_000).toISOString(), username: 'admin', action: 'undrain_node', target: 'gpu-node-04', details: '', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 45 * 60_000).toISOString(), username: 'admin', action: 'create_schedule', target: 'sched-1724170000000000000', details: 'Action: warmup, Node: gpu-node-01, At: 08:30, Models: [llama3.3:8b], Enabled: true', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 90 * 60_000).toISOString(), username: 'system', action: 'api_key_expiry_malformed', target: mockAPIKeys[5].name, details: 'The stored expiry for this API key is malformed, so the key is rejected until the expiry is corrected.', source_ip: '' },
  { time: new Date(Date.now() - 2 * 60 * 60_000).toISOString(), username: 'system', action: 'scheduled_warmup', target: 'gpu-node-01', details: 'Schedule sched-1724170000000000000: action=warmup node=gpu-node-01 models=[llama3.3:8b] status=ok', source_ip: '' },
  { time: new Date(Date.now() - 5 * 60 * 60_000).toISOString(), username: 'admin', action: 'patch_schedule', target: 'sched-1724170000000000000', details: 'Action: warmup, Node: gpu-node-01, At: 09:00, Models: [gemma2:9b], Enabled: true', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 26 * 60 * 60_000).toISOString(), username: 'admin', action: 'delete_schedule', target: 'sched-1724170000000000000', details: '', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 3 * 24 * 60 * 60_000).toISOString(), username: 'admin', action: 'update_settings', target: 'global', details: 'Timezone: UTC, PollInterval: 2000ms, DailyCap: 25, MonthlyCap: 500', source_ip: '10.0.0.5' },
  { time: new Date(Date.now() - 8 * 24 * 60 * 60_000).toISOString(), username: 'admin', action: 'patch_node', target: 'gpu-node-03', details: 'URLChanged: false, RuntimeChanged: true', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 15 * 24 * 60 * 60_000).toISOString(), username: 'system', action: 'scheduled_drain', target: 'gpu-node-03', details: 'Schedule sched-1724100000000000000: action=drain node=gpu-node-03 models=[] status=ok', source_ip: '' },
  { time: new Date(Date.now() - 20 * 24 * 60 * 60_000).toISOString(), username: 'sam.lee', action: 'pull_model', target: 'gpu-node-02', details: 'Model: mistral:7b', source_ip: '192.168.1.20' },
  { time: new Date(Date.now() - 1 * 60_000).toISOString(), username: 'admin', action: 'login_success', target: 'admin', details: '', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 12 * 60_000).toISOString(), username: 'Admin', action: 'login_success', target: 'Admin', details: '', source_ip: '192.168.1.7' },
  { time: new Date(Date.now() - 26 * 60_000).toISOString(), username: 'Admin', action: 'login_failure', target: 'Admin', details: '', source_ip: '203.0.113.9' },
  { time: new Date(Date.now() - 27 * 60_000).toISOString(), username: 'admin', action: 'login_failure', target: 'admin', details: '', source_ip: '203.0.113.9' },
  { time: new Date(Date.now() - 40 * 60_000).toISOString(), username: 'dana.rao', action: 'login_success', target: 'dana.rao', details: '', source_ip: '192.168.1.12' },
  { time: new Date(Date.now() - 160 * 60_000).toISOString(), username: 'admin', action: 'revoke_key', target: 'ci-bot', details: '', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 180 * 60_000).toISOString(), username: 'admin', action: 'add_key', target: 'marketing-team', details: 'RateLimit: 50, DailyLimit: 500, MonthlyLimit: 10000, DailyUsdCap: 50.00, MonthlyUsdCap: 200.00, Models: []', source_ip: '192.168.1.5' },
  { time: new Date(Date.now() - 10 * 24 * 60 * 60_000).toISOString(), username: 'admin', action: 'add_key', target: 'ci-bot', details: 'RateLimit: 1000', source_ip: '10.0.0.1' },
];



// --- Model aliases (demo) ---
// Static demo aliases, resolved against mockModelCatalog so the availability
// and shadow badges follow the same rules as the real API: a target counts as
// available only if the demo catalog lists it, and "shadows" means the alias
// name is itself a model in that catalog. Mutable per session, resets on
// reload, same lifecycle as the model-config demo store above.
const mockModelAliasSeed: Array<[string, string]> = [
  ['gpt-4', 'llama3.3:8b'],
  ['gpt-4o-mini', 'qwen2.5-coder:14b'],
  ['mistral:7b', 'llama3.3:8b'],
];

let demoModelAliases: Map<string, string> | null = null;
function demoModelAliasStore(): Map<string, string> {
  if (!demoModelAliases) demoModelAliases = new Map(mockModelAliasSeed);
  return demoModelAliases;
}

function mockAliasRow(alias: string, target: string): ModelAlias {
  const byName = new Map(mockModelCatalog.models.map(m => [m.name, m]));
  const t = byName.get(target);
  return {
    alias,
    target,
    target_available: !!t,
    target_status: t ? (t.warm_count > 0 ? 'loaded' : 'available') : undefined,
    shadows_model: byName.has(alias),
    inventory_checked: true,
  };
}

export function getMockModelAliases(): ModelAlias[] {
  return [...demoModelAliasStore().entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([alias, target]) => mockAliasRow(alias, target));
}

// Mirrors the server's one-hop rule so the demo rejects the same inputs.
export function setMockModelAlias(alias: string, target: string): ModelAlias {
  const store = demoModelAliasStore();
  if (!alias || !target) throw new Error('alias and target are required');
  if (alias === target) throw new Error(`"${alias}" cannot point to itself`);
  if (store.has(target)) throw new Error(`"${alias}" points to "${target}", which is itself an alias (aliases resolve one hop only)`);
  for (const [a, t] of store) {
    if (t === alias && a !== alias) throw new Error(`"${a}" points to "${alias}", which would become an alias (aliases resolve one hop only)`);
  }
  store.set(alias, target);
  return mockAliasRow(alias, target);
}

export function deleteMockModelAlias(alias: string): void {
  demoModelAliasStore().delete(alias);
}

// Demo cloud-only models list: one exact name and one prefix, so both forms are
// visible. Held in memory, resets on reload, same lifecycle as the aliases.
const mockCloudOnlySeed: string[] = ['llama3.3:70b', 'deepseek-r1*'];
let demoCloudOnly: string[] | null = null;

export function getMockCloudOnly(): string[] {
  if (!demoCloudOnly) demoCloudOnly = [...mockCloudOnlySeed];
  return [...demoCloudOnly];
}

export function setMockCloudOnly(list: string[]): string[] {
  demoCloudOnly = [...list];
  return [...demoCloudOnly];
}

// mockReplicaSuggestions is the demo data for the GPU nodes Replica groups tab:
// one complete llama.cpp pair, one incomplete vLLM group, one vLLM group whose
// members declare something different from what was detected, one group whose
// details conflict (two nodes claiming rank 0), and one already-dismissed group.
// Static and plausible; it only ever feeds the demo path in api.ts, never a
// live fetch.
export const mockReplicaSuggestions: ReplicaSuggestionsResponse = {
  suggestions: [
    {
      fingerprint: '3f9a1c27b8d04e56',
      launcher: 'llamacpp-rpc',
      runtime: 'llamacpp',
      state: 'complete',
      reason: '',
      head: 'gpu-node-04',
      members: ['gpu-node-04', 'gpu-node-06'],
      evidence: [
        { node: 'gpu-node-04', source: 'command line', detail: 'RPC servers: 10.0.0.16:50052' },
        { node: 'gpu-node-06', source: 'address match', detail: 'owns RPC server 10.0.0.16:50052' },
      ],
      missing: [],
      declared: [],
      confirmable: true,
      dismissed: false,
    },
    {
      fingerprint: '7c2e90d4a1b35f68',
      launcher: 'vllm-mp',
      runtime: 'vllm',
      state: 'incomplete',
      reason: 'only rank 0 of 2 has been seen so far',
      head: 'gpu-node-02',
      members: ['gpu-node-02'],
      evidence: [
        { node: 'gpu-node-02', source: 'command line', detail: 'rank 0 of 2, master 10.0.0.12:29500' },
      ],
      missing: ['rank 1 has not been seen. Register its host as a node and update its agent; the worker will show down because a headless worker serves no HTTP'],
      declared: [],
      confirmable: false,
      dismissed: false,
    },
    {
      fingerprint: 'b5d1e7a3c9082f14',
      launcher: 'vllm-mp',
      runtime: 'vllm',
      state: 'contradicts_declared',
      reason: 'a member already declares a different replica membership; clear or fix it first',
      head: 'gpu-node-09',
      members: ['gpu-node-09', 'gpu-node-10'],
      evidence: [
        { node: 'gpu-node-09', source: 'command line', detail: 'rank 0 of 2, master 10.0.0.19:29500' },
        { node: 'gpu-node-10', source: 'command line', detail: 'rank 1 of 2 (headless), master 10.0.0.19:29500' },
      ],
      missing: [],
      declared: [
        { node: 'gpu-node-09', members: ['gpu-node-09', 'gpu-node-10'], head: 'gpu-node-09' },
        { node: 'gpu-node-10', members: ['gpu-node-09', 'gpu-node-10'], head: 'gpu-node-10' },
      ],
      confirmable: false,
      dismissed: false,
    },
    {
      fingerprint: 'e48b02c6d7a91f35',
      launcher: 'vllm-mp',
      runtime: 'vllm',
      state: 'conflicting',
      reason: 'gpu-node-01 and gpu-node-05 both report rank 0 for master 10.0.0.21:29500',
      head: '',
      members: ['gpu-node-01', 'gpu-node-05'],
      evidence: [
        { node: 'gpu-node-01', source: 'command line', detail: 'rank 0 of 2, master 10.0.0.21:29500' },
        { node: 'gpu-node-05', source: 'command line', detail: 'rank 0 of 2, master 10.0.0.21:29500' },
      ],
      missing: [],
      declared: [],
      confirmable: false,
      dismissed: false,
    },
    {
      fingerprint: '19d6a8f03b7c4e52',
      launcher: 'llamacpp-rpc',
      runtime: 'llamacpp',
      state: 'incomplete',
      reason: 'an RPC server address was named but no registered node owns it',
      head: 'gpu-node-03',
      members: ['gpu-node-03'],
      evidence: [
        { node: 'gpu-node-03', source: 'command line', detail: 'RPC servers: 10.0.0.31:50052' },
      ],
      missing: [],
      declared: [],
      confirmable: false,
      dismissed: true,
    },
  ],
  coverage: [
    { node: 'gpu-node-03', host: '10.0.0.13', state: 'agent_update_needed', detected: false, detail: 'the agent is too old to report launch details' },
    { node: 'gpu-node-08', host: '10.0.0.18', state: 'no_agent', detected: false, detail: 'no marbor agent is enabled on this host' },
    { node: 'gpu-node-06', host: '10.0.0.16', state: 'no_agent', detected: false, detail: 'no marbor agent is enabled on this host' },
  ],
  dismissedCount: 1,
};
