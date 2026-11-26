package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Anirudhx7/marbor/internal/config"
	"github.com/Anirudhx7/marbor/internal/marboragent"
	runtimepkg "github.com/Anirudhx7/marbor/internal/runtime"
	"github.com/Anirudhx7/marbor/internal/store"
)

// hostOrDefault returns host if non-empty, else rawURL's bare hostname -
// the shared default used by both New (statically-configured nodes) and
// AddNode (store/admin/Docker-discovered nodes) so every NodeState always
// has a real, non-empty Host to key its Marbor Agent config by, even for a
// node whose config.NodeConfig.Host was never explicitly set.
// ResultingHost predicts the Host UpdateNodeURL would assign to a node
// currently at currentHost/currentURL if its URL changed to newURL, without
// mutating anything - exported so callers outside package router (e.g.
// admin.go's pre-mutation TLS sibling-consistency validation) can predict the
// resulting Host before a URL-changing mutation happens, instead of
// independently reimplementing this derivation and risking drift from
// UpdateNodeURL's actual behavior.
//
// Mirrors hostOrDefault's "explicit beats derived" convention, but on the
// derived side it must re-derive from newURL rather than reuse currentHost:
// by the time a live node reaches UpdateNodeURL, currentHost is never empty
// (New/AddNode already default it), so a plain hostOrDefault(currentHost,
// newURL) would always keep the stale current-URL-derived hostname.
// Comparing currentHost against what an undeclared Host would have resolved
// to for currentURL distinguishes "was this ever operator-declared" from
// "was this just derived" without needing a separate field on NodeState.
func ResultingHost(currentHost, currentURL, newURL string) string {
	if currentHost == hostOrDefault("", currentURL) {
		return hostOrDefault("", newURL)
	}
	return currentHost
}

func hostOrDefault(host, rawURL string) string {
	if host != "" {
		return host
	}
	parseURL := rawURL
	if !strings.Contains(parseURL, "://") {
		parseURL = "//" + parseURL
	}
	if u, err := url.Parse(parseURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return rawURL
}

type ModelInfo struct {
	Name     string `json:"name"`
	SizeVRAM int64  `json:"sizeVram"`
	// Digest is the runtime-reported content-identity signal for this loaded model, when the
	// runtime exposes one: Ollama's own digest, or vLLM/llama.cpp/MLX's OpenAI-compatible
	// "root" field / TGI's "model_sha", whichever the probe in internal/runtime populated it
	// from - not necessarily comparable in format across runtime types, only within one. Empty
	// when unknown - never fabricated.
	Digest string `json:"digest,omitempty"`
	// GPUPercent is the share of this model Ollama reports as held in GPU memory
	// (size_vram of size, 0-100). Ollama only; nil when the runtime does not report it.
	GPUPercent *int `json:"gpuPercent,omitempty"`
	// ContextLength is the context window the model is loaded at, as Ollama reports
	// it. Ollama only; nil when the runtime does not report it.
	ContextLength *int64 `json:"contextLength,omitempty"`
	// sizeAttributed is true when SizeVRAM was not reported for this model but
	// inferred as the node's whole used VRAM (attributeSoleModelVRAM). It is a
	// placement input, not an observed footprint of the model, so it is never
	// remembered as the model's last-known size.
	sizeAttributed bool
}

type NodeState struct {
	Name string
	URL  string
	// Host groups this node with any other node sharing the same physical
	// machine, so a single Marbor Agent process/enrollment/token covers all of
	// them (see SetMarborAgent/MarborAgentSetting, keyed by Host, not Name).
	// Always non-empty in memory: defaulted to the URL's hostname in AddNode
	// when config.NodeConfig.Host is unset, so it never needs a nil check.
	Host         string
	GPUModel     string
	NvidiaIndex  int
	LoadedModels []ModelInfo
	ActiveConns  int32
	// modelInFlight counts, per loaded model name, requests currently routed to
	// it on this node - incremented in IncrConn's model-aware counterpart
	// and decremented on completion. Consulted by EvictForHeadroom's victim
	// selection so a model actively serving a request (last-used timestamp
	// stale mid-stream) isn't picked as the coldest candidate and evicted out
	// from under an in-flight generation. Guarded by mu.
	modelInFlight map[string]int32
	// MaxInFlight is this node's resolved per-node in-flight cap override:
	// 0 means "no override - use Router.maxInFlightPerNode". Set at
	// construction from config.NodeConfig.MaxInFlight and updated live by
	// PatchNode, same lifecycle as VRAMTotalMBConfig. Guarded by mu.
	MaxInFlight int
	// TLSFingerprint is this node's TOFU-pinned SHA-256 fingerprint
	// ("SHA256:...") of its Marbor Agent's TLS certificate: empty means
	// "no pin - plaintext or not yet TLS-enrolled". Set at construction from
	// config/store NodeOverride and updated live by PatchNode, same
	// lifecycle as MaxInFlight. Guarded by mu. Note the
	// multi-GPU-per-host (shared Host) caveat this field does not itself
	// resolve - see dialTLSContext in tls_dial.go.
	TLSFingerprint string
	RequestsTotal  int64 // atomic: lifetime requests routed to this node
	ColdStarts     int64 // atomic
	WarmHits       int64 // atomic
	TokensTotal    int64 // atomic
	LatencySumMs   int64 // atomic
	LatencyCount   int64 // atomic
	Healthy        bool
	Draining       bool
	// DrainedReason records why Draining was set (e.g. "manual", "thermal") -
	// persisted and restored alongside Draining, surfaced to operators in the
	// UI so they can tell an admin-initiated drain from a watchdog-triggered
	// one.
	DrainedReason string
	// DrainedGraceSeconds is the bounded-drain window requested when Draining
	// was set (0 = infinite, today's frozen default) - persisted and restored
	// alongside Draining/DrainedReason. No enforcement engine reads this yet
	// (Phase 3 owns countdown/eviction) - it exists to round-trip and survive
	// restart without retrofitting a changed meaning onto this field later.
	DrainedGraceSeconds int
	// PrewarmDisabled is a live, admin-toggleable, in-memory-only flag: when
	// true, the predictive engine skips this node for new warmup triggers.
	// Never persisted - it always reverts to false (prewarm enabled) on
	// restart, unlike Draining which is an operational state the admin
	// deliberately sets and expects to persist across a reload.
	PrewarmDisabled bool
	// ThermalBreaches counts consecutive polls at/above the configured
	// thermal_watchdog threshold; reset to 0 on any poll below it. Drives
	// Sustained Degradation Auto-Drain.
	ThermalBreaches int
	LastPollAt      time.Time
	Failures        int
	// ConsecutiveSuccesses counts successful polls in a row while the node is
	// unhealthy, gating the unhealthy->healthy transition (flapping
	// hysteresis). Reset to 0 on any failure; irrelevant once Healthy is true.
	ConsecutiveSuccesses int
	CPUPercent           float64
	Temperature          *float64
	VRAMTotalMB          int64
	VRAMUsedMB           int64
	// VRAMTotalMBConfig is the operator-declared total VRAM (config vram_total_mb),
	// used for remote nodes nvidia-smi cannot reach. 0 = not declared.
	VRAMTotalMBConfig int64
	// VRAMSource records how VRAM figures were obtained, so the UI never presents
	// a guess as a measurement: "nvidia" (local nvidia-smi), "api" (summed from the
	// node's own /api/ps size_vram), "declared" (total from config), "none".
	VRAMSource    string
	PowerDrawW    float64
	Uptime        string
	HealthHistory []float64
	FirstSeenAt   time.Time
	// Runtime identifies the backend type: "ollama", "vllm", "tgi", "llamacpp", "mlx".
	// Empty string is treated as "ollama" for backwards compatibility.
	// "auto" means detection is pending; resolved to a real runtime on first poll.
	Runtime string
	// RuntimeMismatchHint is set when this node's health probe is
	// currently running as "llamacpp" and fails specifically because /health
	// returned 404 - i.e. the server genuinely has no /health route, not a
	// generic connection/timeout failure. MLX (mlx_lm.server) has this exact
	// shape and is byte-for-byte indistinguishable from llama.cpp on
	// /v1/models (see internal/runtime/detect.go), so runtime: auto always
	// misclassifies an MLX node as llamacpp and it then fails health forever
	// with no explanation. This does not claim the node IS MLX - a 404
	// here could also mean a llama.cpp build without /health, or a broken
	// reverse proxy) - it only reports the real observed fact and suggests
	// the one actionable fix. Cleared on any successful probe or once
	// Runtime changes away from "llamacpp". Guarded by mu like Runtime.
	RuntimeMismatchHint string
	// VRAMOverrides is the operator-declared, per-model VRAM size (MB) from
	// config (NodeConfig.VRAMOverrides). Used by estimateModelSizeBytes as a
	// fallback when a node's runtime API can't report a real observed size
	// (non-Ollama backends). Whole-map-replaced by PatchNode at runtime,
	// mirroring DeclaredGPUIndices - reads must go through n.mu like
	// any other mutable field, not treated as construction-only.
	VRAMOverrides map[string]int64
	// DeclaredGPUIndices is the operator-declared set of physical GPU indices
	// this specific node/runtime instance actually uses - see
	// nodeVRAMCapacity's doc comment in internal/admin/catalog.go for why
	// host-scoped agent telemetry (AgentGPUs below) alone cannot answer this.
	// nil/empty means "nothing declared" - existing host-level sizing applies
	// unchanged. Set via PatchNode/NodePatch.GPUIndices, persisted in
	// store.NodeOverride.GPUIndices.
	DeclaredGPUIndices []int
	// ParallelismType is the deployment topology type - "" means
	// unconstrained (existing fleet), otherwise "tp"|"pp"|"ep"|"dp".
	// ParallelismWidth is the width for that type - 0 means unconstrained.
	// Together they derive EffectiveRequiredGPUs via EffectiveRequiredGPUs().
	// Guarded by mu like DeclaredGPUIndices.
	ParallelismType  string
	ParallelismWidth int
	// ReplicaPeers is this node's own declared multi-host replica membership
	// (nil = none declared). Guarded by mu like DeclaredGPUIndices/
	// ParallelismType. Read by resolveSchedulingRoles (placement.go) - never
	// consulted directly by any per-node eligibility check, since role
	// resolution is inherently fleet-wide.
	ReplicaPeers *store.ReplicaPeers
	// Auto-discovered deployment from agent (in-memory only, not
	// persisted - derived from agent Deployments report each poll). Declared
	// above always overrides detected: effectiveRequiredGPUsLocked prefers
	// declared if non-nil else (verified) detected else 0 (fail-open). Detected
	// values drive placement only when DetectedGPUScope.CrossChecked is true,
	// meaning an independent per-process check agreed; otherwise they are shown
	// to the operator to adopt but never constrain routing. Guarded by mu.
	DetectedParallelismType  string
	DetectedParallelismWidth int
	// DetectedPipelineWidth/DetectedDataWidth are the secondary degrees from a
	// launch that also sets pipeline or data parallelism (0 = not set).
	DetectedPipelineWidth int
	DetectedDataWidth     int
	DetectedGPUGroup      []int
	// DetectedGPUScope is the agent's full GPU scope evidence (nil = unknown).
	DetectedGPUScope *marboragent.GPUScope
	DetectedSource   string // ps|docker
	DetectedCaps     *marboragent.RuntimeCaps
	DetectedRuntime  string
	autoDetect       bool                    // true if config said runtime: auto; cleared after first detection
	probe            runtimepkg.RuntimeProbe // backend-specific health + runtime warm-model probe
	LastErrorAt      time.Time
	SuccessHistory   []bool
	// RecentTTFT holds this node's last few real observed time-to-first-byte
	// values (seconds), oldest first, capped at recentTTFTCap. Used by
	// scoreComponents to weight the flat ActiveConns count by how loaded the
	// node's connections have actually been recently: a node serving a few
	// prefill-heavy requests keeps its connections busy far longer before the
	// first byte than one serving many decode-light continuations, so an
	// unweighted connection count treats them as equivalent load. A short cap
	// keeps this a recency signal (current load shape), not a long-run
	// average. Empty means no TTFT observed yet (new/idle node) - callers
	// must fall back to the raw connection count, never fabricate a value.
	RecentTTFT []float64

	// Stalled-generation evidence, written by the proxy through RecordStall and
	// ClearStalls under mu. ConsecutiveStalls counts back-to-back distinct
	// streaming requests that produced no first byte by their deadline; a zero
	// LastStallAt means nothing is recorded (unknown). See stall.go.
	ConsecutiveStalls  int
	LastStallAt        time.Time
	LastStallPhase     string
	lastStallRequestID string

	// Marbor Agent-derived telemetry (see internal/marboragent).
	// AgentPresent is true only after a successful poll of this node's agent
	// on the most recent poll cycle; it is set back to false on any failure
	// or when no agent is configured, so a stale AgentVersion/FanPercent
	// value is never displayed as current. AgentVersion is the agent
	// binary's reported build version. FanPercent/RAMUsedMB/DiskFreeGB are
	// only meaningful when AgentPresent is true - consumers must check the
	// flag rather than treating a zero value as a measurement.
	AgentPresent bool
	// AgentStale is true only when an enabled marbor agent IS configured for
	// this node's host but its consecutive poll failures have crossed
	// healthFailureThreshold (the same hysteresis agentUnreachable uses
	// before clearing telemetry) - i.e. an enrolled agent went dark. It stays
	// false both while the agent answers AND when no agent was ever
	// configured for this host, so "configured but stopped responding" is
	// distinguishable from "deliberately agentless" - that difference is the
	// whole point; the dashboard's fleet-health strip alerts on the former
	// only, never nagging fleets that chose to run without agents.
	AgentStale bool
	// AgentTelemetryUnknown is true only while the agent answers but its
	// status reply exceeded the size cap, so none of its live readings can be
	// trusted. The node stays reachable and routable; cleared on the next
	// normal reply. Guarded by mu.
	AgentTelemetryUnknown bool
	AgentVersion          string
	FanPercent            *float64
	RAMUsedMB             int64
	DiskFreeGB            float64
	// AgentCapabilities lists what the polled agent build actually supports
	// (e.g. "status", "models.pull") - the marbor/UI must gate any
	// agent-dependent feature on this list rather than assuming every agent
	// supports everything, since a fleet naturally has agents on different
	// builds over time. AgentPlatform/AgentArchitecture/AgentGPUVendor/
	// AgentRuntime are self-reported agent metadata (runtime.GOOS/GOARCH,
	// selected GPU backend, locally-detected inference runtime) surfaced for
	// debugging a mixed-version/mixed-vendor/mixed-runtime fleet - all
	// cleared alongside AgentPresent so a disabled/unreachable agent never
	// displays stale metadata as current.
	AgentCapabilities []string
	AgentPlatform     string
	AgentArchitecture string
	AgentGPUVendor    string
	AgentRuntime      string
	// AgentRuntimeID pins this node row to one entry of the shared host's
	// polled marboragent.Telemetry.Runtimes array (see agent_poll.go's
	// pollAgentHost) - stable across a port edit to this node's URL, since
	// it's matched by the agent's own opaque runtime_id, not by port. Empty
	// until the first successful match; in-memory only (not persisted to
	// SQLite - a marbor restart simply re-bootstraps the pin via the port
	// heuristic on the next poll, which is harmless). Never surfaced
	// directly in the admin API/UI - it's routing plumbing, not a
	// fleet-debugging fact like AgentNodeID below.
	AgentRuntimeID string
	// AgentNodeID is the agent's self-persisted node_id (internal/marboragent
	// identity.go) - a stable UUID surviving agent binary upgrades and
	// hostname/IP/DNS changes. Not yet used to re-identify a node across a
	// URL change (NodeState is still keyed by URL/Name); surfaced for
	// fleet-debugging/future use, per the marbor agent protocol
	// v1 design notes.
	AgentNodeID string
	// AgentGPUCount/AgentGPUs/DriverVersion/CUDAVersion are the multi-GPU
	// array and driver-stack metadata from the agent's gpu resource
	// (marboragent.GPUBlock) - AgentGPUs holds the full per-device snapshot
	// for admin API serialization; the marbor's own routing/placement fields
	// above (VRAMTotalMB etc.) stay the single-value aggregate they always
	// were, unaffected by this addition.
	// AgentGPUCount is static identity (how many devices), not a live reading,
	// so an oversize status reply leaves it in place.
	AgentGPUCount int
	AgentGPUs     []marboragent.GPUInfo
	DriverVersion string
	CUDAVersion   string
	// RAMTotalMB/DiskTotalGB/Hostname/UptimeSeconds/BootTime are the agent's
	// host capacity/identity fields (marboragent.HostTelemetry) - same
	// AgentPresent-gated discipline as every other agent-derived field here.
	RAMTotalMB    int64
	DiskTotalGB   float64
	Hostname      string
	UptimeSeconds int64
	BootTime      int64
	// RuntimeVersion/RuntimeStatus are the agent-detected runtime's own
	// reported version and live reachability (marboragent.RuntimeInfo) -
	// distinct from AgentRuntime (just the runtime name, already above).
	RuntimeVersion string
	RuntimeStatus  string
	// EngineRunningRequests/EngineWaitingRequests/EngineKVCacheUsagePercent
	// mirror marboragent.RuntimeInfo.Engine - the runtime's own live
	// scheduling state, scraped from its native metrics endpoint. Reporting
	// only: nothing in this codebase reads these for a placement/routing/
	// scoring decision. Pointers, same never-fabricate discipline as
	// AgentGPUs' CorePercent/TemperatureC above - nil means this runtime did
	// not report the metric this poll (unknown), never a real zero. Never
	// persisted to marbor.db (live-only, see EngineState's own doc comment);
	// a poll that can't produce a metric clears the field here too, same as
	// every other agent-derived field on this struct - it never holds a
	// stale prior value.
	EngineRunningRequests     *int
	EngineWaitingRequests     *int
	EngineKVCacheUsagePercent *float64
	// EnginePrefixCacheHitRatePercent is a rate (0-100%) derived from two
	// consecutive polls of the agent's raw PrefixCacheQueries/PrefixCacheHits
	// counters (see EngineState's doc comment - those are cumulative since
	// engine start, not a rate). nil whenever a rate cannot be honestly
	// computed: no counters reported this poll, no prior poll to diff
	// against, or the counters went backwards (engine restarted between
	// polls, so the delta would be nonsense) - never a fabricated 0%.
	EnginePrefixCacheHitRatePercent *float64
	// prevEnginePrefixCacheQueries/Hits are the raw counters from the last
	// poll that reported them, used only to compute the delta above on the
	// next poll. Never exposed outside this package - the rate field is the
	// only prefix-cache surface anything else should read.
	prevEnginePrefixCacheQueries *float64
	prevEnginePrefixCacheHits    *float64
	// AgentControlDiscovered* is what the agent's most recent ControlDriver
	// probe found (marboragent.ControlDiscovery) - purely informational
	// for the admin API's probe/accept UI. The operator-accepted value
	// lifecycle actions actually read lives in ControlConfig (SetNodeControl/
	// NodeControlSetting below), never here - this is never substituted in
	// as a fallback.
	AgentControlDiscoveredDriver     string
	AgentControlDiscoveredIdentifier string
	AgentControlDiscoveredEvidence   []string
	// WarmupErrors holds the last warmup-ping failure per model (model ->
	// error string), so a model that never reaches "resident" is diagnosable
	// instead of silently stuck (previously the error was only visible as an
	// unlabeled Prometheus counter bump - see pingWarmupModels in warmer.go).
	// In-memory only, cleared the moment a ping for that model succeeds;
	// never persisted, same lifecycle as PrewarmDisabled.
	WarmupErrors map[string]string
	// WarmupWarnings holds per-model keep-warm notices that are not ping
	// failures (model -> message): a digest that drifted from the fleet's
	// reference copy (the model is still kept warm), or a keep-warm entry
	// skipped because this node is a replica worker or has an unresolved
	// replica declaration. Written only by the keep-warm pinger, replaced
	// wholesale every cycle, so a warning lives exactly as long as its
	// condition and is never cleared by a successful ping (unlike
	// WarmupErrors). In-memory only, never persisted.
	WarmupWarnings map[string]string
	// UnloadErrors mirrors WarmupErrors for the scheduled-unload path (model
	// -> error string): UnloadModels previously only logged a failed
	// scheduled/agent unload to the marbor process's own stdout, so a schedule
	// could report LastStatus "ok" (dispatch succeeded) while every model's
	// actual unload silently failed with no dashboard-reachable signal.
	// In-memory only, cleared the moment a later unload of that model
	// succeeds; never persisted, same lifecycle as WarmupErrors.
	UnloadErrors map[string]string
	// agentProtocolWarned latches once a poll observes an agent reporting a
	// protocol_version newer than this marbor binary's own
	// marboragent.ProtocolVersion - logged once per node (not every poll
	// cycle) purely for operator visibility during a rolling upgrade where
	// an agent got updated ahead of the marbor. Decoding itself never depends
	// on this - see agent_poll.go.
	agentProtocolWarned bool
	// AgentFailures counts consecutive failed agent polls, mirroring
	// Failures/healthFailureThreshold's hysteresis for the node's own
	// inference-runtime health - a single dropped TCP connection or timeout
	// polling the Marbor Agent must not immediately blank out its telemetry
	// (fan/RAM/disk/GPU/runtime status) the way clearAgentTelemetry used to
	// on the very first failure. Reset to 0 on the next successful poll.
	AgentFailures int
	// AgentTLSMismatch is true when the most recent agent poll failed
	// specifically because the presented certificate didn't match this
	// host's pinned fingerprint (see tls_dial.go's
	// ErrTLSFingerprintMismatch and agent_poll.go's pollAgentHost) - a
	// distinct condition from a generic network/timeout failure
	// (AgentFailures alone), surfaced to the dashboard as its own status so
	// an operator doesn't mistake a stale pin for ordinary unreachability.
	// Cleared to false on the next successful poll or any poll failure that
	// isn't itself a fingerprint mismatch.
	AgentTLSMismatch bool

	mu sync.RWMutex
}

// TagsCache holds a cached result from /api/tags for a single node.
type TagsCache struct {
	Models    []TagModel
	FetchedAt time.Time
}

// TagModel represents one model entry from /api/tags.
type TagModel struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"` // bytes on disk
	Details struct {
		// Family is Ollama's own architecture classification (e.g. "llama",
		// "gemma3", "bert", "nomic-bert") - used downstream to distinguish
		// chat-capable models from embedding/encoder-only ones (which have no
		// chat-completion endpoint) without fabricating that distinction:
		// this is Ollama's own reported field, not a guess.
		Family string `json:"family"`
	} `json:"details"`
}

// tagsInflightEntry represents an in-progress /api/tags fetch.
type tagsInflightEntry struct {
	done   chan struct{}
	models []TagModel
	err    error
}

// maxShowCacheEntries is the hard cap on the number of live FetchModelShow
// cache entries, mirroring maxAffinityEntries below: showCache is
// keyed by "nodeURL|tag" from authenticated callers (Model Advisor), the same
// unique-keys threat maxAffinityEntries guards against, but unlike
// tagsCache/affinity it has no purge on RemoveNode/UpdateNodeURL and no sweep
// of its own - without a cap it grows without bound for the life of the
// process.
const maxShowCacheEntries = 10_000

// maxAffinityEntries is the hard cap on the number of live session-affinity
// entries. When the map is full, new session IDs are routed normally (stateless
// fallback) rather than pinned, to prevent a memory-exhaustion DoS from
// authenticated callers sending unique session IDs at high rate.
const maxAffinityEntries = 10_000

// defaultPollInterval is New()'s fallback for a non-positive
// cfg.PollIntervalMs, matching config.Validate()'s own production default
// (2000ms) so a Router built directly bypassing Validate() (tests,
// embedding) gets the same effective interval rather than panicking in
// Start's time.NewTicker(r.interval).
const defaultPollInterval = 2 * time.Second

// affinityEntry records which node a session was last routed to and when,
// so the router can honour the sticky-session contract for the TTL window.
//
// model is the most recent model the session was routed for on that node
// (empty for an entry restored from the store after a restart, until the
// session's next request fills it in). It lets headroom eviction prefer not
// to evict a model a live session is still using. Entries are immutable once
// published in the affinity map apart from lastSeen: a model change swaps in
// a brand-new entry under affinityMu rather than writing the field in place.
type affinityEntry struct {
	nodeURL  string
	model    string
	lastSeen atomic.Int64 // unix nanoseconds
}

type Router struct {
	nodes    []*NodeState
	strategy string
	fallback string
	interval time.Duration
	client   *http.Client
	// tlsTransport is the single shared http.Transport backing client and
	// every HTTPClientForNode(...) client - its DialTLSContext
	// (tls_dial.go) is the one place TLS fingerprint pinning is enforced,
	// for both the poll path and every admin/eviction action-path call site.
	// Built once in New(), never mutated after - safe to read without a
	// lock.
	tlsTransport *http.Transport
	// nodeLifecycleMu serializes AddNode and RemoveNode against each other so
	// RemoveNode's per-node-state sweep (run after r.mu is released, under
	// each state map's own mutex, keyed by node name) can never delete state
	// that a same-name re-added node wrote in the window. It is the outermost
	// router lock: always taken before r.mu, never while holding it. Because
	// RemoveNode holds it across its final warm-state SQLite delete, an
	// AddNode (including Docker discovery) can wait on that write.
	nodeLifecycleMu sync.Mutex
	mu              sync.RWMutex
	roundRobin      uint32
	rules           []config.RoutingRule
	clouds          []config.CloudProvider
	liteLLM         config.LiteLLMConfig
	dockerCfg       config.DockerConfig
	webhookCfg      config.WebhookConfig
	discoveredURLs  map[string]struct{} // URLs added via Docker discovery
	// prevHealthy tracks the last known health state per node name for
	// transition detection (healthy -> unhealthy and back).
	prevHealthy map[string]bool
	// resolveRoles replaces role resolution in roleForWebhook when set. Nil in
	// production; a test hook to simulate a resolver that panics. It is read
	// without synchronisation, so set it only before any goroutine uses the router.
	resolveRoles func([]*NodeState) (map[string]SchedulingRole, map[string]string)
	// prevAgentPresent mirrors prevHealthy for Marbor Agent reachability, so an
	// operator gets an agent_down/agent_up webhook when a configured agent
	// stops/resumes responding - independent of the node's own inference
	// runtime health, which pollNode/markFailure already cover separately.
	prevAgentPresent map[string]bool
	// tagsCache caches /api/tags results per node URL for 30 seconds.
	tagsCache map[string]*TagsCache
	tagsMu    sync.RWMutex
	// tagsInflight prevents concurrent fetches to the same node URL (cache stampede).
	tagsInflight map[string]*tagsInflightEntry
	// showCache caches FetchModelShow results per "nodeURL|tag" for 30
	// seconds, same TTL and rationale as tagsCache - Model Advisor's context
	// slider re-queries handleModelRepo on every tick, so without this a
	// single browsing session repeats identical /api/show round-trips to the
	// same node for architecture facts that never change between requests.
	showCache       map[string]modelShowCacheEntry
	showMu          sync.Mutex
	upstreamTimeout time.Duration // ResponseHeaderTimeout for upstream Transport
	maxRetries      int           // max alternate nodes to try on upstream failure
	// healthFailureThreshold/healthSuccessThreshold are the asymmetric
	// consecutive-poll thresholds for the healthy<->unhealthy transition
	// (flapping hysteresis). Immutable after construction.
	healthFailureThreshold int
	healthSuccessThreshold int
	// fallbackChains maps a model to an ordered list of already-downloaded
	// alternates to try when the primary model doesn't fit anywhere. Opt-in.
	// Swapped as a whole, never mutated in place, so the per-request lookup
	// takes no lock. See chains.go.
	fallbackChains atomic.Pointer[map[string][]string]
	// localDegradationChains maps a model to an ordered list of local
	// alternates to try when no node can serve it at all, gated by a
	// per-request opt-in header (see config.RoutingConfig.LocalDegradationChains).
	// Opt-in. Swapped as a whole, never mutated in place. See chains.go.
	localDegradationChains atomic.Pointer[map[string][]string]
	// modelAliases holds the operator-declared client-name -> real-model map
	// (config.RoutingConfig.ModelAliases). Swapped as a whole, never mutated
	// in place, so the per-request resolve path takes no lock. See aliases.go.
	modelAliases atomic.Pointer[map[string]string]
	// cloudOnlyModels holds the operator-declared list of models that must
	// never run on a local node (config.RoutingConfig.CloudOnlyModels).
	// Swapped as a whole, never mutated in place. See cloudonly.go.
	cloudOnlyModels atomic.Pointer[cloudOnlySnapshot]
	// cloudOnlyUnreadable is set when the stored list could not be read at
	// startup; every model is then treated as possibly listed. Cleared by the
	// next SetCloudOnlyModels. See cloudonly.go.
	cloudOnlyUnreadable atomic.Bool
	// overflowSLAMs, when > 0, caps how long WaitForNode waits in the local
	// capacity queue before returning nil (triggering cloud fallback or 503)
	// - see config.RoutingConfig.OverflowSLAMs. It never affects Route()'s
	// Hard-Constraint filtering, only how long a request waits for capacity.
	// Live-tunable through SetOverflowSLA.
	overflowSLAMs atomic.Int64
	// thermalWatchdog gates Sustained Degradation Auto-Drain. Immutable after
	// construction (config-only, not runtime-toggleable).
	thermalWatchdog config.ThermalWatchdogConfig
	// affinity maps session ID → sticky node. Populated and swept by Route / sweepAffinity.
	affinity    map[string]*affinityEntry
	affinityMu  sync.RWMutex
	affinityTTL time.Duration
	// sessionAffinity gates sticky-session pinning on routing.session_affinity.
	// When false (default), session IDs are ignored and routing is stateless.
	sessionAffinity bool
	// nvidiaCache holds the last nvidia-smi result per GPU index for local nodes.
	// Populated by a separate ticker (nvidiaPollInterval) so that nvidia-smi is
	// never invoked on every /api/ps poll cycle.
	nvidiaCache map[int]GPUStats
	// nvidiaCacheAt is when nvidiaCache was last refreshed; a zero value means
	// never stamped and is not treated as expired.
	nvidiaCacheAt      time.Time
	nvidiaMu           sync.RWMutex
	nvidiaPollInterval time.Duration
	// modelDigests remembers the first-observed content digest per model
	// name across all nodes (see ModelInfo.Digest - currently Ollama-only).
	// Used to detect a name collision between two different sets of weights
	// (a stale re-pull, a mismatched quantization) so warm-residency scoring
	// doesn't silently treat them as fungible. See recordModelDigest/
	// digestMismatch in placement.go.
	modelDigests map[string]string
	digestMu     sync.RWMutex
	// contextWindows mirrors config.Config.ContextWindows (operator-declared
	// per-model max context, in tokens), pushed by admin via SetContextWindows
	// at startup and on every settings update. Guarded by r.mu, same as
	// the other admin-pushed config fields (timezone, liteLLM, ...) it lives
	// alongside. Gives ensureHeadroom a context-length signal on the
	// router-internal proactive warm paths, which have no live per-request
	// context length of their own. See kvcache.go.
	contextWindows map[string]int
	// modelArchFacts caches real transformer architecture facts per
	// model, pushed opportunistically by admin/catalog.go's Model Advisor
	// handlers - see kvcache.go's SetModelArchFacts for the full rationale.
	// A model never looked up in the Advisor has no entry and falls back to
	// the non-GQA-aware estimated path.
	modelArchFacts map[string]ModelArchFacts
	archFactsMu    sync.RWMutex
	// notifyCh is closed and recreated to broadcast wakes when a connection is freed.
	notifyCh   chan struct{}
	notifyMu   sync.Mutex
	queueDepth int32 // atomic, current waiters in WaitForNode
	// queueMaxDepth, queueTimeoutMs and overflowSLAMs are live-tunable: the
	// settings page writes them through SetQueueMaxDepth, SetQueueTimeout and
	// SetOverflowSLA while requests are waiting, so they are atomics. A waiter
	// reads each once on entry; a change applies to requests that enter the
	// queue after it.
	queueMaxDepth  atomic.Int32
	queueTimeoutMs atomic.Int64
	// maxInFlightPerNode is the global default in-flight cap - 0 means
	// uncapped. Overridable per node via NodeState.MaxInFlight. Set once at
	// construction; a live change requires a restart. The queue timeout, queue
	// depth and overflow SLA above are the RoutingConfig numeric knobs that are
	// live-tunable.
	maxInFlightPerNode int
	timezone           string // timezone location name (e.g. "UTC", "Asia/Kolkata", "Local")
	warmupCfg          config.WarmupConfig
	// nodeWarmup holds per-node runtime warmup settings toggled via the admin API
	// and persisted in the KV store. Merged with warmupCfg by the warm loop.
	// Guarded by r.mu.
	nodeWarmup map[string]NodeWarmup
	// warmupInProgress guards against overlapping pingWarmupModels cycles for
	// the same node: the periodic ticker, the startup ping, and a
	// manual TriggerWarmup all fire the same per-node goroutine from
	// independent, uncoordinated call sites with no other coordination. A
	// node still mid-cycle when a new cycle starts is skipped rather than
	// dispatching a second overlapping warm request for the same (node,
	// model) pairs.
	warmupInProgress   map[string]bool
	warmupInProgressMu sync.Mutex
	// nodeLoadLocks holds one mutex per node name serializing each model's
	// headroom-then-load sequence across the keep-warm pinger, scheduled
	// warmup and predictive prewarm (see lockNodeLoad in warmer.go). The map
	// and each entry's reference count are guarded by warmupInProgressMu; an
	// entry is removed once no warmup holds or awaits it.
	nodeLoadLocks map[string]*nodeLoadLock
	// marborAgents holds per-HOST Marbor Agent poll configuration (enabled,
	// port, bearer token), keyed by NodeState.Host - not by node name - so
	// every node sharing a physical machine polls the same agent process
	// with the same token (see pollAgentHost in agent_poll.go). Toggled via
	// the admin API (resolved from a node name to its Host first) and
	// persisted in the marbor_agent table (internal/store) under that same
	// host-string key. Guarded by r.mu, same pattern as nodeWarmup. A host
	// absent from this map (or present with Enabled: false) means every
	// node on it is polled for /api/ps as normal but never has its agent
	// fields (AgentPresent, FanPercent, RAMUsedMB, DiskFreeGB) populated.
	marborAgents map[string]MarborAgentConfig
	// hostEvidence holds the latest host-wide agent report per host (keyed by
	// NodeState.Host, the same key marborAgents uses) for replica suggestion
	// correlation. Guarded by hostEvidenceMu only - never held together with
	// r.mu or a node lock. See host_evidence.go.
	hostEvidenceMu sync.RWMutex
	hostEvidence   map[string]HostEvidence
	// hostLogAt remembers when a rate-limited per-host agent warning last
	// fired per key, so a persistent condition logs once per interval, not per
	// poll. Guarded by hostEvidenceMu.
	hostLogAt map[string]time.Time
	// hostLogNow overrides the clock the log rate limiter and its prune
	// read; nil means time.Now. Tests set it before any use. Reads happen
	// under hostEvidenceMu.
	hostLogNow func() time.Time
	// applyTelemetryHook, when set, runs inside the locked telemetry apply so a
	// test can inject a panic there.
	applyTelemetryHook func()
	// nodeControl holds the per-node accepted ControlDriver config,
	// guarded by r.mu same as marborAgents. Absent (or Configured: false)
	// means lifecycle actions must return the "no control driver
	// configured" error rather than guessing.
	nodeControl map[string]ControlConfig
	// schedules holds recurring time-of-day warmup/drain/undrain actions (guarded
	// by r.mu). schedLastFired (guarded by schedMu) dedupes firing within a minute.
	schedules      []Schedule
	schedMu        sync.Mutex
	schedLastFired map[string]string
	// lastUsed tracks the last-request time per node+model (LRU eviction key),
	// guarded by lruMu (hot path). pinned holds never-evict models per node,
	// guarded by r.mu.
	lastUsed map[string]time.Time
	// lastUsedCount is the per-node entry count of lastUsed, guarded by lruMu,
	// so the cap check never scans the whole map.
	lastUsedCount map[string]int
	// lastUsedKeys is the per-node set of lastUsed keys, guarded by lruMu, so a
	// trim scans one node instead of every node's entries.
	lastUsedKeys map[string]map[string]struct{}
	lruMu        sync.Mutex
	pinned       map[string]map[string]bool
	// lastKnownVRAM caches the most recent REAL /api/ps size_vram observed for a
	// (node, model) pair, keyed by modelKey, surviving after the model is
	// unloaded/evicted. estimateModelSizeBytes prefers this over the on-disk
	// weights size, since a model that doesn't fully fit in VRAM (partial
	// GPU+CPU split) can have a real VRAM footprint far smaller than its file
	// size - using the file size there overstates every future headroom
	// reservation for it without bound. Guarded by vramSeenMu.
	vramSeenMu    sync.Mutex
	lastKnownVRAM map[string]int64
	// lastKnownCount is the per-node entry count of lastKnownVRAM, guarded by
	// vramSeenMu, so the cap check never scans the whole map.
	lastKnownCount map[string]int
	// lastKnownKeys is lastUsedKeys for lastKnownVRAM, guarded by vramSeenMu.
	lastKnownKeys map[string]map[string]struct{}
	// lastEvictAt throttles auto-eviction per node (thrash guard), guarded by evictMu.
	evictMu     sync.Mutex
	lastEvictAt map[string]time.Time
	// evictClaimID/evictClaimSeq tag each cooldown claim so a release never
	// undoes a newer claim; guarded by evictMu.
	evictClaimID  map[string]uint64
	evictClaimSeq uint64
	// warmReserved tracks VRAM bytes reserved for warmup loads that have started
	// but aren't yet reflected in a node's LoadedModels (populated only by the
	// next /api/ps poll). Keyed by node -> model. Guarded by evictMu. See
	// reserveWarmBytes in eviction.go for why this exists.
	warmReserved map[string]map[string]warmReservation
	// warmPriority ranks the "keep warm" set per node (0 = highest priority,
	// i.e. first in the configured/toggled list). Refreshed every
	// pingWarmupModels tick from the current config+toggle order. Used by
	// EvictForHeadroom so that when two or more keep-warm models don't fit
	// together, the same higher-priority model always wins - deterministically,
	// not whichever happened to warm last. Guarded by warmPriorityMu.
	warmPriorityMu sync.RWMutex
	warmPriority   map[string]map[string]int
	// warmupSuppressed marks (node, model) pairs that a manual or scheduled
	// unload just took cold, so pingWarmupModels skips them until explicitly
	// re-armed (SetNodeWarmup or a "warmup" schedule/WarmModels call) instead of
	// silently reloading them on the next warmup tick. Guarded by suppressMu.
	suppressMu       sync.Mutex
	warmupSuppressed map[string]map[string]suppressedInfo
	// store persists the warm-state residency map so the router starts warm after
	// a restart instead of cold (Phase 1). Set once via SetStore before Start; nil
	// disables all warm-state persistence (the default for tests). Guarded by r.mu.
	store store.Store

	// Predictive prewarming fields
	predictiveMu             sync.Mutex
	predictiveHistory        []TransitionEntry
	lastModelRequested       string
	activePredictions        []ActivePrediction
	predictionsMadeTotal     int64
	predictionsMetTotal      int64
	lastAccuracyLogAt        time.Time
	lastTimeOfDayPrewarmHour int
	// prewarmHook, when set, runs at the start of every predictive prewarm. It
	// must be set before the router starts and never changed afterwards (it is
	// read without a lock). Tests use it to observe or fail a prewarm
	// goroutine; production leaves it nil.
	prewarmHook func()
	// decisionLog is a capped ring buffer of the most recent predictive
	// decisions, exposed read-only via GET /api/predictive/decisions for
	// dashboard visibility. The engine has no scheduled queue to inspect -
	// it's a stateless tick-and-act loop - so this is the log of what it
	// actually decided on each tick, not a plan of what it will do next.
	decisionLog []PredictiveDecision

	// pollInFlight guards against overlapping pollAll cycles: if a node hangs
	// past its 5s timeout, the next ticker tick skips rather than stacking a
	// second concurrent pollAll goroutine.
	pollInFlight atomic.Bool
	// dockerInFlight/nvidiaInFlight/predictiveInFlight guard discoverAndAddDockerNodes/
	// pollNvidiaAll/RunPredictionCycle the same way pollInFlight guards pollAll -
	// each of these calls out to something that can hang (Docker socket,
	// nvidia-smi subprocess, SQLite), and since Start's select loop now
	// backgrounds them with `go safeRun(...)` instead of calling them
	// synchronously, a hung dependency would otherwise let the ticker stack an
	// unbounded number of overlapping goroutines instead of the old implicit
	// single-flight behavior the synchronous call provided for free.
	dockerInFlight     atomic.Bool
	nvidiaInFlight     atomic.Bool
	predictiveInFlight atomic.Bool
	// agentPollInFlight guards pollAgentHosts the same way pollInFlight guards
	// pollAll: a slow/unreachable agent host can otherwise let 2-3 poll
	// cycles overlap, each incrementing NodeState.AgentFailures independently.
	agentPollInFlight atomic.Bool

	// Rolling prefix-locality routing preference (soft, tier-5, optimization
	// only - see prefixlocality.go). prefixStore is the SOLE runtime
	// authority for lookups; SQLite is restart-continuity persistence only,
	// written best-effort and asynchronously, never consulted on the routing
	// hot path. prefixLocalityEnabled/Weight are atomics so a settings-page
	// change (SetPrefixLocality) applies to live routing immediately while
	// the hot path still reads them without a lock; the weight is a float64
	// stored as its bit pattern. prefixStore owns its own independent mutex
	// (see prefixLocalityStore), separate from both r.mu and affinityMu
	// since it is an unrelated subsystem.
	prefixStore           *prefixLocalityStore
	prefixLocalityEnabled atomic.Bool
	prefixLocalityWeight  atomic.Uint64
}

// NodeWarmup is the per-node runtime warmup setting: whether proactive warmup is
// enabled for the node and which models to keep resident on it.
type NodeWarmup struct {
	Enabled bool     `json:"enabled"`
	Models  []string `json:"models"`
}

// sortCloudsByPriority orders providers highest-priority-first, in place.
// Stable so equal-priority providers (the common case: priority left at its
// zero-value default) keep their original insertion order, matching this
// package's existing "first enabled" behavior when no priority is set.
func sortCloudsByPriority(clouds []config.CloudProvider) {
	sort.SliceStable(clouds, func(i, j int) bool {
		return clouds[i].Priority > clouds[j].Priority
	})
}

func New(cfg config.RoutingConfig, nodesCfg []config.NodeConfig, clouds []config.CloudProvider) *Router {
	// rr is assigned the real *Router immediately after it's constructed
	// below (once, at the end of this function) - the transport is built
	// first (client is needed while constructing per-node runtime probes,
	// further down) so DialTLSContext closes over rr by reference instead
	// of requiring the Router to already exist. By the time any real dial
	// happens, New() has returned and rr is set. See tls_dial.go.
	var rr *Router
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return rr.dialTLSContext(ctx, network, addr)
		},
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport, CheckRedirect: noRedirect}
	nodes := make([]*NodeState, len(nodesCfg))
	for i, n := range nodesCfg {
		ns := &NodeState{
			Name:              n.Name,
			URL:               n.URL,
			Host:              hostOrDefault(n.Host, n.URL),
			GPUModel:          n.GPUModel,
			NvidiaIndex:       n.NvidiaIndex,
			VRAMTotalMBConfig: n.VRAMTotalMB,
			VRAMOverrides:     n.VRAMOverrides,
			MaxInFlight:       n.MaxInFlight,
			Healthy:           true,
			FirstSeenAt:       time.Now(),
			Runtime:           n.Runtime,
		}
		if n.Runtime == "auto" {
			ns.autoDetect = true
			// probe is nil until first detection in pollNode
		} else {
			ns.probe = runtimepkg.NewProbe(n.Runtime, client)
		}
		nodes[i] = ns
	}
	cloudsCopy := make([]config.CloudProvider, len(clouds))
	copy(cloudsCopy, clouds)
	sortCloudsByPriority(cloudsCopy)
	prev := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		prev[n.Name] = true // assume healthy at start
	}
	upstreamTimeout := time.Duration(cfg.UpstreamTimeoutMs) * time.Millisecond
	if upstreamTimeout <= 0 {
		upstreamTimeout = 120 * time.Second
	}
	maxRetries := cfg.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 2
	}
	affinityTTL := 10 * time.Minute
	if cfg.SessionAffinityTTL != "" {
		if d, err := time.ParseDuration(cfg.SessionAffinityTTL); err == nil && d > 0 {
			affinityTTL = d
		}
	}
	nvidiaPollInterval := time.Duration(cfg.NvidiaPollIntervalMs) * time.Millisecond
	if nvidiaPollInterval <= 0 {
		nvidiaPollInterval = 30 * time.Second
	}
	// r.interval has no <=0 fallback below unlike every sibling ticker in
	// this function - time.NewTicker(r.interval) in Start panics on a
	// non-positive duration, only reachable by a Router built directly with
	// PollIntervalMs unset (bypassing config.Validate(), which defaults it
	// to 2000ms - tests, embedding).
	pollInterval := time.Duration(cfg.PollIntervalMs) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	// Queue config: 0 means disabled (immediate fallthrough to cloud/503).
	// config.Validate() sets the production defaults (30s, depth 100).
	// Tests that construct RoutingConfig{} directly bypass Validate() and get
	// no queue, which is correct - they test 503/cloud paths, not queuing.
	queueTimeout := time.Duration(cfg.QueueTimeoutMs) * time.Millisecond
	queueMaxDepth := cfg.QueueMaxDepth
	healthFailureThreshold := cfg.HealthFailureThreshold
	if healthFailureThreshold <= 0 {
		healthFailureThreshold = 3
	}
	healthSuccessThreshold := cfg.HealthSuccessThreshold
	if healthSuccessThreshold <= 0 {
		healthSuccessThreshold = 2
	}
	thermalWatchdog := cfg.ThermalWatchdog
	if thermalWatchdog.Enabled && thermalWatchdog.ConsecutiveBreaches <= 0 {
		thermalWatchdog.ConsecutiveBreaches = 3
	}
	r := &Router{
		nodes:                    nodes,
		strategy:                 cfg.Strategy,
		fallback:                 cfg.Fallback,
		interval:                 pollInterval,
		client:                   client,
		tlsTransport:             transport,
		rules:                    cfg.Rules,
		clouds:                   cloudsCopy,
		discoveredURLs:           make(map[string]struct{}),
		prevHealthy:              prev,
		prevAgentPresent:         make(map[string]bool),
		tagsCache:                make(map[string]*TagsCache),
		tagsInflight:             make(map[string]*tagsInflightEntry),
		showCache:                make(map[string]modelShowCacheEntry),
		upstreamTimeout:          upstreamTimeout,
		maxRetries:               maxRetries,
		healthFailureThreshold:   healthFailureThreshold,
		healthSuccessThreshold:   healthSuccessThreshold,
		thermalWatchdog:          thermalWatchdog,
		affinity:                 make(map[string]*affinityEntry),
		affinityTTL:              affinityTTL,
		sessionAffinity:          cfg.SessionAffinity,
		modelDigests:             make(map[string]string),
		nodeWarmup:               make(map[string]NodeWarmup),
		marborAgents:             make(map[string]MarborAgentConfig),
		schedLastFired:           make(map[string]string),
		lastUsed:                 make(map[string]time.Time),
		pinned:                   make(map[string]map[string]bool),
		lastEvictAt:              make(map[string]time.Time),
		warmReserved:             make(map[string]map[string]warmReservation),
		nvidiaCache:              make(map[int]GPUStats),
		nvidiaPollInterval:       nvidiaPollInterval,
		notifyCh:                 make(chan struct{}),
		maxInFlightPerNode:       cfg.MaxInFlightPerNode,
		lastAccuracyLogAt:        time.Now(),
		lastTimeOfDayPrewarmHour: -1,
		prefixStore:              newPrefixLocalityStore(),
	}
	r.prefixLocalityEnabled.Store(cfg.PrefixLocalityEnabled)
	r.prefixLocalityWeight.Store(math.Float64bits(cfg.PrefixLocalityWeight))
	r.SetModelAliases(cfg.ModelAliases)
	r.SetFallbackChains(cfg.FallbackChains)
	r.SetLocalDegradationChains(cfg.LocalDegradationChains)
	r.SetCloudOnlyModels(cfg.CloudOnlyModels)
	if cfg.CloudOnlyListUnreadable {
		r.SetCloudOnlyUnreadable()
	}
	r.queueTimeoutMs.Store(queueTimeout.Milliseconds())
	r.SetQueueMaxDepth(queueMaxDepth)
	r.overflowSLAMs.Store(int64(cfg.OverflowSLAMs))
	rr = r
	return r
}

func (r *Router) SetWarmupConfig(cfg config.WarmupConfig) {
	r.mu.Lock()
	r.warmupCfg = cfg
	r.mu.Unlock()
}

func (r *Router) SetTimezone(tz string) {
	r.mu.Lock()
	r.timezone = tz
	r.mu.Unlock()
}

func (r *Router) Timezone() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.timezone
}

// TriggerWarmup fires an immediate warmup ping cycle for all configured models.
// Safe to call concurrently; each (model, node) pair runs in its own goroutine.
//
// The cycle runs in the background after TriggerWarmup returns, so it must not
// be tied to the caller's cancellation: an HTTP handler's request context ends
// the moment the response is written, which aborted every in-flight warmup ping
// with "context canceled". Values are kept, cancellation is not inherited.
func (r *Router) TriggerWarmup(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	go safeRun("pingWarmupModels", func() { r.pingWarmupModels(ctx) })
}

// SetNodeWarmup sets the per-node runtime warmup config (admin-toggled, KV-
// persisted). Disabling with an empty model list removes the node from the warm
// set entirely. Safe for concurrent use.
func (r *Router) SetNodeWarmup(name string, enabled bool, models []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodeWarmup == nil {
		r.nodeWarmup = make(map[string]NodeWarmup)
	}
	if !enabled && len(models) == 0 {
		delete(r.nodeWarmup, name)
		return
	}
	cp := append([]string(nil), models...)
	r.nodeWarmup[name] = NodeWarmup{Enabled: enabled, Models: cp}
	// Config change re-arms warmup: an operator turning keep-warm back on (or
	// changing which models it covers) always wins over a prior unload's
	// suppression, else a still-suppressed model would never warm again.
	r.clearAllWarmupSuppress(name)
}

// NodeWarmupSetting returns a copy of the per-node warmup config for name (the
// zero value if unset).
func (r *Router) NodeWarmupSetting(name string) NodeWarmup {
	r.mu.RLock()
	defer r.mu.RUnlock()
	nw := r.nodeWarmup[name]
	return NodeWarmup{Enabled: nw.Enabled, Models: append([]string(nil), nw.Models...)}
}

// MarborAgentConfig is the router's in-memory view of a host's Marbor Agent
// poll configuration: whether the agent is enabled, which port it listens
// on, and the bearer token marbor presents when polling it. One config
// per physical host, shared by every node row on that host.
type MarborAgentConfig struct {
	Enabled bool
	Port    int
	Token   string `json:"-"`
	// Scheme is the agent's own transport scheme ("http" or "https"),
	// independent of the node's runtime URL scheme - see
	// store.MarborAgentRecord.Scheme's doc comment. Always "http" or "https";
	// SetMarborAgent defaults it to "http" if passed empty.
	Scheme string
}

// SetMarborAgent sets the per-HOST Marbor Agent poll config (admin-toggled,
// store-persisted by the caller under the same host key). Disabling removes
// the host from the map entirely so pollAgentHost's "no agent configured"
// branch runs on the next poll, clearing any previously-reported agent
// fields for every node on that host.
func (r *Router) SetMarborAgent(host string, enabled bool, port int, token string, scheme string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.marborAgents == nil {
		r.marborAgents = make(map[string]MarborAgentConfig)
	}
	if !enabled {
		delete(r.marborAgents, host)
		return
	}
	if scheme == "" {
		scheme = "http"
	}
	r.marborAgents[host] = MarborAgentConfig{Enabled: true, Port: port, Token: token, Scheme: scheme}
}

// MarborAgentSetting returns the agent config for the HOST that name's node
// belongs to, and whether one is configured (enabled) at all. Callers that
// already have a host string (e.g. pollAgentHost) should index marborAgents
// directly instead - this is the node-name-based convenience for admin.go
// handlers that still receive a node name from the URL path.
func (r *Router) MarborAgentSetting(name string) (MarborAgentConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	host, ok := r.hostOfLocked(name)
	if !ok {
		return MarborAgentConfig{}, false
	}
	cfg, ok := r.marborAgents[host]
	return cfg, ok
}

// MarborAgentSettingByHost returns the agent config for a bare host string
// directly (no node-name resolution) - for callers like validateTLSPatch
// that must check the config for a node's RESULTING host (post-patch),
// which a name-based lookup cannot express since name still resolves to the
// node's CURRENT (pre-mutation) host.
func (r *Router) MarborAgentSettingByHost(host string) (MarborAgentConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cfg, ok := r.marborAgents[host]
	return cfg, ok
}

// NodeHost returns the Host that name's node belongs to, and whether name
// was found at all. admin.go handlers use this to resolve a node name (from
// the URL path) to the shared host key before reading/writing marbor_agent -
// see SetMarborAgent/MarborAgentSetting's doc comments.
func (r *Router) NodeHost(name string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hostOfLocked(name)
}

// hostOfLocked returns the Host of the node named name - caller must already
// hold r.mu (read or write lock).
func (r *Router) hostOfLocked(name string) (string, bool) {
	for _, n := range r.nodes {
		if n.Name == name {
			n.RLock()
			host := n.Host
			n.RUnlock()
			return host, true
		}
	}
	return "", false
}

// ControlConfig is the router's in-memory view of a node's accepted
// ControlDriver configuration - Driver/Identifier are the operator-
// accepted values lifecycle actions read; Configured is false until an
// operator explicitly accepts one.
type ControlConfig struct {
	Driver     string
	Identifier string
	Configured bool
	// StartCommand is the Process driver's launch command - only
	// meaningful when Driver=="process", carried alongside Driver/Identifier
	// so a lifecycle dispatch never has to re-read the store mid-request.
	StartCommand string
}

// SetNodeControl sets the per-node ControlDriver config (admin-toggled,
// store-persisted by the caller). Removing the node from the map entirely
// on !configured mirrors SetMarborAgent's disable behavior.
func (r *Router) SetNodeControl(name string, cfg ControlConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodeControl == nil {
		r.nodeControl = make(map[string]ControlConfig)
	}
	if !cfg.Configured {
		delete(r.nodeControl, name)
		return
	}
	r.nodeControl[name] = cfg
}

// NodeControlSetting returns the accepted ControlDriver config for name and
// whether one is configured at all.
func (r *Router) NodeControlSetting(name string) (ControlConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cfg, ok := r.nodeControl[name]
	return cfg, ok
}

func (r *Router) SetDockerConfig(cfg config.DockerConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dockerCfg = cfg
}

func (r *Router) SetWebhookConfig(cfg config.WebhookConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.webhookCfg = cfg
}

// fireWebhook sends a node-state-change notification to the configured webhook
// URL in a goroutine. Errors are logged but never propagate to the caller.
func (r *Router) fireWebhook(event, nodeName, nodeURL string) {
	r.mu.RLock()
	cfg := r.webhookCfg
	r.mu.RUnlock()
	if !cfg.Enabled || cfg.URL == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[router] panic in goroutine: %v", truncateForLog(fmt.Sprint(r), maxLogValueBytes))
			}
		}()
		payload := map[string]string{
			"event": event,
			"node":  nodeName,
			"url":   nodeURL,
			"time":  time.Now().UTC().Format(time.RFC3339),
		}
		body, err := json.Marshal(payload)
		if err != nil {
			log.Printf("webhook: marshal payload: %v", err)
			return
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, cfg.URL, bytes.NewReader(body))
		if err != nil {
			log.Printf("webhook: create request: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.Secret != "" {
			mac := hmac.New(sha256.New, []byte(cfg.Secret))
			mac.Write(body)
			sig := hex.EncodeToString(mac.Sum(nil))
			req.Header.Set("X-Marbor-Signature", fmt.Sprintf("sha256=%s", sig))
		}
		client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect}
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("webhook: post %q: %v", strings.TrimRight(cfg.URL, "/"), err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			log.Printf("webhook: server returned %d for event %s", resp.StatusCode, event)
		}
	}()
}

func (r *Router) Rules() []config.RoutingRule {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]config.RoutingRule(nil), r.rules...)
}

func (r *Router) AddRule(rule config.RoutingRule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rules = append(r.rules, rule)
}

func (r *Router) RemoveRule(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, rule := range r.rules {
		if rule.ID == id {
			r.rules = append(r.rules[:i], r.rules[i+1:]...)
			break
		}
	}
}

func (r *Router) ToggleRule(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, rule := range r.rules {
		if rule.ID == id {
			r.rules[i].Enabled = !r.rules[i].Enabled
			break
		}
	}
}

// validStrategies is the set of accepted routing strategy values.
var validStrategies = map[string]bool{
	"warm-first":        true,
	"least-connections": true,
	"round-robin":       true,
	"vram-aware":        true,
}

func (r *Router) SetStrategy(strategy string) error {
	if !validStrategies[strategy] {
		return fmt.Errorf("unknown routing strategy %q (valid: warm-first, least-connections, round-robin, vram-aware)", strategy)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.strategy = strategy
	return nil
}

// Strategy returns the current routing strategy.
func (r *Router) Strategy() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.strategy
}

// RouteCloud returns the first enabled cloud provider as fallback when no local
// nodes are available. It returns a pointer to a *copy* of the provider, never a
// pointer into the r.clouds slice: SetClouds (SIGHUP reload) replaces that slice
// under the write lock, so an aliased pointer could be read concurrently or go
// stale mid-request. The copy is safe to read without holding r.mu.
func (r *Router) RouteCloud() *config.CloudProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i := range r.clouds {
		if r.clouds[i].Enabled {
			cp := r.clouds[i]
			return &cp
		}
	}
	return nil
}

func (r *Router) SetClouds(providers []config.CloudProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clouds = make([]config.CloudProvider, len(providers))
	copy(r.clouds, providers)
	sortCloudsByPriority(r.clouds)
}

// SetLiteLLM updates the LiteLLM integration config. When Enabled, CloudChain
// ignores the per-provider list entirely and routes cloud fallback through
// the single LiteLLM endpoint instead - LiteLLM owns provider ordering and
// retries internally once a request reaches it, so running both this
// package's priority chain and LiteLLM's own chain at the same time would
// double-manage failover.
func (r *Router) SetLiteLLM(cfg config.LiteLLMConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.liteLLM = cfg
}

// CloudChain returns every enabled cloud provider as a priority-ordered
// snapshot for cloud fallback, or - when LiteLLM integration is enabled - a
// single synthetic provider pointing at the LiteLLM endpoint. Every element
// is a copy, never an alias into r.clouds, matching the invariant RouteCloud
// documents above: SetClouds/SetLiteLLM can replace the backing state under
// the write lock at any time, and a caller mid-request must not observe that.
func (r *Router) CloudChain() []config.CloudProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.liteLLM.Enabled && r.liteLLM.URL != "" {
		return []config.CloudProvider{{
			Name:     "litellm",
			Provider: "openai",
			BaseURL:  r.liteLLM.URL,
			APIKey:   r.liteLLM.APIKey,
			Enabled:  true,
		}}
	}
	out := make([]config.CloudProvider, 0, len(r.clouds))
	for _, cp := range r.clouds {
		if cp.Enabled {
			out = append(out, cp)
		}
	}
	return out
}

func (n *NodeState) Lock() {
	n.mu.Lock()
}

func (n *NodeState) Unlock() {
	n.mu.Unlock()
}

func (n *NodeState) RLock() {
	n.mu.RLock()
}

func (n *NodeState) RUnlock() {
	n.mu.RUnlock()
}

// GetRuntime returns n.Runtime under RLock. Runtime is written under Lock by
// pollNode's auto-detect path, so every read site must go through this
// accessor rather than a bare field read.
func (n *NodeState) GetRuntime() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.Runtime
}

// localNow converts now into the configured timezone (routing.timezone), or
// returns it unchanged if unset/"Local"/invalid. Shared by every caller that
// needs the operator-configured wall-clock hour/day (RecordTransition,
// RunPredictionCycle, runSchedules) so they can never diverge from each
// other or from the OS-local zone the binary happens to run under.
func (r *Router) localNow(now time.Time) time.Time {
	r.mu.RLock()
	tz := r.timezone
	r.mu.RUnlock()

	if tz != "" && tz != "Local" {
		if l, err := time.LoadLocation(tz); err == nil {
			now = now.In(l)
		}
	}
	return now
}

// safeRun invokes fn, recovering and logging any panic instead of letting it
// escape. Go has no per-goroutine crash isolation - an unrecovered panic in
// ANY goroutine (not just main's) terminates the entire process, and this
// marbor is architecturally a single process for the whole fleet. Start's
// background maintenance tasks all run against persisted/live state that can
// contain surprises (a stale DB row, an unexpected node response); one bad
// input in any of them must degrade that one task for one cycle, never take
// the whole marbor down and lock an operator out of everything they run.
func safeRun(label string, fn func()) {
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("router: recovered panic in %s: %v", label, truncateForLog(fmt.Sprint(rec), maxLogValueBytes))
		}
	}()
	fn()
}

func (r *Router) Start(ctx context.Context) {
	safeRun("pollNvidiaAll", r.pollNvidiaAll)
	safeRun("pollAll", r.pollAll)
	safeRun("pollAgentHosts", r.pollAgentHosts)
	safeRun("discoverAndAddDockerNodes", r.discoverAndAddDockerNodes)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	dockerInterval := 30 * time.Second
	r.mu.RLock()
	if r.dockerCfg.PollIntervalMs > 0 {
		dockerInterval = time.Duration(r.dockerCfg.PollIntervalMs) * time.Millisecond
	}
	r.mu.RUnlock()
	dockerTicker := time.NewTicker(dockerInterval)
	defer dockerTicker.Stop()

	nvidiaTicker := time.NewTicker(r.nvidiaPollInterval)
	defer nvidiaTicker.Stop()

	// Sweep expired affinity entries at half the TTL interval to avoid
	// holding memory for sessions that have been idle for >1 TTL.
	sweepInterval := r.affinityTTL / 2
	if sweepInterval < time.Minute {
		sweepInterval = time.Minute
	}
	sweepTicker := time.NewTicker(sweepInterval)
	defer sweepTicker.Stop()

	// Warmup ticker: always runs so per-node warmup toggled at runtime via the
	// admin API (or a scheduled warmup) takes effect without a restart.
	// pingWarmupModels is a fast no-op when there is nothing to warm, and the
	// interval is guarded against zero (config.Validate sets 5m in production;
	// a Router built directly in a test may leave it unset, and NewTicker(0)
	// would panic).
	r.mu.RLock()
	warmupInterval := time.Duration(r.warmupCfg.IntervalMs) * time.Millisecond
	r.mu.RUnlock()
	if warmupInterval <= 0 {
		warmupInterval = 5 * time.Minute
	}
	go safeRun("pingWarmupModels", func() { r.pingWarmupModels(ctx) }) // initial ping on startup
	warmupTicker := time.NewTicker(warmupInterval)
	defer warmupTicker.Stop()
	warmupTickerC := warmupTicker.C

	// Schedule ticker: evaluates time-of-day warmup/drain/undrain schedules once
	// a minute (runSchedules dedupes so it fires each schedule at most once per
	// matching minute).
	scheduleTicker := time.NewTicker(1 * time.Minute)
	defer scheduleTicker.Stop()

	// Warm-state flush ticker: Tier 2 of persistence - snapshots the full residency
	// map to SQLite every 60s so drift the immediate lifecycle writes miss (VRAM,
	// last-used) is captured even without a load/unload event.
	warmStateTicker := time.NewTicker(warmStateFlushInterval)
	defer warmStateTicker.Stop()

	predictiveTicker := time.NewTicker(5 * time.Minute)
	defer predictiveTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Run asynchronously, but skip this tick if the previous pollAll
			// (bounded by each pollNode's 5s timeout) hasn't finished yet -
			// otherwise a hung node would let poll cycles stack goroutines.
			if r.pollInFlight.CompareAndSwap(false, true) {
				go func() {
					defer r.pollInFlight.Store(false)
					safeRun("pollAll", r.pollAll)
				}()
			}
			// Runs alongside pollAll, not nested inside it - one poll per
			// physical host (see pollAgentHosts), independent of the
			// per-node /api/ps health poll's own in-flight guard above.
			// CAS-guarded so a slow/unreachable agent host can't let
			// overlapping cycles race stale telemetry against a newer one.
			if r.agentPollInFlight.CompareAndSwap(false, true) {
				go func() {
					defer r.agentPollInFlight.Store(false)
					safeRun("pollAgentHosts", r.pollAgentHosts)
				}()
			}
		case <-dockerTicker.C:
			if r.dockerInFlight.CompareAndSwap(false, true) {
				go func() {
					defer r.dockerInFlight.Store(false)
					safeRun("discoverAndAddDockerNodes", r.discoverAndAddDockerNodes)
				}()
			}
		case <-nvidiaTicker.C:
			if r.nvidiaInFlight.CompareAndSwap(false, true) {
				go func() {
					defer r.nvidiaInFlight.Store(false)
					safeRun("pollNvidiaAll", r.pollNvidiaAll)
				}()
			}
		case <-sweepTicker.C:
			safeRun("sweepAffinity", r.sweepAffinity)
			safeRun("FlushAffinity", r.FlushAffinity)
			// Reuses this existing ticker rather than starting a new
			// background loop - its cadence (affinityTTL/2, floored at 1m)
			// is at or below prefix locality's own TTL/2 target (5m for the
			// fixed 10m TTL), so entries are never retained past their TTL
			// by more than one extra tick in the worst case.
			if r.prefixLocalityEnabled.Load() {
				safeRun("sweepPrefixLocality", r.prefixStore.sweep)
			}
		case <-warmupTickerC:
			go safeRun("pingWarmupModels", func() { r.pingWarmupModels(ctx) })
		case <-scheduleTicker.C:
			// Backgrounded like pingWarmupModels/FlushWarmState above - a
			// warmup/unload schedule's WarmModels/UnloadModels call blocks
			// synchronously on each model's HTTP round trip (up to
			// warmupPingTimeout each), and running it inline on this select
			// loop would delay every other periodic tick (health polling,
			// discovery, warm-state flush) for as long as a slow node takes.
			go safeRun("runSchedules", func() { r.runSchedules(ctx, time.Now()) })
		case <-warmStateTicker.C:
			go safeRun("FlushWarmState", r.FlushWarmState)
		case <-predictiveTicker.C:
			if r.predictiveInFlight.CompareAndSwap(false, true) {
				go func() {
					defer r.predictiveInFlight.Store(false)
					safeRun("RunPredictionCycle", func() { r.RunPredictionCycle(ctx, time.Now()) })
				}()
			}
		}
	}
}

// AddNode registers a node with the router, or - if a node with the same
// Name is already live - upserts its config in place. This mirrors
// sqliteStore.UpsertNode's INSERT OR REPLACE-by-name semantics exactly: the
// DB layer has always treated a repeat POST /admin/nodes for an existing
// name as "replace this row's config," never as "add a second row." Before
// this fix, the in-memory router disagreed - it silently appended a SECOND
// live *NodeState for the same name (independently polled, doubling that
// node's perceived capacity/routing weight) while the DB still correctly
// held one row, an inconsistency that self-healed only on the next marbor
// restart (DB rehydration produces one node). Reachable today via a plain
// double-click of "Add Node" in the UI, and would become a routine
// operation once fleet registration is automated (e.g. a re-run Ansible
// playbook). Upsert is done by mutating the EXISTING *NodeState in place
// (never replacing the pointer), so telemetry/health/warm-residency/session-
// affinity tracked against this node's identity survive the upsert for free
// - there is no separate "preserve vs. reset" step to get wrong.
// AddNode registers n as a new node, or upserts config fields onto an
// existing node of the same name. Returns true if the node was actually
// added/upserted, false if it was rejected (invalid URL, or a URL collision
// with a differently-named existing node) - callers that track discovered
// URLs (health.go's Docker auto-discovery) need this signal so a rejected
// node's URL isn't marked as "already handled" forever.
func (r *Router) AddNode(n config.NodeConfig) bool {
	// Defense-in-depth: reject invalid or link-local/metadata node URLs even when
	// they arrive from the store overlay or Docker discovery, which bypass
	// config.Validate. Prevents an SSRF relay from a persisted/discovered node.
	if err := config.ValidateNodeURL(n.URL); err != nil {
		log.Printf("router: rejecting node %q: %v", n.Name, err)
		return false
	}
	// Reject a node whose URL already resolves to an existing, differently-named
	// node. config.Validate() only catches duplicate URLs within a single
	// config.yaml; it cannot see nodes that arrived from the DB store overlay,
	// the admin "add node" API, or Docker auto-discovery, all of which funnel
	// through AddNode. Without this check, the SAME physical backend can end up
	// registered twice under two names (e.g. a statically-configured "pve" and
	// an auto-discovered "discovered-ollama-1" both pointing at
	// 192.168.1.115:11434), which silently doubles perceived capacity and splits
	// that node's usage/eviction accounting across two independent NodeStates.
	// Comparison is normalized (case-insensitive scheme/host, trailing-slash
	// agnostic) so cosmetic differences don't defeat the check. First-seen wins;
	// the duplicate is logged loudly and dropped rather than silently added.
	//
	// While walking r.nodes for that check, also look for an existing node
	// with the SAME name - if found, this call is an upsert, not a fresh add.
	// Held as a single write lock through both the existence scan and whichever
	// branch (upsert-in-place or append) is taken: two concurrent
	// AddNode calls for the same new name could otherwise both scan under a
	// released RLock, both find no match, and both append separate NodeStates
	// with identical names (a check-then-append TOCTOU). r.mu is always the
	// outer lock relative to a node's own n.mu elsewhere in this file (see
	// DrainNode/UndrainNode), so nesting existingByName.mu.Lock() inside this
	// r.mu.Lock() below matches the established ordering.
	normURL := config.NormalizeNodeURL(n.URL)
	r.nodeLifecycleMu.Lock()
	defer r.nodeLifecycleMu.Unlock()
	r.mu.Lock()
	var existingByName *NodeState
	for _, existing := range r.nodes {
		if existing.Name == n.Name {
			existingByName = existing
			continue
		}
		if config.NormalizeNodeURL(existing.URL) == normURL {
			r.mu.Unlock()
			log.Printf("router: WARNING: rejecting node %q (%q): URL already registered as node %q - refusing to register the same backend twice under different names", n.Name, n.URL, existing.Name)
			return false
		}
	}

	if existingByName != nil {
		// Upsert-by-name: update config fields on the SAME NodeState rather
		// than appending a new one. Deliberately unconditional on the URL
		// changing too - the DB's INSERT OR REPLACE already replaces the URL
		// on a same-name POST with zero protection, so matching that is the
		// correct minimal fix, not a new restriction.
		existingByName.mu.RLock()
		oldURL := existingByName.URL
		existingByName.mu.RUnlock()
		urlChanging := oldURL != n.URL
		var st store.Store
		if urlChanging {
			// A URL change publishes a brand-new NodeState instead of
			// rewriting the live one: request handlers read node.URL without
			// the node lock after Route returns, so an in-place write would
			// race them. Prior live telemetry (health history, loaded
			// models, failures) is stale for a new URL and starts fresh;
			// draining is an explicit operator choice and is carried over,
			// so a URL fix does not silently un-drain a node.
			replacement := r.replacementNodeState(existingByName, n.URL, hostOrDefault(n.Host, n.URL))
			st = r.swapNodeForURLChange(existingByName, replacement, oldURL)
			existingByName = replacement
		}
		// Only fields whose value actually changed are written, so an
		// unchanged re-submit never touches what lock-free readers see.
		newHost := hostOrDefault(n.Host, n.URL)
		existingByName.mu.Lock()
		if existingByName.Host != newHost {
			existingByName.Host = newHost
		}
		if existingByName.GPUModel != n.GPUModel {
			existingByName.GPUModel = n.GPUModel
		}
		if existingByName.NvidiaIndex != n.NvidiaIndex {
			existingByName.NvidiaIndex = n.NvidiaIndex
		}
		// VRAMOverrides is deliberately NOT overwritten here -
		// unlike MaxInFlight, it is now live-mutable via PatchNode/node_overrides,
		// and config.NodeConfig.VRAMOverrides is never populated by any live
		// upsert caller (e.g. handleAddNode's POST /admin/nodes body never
		// carries it). Overwriting it here would silently wipe an
		// operator-declared override on every basic-field edit. Matches how
		// DeclaredGPUIndices/ParallelismType/ParallelismWidth/TLSFingerprint
		// are already excluded from this block for the same reason.
		if existingByName.MaxInFlight != n.MaxInFlight {
			existingByName.MaxInFlight = n.MaxInFlight
		}
		runtimeChanged := existingByName.Runtime != n.Runtime
		if runtimeChanged {
			existingByName.Runtime = n.Runtime
		}
		// A re-submitted declared total replaces the old one; an omitted
		// total (0) keeps whatever was declared before, same as the other
		// live-patchable fields above.
		if n.VRAMTotalMB > 0 {
			existingByName.VRAMTotalMBConfig = n.VRAMTotalMB
			if existingByName.VRAMSource != "agent" && existingByName.VRAMSource != "nvidia" {
				existingByName.VRAMTotalMB = n.VRAMTotalMB
				existingByName.VRAMSource = "declared"
			}
		}
		if wantAuto := n.Runtime == "auto"; runtimeChanged || existingByName.autoDetect != wantAuto {
			if wantAuto {
				existingByName.autoDetect = true
				existingByName.probe = nil // re-armed; pollNode probes on next cycle
			} else {
				existingByName.autoDetect = false
				existingByName.probe = runtimepkg.NewProbe(n.Runtime, r.client)
			}
		}
		existingByName.mu.Unlock()
		r.mu.Unlock()
		if urlChanging {
			deleteWarmStateForURLChange(st, n.Name)
		}
		// Refresh immediately against the (possibly new) URL/runtime, same as
		// a fresh AddNode. pollNode is a single one-shot probe - it is not a
		// persistent per-node loop (recurring polling comes from pollAll on
		// Router.Start's ticker, which re-reads r.nodes every cycle) - so
		// calling it again here cannot leak a goroutine or race a prior
		// invocation for this node past its own single pass.
		go r.pollNode(existingByName)
		return true
	}

	node := &NodeState{
		Name:              n.Name,
		URL:               n.URL,
		Host:              hostOrDefault(n.Host, n.URL),
		GPUModel:          n.GPUModel,
		NvidiaIndex:       n.NvidiaIndex,
		VRAMTotalMBConfig: n.VRAMTotalMB,
		VRAMOverrides:     n.VRAMOverrides,
		MaxInFlight:       n.MaxInFlight,
		Healthy:           true,
		FirstSeenAt:       time.Now(),
		Runtime:           n.Runtime,
	}
	if n.VRAMTotalMB > 0 {
		// Visible from the first listing, not only after the first health poll.
		node.VRAMTotalMB = n.VRAMTotalMB
		node.VRAMSource = "declared"
	}
	if n.Runtime == "auto" {
		node.autoDetect = true
		// probe is nil until first detection in pollNode
	} else {
		node.probe = runtimepkg.NewProbe(n.Runtime, r.client)
	}
	r.nodes = append(r.nodes, node)
	r.mu.Unlock()
	// Start polling immediately
	go r.pollNode(node)
	return true
}

func (r *Router) RemoveNode(name string) {
	// Held for the whole function, including the post-r.mu sweeps below, so a
	// same-name AddNode cannot interleave and have its fresh per-node state
	// swept away (see nodeLifecycleMu).
	r.nodeLifecycleMu.Lock()
	defer r.nodeLifecycleMu.Unlock()
	r.mu.Lock()
	var urlToRemove, hostRemoved string
	for i, n := range r.nodes {
		if n.Name == name {
			urlToRemove, hostRemoved = n.URL, n.Host
			r.nodes = append(r.nodes[:i], r.nodes[i+1:]...)
			break
		}
	}
	delete(r.prevHealthy, name)
	delete(r.prevAgentPresent, name)
	// marborAgents is keyed by Host, shared by every node on that host - only
	// drop the entry once no other node still references this host, so
	// removing one node on a multi-runtime host doesn't disable the agent
	// for its siblings.
	if hostRemoved != "" {
		stillShared := false
		for _, n := range r.nodes {
			if n.Host == hostRemoved {
				stillShared = true
				break
			}
		}
		if !stillShared {
			delete(r.marborAgents, hostRemoved)
		}
	}
	if urlToRemove != "" {
		delete(r.discoveredURLs, urlToRemove)
		r.tagsMu.Lock()
		delete(r.tagsCache, urlToRemove)
		r.tagsMu.Unlock()
	}
	// pinned is guarded by r.mu itself (see its field doc comment) - clear
	// here while still holding it.
	delete(r.pinned, name)
	st := r.store
	r.mu.Unlock()

	// The remaining per-node state below is each guarded by its own
	// mutex, not r.mu, so it's cleaned up after releasing r.mu rather than
	// nesting a new lock inside r.mu (avoids introducing a new lock-ordering
	// dependency). Previously RemoveNode left affinity/lastUsed/
	// warmReserved/lastKnownVRAM/lastEvictAt entirely untouched - e.g.
	// affinity pins kept steering sessions to the removed/dead node's
	// address until natural TTL expiry (default 10m).

	// affinity is keyed by session ID with a nodeURL field, not by node
	// name - sweep for entries pointing at the removed node's URL.
	if urlToRemove != "" {
		r.affinityMu.Lock()
		for sessionID, entry := range r.affinity {
			if entry.nodeURL == urlToRemove {
				delete(r.affinity, sessionID)
			}
		}
		r.affinityMu.Unlock()
	}

	// lastUsed/lastKnownVRAM are keyed by modelKey(node, model), where node
	// is the node's Name (same convention as SetPinnedModels/IsPinned's
	// `node string` param) - delete every key with this node's prefix. The
	// "\x00" separator in modelKey means a prefix match can't collide with
	// a different node whose name happens to start with this one's.
	prefix := name + "\x00"
	r.lruMu.Lock()
	delete(r.lastUsedCount, name)
	delete(r.lastUsedKeys, name)
	for k := range r.lastUsed {
		if strings.HasPrefix(k, prefix) {
			delete(r.lastUsed, k)
		}
	}
	r.lruMu.Unlock()

	r.vramSeenMu.Lock()
	delete(r.lastKnownCount, name)
	delete(r.lastKnownKeys, name)
	for k := range r.lastKnownVRAM {
		if strings.HasPrefix(k, prefix) {
			delete(r.lastKnownVRAM, k)
		}
	}
	r.vramSeenMu.Unlock()

	r.evictMu.Lock()
	delete(r.lastEvictAt, name)
	delete(r.evictClaimID, name)
	delete(r.warmReserved, name)
	r.evictMu.Unlock()
	r.dropNodeLogKeys(name)

	// B1 ROUTER-05: warmupSuppressed (keyed by node name) and showCache
	// (keyed by "nodeURL|tag") used to survive RemoveNode entirely - a ghost
	// warmupSuppressed entry forever reported the removed node as suppressed
	// if the name were ever reused, and showCache accumulated dead entries
	// for the removed node's URL until their own 30s TTL/size-cap eviction.
	// Neither is catastrophic (showCache is TTL'd and size-capped;
	// warmupSuppressed is invisible unless the name is reused) but both are
	// a one-line delete/purge with no risk, so clean them up here too.
	r.clearAllWarmupSuppress(name)
	if urlToRemove != "" {
		r.showMu.Lock()
		prefix := urlToRemove + "|"
		for k := range r.showCache {
			if strings.HasPrefix(k, prefix) {
				delete(r.showCache, k)
			}
		}
		r.showMu.Unlock()
	}

	// Drop the removed node's warm state immediately (Tier 1): its residency is
	// no longer meaningful and must not be restored on the next start.
	if st != nil {
		if err := st.DeleteWarmStateByNode(name); err != nil {
			log.Printf("warmstate: delete node %q: %v", name, err)
		}
	}
}

// SyncNodes reconciles the live node pool against a new config slice.
// Nodes present in the config but not in the current pool are added.
// Nodes in the current pool but absent from the config are removed.
// Nodes present in both (matched by name AND URL) are left untouched so
// in-flight connections and health history are not disrupted.
func (r *Router) SyncNodes(newNodes []config.NodeConfig) (added, removed int) {
	// Build lookup sets.
	newByName := make(map[string]config.NodeConfig, len(newNodes))
	for _, n := range newNodes {
		newByName[n.Name] = n
	}

	r.mu.RLock()
	currentNames := make(map[string]string, len(r.nodes)) // name -> URL
	for _, n := range r.nodes {
		currentNames[n.Name] = n.URL
	}
	r.mu.RUnlock()

	// Remove nodes that are no longer in config.
	for name := range currentNames {
		if _, ok := newByName[name]; !ok {
			r.RemoveNode(name)
			removed++
		}
	}

	// Add nodes that are new in config.
	for _, n := range newNodes {
		if existingURL, ok := currentNames[n.Name]; !ok || existingURL != n.URL {
			if ok {
				// Same name, different URL - remove old first.
				r.RemoveNode(n.Name)
				removed++
			}
			r.AddNode(n)
			added++
		}
	}
	return added, removed
}

// DrainNode marks a node as draining: it will no longer receive new requests
// but in-flight connections are allowed to finish. reason records why (e.g.
// "manual", "thermal", "scheduled") and is surfaced to operators in the UI.
// graceSeconds is the bounded-drain window (0 = infinite, today's frozen
// default) - stored only, no enforcement engine reads it yet (Phase 3).
// Returns false if not found.
func (r *Router) DrainNode(name string, reason string, graceSeconds int) bool {
	r.mu.RLock()
	var nodeURL string
	found := false
	for _, n := range r.nodes {
		if n.Name == name {
			n.mu.Lock()
			n.Draining = true
			n.DrainedReason = reason
			n.DrainedGraceSeconds = graceSeconds
			nodeURL = n.URL
			n.mu.Unlock()
			found = true
			break
		}
	}
	r.mu.RUnlock()
	if !found {
		return false
	}
	// fireWebhook takes r.mu.RLock() itself - it must never nest inside an
	// already-held RLock, since a writer queued between the two RLocks (e.g.
	// SetStrategy, AddNode) can deadlock the whole single-process gateway.
	r.fireWebhook("node_drain", name, nodeURL)
	return true
}

// UndrainNode clears the draining flag, returning the node to the active pool.
// Returns false if not found.
func (r *Router) UndrainNode(name string) bool {
	r.mu.RLock()
	var nodeURL string
	found := false
	for _, n := range r.nodes {
		if n.Name == name {
			n.mu.Lock()
			n.Draining = false
			n.DrainedReason = ""
			n.DrainedGraceSeconds = 0
			nodeURL = n.URL
			n.mu.Unlock()
			found = true
			break
		}
	}
	r.mu.RUnlock()
	if !found {
		return false
	}
	// See DrainNode: fireWebhook must never nest inside an already-held RLock.
	r.fireWebhook("node_undrain", name, nodeURL)
	return true
}

// SetPrewarmDisabled toggles whether the predictive engine may warm new
// models onto this node. Live, in-memory only - it is never persisted and
// always reverts to enabled on restart. Returns false if the node is not
// found.
func (r *Router) SetPrewarmDisabled(name string, disabled bool) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, n := range r.nodes {
		if n.Name == name {
			n.mu.Lock()
			n.PrewarmDisabled = disabled
			n.mu.Unlock()
			return true
		}
	}
	return false
}

// NodePatch holds optional runtime-mutable node metadata.
// Only non-nil fields are applied.
type NodePatch struct {
	VRAMTotalMB *int64  `json:"vram_total_mb"`
	GPUModel    *string `json:"gpu_model"`
	Runtime     *string `json:"runtime"`
	// GPUIndices declares which physical GPU indices this node/runtime
	// instance actually uses - nil means "not present in this
	// PATCH, no change"; a non-nil pointer to an empty slice explicitly
	// clears a prior declaration. See NodeState.DeclaredGPUIndices.
	GPUIndices *[]int `json:"gpu_indices"`
	// URL is handled separately from the other fields - see UpdateNodeURL -
	// but is decoded here so a single PATCH body can carry it.
	URL *string `json:"url"`
	// MaxInFlight declares this node's per-node in-flight cap override -
	// nil means "not present in this PATCH, no change"; a non-nil pointer to
	// 0 explicitly clears any prior override back to "use the global default"
	// (mirrors GPUIndices' non-nil-empty-slice-clears convention).
	MaxInFlight *int `json:"max_in_flight"`
	// TLSFingerprint declares this node's TOFU-pinned Marbor Agent cert
	// fingerprint - nil means "not present in this PATCH, no change";
	// a non-nil pointer to "" explicitly clears a prior pin (reset flow).
	// No-downgrade enforcement (rejecting a patch that would leave this set
	// alongside an http:// URL) and the sibling-consistency guard both live in
	// admin.go's handlePatchNode, not here - PatchNode itself only merges.
	TLSFingerprint *string `json:"tls_fingerprint"`
	// ParallelismType declares deployment topology type - nil means no
	// change, pointer to "" clears. ParallelismWidth declares width - nil
	// means no change, pointer to 0 clears.
	ParallelismType  *string `json:"parallelism_type"`
	ParallelismWidth *int    `json:"parallelism_width"`
	// VRAMOverrides declares, per model name, how much VRAM (MB) that model
	// consumes on this node - nil means "not present in this PATCH,
	// no change"; a non-nil pointer to an empty map explicitly clears a
	// prior declaration (mirrors GPUIndices' whole-value-replace
	// convention above). Key is currently the plain model name - see
	// config.NodeConfig.VRAMOverrides for why quant-variant qualification
	// is deliberately deferred.
	VRAMOverrides *map[string]int64 `json:"vram_overrides"`
	// ReplicaPeers declares multi-host replica membership - nil means "not
	// present in this PATCH, no change"; a non-nil pointer to a zero-value
	// store.ReplicaPeers{} explicitly clears a prior declaration.
	ReplicaPeers *store.ReplicaPeers `json:"replica_peers"`
}

// UpdateNodeURL rewrites a node's backend address. Unlike PatchNode's other
// fields, URL cannot be mutated on the live *NodeState in place: proxy.go
// reads node.URL on the hot path with no lock at all (it relies on URL never
// changing once a *NodeState exists), so writing it under n.mu while proxy.go
// reads it unlocked would be a data race. Instead this replaces the slice
// entry wholesale under r.mu.Lock() - the same discipline AddNode/RemoveNode
// already use - preserving the metadata that still applies (runtime, VRAM
// overrides, GPU model) but resetting health/warm-state, since the node now
// points at a different physical address and its prior live state is stale.
// Returns an error if the node is not found or the new URL collides with
// another node's.
func (r *Router) UpdateNodeURL(name string, newURL string) error {
	if err := config.ValidateNodeURL(newURL); err != nil {
		return err
	}
	normURL := config.NormalizeNodeURL(newURL)

	r.mu.Lock()
	var old *NodeState
	for _, n := range r.nodes {
		if n.Name == name {
			old = n
			continue
		}
		if config.NormalizeNodeURL(n.URL) == normURL {
			r.mu.Unlock()
			return fmt.Errorf("url already registered as node %q", n.Name)
		}
	}
	if old == nil {
		r.mu.Unlock()
		return fmt.Errorf("node %q not found", name)
	}

	old.mu.RLock()
	oldURL := old.URL
	oldHost := old.Host
	old.mu.RUnlock()

	node := r.replacementNodeState(old, newURL, ResultingHost(oldHost, oldURL, newURL))
	st := r.swapNodeForURLChange(old, node, oldURL)
	r.mu.Unlock()

	deleteWarmStateForURLChange(st, name)
	go r.pollNode(node)
	return nil
}

// swapNodeForURLChange publishes repl in place of old in r.nodes and drops the
// bookkeeping keyed by old's URL (Docker-discovery set, model-tag cache). It
// returns the store so the caller can clear persisted warm state once r.mu is
// released. The caller must hold r.mu.
func (r *Router) swapNodeForURLChange(old, repl *NodeState, oldURL string) store.Store {
	for i, cur := range r.nodes {
		if cur == old {
			r.nodes[i] = repl
			break
		}
	}
	delete(r.discoveredURLs, oldURL)
	r.tagsMu.Lock()
	delete(r.tagsCache, oldURL)
	r.tagsMu.Unlock()
	return r.store
}

// deleteWarmStateForURLChange clears the persisted warm state of a node whose
// URL changed: it described a different address.
func deleteWarmStateForURLChange(st store.Store, name string) {
	if st == nil {
		return
	}
	if err := st.DeleteWarmStateByNode(name); err != nil {
		log.Printf("warmstate: delete node %q (url change): %v", name, err)
	}
}

// replacementNodeState builds the NodeState that takes over from old when its
// URL changes. Configuration and operator choices carry over (metadata,
// overrides, pinned TLS fingerprint, parallelism, and the drain and
// prewarm-disabled flags, so a URL fix never silently un-drains a node);
// the effective VRAM total and its source stay so headroom math holds until
// the next poll refreshes them; everything not copied here (health history,
// loaded models, in-flight counts, failures, detected hardware details and
// lifetime counters)
// starts fresh because it described a different address. In-flight counts are
// not copied on purpose: requests already running hold old and release their
// counts there. The caller must hold r.mu and publish the result itself.
func (r *Router) replacementNodeState(old *NodeState, newURL, newHost string) *NodeState {
	old.mu.RLock()
	node := &NodeState{
		Name:                old.Name,
		URL:                 newURL,
		Host:                newHost,
		GPUModel:            old.GPUModel,
		NvidiaIndex:         old.NvidiaIndex,
		VRAMOverrides:       old.VRAMOverrides,
		VRAMTotalMBConfig:   old.VRAMTotalMBConfig,
		VRAMTotalMB:         old.VRAMTotalMB,
		VRAMSource:          old.VRAMSource,
		DeclaredGPUIndices:  old.DeclaredGPUIndices,
		MaxInFlight:         old.MaxInFlight,
		TLSFingerprint:      old.TLSFingerprint,
		ParallelismType:     old.ParallelismType,
		ParallelismWidth:    old.ParallelismWidth,
		ReplicaPeers:        old.ReplicaPeers,
		Draining:            old.Draining,
		DrainedReason:       old.DrainedReason,
		DrainedGraceSeconds: old.DrainedGraceSeconds,
		PrewarmDisabled:     old.PrewarmDisabled,
		Healthy:             true,
		FirstSeenAt:         time.Now(),
		Runtime:             old.Runtime,
	}
	autoDetect := old.autoDetect
	rt := old.Runtime
	old.mu.RUnlock()
	if autoDetect {
		node.autoDetect = true
	} else {
		node.probe = runtimepkg.NewProbe(rt, r.client)
	}
	return node
}

// PatchNode applies runtime metadata overrides to a node without restarting.
// Returns false if the node is not found.
func (r *Router) PatchNode(name string, patch NodePatch) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, n := range r.nodes {
		if n.Name == name {
			n.mu.Lock()
			if patch.VRAMTotalMB != nil {
				n.VRAMTotalMBConfig = *patch.VRAMTotalMB
				// Only override live total when nvidia-smi has no measurement.
				if n.VRAMSource == "none" || n.VRAMSource == "declared" {
					n.VRAMTotalMB = *patch.VRAMTotalMB
					n.VRAMSource = "declared"
				}
			}
			if patch.GPUModel != nil {
				n.GPUModel = *patch.GPUModel
			}
			if patch.Runtime != nil {
				n.Runtime = *patch.Runtime
				// Clear any stale llamacpp/MLX mismatch hint - it no
				// longer describes this node's current runtime once the
				// operator has explicitly changed it (that's the hint's own
				// suggested fix, in the mlx case).
				n.RuntimeMismatchHint = ""
				// "auto" re-arms detection so the next poll re-probes the
				// node instead of keeping whatever runtime it had before.
				n.autoDetect = *patch.Runtime == "auto"
				if !n.autoDetect {
					// Mirror New()/AddNode(): an explicit runtime must always
					// carry a matching probe. Without this, a node still
					// awaiting its first auto-detect (probe == nil) that gets
					// patched straight to an explicit runtime would leave
					// autoDetect false with probe still nil - pollNode's
					// needsDetect guard would then never re-arm detection,
					// and the next poll dereferences a nil probe and panics
					// (crashes the whole single-process marbor - there is only
					// one process for the entire marbor).
					n.probe = runtimepkg.NewProbe(*patch.Runtime, r.client)
				}
			}
			if patch.GPUIndices != nil {
				n.DeclaredGPUIndices = append([]int(nil), (*patch.GPUIndices)...)
			}
			if patch.MaxInFlight != nil {
				n.MaxInFlight = *patch.MaxInFlight
			}
			if patch.TLSFingerprint != nil {
				n.TLSFingerprint = *patch.TLSFingerprint
			}
			if patch.ParallelismType != nil {
				n.ParallelismType = *patch.ParallelismType
			}
			if patch.ParallelismWidth != nil {
				n.ParallelismWidth = *patch.ParallelismWidth
			}
			if patch.VRAMOverrides != nil {
				overrides := make(map[string]int64, len(*patch.VRAMOverrides))
				for k, v := range *patch.VRAMOverrides {
					overrides[k] = v
				}
				n.VRAMOverrides = overrides
			}
			if patch.ReplicaPeers != nil {
				rp := *patch.ReplicaPeers
				rp.Members = append([]string(nil), patch.ReplicaPeers.Members...)
				n.ReplicaPeers = &rp
			}
			n.mu.Unlock()
			return true
		}
	}
	return false
}

// EffectiveRequiredGPUs returns the derived placement requirement for n.
// 0 means unconstrained (existing fleet unaffected). For tp/pp/ep/dp the
// required count is max(len(DeclaredGPUIndices), ParallelismWidth) when
// both are declared, otherwise whichever is declared. Validated at API
// layer: tp with len < width is rejected with 422 before it reaches here.
// When nothing is declared, effective falls back to the
// auto-detected deployment (per-port Deployments report) so a fresh host
// with a running vLLM TP=8 is placement-aware without typing. Declared
// always wins when present (operator override).
func (n *NodeState) EffectiveRequiredGPUs() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return effectiveRequiredGPUsLocked(n)
}

// deriveRequiredGPUs is the single source of truth for required-GPU
// derivation: required = max(width, len(indices)), with an explicit indices
// list winning when it is longer than the declared width. width<=0 means
// "use indices only".
func deriveRequiredGPUs(width int, indices []int) int {
	if width <= 0 {
		return len(indices)
	}
	if len(indices) > width {
		return len(indices)
	}
	return width
}

func effectiveRequiredGPUsLocked(n *NodeState) int {
	// Declared wins when present (operator override).
	if n.ParallelismWidth > 0 || len(n.DeclaredGPUIndices) > 0 {
		return deriveRequiredGPUs(n.ParallelismWidth, n.DeclaredGPUIndices)
	}
	// No declared constraint - fall back to the detected deployment, but only
	// when an independent per-process check confirmed it. An unconfirmed
	// detection is shown for the operator to adopt, never applied silently.
	if detectedDrivesPlacementLocked(n) {
		return deriveRequiredGPUs(n.DetectedParallelismWidth, n.DetectedGPUGroup)
	}
	return 0
}

// detectedVerifiedLocked reports whether the agent's detected deployment was
// confirmed by an independent per-process check, the only case in which it may
// influence placement. Caller must hold n.mu.
func detectedVerifiedLocked(n *NodeState) bool {
	return n.DetectedGPUScope != nil && n.DetectedGPUScope.CrossChecked
}

// DetectedDrivesPlacement reports whether a verified detected deployment is
// what currently constrains this node's placement (nothing declared, and the
// agent's scope was confirmed by the per-process check).
func (n *NodeState) DetectedDrivesPlacement() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return detectedDrivesPlacementLocked(n)
}

// detectedDrivesPlacementLocked is DetectedDrivesPlacement for a caller that
// already holds n.mu.
func detectedDrivesPlacementLocked(n *NodeState) bool {
	if n.ParallelismWidth > 0 || len(n.DeclaredGPUIndices) > 0 {
		return false
	}
	return detectedVerifiedLocked(n) && (n.DetectedParallelismWidth > 0 || len(n.DetectedGPUGroup) > 0)
}

// DetectedGPUScopeCopy returns a copy of the agent's GPU scope evidence, or
// nil when the agent did not report one.
func (n *NodeState) DetectedGPUScopeCopy() *marboragent.GPUScope {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return copyGPUScope(n.DetectedGPUScope)
}

// DetectedSecondaryWidths returns the detected pipeline and data parallel
// degrees (0 = not set).
func (n *NodeState) DetectedSecondaryWidths() (pipeline, data int) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.DetectedPipelineWidth, n.DetectedDataWidth
}

func copyGPUScope(s *marboragent.GPUScope) *marboragent.GPUScope {
	if s == nil {
		return nil
	}
	c := *s
	c.Indices = append([]int(nil), s.Indices...)
	c.UUIDs = append([]string(nil), s.UUIDs...)
	return &c
}

// EffectiveDeclaredRequiredGPUs is the declared-only derived value
// (ignores detected) - useful for mismatch warning UI.
func (n *NodeState) EffectiveDeclaredRequiredGPUs() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return deriveRequiredGPUs(n.ParallelismWidth, n.DeclaredGPUIndices)
}

// EffectiveDetectedRequiredGPUs is the detected-only derived value.
func (n *NodeState) EffectiveDetectedRequiredGPUs() int {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return deriveRequiredGPUs(n.DetectedParallelismWidth, n.DetectedGPUGroup)
}

// MismatchWarning returns amber warning when declared and detected disagree
// (e.g. declared 4 vs detected 8) - not a 422 block, just honest visibility
// so Adopt can fix it in one click. Empty means no mismatch.
func (n *NodeState) MismatchWarning() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return mismatchWarningLocked(n)
}

// mismatchWarningLocked is MismatchWarning for a caller that already holds
// n.mu.
func mismatchWarningLocked(n *NodeState) string {
	declared := effectiveRequiredGPUsDeclaredLocked(n)
	detected := effectiveDetectedRequiredGPUsLocked(n)
	if declared == 0 || detected == 0 {
		return ""
	}
	if declared != detected {
		return fmt.Sprintf("declared %d GPUs vs detected %d GPUs", declared, detected)
	}
	// Also warn on type mismatch even if width equal
	if n.ParallelismType != "" && n.DetectedParallelismType != "" && n.ParallelismType != n.DetectedParallelismType {
		return fmt.Sprintf("declared %s vs detected %s", n.ParallelismType, n.DetectedParallelismType)
	}
	return ""
}

// PlacementRequirementView is a point-in-time copy of the lock-sensitive
// derived placement values: the derived GPU counts, the mismatch warning, the
// detected pipeline and data widths, a copy of the detected scope, and whether
// detection drives placement. Raw detected fields are not included; the
// caller reads those directly under the same lock. Build it with
// PlacementRequirementViewLocked while holding the node lock once, instead of
// calling the self-locking accessors one by one.
type PlacementRequirementView struct {
	EffectiveRequiredGPUs         int
	DetectedEffectiveRequiredGPUs int
	MismatchWarning               string
	PipelineWidth                 int
	DataWidth                     int
	// GPUScope is a deep copy, safe to use after the node lock is released.
	GPUScope        *marboragent.GPUScope
	DrivesPlacement bool
}

// PlacementRequirementViewLocked builds the view. The caller must already
// hold n.mu (through RLock or Lock); never call it without the lock. It takes
// no lock itself on purpose: Go's RWMutex blocks a second reader once a writer
// is waiting, so a nested read lock under the caller's read lock can deadlock
// the node for good.
func (n *NodeState) PlacementRequirementViewLocked() PlacementRequirementView {
	return PlacementRequirementView{
		EffectiveRequiredGPUs:         effectiveRequiredGPUsLocked(n),
		DetectedEffectiveRequiredGPUs: effectiveDetectedRequiredGPUsLocked(n),
		MismatchWarning:               mismatchWarningLocked(n),
		PipelineWidth:                 n.DetectedPipelineWidth,
		DataWidth:                     n.DetectedDataWidth,
		GPUScope:                      copyGPUScope(n.DetectedGPUScope),
		DrivesPlacement:               detectedDrivesPlacementLocked(n),
	}
}

func effectiveRequiredGPUsDeclaredLocked(n *NodeState) int {
	return deriveRequiredGPUs(n.ParallelismWidth, n.DeclaredGPUIndices)
}

func effectiveDetectedRequiredGPUsLocked(n *NodeState) int {
	return deriveRequiredGPUs(n.DetectedParallelismWidth, n.DetectedGPUGroup)
}

func (r *Router) Nodes() []*NodeState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*NodeState, len(r.nodes))
	copy(out, r.nodes)
	return out
}

// IsHeadlessWorker reports whether a node with this role and probe state
// should be presented as a headless worker: a resolved replica worker whose
// health probe is failing. A headless worker serves no HTTP of its own, so a
// failing probe is expected and is not an outage. The raw health state, the
// routing decisions and the admin gates are unaffected; only presentation
// (counts, signals, webhooks) consults this. A role that did not resolve is
// never headless, so a misdeclared group still shows as down. The caller
// reads healthy and failures under the node's own lock.
// The router and the admin API share this one rule.
func IsHeadlessWorker(role SchedulingRole, healthy bool, failures int) bool {
	return role == RoleWorker && (!healthy || failures > 0)
}

// SchedulingRoles exposes resolveSchedulingRoles (placement.go) to callers
// outside this package - the admin API and CLI both need to compute every
// node's replica-scheduling role once per request/list (never per node) to
// surface it alongside the node's other declared/derived fields. Read-only
// derivation, same guarantee as resolveSchedulingRoles itself: no side
// effects, safe to call on every node-list request.
func (r *Router) SchedulingRoles(nodes []*NodeState) map[string]SchedulingRole {
	return r.resolveSchedulingRoles(nodes)
}

// SchedulingRolesWithHeads is SchedulingRoles plus a name -> resolved-head-
// name map for every RoleHead/RoleWorker node, computed in the same single
// fleet-wide pass. Prefer this over calling SchedulingRoles followed by
// ComponentFor per node: ComponentFor rebuilds the whole closure computation
// from scratch on every call, so using it once per worker in a node-list
// response is O(n) work per worker instead of the O(1) map lookup this
// gives you for the same already-computed result.
func (r *Router) SchedulingRolesWithHeads(nodes []*NodeState) (map[string]SchedulingRole, map[string]string) {
	return resolveSchedulingRolesAndHeads(nodes)
}

// ReplicaBlockedHeads maps each replica head whose routing is held back
// because a member's host agent is not answering to that member's name (the
// lowest-named one when several are silent). It is the same derivation the
// router uses to put such a head on the last-resort path, so the node list
// can name the cause without a request having to be routed first. nodes must
// be the whole fleet, with roles and heads from SchedulingRolesWithHeads over
// that same slice: a member missing from nodes is never visited, so a partial
// list under-reports. Head health and draining are not consulted; callers
// decide how to present a head that is itself down. Only names are returned,
// so the result is safe to use after the caller releases every node lock.
// Returns nil when there are no replica heads or nothing is blocked.
func (r *Router) ReplicaBlockedHeads(nodes []*NodeState, roles map[string]SchedulingRole, heads map[string]string) map[string]string {
	down := unreachableReplicaHeads(nodes, roles, heads)
	if len(down) == 0 {
		return nil
	}
	out := make(map[string]string, len(down))
	for head, member := range down {
		out[head] = member.Name
	}
	return out
}

// ComponentFor exposes componentFor (placement.go) to callers outside this
// package that need the resolved head node name for a RoleHead/RoleWorker
// node - e.g. the admin API's replicaHead response field. Only meaningful
// when name's SchedulingRole (from SchedulingRoles) is RoleHead or
// RoleWorker; callers must check that first, per componentFor's own
// contract. Prefer SchedulingRolesWithHeads when resolving heads for more
// than one node in the same request - this rebuilds the whole closure
// computation from scratch on every call, which is fine for a single
// lookup but wasteful in a loop.
func ComponentFor(name string, allNodes []*NodeState) (members []*NodeState, head string) {
	return componentFor(name, allNodes)
}

// String renders a SchedulingRole as the lowercase form the admin API/CLI
// wire format uses ("standalone"|"head"|"worker"|"unresolved").
func (s SchedulingRole) String() string {
	switch s {
	case RoleHead:
		return "head"
	case RoleWorker:
		return "worker"
	case RoleUnresolved:
		return "unresolved"
	default:
		return "standalone"
	}
}

// NodeURLs returns a map of node name to URL for all configured nodes.
func (r *Router) NodeURLs() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m := make(map[string]string, len(r.nodes))
	for _, s := range r.nodes {
		m[s.Name] = s.URL
	}
	return m
}

// FindNodeByURL returns the name of an existing node whose URL matches url
// under normalized comparison (case-insensitive scheme/host, trailing-slash
// agnostic), and true if found. excludeName is skipped so callers can check
// "does this URL belong to some OTHER node" (e.g. an admin API update that
// re-submits the same node's own URL is not a collision). Used to reject
// admin "add node" requests that would silently duplicate an already-known
// backend under a second name - see AddNode for the same check applied to
// the DB store overlay and Docker discovery paths.
func (r *Router) FindNodeByURL(url string, excludeName string) (string, bool) {
	norm := config.NormalizeNodeURL(url)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, n := range r.nodes {
		if n.Name == excludeName {
			continue
		}
		if config.NormalizeNodeURL(n.URL) == norm {
			return n.Name, true
		}
	}
	return "", false
}

// UpstreamTimeout returns the configured upstream response-header timeout.
// Used by proxy.go to set Transport.ResponseHeaderTimeout without changing
// NewHandler's signature.
func (r *Router) UpstreamTimeout() time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	// RoutingConfig is not stored on Router directly; read from the nodes
	// slice is not applicable. We store the timeout in a field set during New.
	return r.upstreamTimeout
}

// MaxRetries returns the configured maximum number of alternate nodes to try
// on upstream failure before falling back to cloud or returning 502.
func (r *Router) MaxRetries() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.maxRetries
}

func ExtractModelName(body []byte) string {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err == nil && req.Model != "" {
		return req.Model
	}
	return ""
}

// FetchModelTags fetches /api/tags from a node and returns the list of
// downloaded models with their disk sizes. Results are cached for 30 seconds
// to avoid hammering nodes on every dashboard refresh.
// Concurrent callers for the same nodeURL share a single in-flight request
// (singleflight pattern) to prevent cache stampedes.
func (r *Router) FetchModelTags(nodeURL string) ([]TagModel, error) {
	const cacheTTL = 30 * time.Second

	r.tagsMu.Lock()
	// Serve from cache if fresh.
	if cached, ok := r.tagsCache[nodeURL]; ok && time.Since(cached.FetchedAt) < cacheTTL {
		models := make([]TagModel, len(cached.Models))
		copy(models, cached.Models)
		r.tagsMu.Unlock()
		return models, nil
	}
	// Deduplicate concurrent fetches to the same node.
	if inflight, ok := r.tagsInflight[nodeURL]; ok {
		r.tagsMu.Unlock()
		<-inflight.done
		if inflight.err != nil {
			return nil, inflight.err
		}
		models := make([]TagModel, len(inflight.models))
		copy(models, inflight.models)
		return models, nil
	}
	entry := &tagsInflightEntry{done: make(chan struct{})}
	r.tagsInflight[nodeURL] = entry
	r.tagsMu.Unlock()

	// Panic safety: always close entry.done so waiters are never blocked forever
	// even if a panic occurs mid-fetch (#14).
	defer func() {
		r.tagsMu.Lock()
		delete(r.tagsInflight, nodeURL)
		r.tagsMu.Unlock()
		// close is idempotent-safe here because we only reach this defer once;
		// the channel is unbuffered and only this path closes it.
		select {
		case <-entry.done:
			// already closed (shouldn't happen, but guard against double-close)
		default:
			close(entry.done)
		}
	}()

	// This function is the sole fetcher; all others wait on entry.done.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", nodeURL+"/api/tags", nil)
	if err != nil {
		entry.err = fmt.Errorf("build request: %w", err)
		return nil, entry.err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		entry.err = fmt.Errorf("fetch tags from %s: %w", nodeURL, err)
		return nil, entry.err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		entry.err = fmt.Errorf("tags %s: status %d", nodeURL, resp.StatusCode)
		return nil, entry.err
	}

	var tagsResp struct {
		Models []TagModel `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&tagsResp); err != nil {
		entry.err = fmt.Errorf("decode tags: %w", err)
		return nil, entry.err
	}

	entry.models = tagsResp.Models
	r.tagsMu.Lock()
	r.tagsCache[nodeURL] = &TagsCache{
		Models:    tagsResp.Models,
		FetchedAt: time.Now(),
	}
	r.tagsMu.Unlock()

	models := make([]TagModel, len(tagsResp.Models))
	copy(models, tagsResp.Models)
	return models, nil
}

// ModelShowInfo carries the subset of Ollama's /api/show model_info block
// that Model Advisor's context-length feasibility advice needs to run
// a real per-token KV-cache formula instead of a linear size estimate. Every
// field here is read verbatim from Ollama's own GGUF-derived metadata -
// never guessed - which is what makes this the one runtime where a model's
// true max context and architecture facts are Known rather than Estimated.
type ModelShowInfo struct {
	ContextLength   int64 // <arch>.context_length - the model's trained max context
	BlockCount      int64 // <arch>.block_count - number of transformer layers
	HeadCount       int64 // <arch>.attention.head_count - number of attention heads
	HeadCountKV     int64 // <arch>.attention.head_count_kv - number of KV heads (GQA)
	EmbeddingLength int64 // <arch>.embedding_length - hidden size
}

// modelShowCacheEntry holds a cached FetchModelShow result (success or
// failure) for the showCache TTL cache.
type modelShowCacheEntry struct {
	Info      ModelShowInfo
	OK        bool
	FetchedAt time.Time
}

const modelShowCacheTTL = 30 * time.Second

// FetchModelShow calls a node's Ollama /api/show endpoint for one model tag
// and extracts the architecture facts Model Advisor needs. Returns ok=false
// (never an error the caller must handle) whenever the node/model doesn't
// yield a complete set of facts - a formula missing even one input isn't
// reliable, so a partial answer is treated the same as no answer. Cached for 30s
// per (nodeURL, tag) - same TTL as FetchModelTags - since Model Advisor's
// context-length slider re-triggers this on every tick and the underlying
// architecture facts never change between requests for the same model.
func (r *Router) FetchModelShow(nodeURL, tag string) (ModelShowInfo, bool) {
	cacheKey := nodeURL + "|" + tag
	r.showMu.Lock()
	if cached, ok := r.showCache[cacheKey]; ok && time.Since(cached.FetchedAt) < modelShowCacheTTL {
		r.showMu.Unlock()
		return cached.Info, cached.OK
	}
	r.showMu.Unlock()

	info, ok := r.fetchModelShowUncached(nodeURL, tag)

	r.showMu.Lock()
	if _, exists := r.showCache[cacheKey]; exists || len(r.showCache) < maxShowCacheEntries {
		r.showCache[cacheKey] = modelShowCacheEntry{Info: info, OK: ok, FetchedAt: time.Now()}
	}
	r.showMu.Unlock()

	return info, ok
}

// fetchModelShowUncached does the actual /api/show HTTP round-trip; see
// FetchModelShow for the caching wrapper around it.
func (r *Router) fetchModelShowUncached(nodeURL, tag string) (ModelShowInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	body, err := json.Marshal(map[string]string{"name": tag})
	if err != nil {
		return ModelShowInfo{}, false
	}
	req, err := http.NewRequestWithContext(ctx, "POST", nodeURL+"/api/show", bytes.NewReader(body))
	if err != nil {
		return ModelShowInfo{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return ModelShowInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ModelShowInfo{}, false
	}

	var showResp struct {
		ModelInfo map[string]interface{} `json:"model_info"`
	}
	// A node's Ollama instance is a trusted-ish but not infallible peer - cap
	// the decoded body so a misbehaving or compromised node can't stream an
	// unbounded response into memory for the full 5s window (same 10MB
	// ceiling FetchModelTags' /api/tags decode would benefit from, chosen
	// generously above any real /api/show payload size).
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&showResp); err != nil {
		return ModelShowInfo{}, false
	}
	arch, _ := showResp.ModelInfo["general.architecture"].(string)
	if arch == "" {
		return ModelShowInfo{}, false
	}
	num := func(key string) (int64, bool) {
		v, ok := showResp.ModelInfo[arch+"."+key]
		if !ok {
			return 0, false
		}
		f, ok := v.(float64)
		if !ok {
			return 0, false
		}
		return int64(f), true
	}

	ctxLen, ok1 := num("context_length")
	blocks, ok2 := num("block_count")
	headCount, ok3 := num("attention.head_count")
	headCountKV, ok4 := num("attention.head_count_kv")
	embed, ok5 := num("embedding_length")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || ctxLen <= 0 || blocks <= 0 || headCount <= 0 || headCountKV <= 0 || embed <= 0 {
		return ModelShowInfo{}, false
	}
	if embed < headCount {
		// embedding_length/attention.head_count (head_dim) would truncate to
		// 0 via integer division downstream, silently zeroing the entire
		// KV-cache term while still being labeled "derived" (high
		// confidence) - malformed model_info is data this codebase can't
		// trust, not data it should guess a zero-cost answer from.
		return ModelShowInfo{}, false
	}
	return ModelShowInfo{
		ContextLength:   ctxLen,
		BlockCount:      blocks,
		HeadCount:       headCount,
		HeadCountKV:     headCountKV,
		EmbeddingLength: embed,
	}, true
}

// RecordRequestOutcome logs whether a request routed to a node succeeded or failed.
// Failure marks LastErrorAt, which triggers node cooldown.
func (r *Router) RecordRequestOutcome(nodeName string, success bool) {
	n := r.FindNode(nodeName)
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.SuccessHistory = append(n.SuccessHistory, success)
	if len(n.SuccessHistory) > 50 {
		n.SuccessHistory = n.SuccessHistory[len(n.SuccessHistory)-50:]
	}
	if !success {
		n.LastErrorAt = time.Now()
	}
}

// recentTTFTCap bounds NodeState.RecentTTFT to a short recency window rather
// than a long-run average, so scoreComponents' load weighting reacts
// to the node's current load shape, not history from minutes ago.
const recentTTFTCap = 10

// RecordTTFT stamps a real observed time-to-first-byte for a request served
// by nodeName, feeding scoreComponents' load-shape weighting of ActiveConns.
// ttft must be a genuinely measured duration (proxy.go's
// statusRecorder.ttft(), > 0) - never a synthetic or estimated value.
func (r *Router) RecordTTFT(nodeName string, ttft time.Duration) {
	if ttft <= 0 {
		return
	}
	n := r.FindNode(nodeName)
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.RecentTTFT = append(n.RecentTTFT, ttft.Seconds())
	if len(n.RecentTTFT) > recentTTFTCap {
		n.RecentTTFT = n.RecentTTFT[len(n.RecentTTFT)-recentTTFTCap:]
	}
}
