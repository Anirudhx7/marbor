package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// parseVRAMOverrides parses a CLI --vram-override value of the form
// "model=mb[,model2=mb2...]" into a map[string]int64, validating positive
// integers client-side (fast-fail UX pre-check, matching
// isValidTLSFingerprintArg's role - the server remains the authority).
// An empty input string parses to a non-nil empty map (explicit clear).
func parseVRAMOverrides(s string) (map[string]int64, error) {
	out := map[string]int64{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid --vram-override entry %q (want model=mb)", pair)
		}
		model := strings.TrimSpace(parts[0])
		if model == "" {
			return nil, fmt.Errorf("invalid --vram-override entry %q (empty model name)", pair)
		}
		mb, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || mb <= 0 {
			return nil, fmt.Errorf("invalid --vram-override entry %q (mb must be a positive integer)", pair)
		}
		out[model] = mb
	}
	return out, nil
}

// isValidTLSFingerprintArg mirrors internal/admin/admin.go's
// isValidTLSFingerprint (server-side validation) so an obviously malformed
// --fingerprint value fails fast locally with a clear message instead of a
// round-trip to the server for the same rejection. The server remains the
// authority - this is a UX fast-path, not a replacement for its check.
func isValidTLSFingerprintArg(s string) bool {
	const prefix = "SHA256:"
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	hex := s[len(prefix):]
	if len(hex) != 64 {
		return false
	}
	for _, c := range hex {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// runNodesConfirmTLS implements `marbor nodes confirm-tls <node-name>
// --fingerprint=SHA256:...` (a headless-enrollment exception - the only CLI
// surface that confirms a fingerprint). fingerprint must come
// from the operator's own flag value; this command never probes the node or
// otherwise infers/accepts a certificate on its own - the caller is
// expected to have already read the value from "agent service status" on
// the node itself, or from the marbor's tls-probe endpoint via another
// client, and independently confirmed it out of band.
func runNodesConfirmTLS(flags *globalFlags, name, fingerprint string, stdout, stderr io.Writer) int {
	if !isValidTLSFingerprintArg(fingerprint) {
		fmt.Fprintf(stderr, "invalid --fingerprint %q (want SHA256:<64 hex characters>)\n", fingerprint)
		return ExitUserError
	}

	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	if err := client.PatchNodeTLSFingerprint(name, fingerprint); err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"ok": true, "node": name, "tls_fingerprint": fingerprint,
	}); handled {
		return code
	}

	fmt.Fprintf(stdout, "node %q TLS fingerprint pinned: %s\n", name, fingerprint)
	return ExitOK
}

// healthWorker is the HEALTH column value for a replica worker whose probe is
// failing; the raw health stays in --json.
const healthWorker = "worker"

// runNodes implements `marbor nodes` - GET /admin/v1/nodes, session-authed.
// --signal and --search are passed to the server as-is; the server owns the
// signal definitions and rejects an unknown id, so the CLI keeps no copy.
func runNodes(ctx *RunCtx) int {
	flags, stdout, stderr := ctx.Flags, ctx.Stdout, ctx.Stderr
	signals := strings.Trim(ctx.String("signal"), ",")
	search := ctx.String("search")
	if ctx.IsSet("signal") && strings.TrimSpace(strings.ReplaceAll(signals, ",", "")) == "" {
		fmt.Fprintln(stderr, "error: --signal needs at least one signal id: healthy, degraded, draining, down, agent, warm, pressure, stalled")
		return ExitUserError
	}

	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	nodes, rawNodes, err := client.NodesFilteredRaw(signals, search)
	if err != nil {
		return reportError(err, stderr)
	}
	if (ctx.IsSet("signal") || ctx.IsSet("search")) && lacksSignals(nodes) {
		return reportError(serverErrorf("this server is too old for filtering nodes; upgrade marbor on the server, or run marbor nodes without --signal/--search"), stderr)
	}

	if handled, code := emitRawJSON(stdout, stderr, flags.jsonOutput, rawNodes); handled {
		return code
	}

	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "NAME\tHOST:PORT\tHEALTH\tRUNTIME\tGPU\tVRAM USED/TOTAL\tMODELS WARM\tDRAINING\tREPLICA ROLE\tREPLICA HEAD\tDETECTED GPUS\tKEEP-WARM")
	for _, n := range nodes {
		role := n.SchedulingRole
		if role == "" {
			role = "standalone"
		}
		replicaHead := n.ReplicaHead
		if replicaHead == "" {
			replicaHead = "-"
		}
		keepWarm := "-"
		if n.WarmupSupported != nil {
			keepWarm = yesNo(*n.WarmupSupported)
		}
		health := n.Health
		if n.HeadlessWorker {
			health = healthWorker
		}
		fmt.Fprintf(tw, "%s\t%s:%d\t%s\t%s\t%s\t%s / %s\t%d\t%s\t%s\t%s\t%s\t%s\n",
			n.Name, n.Host, n.Port, health, n.Runtime, n.GPUModel,
			fmtVRAMUsed(n), fmtVRAMTotal(n), len(n.LoadedModels), yesNo(n.Draining),
			role, replicaHead, formatDetectedGPUs(n), keepWarm)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitServerError
	}
	printWarmupWarnings(stdout, nodes)
	printReplicaBlockedNotes(stdout, nodes)
	printPartialGPUNotes(stdout, nodes)
	return ExitOK
}

// fmtVRAMUsed shows used VRAM only when it is a real reading. A declared total
// or no source at all means used is unknown, which is "-", never "0 MB".
func fmtVRAMUsed(n NodeResp) string {
	switch n.VRAMSource {
	case "declared", "none":
		return "-"
	}
	if n.VRAMSource == "" && n.VRAMTotalMB == 0 && n.VRAMUsedMB == 0 {
		return "-"
	}
	return fmtMB(n.VRAMUsedMB)
}

// fmtVRAMTotal shows the total, marking an operator-declared figure, or "-"
// when no total is known.
func fmtVRAMTotal(n NodeResp) string {
	if n.VRAMTotalMB <= 0 {
		return "-"
	}
	if n.VRAMSource == "declared" {
		return fmtMB(n.VRAMTotalMB) + " (declared)"
	}
	return fmtMB(n.VRAMTotalMB)
}

// lacksSignals reports whether any node came back without a signals field at
// all (not even an empty array), which only a server that predates node
// filtering does. Such a server also ignores the filter parameters, so a
// filtered request would silently return every node. An empty fleet is
// indistinguishable from a new server and harmless to treat as fine; this
// relies on an absent field decoding to a nil slice.
func lacksSignals(nodes []NodeResp) bool {
	for _, n := range nodes {
		if n.Signals == nil {
			return true
		}
	}
	return false
}

// printReplicaBlockedNotes prints one line per replica head that routing is
// using only as a last resort because a member's host agent is not answering.
// Only a healthy head that is not draining gets a note: for a head that is
// down or draining the table already says why it takes no work. The server
// reports the fact for every head; this decides what is worth saying.
func printReplicaBlockedNotes(w io.Writer, nodes []NodeResp) {
	var lines []string
	for _, n := range nodes {
		if n.ReplicaBlockedBy == "" || n.Health != "healthy" || n.Draining {
			continue
		}
		lines = append(lines, fmt.Sprintf("note: %s is a last-resort routing target: the host agent on replica member %s is not answering", n.Name, n.ReplicaBlockedBy))
	}
	if len(lines) == 0 {
		return
	}
	sort.Strings(lines)
	fmt.Fprintln(w)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// loadedModelShare is the part of a node's loadedModels entry the partial-GPU
// note needs. Entries are decoded one at a time from the raw JSON, so a server
// that predates these fields, or an entry of an unexpected shape, is skipped
// and never fails the command.
type loadedModelShare struct {
	Name          string `json:"name"`
	GPUPercent    *int   `json:"gpuPercent"`
	ContextLength *int64 `json:"contextLength"`
}

// decodeModelShares decodes each raw loadedModels entry independently and keeps
// the ones that parse and carry a name; malformed entries are dropped silently.
func decodeModelShares(raw []json.RawMessage) []loadedModelShare {
	out := make([]loadedModelShare, 0, len(raw))
	for _, r := range raw {
		var m loadedModelShare
		if err := json.Unmarshal(r, &m); err != nil || m.Name == "" {
			continue
		}
		out = append(out, m)
	}
	return out
}

// anyOnGPU reports whether any entry has a positive GPU share.
func anyOnGPU(shares []loadedModelShare) bool {
	for _, m := range shares {
		if m.GPUPercent != nil && *m.GPUPercent > 0 {
			return true
		}
	}
	return false
}

// printPartialGPUNotes prints one line per Ollama model that is not fully in GPU
// memory, with the context it is loaded at when Ollama reports one. A model at 0%
// is listed only where a GPU is known: the node reports VRAM, or another model on
// it is on the GPU. Otherwise 0% can simply mean a CPU-only node. Models fully on
// GPU, and models whose runtime reports no share, print nothing here; their
// values are in --json.
func printPartialGPUNotes(w io.Writer, nodes []NodeResp) {
	var lines []string
	for _, n := range nodes {
		shares := decodeModelShares(n.LoadedModels)
		onGPU := anyOnGPU(shares)
		for _, m := range shares {
			if m.GPUPercent == nil || *m.GPUPercent < 0 || *m.GPUPercent >= 100 {
				continue
			}
			if *m.GPUPercent == 0 && n.VRAMTotalMB <= 0 && !onGPU {
				continue
			}
			line := fmt.Sprintf("note: %s runs %s at %d%% on GPU", stripControl(n.Name), stripControl(m.Name), *m.GPUPercent)
			if m.ContextLength != nil && *m.ContextLength > 0 {
				line += fmt.Sprintf(", context %d", *m.ContextLength)
			}
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return
	}
	sort.Strings(lines)
	fmt.Fprintln(w)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// printWarmupWarnings lists every node's keep-warm warnings under the table,
// sorted by node then model so the output is stable.
func printWarmupWarnings(w io.Writer, nodes []NodeResp) {
	var lines []string
	for _, n := range nodes {
		models := make([]string, 0, len(n.WarmupWarnings))
		for m := range n.WarmupWarnings {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			lines = append(lines, fmt.Sprintf("  %s / %s: %s", n.Name, m, n.WarmupWarnings[m]))
		}
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(w, "\nkeep-warm warnings:")
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// runNodesAdd implements `marbor nodes add <name> <url> [--runtime x]
// [--gpu-model x] [--vram-total-mb n]` - POST /admin/nodes.
func runNodesAdd(flags *globalFlags, name, url, gpuModel, runtime string, vramTotalMB int64, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	created, err := client.AddNode(NodeAddRequest{
		Name:        name,
		URL:         url,
		GPUModel:    gpuModel,
		VRAMTotalMB: vramTotalMB,
		Runtime:     runtime,
	})
	if err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"ok": true, "node": name, "created": created,
	}); handled {
		return code
	}
	if created {
		fmt.Fprintf(stdout, "node %q added\n", name)
	} else {
		fmt.Fprintf(stdout, "node %q updated\n", name)
	}
	return ExitOK
}

// runNodesRemove implements `marbor nodes remove <name> [--yes]` - DELETE
// /admin/nodes/{name}. Destructive: requires --yes or an
// interactive TTY confirmation, matching the "key revoke"/"users delete"
// pattern (confirm.go).
func runNodesRemove(flags *globalFlags, name string, yes bool, stdout, stderr io.Writer) int {
	if err := requireConfirm("remove node", name, yes, stderr); err != nil {
		return reportError(err, stderr)
	}
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	if err := client.DeleteNode(name); err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"ok": true, "node": name, "removed": true,
	}); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q removed\n", name)
	return ExitOK
}

// parseGPUIndices parses a CLI --gpu-indices value of the form "0,1,2" into
// a []int, validating non-negative integers client-side (same fast-fail
// role as parseVRAMOverrides). An empty input string parses to a non-nil
// empty slice (explicit clear).
func parseGPUIndices(s string) ([]int, error) {
	out := []int{}
	s = strings.TrimSpace(s)
	if s == "" {
		return out, nil
	}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid --gpu-indices entry %q (want non-negative integers)", part)
		}
		out = append(out, n)
	}
	return out, nil
}

// parseCommaList splits a comma-separated flag value into a trimmed,
// non-empty-entry slice. An empty input string returns a non-nil empty
// slice (explicit clear), matching parseVRAMOverrides' convention.
func parseCommaList(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// runNodesWarmupGet implements `marbor nodes warmup get <node>` - GET
// /admin/nodes/{name}/warmup.
func runNodesWarmupGet(flags *globalFlags, name string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	info, err := client.GetNodeWarmup(name)
	if err != nil {
		return reportError(err, stderr)
	}
	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, info); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q warmup enabled=%v models=%v\n", name, info.Enabled, info.Models)
	return ExitOK
}

// runNodesWarmupSet implements `marbor nodes warmup set <node> [--enabled
// true|false] [--models a,b]` - PUT /admin/nodes/{name}/warmup.
// handleSetNodeWarmup takes enabled+models together in one whole-object PUT
// with no partial-patch semantics, so an operator who only wants to flip
// --enabled (a common single-purpose case, e.g. pausing warmup) would
// otherwise silently wipe any previously configured --models by omitting it
// (code review finding). To make "set" behave like a patch from the
// operator's point of view without inventing a new Admin API capability,
// any flag NOT explicitly passed is filled in from the node's
// current warmup config (one extra GET) before the PUT.
func runNodesWarmupSet(ctx *RunCtx, name string) int {
	client, err := authenticatedClient(ctx.Flags)
	if err != nil {
		return reportError(err, ctx.Stderr)
	}

	enabled := ctx.Bool("enabled")
	models := parseCommaList(ctx.String("models"))
	if !ctx.IsSet("enabled") || !ctx.IsSet("models") {
		cur, err := client.GetNodeWarmup(name)
		if err != nil {
			return reportError(err, ctx.Stderr)
		}
		if !ctx.IsSet("enabled") {
			enabled = cur.Enabled
		}
		if !ctx.IsSet("models") {
			models = cur.Models
		}
	}

	info, err := client.SetNodeWarmup(name, enabled, models)
	if err != nil {
		return reportError(err, ctx.Stderr)
	}
	if handled, code := emitJSON(ctx.Stdout, ctx.Stderr, ctx.Flags.jsonOutput, info); handled {
		return code
	}
	fmt.Fprintf(ctx.Stdout, "node %q warmup set: enabled=%v models=%v\n", name, info.Enabled, info.Models)
	return ExitOK
}

// runNodesPinnedGet implements `marbor nodes pinned get <node>` - GET
// /admin/nodes/{name}/pinned.
func runNodesPinnedGet(flags *globalFlags, name string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	models, err := client.GetPinned(name)
	if err != nil {
		return reportError(err, stderr)
	}
	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{"models": models}); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q pinned models: %v\n", name, models)
	return ExitOK
}

// runNodesPinnedSet implements `marbor nodes pinned set <node> --models
// a,b` - PUT /admin/nodes/{name}/pinned (whole-list replace).
func runNodesPinnedSet(flags *globalFlags, name, models string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	out, err := client.SetPinned(name, parseCommaList(models))
	if err != nil {
		return reportError(err, stderr)
	}
	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{"models": out}); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q pinned models set: %v\n", name, out)
	return ExitOK
}

// runNodesPrewarmSet implements `marbor nodes prewarm set <node> --disabled
// true|false` - POST /admin/nodes/{name}/prewarm.
func runNodesPrewarmSet(flags *globalFlags, name string, disabled bool, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	if err := client.SetNodePrewarm(name, disabled); err != nil {
		return reportError(err, stderr)
	}
	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"node": name, "prewarm_disabled": disabled,
	}); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q prewarm disabled=%v\n", name, disabled)
	return ExitOK
}

// requirePairedFlags rejects setting exactly one of a two-flag pair (e.g.
// --replica-members/--replica-head, --parallelism-type/--parallelism-width)
// without the other - both must be explicitly set together or both left
// unset/cleared together, since one flag alone is ambiguous client-side
// input this CLI can catch before it ever reaches the server's own
// structural validation. Prints a "%s and %s must be set together or
// cleared together" error and returns false when aSet != bSet; returns
// true (nothing printed) when the pair is consistent.
func requirePairedFlags(stderr io.Writer, aSet, bSet bool, aFlag, bFlag string) bool {
	if aSet == bSet {
		return true
	}
	fmt.Fprintf(stderr, "error: %s and %s must be set together or cleared together\n", aFlag, bFlag)
	return false
}

// runNodesPatchWithCtx implements `marbor nodes patch <node>` against every
// field router.NodePatch supports except setting a new TLS fingerprint
// (that stays exclusive to "nodes confirm-tls" - see NodePatchFields'
// ClearTLS doc comment for why).
func runNodesPatchWithCtx(ctx *RunCtx, name string) int {
	pTypeSet := ctx.IsSet("parallelism-type")
	pWidthSet := ctx.IsSet("parallelism-width")
	pType := ctx.String("parallelism-type")
	pWidth := ctx.Int("parallelism-width")
	vramOverrideSet := ctx.IsSet("vram-override")
	urlSet := ctx.IsSet("url")
	runtimeSet := ctx.IsSet("runtime")
	gpuModelSet := ctx.IsSet("gpu-model")
	vramTotalSet := ctx.IsSet("vram-total-mb")
	gpuIndicesSet := ctx.IsSet("gpu-indices")
	maxInFlightSet := ctx.IsSet("max-in-flight")
	clearTLS := ctx.Bool("tls-clear")
	replicaMembersSet := ctx.IsSet("replica-members")
	replicaHeadSet := ctx.IsSet("replica-head")

	var vramOverrides map[string]int64
	if vramOverrideSet {
		var err error
		vramOverrides, err = parseVRAMOverrides(ctx.String("vram-override"))
		if err != nil {
			fmt.Fprintf(ctx.Stderr, "error: %v\n", err)
			return ExitUserError
		}
	}
	var gpuIndices []int
	if gpuIndicesSet {
		var err error
		gpuIndices, err = parseGPUIndices(ctx.String("gpu-indices"))
		if err != nil {
			fmt.Fprintf(ctx.Stderr, "error: %v\n", err)
			return ExitUserError
		}
	}
	replicaMembers := parseCommaList(ctx.String("replica-members"))
	replicaHead := ctx.String("replica-head")

	if !pTypeSet && !pWidthSet && !vramOverrideSet && !urlSet && !runtimeSet &&
		!gpuModelSet && !vramTotalSet && !gpuIndicesSet && !maxInFlightSet && !clearTLS &&
		!replicaMembersSet && !replicaHeadSet {
		fmt.Fprintln(ctx.Stderr, "error: at least one field flag is required (see \"nodes patch --help\")")
		return ExitUserError
	}
	// For clearing, both must be explicitly set to empty - a lone
	// --replica-head with no --replica-members (or vice versa) is
	// ambiguous client-side input, rejected before it ever reaches the
	// server's own structural validation.
	if !requirePairedFlags(ctx.Stderr, replicaMembersSet, replicaHeadSet, "--replica-members", "--replica-head") {
		return ExitUserError
	}
	if replicaMembersSet && len(replicaMembers) > 0 && replicaHead == "" {
		fmt.Fprintln(ctx.Stderr, "error: --replica-head is required when --replica-members is non-empty")
		return ExitUserError
	}
	// For clearing, both must be explicitly set to empty/0
	if !requirePairedFlags(ctx.Stderr, pTypeSet, pWidthSet, "--parallelism-type", "--parallelism-width") {
		return ExitUserError
	}
	if pType != "" {
		switch pType {
		case "tp", "pp", "ep", "dp":
		default:
			fmt.Fprintf(ctx.Stderr, "error: --parallelism-type must be one of tp, pp, ep, dp (got %q)\n", pType)
			return ExitUserError
		}
	}
	if pWidth < 0 || pWidth > 64 {
		fmt.Fprintf(ctx.Stderr, "error: --parallelism-width must be between 0 and 64 (got %d)\n", pWidth)
		return ExitUserError
	}
	if urlSet && ctx.String("url") == "" {
		fmt.Fprintln(ctx.Stderr, "error: --url cannot be empty")
		return ExitUserError
	}
	if runtimeSet && ctx.String("runtime") == "" {
		fmt.Fprintln(ctx.Stderr, "error: --runtime cannot be empty (the server rejects a cleared runtime)")
		return ExitUserError
	}

	client, err := authenticatedClient(ctx.Flags)
	if err != nil {
		return reportError(err, ctx.Stderr)
	}

	fields := NodePatchFields{ClearTLS: clearTLS}
	if pTypeSet {
		v := pType
		fields.ParallelismType = &v
	}
	if pWidthSet {
		v := pWidth
		fields.ParallelismWidth = &v
	}
	if vramOverrideSet {
		fields.VRAMOverrides = &vramOverrides
	}
	if urlSet {
		v := ctx.String("url")
		fields.URL = &v
	}
	if runtimeSet {
		v := ctx.String("runtime")
		fields.Runtime = &v
	}
	if gpuModelSet {
		v := ctx.String("gpu-model")
		fields.GPUModel = &v
	}
	if vramTotalSet {
		v := int64(ctx.Int("vram-total-mb"))
		fields.VRAMTotalMB = &v
	}
	if gpuIndicesSet {
		fields.GPUIndices = &gpuIndices
	}
	if maxInFlightSet {
		v := ctx.Int("max-in-flight")
		fields.MaxInFlight = &v
	}
	if replicaMembersSet {
		fields.ReplicaPeers = &NodeReplicaPeers{Members: replicaMembers, Head: replicaHead}
	}
	if err := client.PatchNodeFields(name, fields); err != nil {
		return reportError(err, ctx.Stderr)
	}

	result := map[string]interface{}{"ok": true, "node": name}
	if pTypeSet || pWidthSet {
		result["parallelism_type"] = pType
		result["parallelism_width"] = pWidth
	}
	if vramOverrideSet {
		result["vram_overrides"] = vramOverrides
	}
	if urlSet {
		result["url"] = ctx.String("url")
	}
	if runtimeSet {
		result["runtime"] = ctx.String("runtime")
	}
	if gpuModelSet {
		result["gpu_model"] = ctx.String("gpu-model")
	}
	if vramTotalSet {
		result["vram_total_mb"] = ctx.Int("vram-total-mb")
	}
	if gpuIndicesSet {
		result["gpu_indices"] = gpuIndices
	}
	if maxInFlightSet {
		result["max_in_flight"] = ctx.Int("max-in-flight")
	}
	if clearTLS {
		result["tls_fingerprint"] = ""
	}
	if replicaMembersSet {
		result["replica_peers"] = map[string]interface{}{"members": replicaMembers, "head": replicaHead}
	}
	if handled, code := emitJSON(ctx.Stdout, ctx.Stderr, ctx.Flags.jsonOutput, result); handled {
		return code
	}
	if pTypeSet || pWidthSet {
		if pType == "" {
			fmt.Fprintf(ctx.Stdout, "node %q parallelism cleared\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q parallelism set to %s=%d\n", name, pType, pWidth)
		}
	}
	if vramOverrideSet {
		if len(vramOverrides) == 0 {
			fmt.Fprintf(ctx.Stdout, "node %q vram overrides cleared\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q vram overrides set: %v\n", name, vramOverrides)
		}
	}
	if urlSet {
		fmt.Fprintf(ctx.Stdout, "node %q url set to %s\n", name, ctx.String("url"))
	}
	if runtimeSet {
		fmt.Fprintf(ctx.Stdout, "node %q runtime set to %s\n", name, ctx.String("runtime"))
	}
	if gpuModelSet {
		if ctx.String("gpu-model") == "" {
			fmt.Fprintf(ctx.Stdout, "node %q gpu model cleared\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q gpu model set to %s\n", name, ctx.String("gpu-model"))
		}
	}
	if vramTotalSet {
		fmt.Fprintf(ctx.Stdout, "node %q vram total set to %d MB\n", name, ctx.Int("vram-total-mb"))
	}
	if gpuIndicesSet {
		if len(gpuIndices) == 0 {
			fmt.Fprintf(ctx.Stdout, "node %q gpu indices cleared\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q gpu indices set: %v\n", name, gpuIndices)
		}
	}
	if maxInFlightSet {
		if ctx.Int("max-in-flight") == 0 {
			fmt.Fprintf(ctx.Stdout, "node %q max in-flight cleared (uses global default)\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q max in-flight set to %d\n", name, ctx.Int("max-in-flight"))
		}
	}
	if clearTLS {
		fmt.Fprintf(ctx.Stdout, "node %q TLS fingerprint pin cleared\n", name)
	}
	if replicaMembersSet {
		if len(replicaMembers) == 0 {
			fmt.Fprintf(ctx.Stdout, "node %q replica membership cleared\n", name)
		} else {
			fmt.Fprintf(ctx.Stdout, "node %q replica membership set: members=%v head=%s\n", name, replicaMembers, replicaHead)
		}
	}
	return ExitOK
}

// runNodesTLSProbe implements `marbor nodes tls-probe <node>` - reads the
// node's Marbor Agent TLS certificate fingerprint WITHOUT pinning it. The
// operator compares the printed value against "agent service status" on the
// node itself, then pins it via "nodes confirm-tls" if it matches - this
// command never pins on its own (see client.NodeTLSProbe's doc comment).
func runNodesTLSProbe(flags *globalFlags, name string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}
	fingerprint, err := client.NodeTLSProbe(name)
	if err != nil {
		return reportError(err, stderr)
	}
	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"node": name, "fingerprint": fingerprint,
	}); handled {
		return code
	}
	fmt.Fprintf(stdout, "node %q Marbor Agent TLS fingerprint: %s (NOT pinned - confirm out of band, then run \"nodes confirm-tls\")\n", name, fingerprint)
	return ExitOK
}

// formatDetectedGPUs renders the agent's detected GPU scope for the node
// table: the devices plus whether an independent check confirmed them,
// "unknown" when the agent looked but could not tell, "-" when nothing was
// reported (no agent, or an older one).
func formatDetectedGPUs(n NodeResp) string {
	sc := n.DetectedGPUScope
	var devices []string
	verified := false
	switch {
	case sc != nil:
		for _, i := range sc.Indices {
			devices = append(devices, strconv.Itoa(i))
		}
		devices = append(devices, sc.UUIDs...)
		verified = sc.CrossChecked
	case len(n.DetectedGPUGroup) > 0:
		for _, i := range n.DetectedGPUGroup {
			devices = append(devices, strconv.Itoa(i))
		}
	default:
		return "-"
	}
	if len(devices) == 0 {
		return "unknown"
	}
	label := "unverified"
	if verified {
		label = "verified"
	}
	return strings.Join(devices, ",") + " [" + label + "]"
}
