package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// runModels implements `marbor models` - GET /admin/v1/models, session-authed.
func runModels(flags *globalFlags, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	models, raw, err := client.ModelsRaw()
	if err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitRawEnvelopeJSON(stdout, stderr, flags.jsonOutput, raw); handled {
		return code
	}

	// Header says "healthy", not "total", because ModelEntry.TotalNodes is
	// populated server-side (admin.go handleModels) from the count of
	// currently-healthy nodes, not the fleet's total node count - labeling
	// it "total" here would silently understate the fleet whenever any node
	// is unhealthy.
	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "NAME\tWARM/HEALTHY NODES\tVRAM\tTOTAL VRAM\tDISK\tFAMILY\tDRIFT\tDIGEST MISMATCH")
	for _, m := range models.Models {
		totalVRAM := "-"
		if m.TotalVRAMBytes > 0 {
			totalVRAM = fmtMB(m.TotalVRAMBytes / 1024 / 1024)
		} else if m.WarmCount > 0 && m.SizeVRAM > 0 {
			// Fallback for mixed-version server that hasn't yet populated
			// total_vram_bytes - derive from per-copy size (a real fallback, not
			// estimate: shown only when warm copies exist and a real per-copy
			// figure is known).
			totalVRAM = fmtMB(int64(m.WarmCount) * m.SizeVRAM / 1024 / 1024)
		}
		drift := m.DriftDetails
		if drift == "" {
			drift = "-"
		}
		fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.Name, m.WarmCount, m.TotalNodes, fmtMB(m.SizeVRAM/1024/1024), totalVRAM, fmtMB(m.SizeDisk/1024/1024),
			m.Family, drift, yesNo(m.DigestMismatch))
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitServerError
	}
	return ExitOK
}

// runModelsFleet implements `marbor models fleet [--drifted-only]` - same GET
// /admin/v1/models fleet aggregation as bare `marbor models`, but with the
// fleet-first columns and an optional drifted-only filter mirroring the UI's
// drift toggle. No new Admin API route - one endpoint, same live data.
func runModelsFleet(flags *globalFlags, driftedOnly bool, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	models, raw, err := client.ModelsRaw()
	if err != nil {
		return reportError(err, stderr)
	}

	if flags.jsonOutput && driftedOnly {
		filteredRaw, err := filterDriftedRaw(raw)
		if err != nil {
			return reportError(err, stderr)
		}
		raw = filteredRaw
	}
	if handled, code := emitRawEnvelopeJSON(stdout, stderr, flags.jsonOutput, raw); handled {
		return code
	}

	filtered := models.Models
	if driftedOnly {
		out := make([]ModelEntry, 0, len(models.Models))
		for _, m := range models.Models {
			if m.DigestMismatch {
				out = append(out, m)
			}
		}
		filtered = out
		// Preserve the wrapper's metadata but swap the list for filtered.
		models.Models = filtered
		models.TotalModels = len(filtered)
	}

	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "NAME\tWARM/HEALTHY\tTOTAL VRAM\tDRIFT\tNODES")
	for _, m := range filtered {
		totalVRAM := "-"
		if m.TotalVRAMBytes > 0 {
			totalVRAM = fmtMB(m.TotalVRAMBytes / 1024 / 1024)
		} else if m.WarmCount > 0 && m.SizeVRAM > 0 {
			totalVRAM = fmtMB(int64(m.WarmCount) * m.SizeVRAM / 1024 / 1024)
		}
		drift := m.DriftDetails
		if drift == "" {
			drift = "-"
		}
		// Nodes column: compact "gpu-01(warm,ollama) gpu-02(cold)" - mirrors
		// the UI's node chips but in a single shell-friendly column.
		nodeParts := make([]string, 0, len(m.Nodes))
		for _, n := range m.Nodes {
			part := n.Name
			if n.Warm {
				part += "(warm"
			} else {
				part += "(cold"
			}
			if n.Runtime != "" {
				part += "," + n.Runtime
			}
			part += ")"
			nodeParts = append(nodeParts, part)
		}
		nodesStr := "-"
		if len(nodeParts) > 0 {
			// Join with comma for single-line shell output; tabwriter already
			// separates columns by tabs, so commas keep node list as one column.
			nodesStr = ""
			for i, p := range nodeParts {
				if i > 0 {
					nodesStr += ","
				}
				nodesStr += p
			}
		}
		fmt.Fprintf(tw, "%s\t%d/%d\t%s\t%s\t%s\n",
			m.Name, m.WarmCount, m.TotalNodes, totalVRAM, drift, nodesStr)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitServerError
	}
	return ExitOK
}

// runModelsPull implements `marbor models pull <node> <model>` - POST
// /admin/nodes/{name}/pull, capability "models.pull". The pull runs async
// server-side; this only confirms the job started (same contract as the UI's
// Models.tsx pull flow) - it does not block for completion.
func runModelsPull(flags *globalFlags, node, model string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	result, err := client.PullModel(node, model)
	if err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, result); handled {
		return code
	}

	fmt.Fprintf(stdout, "%s: pull started for %s\n", node, model)
	// vLLM and TGI serve one launched model: a pull only downloads the
	// weights, so say what the operator still has to do. The note goes to
	// stderr so scripts reading stdout see the same line as before. This is
	// one bounded lookup (the client has its own request timeout); the pull has
	// already started, so a failed or empty lookup only warns on stderr and the
	// command still exits OK.
	nodes, err := client.Nodes()
	if err != nil {
		fmt.Fprintf(stderr, "warning: could not look up the node runtime: %v\n", err)
		return ExitOK
	}
	if i := slices.IndexFunc(nodes, func(n NodeResp) bool { return n.Name == node }); i >= 0 {
		if rt := nodes[i].Runtime; rt == "vllm" || rt == "tgi" {
			fmt.Fprintf(stderr, "%s: this only downloads; relaunch the runtime to serve it\n", node)
		}
		return ExitOK
	}
	fmt.Fprintf(stderr, "warning: node %s not found in the node list; could not check its runtime\n", node)
	return ExitOK
}

// runModelsDelete implements `marbor models delete <node> <model> [--yes]` -
// DELETE /admin/nodes/{name}/models/{model}, capability "models.delete".
// Destructive and irreversible (removes the model from the node's local
// storage): requires --yes or an interactive TTY confirmation, matching the
// "nodes remove"/"users delete" pattern (confirm.go).
//
// Replica safety: no separate role check here - the same domain
// guard the UI goes through (handleNodeDeleteModel) applies identically,
// since this hits the exact same admin endpoint. A worker/unresolved node
// or an inconsistent replica component surfaces as a 409 via reportError,
// server message intact; deleting via a resolved head instead expands
// server-side into a replica-wide delete, reflected in the result below.
func runModelsDelete(flags *globalFlags, node, model string, yes bool, stdout, stderr io.Writer) int {
	if err := requireConfirm("delete model", fmt.Sprintf("%s on %s", model, node), yes, stderr); err != nil {
		return reportError(err, stderr)
	}
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	result, err := client.DeleteNodeModel(node, model)
	if err != nil {
		// Unlike every other CLI command's error path (plain text only via
		// reportError), a partial replica-wide failure decodes real
		// structured detail (Members/Results) even though the request
		// failed - result is non-nil here specifically for that case. In
		// --json mode, print it before reporting the error, so a scripted
		// caller gets the same per-member breakdown the raw HTTP response
		// carries, not just a flattened error string. Exit code is still
		// driven entirely by err via reportError, unaffected by whether
		// this printed anything.
		if flags.jsonOutput && result != nil {
			if writeErr := writeJSON(stdout, result); writeErr != nil {
				fmt.Fprintln(stderr, writeErr)
			}
		}
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, result); handled {
		return code
	}

	if result.Replica {
		fmt.Fprintf(stdout, "%s: deleted %s from replica (head %s, %d members: %s)\n",
			node, model, result.Head, len(result.Members), strings.Join(result.Members, ", "))
	} else {
		fmt.Fprintf(stdout, "%s: deleted %s\n", node, model)
	}
	return ExitOK
}

// runModelsUnload implements `marbor models unload <node> <model>` - POST
// /admin/nodes/{name}/unload, capability "models.unload".
func runModelsUnload(flags *globalFlags, node, model string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	if err := client.UnloadModel(node, model); err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitJSON(stdout, stderr, flags.jsonOutput, map[string]interface{}{
		"ok": true, "node": node, "model": model,
	}); handled {
		return code
	}

	fmt.Fprintf(stdout, "%s: unloaded %s\n", node, model)
	return ExitOK
}

// runModelsList implements `marbor models list <node>` - GET
// /admin/nodes/{name}/models, capability "models.list" - the per-node local
// inventory, distinct from the bare `marbor models` fleet-wide summary above.
func runModelsList(flags *globalFlags, node string, stdout, stderr io.Writer) int {
	client, err := authenticatedClient(flags)
	if err != nil {
		return reportError(err, stderr)
	}

	models, raw, err := client.NodeModelsRaw(node)
	if err != nil {
		return reportError(err, stderr)
	}

	if handled, code := emitRawEnvelopeJSON(stdout, stderr, flags.jsonOutput, raw); handled {
		return code
	}

	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "NAME\tSIZE\tSOURCE\tFAMILY")
	for _, m := range models {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", m.Name, fmtMB(m.SizeBytes/1024/1024), m.Source, m.Family)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitServerError
	}
	return ExitOK
}

// filterDriftedRaw keeps only the drifted entries of a fleet models body,
// working on the raw JSON so every per-entry field and every other envelope
// field survives. total_models becomes the kept count; a missing or null
// models list yields an empty one. An entry without digest_mismatch is not
// drifted. Top-level key order may change (keys come out sorted).
func filterDriftedRaw(raw json.RawMessage) (json.RawMessage, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, errNullEnvelope()
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, serverErrorf("could not parse /admin/v1/models response: %v", err)
	}
	// Duplicate exact keys are not rejected: the map decode keeps the last
	// value. Only a key that differs from the expected one in letter case is.
	for key := range env {
		if want, ok := caseVariantOf(key); ok {
			return nil, serverErrorf("could not parse /admin/v1/models response: key %q differs only in case from %q", key, want)
		}
	}
	var entries []json.RawMessage
	if models, ok := env["models"]; ok {
		if err := json.Unmarshal(models, &entries); err != nil {
			return nil, serverErrorf("could not parse /admin/v1/models response: %v", err)
		}
	}
	kept := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		var flag struct {
			DigestMismatch bool `json:"digest_mismatch"`
		}
		if err := json.Unmarshal(entry, &flag); err != nil {
			return nil, serverErrorf("could not parse /admin/v1/models response: %v", err)
		}
		if flag.DigestMismatch {
			kept = append(kept, entry)
		}
	}
	keptList, err := marshalNoEscape(kept)
	if err != nil {
		return nil, serverErrorf("could not encode the filtered models: %v", err)
	}
	env["models"] = keptList
	env["total_models"] = json.RawMessage(strconv.Itoa(len(kept)))
	out, err := marshalNoEscape(env)
	if err != nil {
		return nil, serverErrorf("could not encode the filtered models: %v", err)
	}
	return out, nil
}

// caseVariantOf reports the expected lowercase envelope key that key matches
// only when letter case is ignored (for example "Models" -> "models").
func caseVariantOf(key string) (string, bool) {
	for _, want := range []string{"models", "total_models"} {
		if key != want && strings.EqualFold(key, want) {
			return want, true
		}
	}
	return "", false
}

// marshalNoEscape encodes v without HTML escaping, so a model name holding
// &, < or > comes out as the server sent it.
func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
