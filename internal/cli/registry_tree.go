package cli

import "sync"

// root is the CLI command tree, built exactly once on first use. Using
// sync.OnceValue (stdlib, no dependency) rather than an init()-time global
// or a package-level var literal means: (1) buildRoot only runs when
// something actually asks for the tree - never at server start, since the
// marbor server binary imports this package but never calls into CLI dispatch
// - and (2) tests can still call buildRoot() directly to get a fresh,
// unmemoized tree for constructing deliberately-malformed variants.
//
// This tree is UNUSED as of this plan step: nothing in cli.go, main.go, or
// any dispatcher reads root() yet. It exists purely as a data structure to
// be validated by finalize and, in later plan steps, wired into the real
// dispatcher, help writer, completion writer, man generator, and main.go's
// command whitelist.
var root = sync.OnceValue(buildRoot)

// rootBuilt is set by buildRoot and exists solely so
// TestRegistry_TreeValid can confirm the tree is not constructed eagerly
// (e.g. by an accidental init() call) - it is not read anywhere in
// non-test code.
var rootBuilt bool

// notYetMigrated is the placeholder Run for every leaf command in this plan
// step. finalize requires every leaf (Run == nil, no Sub) to have Run set;
// the alternative was relaxing that check to allow nil, but a hard panic
// here is a better guardrail - it means a later step that forgets to wire a
// leaf's real Run function fails loudly in TestRegistry_TreeValid instead of
// silently reaching an unreachable code path in production. Nothing calls
// Run yet (the dispatcher isn't wired), so this panic never fires outside
// of tests that would call it directly.
func notYetMigrated(ctx *RunCtx) int {
	panic("cli: Run not yet migrated for " + ctx.Cmd.Path())
}

// buildRoot constructs the full current CLI command tree, matching
// cli.go's switch-based dispatcher exactly as of this plan step: same
// names, same aliases (none exist today), same flags (name/kind/default/
// usage taken verbatim from the flag registrations and print*Usage
// functions in cli.go/keys.go/requests.go), and same positional arity
// (taken from the len(positional) != N checks). "key", "spill", and
// "requests" are included even though they are currently unreachable from
// the real binary (main.go's resolveCommand whitelist omits them) - fixing
// that reachability bug is a later plan step (item 2), not this one.
func buildRoot() *Command {
	rootBuilt = true
	authFlags := "requires credentials: run \"marbor login\" once (recommended), or pass --username+--password (or MARBOR_USERNAME+MARBOR_PASSWORD)."

	r := &Command{
		Name:  "marbor",
		Short: "CLI client for the Marbor Admin API",
		// Footer reproduces the credential-requirement note that used to be
		// hand-written at the bottom of cli.go's `usage` const (deleted during
		// the CLI hardening code review) - writeRootHelp prints it
		// verbatim below the global flags table, same as any group/leaf's
		// Footer.
		Footer: "\"nodes\", \"models\", \"runtime\", and \"node control\" require credentials: run\n" +
			"\"marbor login\" once (recommended), or pass --username+--password (or\n" +
			"MARBOR_USERNAME+MARBOR_PASSWORD) on every invocation instead.\n" +
			"\"version\" and \"status\" do not require credentials.",
		Sub: []*Command{
			{
				Name:  "version",
				Short: "print CLI and (if reachable) server version",
				Run:   func(ctx *RunCtx) int { return runVersion(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "status",
				Short: "print marbor health/status summary",
				Run:   func(ctx *RunCtx) int { return runStatus(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "login",
				Short: "authenticate once and save the session locally (recommended)",
				// Line breaks below are deliberate, not stylistic: they
				// reproduce printLoginUsage's old hand-wrapped paragraph
				// byte-for-byte (see testdata/help/login.golden) now that
				// help.go's writeHelp prints Long verbatim.
				Long: "Authenticates once and saves the resulting session to a local file (0600,\n" +
					"under the OS user config dir) so other commands can omit --username/\n" +
					"--password afterward. Run without --username/--password in a terminal to\n" +
					"be prompted interactively (password input is not echoed).",
				Run: func(ctx *RunCtx) int { return runLogin(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "logout",
				Short: "remove the saved session",
				Run:   func(ctx *RunCtx) int { return runLogout(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "whoami",
				Short: "show the CLI's saved identity (live-verified)",
				Run:   func(ctx *RunCtx) int { return runWhoami(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:      "nodes",
				Short:     "list nodes known to marbor",
				NeedsAuth: true,
				Long: "With --signal, lists only nodes that match any of the given signals, the dashboard's filter chips offer all of these except stalled, which they do not include yet: healthy,\n" +
					"degraded, draining, down, agent, warm, pressure, stalled. healthy and degraded leave out draining nodes; a node that is down and draining\n" +
					"matches both down and draining; agent means a live marbor agent is reporting; warm means a model is loaded; pressure means used\n" +
					"VRAM is at least 90% of a known total (a node without measured VRAM never matches, so \"no pressure\" there means unknown, not ok).\n" +
					"A worker whose probe is failing shows worker instead of down and matches none of healthy, degraded or down.\n" +
					"--search keeps nodes whose name or GPU model contains the text, trimmed and ignoring case, and combines with --signal. Giving --signal more\n" +
					"than once adds to the list. No match is an empty table (header only) or [] with --json and still exits 0, so scripts that act on\n" +
					"matches should count rows rather than check the exit status.\n" +
					"Under the table, one note names each Ollama model that Ollama reports as only partly in GPU memory (the rest runs on CPU, which is slower), with the\n" +
					"context it is loaded at. A model at 0% is listed only when a GPU is known for that node. Models fully on GPU are not listed; every loaded model's\n" +
					"share and context are in --json (gpuPercent, contextLength). Both are Ollama only and absent for other runtimes and older Ollama builds.",
				Flags: []FlagSpec{
					{Name: "signal", Kind: FlagString, Repeatable: true, Usage: "only nodes matching any of these signals, comma-separated or repeated: healthy, degraded, draining, down, agent, warm, pressure, stalled"},
					{Name: "search", Kind: FlagString, Usage: "only nodes whose name or GPU model contains this text (trimmed, case-insensitive)"},
				},
				Examples: []string{
					"marbor nodes --signal degraded,down --json | jq length",
					"marbor nodes --signal pressure --search a100",
				},
				Footer: authFlags,
				Run:    runNodes,
				Sub: []*Command{
					{
						Name:      "confirm-tls",
						Short:     "pin a marbor agent's TLS certificate fingerprint (headless enrollment)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{
							{
								Name:        "fingerprint",
								Kind:        FlagString,
								Usage:       "SHA-256 fingerprint the operator has independently confirmed matches the node's actual TLS certificate (see \"agent service status\" on the node), in the form SHA256:<64 hex characters>",
								Required:    true,
								RequiredMsg: "error: --fingerprint is required (the value must come from you, not be silently accepted from the wire)",
							},
						},
						Run: func(ctx *RunCtx) int {
							return runNodesConfirmTLS(ctx.Flags, ctx.Args[0], ctx.String("fingerprint"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "patch",
						Short:     "update a node's deployment/placement fields (url, runtime, GPU, VRAM, parallelism, replica membership, TLS pin clear)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{
							{Name: "url", Kind: FlagString, Usage: "backend URL to route this node's traffic to"},
							{Name: "runtime", Kind: FlagString, Usage: "runtime: ollama, vllm, tgi, llamacpp, mlx"},
							{Name: "gpu-model", Kind: FlagString, Usage: "GPU model label, informational (empty to clear)"},
							{Name: "vram-total-mb", Kind: FlagInt, Usage: "declared total VRAM in MB"},
							{Name: "gpu-indices", Kind: FlagString, Usage: "physical GPU indices this node/runtime uses, comma-separated (e.g. 0,1) - REPLACES the whole declared list (empty to clear)"},
							{Name: "max-in-flight", Kind: FlagInt, Usage: "per-node in-flight request cap override (0 to clear, falls back to the global default)"},
							{Name: "parallelism-type", Kind: FlagString, Usage: "parallelism type: tp, pp, ep, dp (empty to clear)"},
							{Name: "parallelism-width", Kind: FlagInt, Usage: "parallelism width 1..64 (0 to clear)"},
							{Name: "vram-override", Kind: FlagString, Usage: "per-model VRAM size overrides in MB, comma-separated model=mb pairs - REPLACES the whole declared list, dropping any entry not listed here (empty to clear all)"},
							{Name: "tls-clear", Kind: FlagBool, Usage: "clear this node's pinned TLS fingerprint (setting a new one requires \"nodes confirm-tls\", never this flag)"},
							{Name: "replica-members", Kind: FlagString, Usage: "declare this node as part of a multi-host replica: comma-separated node names, including this node's own name (e.g. node-a,node-b) - must be set together with --replica-head (empty to clear the declaration)"},
							{Name: "replica-head", Kind: FlagString, Usage: "the node name (from --replica-members) that clients/marbor route requests to for this replica - must be set together with --replica-members"},
						},
						Run: func(ctx *RunCtx) int {
							return runNodesPatchWithCtx(ctx, ctx.Args[0])
						},
					},
					{
						Name:      "tls-probe",
						Short:     "read a node's Marbor Agent TLS certificate fingerprint without pinning it",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Run: func(ctx *RunCtx) int {
							return runNodesTLSProbe(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "add",
						Short:     "add (or update, by name) a node in the fleet",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}, {Name: "url"}},
						Flags: []FlagSpec{
							{Name: "runtime", Kind: FlagString, DefString: "", Usage: "runtime: ollama (default), vllm, tgi, llamacpp, mlx"},
							{Name: "gpu-model", Kind: FlagString, DefString: "", Usage: "GPU model label (informational)"},
							{Name: "vram-total-mb", Kind: FlagInt, DefInt: 0, Usage: "declared total VRAM in MB (0 = unknown)"},
						},
						Run: func(ctx *RunCtx) int {
							return runNodesAdd(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.String("gpu-model"), ctx.String("runtime"), int64(ctx.Int("vram-total-mb")), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "remove",
						Short:     "remove a node from the fleet",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm removal without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runNodesRemove(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "warmup",
						Short:     "get or set a node's proactive warmup config",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "get",
								Short:     "show a node's proactive warmup config",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Run:       func(ctx *RunCtx) int { return runNodesWarmupGet(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "set",
								Short:     "set a node's proactive warmup config",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "enabled", Kind: FlagBool, Usage: "enable proactive warmup (omit to leave the node's current setting unchanged)"},
									{Name: "models", Kind: FlagString, DefString: "", Usage: "comma-separated models to keep resident (omit to leave unchanged, pass empty string to clear)"},
								},
								Run: func(ctx *RunCtx) int {
									return runNodesWarmupSet(ctx, ctx.Args[0])
								},
							},
						},
					},
					{
						Name:      "pinned",
						Short:     "get or set a node's never-evict (pinned) model list",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "get",
								Short:     "show a node's pinned model list",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Run:       func(ctx *RunCtx) int { return runNodesPinnedGet(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "set",
								Short:     "set a node's pinned model list (whole-list replace)",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "models", Kind: FlagString, DefString: "", Usage: "comma-separated models to pin (empty clears all)"},
								},
								Run: func(ctx *RunCtx) int {
									return runNodesPinnedSet(ctx.Flags, ctx.Args[0], ctx.String("models"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						Name:      "prewarm",
						Short:     "disable or re-enable predictive prewarm for a node",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "set",
								Short:     "disable or re-enable predictive prewarm for a node",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "disabled", Kind: FlagBool, Usage: "disable predictive prewarm for this node"},
								},
								Run: func(ctx *RunCtx) int {
									return runNodesPrewarmSet(ctx.Flags, ctx.Args[0], ctx.Bool("disabled"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						Name:      "fit",
						Short:     "show per-node VRAM fit analysis for resident/warm models",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runNodesFit(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "suggestions",
						Short:     "list multi-host replica groups detected from agent launch details, and confirm or dismiss them",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "all", Kind: FlagBool, Usage: "also show dismissed suggestions"},
						},
						Run: runNodesSuggestions,
						Sub: []*Command{
							{
								Name:      "confirm",
								Short:     "declare a detected replica group on every member in one step",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "id"}},
								Flags: []FlagSpec{
									{Name: "adopt", Kind: FlagBool, Usage: "for a group that conflicts with a declaration: overwrite the members' declarations with the detected group (the prompt shows each node's declared and detected values)"},
									{Name: "yes", Kind: FlagBool, Usage: "confirm without prompting"},
								},
								Run: func(ctx *RunCtx) int { return runNodesSuggestionsConfirm(ctx, ctx.Args[0]) },
							},
							{
								Name:      "dismiss",
								Short:     "hide a suggestion until its members change",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "id"}},
								Run:       func(ctx *RunCtx) int { return runNodesSuggestionsDismiss(ctx, ctx.Args[0], true) },
							},
							{
								Name:      "restore",
								Short:     "show a dismissed suggestion again",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "id"}},
								Run:       func(ctx *RunCtx) int { return runNodesSuggestionsDismiss(ctx, ctx.Args[0], false) },
							},
						},
					},
				},
			},
			{
				Name:      "models",
				Short:     "fleet-wide list, or pull/delete/unload/list on one node",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runModels(ctx.Flags, ctx.Stdout, ctx.Stderr) },
				Sub: []*Command{
					{
						Name:  "pull",
						Short: "start pulling a model onto a node (async - does not wait for completion)",
						Long: "Starts the pull and returns; it does not wait for completion. On a vLLM or TGI node (use a Hugging Face owner/name) the pull\n" +
							"only downloads the weights: relaunch the runtime on the node to serve the new model.",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Run: func(ctx *RunCtx) int {
							return runModelsPull(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "delete",
						Short:     "delete a model from a node's local storage",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm deletion without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelsDelete(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "unload",
						Short:     "unload a model from a node's warm state",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Run: func(ctx *RunCtx) int {
							return runModelsUnload(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "list",
						Short:     "list models present on a node's local storage (per-node, not the fleet-wide aggregate above)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Run:       func(ctx *RunCtx) int { return runModelsList(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "fleet",
						Short:     "fleet residency with VRAM totals and drift (same live data as bare models, filterable)",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "drifted-only", Kind: FlagBool, Usage: "only show models where nodes disagree on digest"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelsFleet(ctx.Flags, ctx.Bool("drifted-only"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "search",
						Short:     "search Hugging Face models",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "q", Kind: FlagString, DefString: "", Usage: "search query"},
							{Name: "runtime", Kind: FlagString, DefString: "", Usage: "filter by runtime compatibility"},
							{Name: "sort", Kind: FlagString, DefString: "", Usage: "downloads (default), likes, newest, or oldest"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelsSearch(ctx.Flags, ctx.String("q"), ctx.String("runtime"), ctx.String("sort"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "repo",
						Short:     "show Hugging Face repo detail with per-node fit",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "owner/name"}},
						Flags: []FlagSpec{
							{Name: "node", Kind: FlagString, DefString: "", Usage: "node to check fit/downloaded-status against"},
							{Name: "runtime", Kind: FlagString, DefString: "", Usage: "runtime to size variants for"},
							{Name: "ctx", Kind: FlagInt, DefInt: 0, Usage: "context window in tokens for VRAM sizing (0 = server default 8192)"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelsRepo(ctx.Flags, ctx.Args[0], ctx.String("node"), ctx.String("runtime"), ctx.Int("ctx"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "pull-progress",
						Short:     "show a point-in-time snapshot of an active pull",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Run: func(ctx *RunCtx) int {
							return runModelsPullProgress(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:  "alias",
						Short: "map client-facing model names (e.g. gpt-4) to real models on the fleet",
						Long: "An alias rewrites a request for its name to the real target model before\n" +
							"routing, so existing client configs keep working. Aliases resolve one hop\n" +
							"only and take effect immediately, with no restart.",
						NeedsAuth: true,
						Footer:    authFlags,
						Sub: []*Command{
							{
								Name:      "list",
								Short:     "list model aliases with their target's live status",
								NeedsAuth: true,
								Run:       func(ctx *RunCtx) int { return runModelsAliasList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "set",
								Short:     "create or replace an alias",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "alias"}, {Name: "target"}},
								Run: func(ctx *RunCtx) int {
									return runModelsAliasSet(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "remove",
								Short:     "remove an alias (clients still using its name start failing)",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "alias"}},
								Flags: []FlagSpec{
									{Name: "yes", Kind: FlagBool, Usage: "confirm removal without prompting"},
								},
								Run: func(ctx *RunCtx) int {
									return runModelsAliasRemove(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						Name:      "cancel-pull",
						Short:     "cancel an in-flight pull",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Run: func(ctx *RunCtx) int {
							return runModelsCancelPull(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
				},
			},
			{
				Name:      "runtime",
				Short:     "start/stop/restart/logs/drain/undrain/health on one node",
				NeedsAuth: true,
				Footer:    authFlags,
				Long: "\"start|stop|restart\" requires the target node to have an operator-accepted " +
					"control driver (see \"node control accept\") - a node with none configured " +
					"returns an error rather than guessing one.\n\n" +
					"\"stop|restart\" on the head, a worker, or an unresolved member of a multi-host " +
					"replica is rejected unless --acknowledge-replica is passed: stopping any member " +
					"breaks the replica, and marbor does not restart the other members. " +
					"\"drain\" on a replica member is allowed and prints what it does: draining a " +
					"worker has no routing effect, draining the head drains the replica.\n\n" +
					"\"drain\" and \"restart\" first check whether the node is the only server of any " +
					"model it holds. If it is, they ask for confirmation on a terminal, or exit 1 " +
					"without a terminal unless --force is passed. Models that only an Ollama node " +
					"could load on demand, and places where other nodes cannot be verified, are " +
					"printed but never block. --dry-run prints the check and changes nothing. " +
					"The check covers drains and restarts made through marbor only.\n\n" +
					"The interactive confirm is scoped to the list it printed: marbor sends that " +
					"list with the request, and the server changes nothing, prints the new list and " +
					"exits 1 if another model has lost its last server since. --force skips the " +
					"prompt and does not check the list. A script can get the same scoping from the " +
					"Admin API: GET /admin/nodes/{name}/sole-replica, then POST the drain or restart " +
					"with force=true and one acknowledge_sole=<model> per model listed, and on a 409 " +
					"review the new list and repeat. Models match by name, so one entry covers that " +
					"model on every runtime. The list is sent in the URL, so a very long one can hit " +
					"a proxy's request-line limit: the CLI refuses above 6000 encoded bytes and " +
					"--force is the way past it.\n\n" +
					"\"logs\" is a point-in-time snapshot, not a live tail. A node whose control " +
					"driver has no real log source (e.g. a bare PID-file process with no supervisor) " +
					"returns a clear \"not supported\" error.",
				Sub: []*Command{
					{Name: "start", Short: "start the node's inference runtime process", NeedsAuth: true, Args: []ArgSpec{{Name: "node"}}, Run: func(ctx *RunCtx) int {
						return runRuntimeAction(ctx.Flags, ctx.Cmd.Name, ctx.Args[0], false, false, false, ctx.Stdout, ctx.Stderr)
					}},
					{Name: "stop", Short: "stop the node's inference runtime process", NeedsAuth: true, Args: []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{acknowledgeReplicaFlag},
						Run: func(ctx *RunCtx) int {
							return runRuntimeAction(ctx.Flags, ctx.Cmd.Name, ctx.Args[0], ctx.Bool("acknowledge-replica"), false, false, ctx.Stdout, ctx.Stderr)
						}},
					{Name: "restart", Short: "restart the node's inference runtime process", NeedsAuth: true, Args: []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{acknowledgeReplicaFlag, forceFlag, dryRunFlag},
						Run: func(ctx *RunCtx) int {
							return runRuntimeAction(ctx.Flags, ctx.Cmd.Name, ctx.Args[0], ctx.Bool("acknowledge-replica"), ctx.Bool("force"), ctx.Bool("dry-run"), ctx.Stdout, ctx.Stderr)
						}},
					{
						Name:      "logs",
						Short:     "fetch recent log lines from the node's runtime process",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{
							{Name: "lines", Kind: FlagInt, DefInt: 0, Usage: "number of log lines to fetch (0 = server default)"},
						},
						Run: func(ctx *RunCtx) int {
							return runRuntimeLogs(ctx.Flags, ctx.Args[0], ctx.Int("lines"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "drain",
						Short:     "mark the node draining (stop routing new requests to it)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Flags: []FlagSpec{
							{Name: "reason", Kind: FlagString, DefString: "", Usage: `reason recorded for the drain (default "manual")`},
							{Name: "grace-period", Kind: FlagInt, DefInt: -1, Usage: "bounded-drain window in seconds (omit for infinite - no enforcement engine reads this yet)"},
							forceFlag,
							dryRunFlag,
						},
						Run: func(ctx *RunCtx) int {
							return runRuntimeDrain(ctx.Flags, ctx.Args[0], ctx.String("reason"), ctx.Int("grace-period"), ctx.Bool("force"), ctx.Bool("dry-run"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "undrain",
						Short:     `reverse "runtime drain"`,
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Run:       func(ctx *RunCtx) int { return runRuntimeUndrain(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "health",
						Short:     "run an on-demand active liveness probe on the node",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}},
						Run:       func(ctx *RunCtx) int { return runRuntimeHealth(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:  "node",
				Short: "node control driver operations",
				Sub: []*Command{
					{
						// NeedsAuth is set on this group (not just its
						// children) so writeHelp's group-help shape prints
						// authFlagsRows - matching printNodeControlUsage's
						// old output, which always showed the auth flags
						// regardless of which action was requested.
						Name:      "control",
						Short:     "show or accept a node's control driver",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "probe",
								Short:     "show a node's control-driver status (configured + discovered)",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Run:       func(ctx *RunCtx) int { return runNodeControlProbe(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "accept",
								Short:     "accept a control driver + identifier for a node",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									// driver/identifier share one combined RequiredMsg (not
									// per-flag wording) because that is what cli.go:517-520's
									// old check produced regardless of which of the two was
									// actually left empty - see dispatch.go's required-flag
									// validation, which prints whichever zero flag it hits
									// first.
									{Name: "driver", Kind: FlagString, Usage: "control driver: systemd, docker, process, launchd, or windows_service", Required: true, RequiredMsg: "error: --driver and --identifier are required"},
									{Name: "identifier", Kind: FlagString, Usage: "driver-specific identifier (unit name, container name, PID file path, plist label, service name)", Required: true, RequiredMsg: "error: --driver and --identifier are required"},
									{Name: "start-command", Kind: FlagString, Usage: "launch command for the process driver's Start action (only meaningful when --driver=process)"},
								},
								Run: func(ctx *RunCtx) int {
									return runNodeControlAccept(ctx.Flags, ctx.Args[0], ctx.String("driver"), ctx.String("identifier"), ctx.String("start-command"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "clear",
								Short:     "clear the accepted control driver for a node",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "yes", Kind: FlagBool, Usage: "confirm without prompting"},
								},
								Run: func(ctx *RunCtx) int {
									return runNodeControlClear(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						// Deliberately NOT a bare top-level "agent" command: main.go's
						// resolveCommand special-cases the literal word "agent" to mean
						// "removed" (the marbor agent binary split, v0.19.2) before it ever
						// consults this registry - that subcommand no longer
						// exists, so see TestResolveCommand_MatchesRegistry, which
						// caught this the first time. Nested here as a sibling of
						// "control" instead, matching the existing "node control ..." shape.
						Name:      "agent",
						Short:     "manage marbor agent lifecycle for a node",
						NeedsAuth: true,
						Footer:    authFlags,
						Sub: []*Command{
							{
								Name:      "get",
								Short:     "show a node's marbor agent config (does not display the auth token)",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Run:       func(ctx *RunCtx) int { return runAgentGet(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "enable",
								Short:     "enable or reconfigure the marbor agent for a node",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "port", Kind: FlagInt, Usage: "agent port (required)", Required: true, RequiredMsg: "error: --port is required"},
									{Name: "scheme", Kind: FlagString, DefString: "", Usage: "http or https (empty = keep existing, or http on first enable)"},
								},
								Run: func(ctx *RunCtx) int {
									return runAgentEnable(ctx.Flags, ctx.Args[0], ctx.Int("port"), ctx.String("scheme"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "disable",
								Short:     "disable the marbor agent for a node",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Flags: []FlagSpec{
									{Name: "yes", Kind: FlagBool, Usage: "confirm without prompting"},
								},
								Run: func(ctx *RunCtx) int {
									return runAgentDisable(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "regenerate",
								Short:     "issue a fresh token for an already-enabled marbor agent",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "node"}},
								Run:       func(ctx *RunCtx) int { return runAgentRegenerate(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
						},
					},
				},
			},
			{
				// NeedsAuth is set on this group (not just its children)
				// so writeHelp's group-help shape prints authFlagsRows -
				// matching printKeyUsage's old output.
				Name:      "key",
				Short:     "per-API-key local/cloud routing overrides (masked list, plaintext-once on create)",
				NeedsAuth: true,
				Sub: []*Command{
					{
						Name:      "list",
						Short:     "list keys (masked)",
						NeedsAuth: true,
						Run: func(ctx *RunCtx) int {
							return runKeyList(ctx.Flags, ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "create",
						Short:     "create a key (prints plaintext once)",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "name", Kind: FlagString, Usage: "key name (required)", Required: true, RequiredMsg: "error: --name is required"},
							{Name: "rate-limit", Kind: FlagInt, Usage: "max requests per hour (0 = unlimited)"},
							{Name: "daily-limit", Kind: FlagInt, Usage: "max requests per day (0 = unlimited)"},
							{Name: "monthly-limit", Kind: FlagInt, Usage: "max requests per month (0 = unlimited)"},
							{Name: "daily-usd-cap", Kind: FlagString, Usage: "daily cloud spend cap in USD (0 = unlimited)"},
							{Name: "monthly-usd-cap", Kind: FlagString, Usage: "monthly cloud spend cap in USD (0 = unlimited)"},
							{Name: "models", Kind: FlagString, Usage: "comma-separated allowed models (empty = all)"},
							{Name: "expires-at", Kind: FlagString, Usage: "expiry date (2006-01-02 or RFC3339)"},
							{Name: "key", Kind: FlagString, Usage: "explicit secret (default: server-generated)"},
							{Name: "local-only", Kind: FlagString, Usage: "block cloud fallback: true or false"},
							{Name: "allow-local-degradation", Kind: FlagString, Usage: "allow local alternate model: true or false"},
						},
						Run: func(ctx *RunCtx) int {
							return runKeyCreate(ctx.Flags, ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "revoke",
						Short:     "revoke (delete) a key",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm revocation without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runKeyRevoke(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "patch",
						Short:     "update key settings",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}},
						Flags: []FlagSpec{
							{Name: "rate-limit", Kind: FlagString, Usage: "max requests per hour (0 = unlimited)"},
							{Name: "daily-limit", Kind: FlagString, Usage: "max requests per day (0 = unlimited)"},
							{Name: "monthly-limit", Kind: FlagString, Usage: "max requests per month (0 = unlimited)"},
							{Name: "daily-usd-cap", Kind: FlagString, Usage: "daily cloud spend cap in USD"},
							{Name: "monthly-usd-cap", Kind: FlagString, Usage: "monthly cloud spend cap in USD"},
							{Name: "models", Kind: FlagString, Usage: "comma-separated allowed models (empty = clear)"},
							{Name: "expires-at", Kind: FlagString, Usage: "expiry date (2006-01-02 or RFC3339, empty = clear)"},
							{Name: "local-only", Kind: FlagString, Usage: "block cloud fallback: true or false"},
							{Name: "allow-local-degradation", Kind: FlagString, Usage: "allow local alternate model: true or false"},
						},
						Run: func(ctx *RunCtx) int {
							return runKeyPatch(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "set-local-only",
						Short:     "block (or re-allow) cloud fallback for one API key",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}, {Name: "true|false"}},
						Run: func(ctx *RunCtx) int {
							return runKeySetLocalOnly(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "set-allow-local-degradation",
						Short:     "let (or forbid) one API key receive a local alternate model",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}, {Name: "true|false"}},
						Run: func(ctx *RunCtx) int {
							return runKeySetAllowLocalDegradation(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Stdout, ctx.Stderr)
						},
					},
				},
			},
			{
				Name:      "schedules",
				Short:     "manage time-of-day warmup/unload/drain/undrain automations",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "list",
						Short:     "list schedules",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runSchedulesList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "create",
						Short:     "create a schedule",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "action", Kind: FlagString, Usage: "warmup, unload, drain, or undrain (required)", Required: true, RequiredMsg: "error: --action is required"},
							{Name: "node", Kind: FlagString, Usage: "target node name (required)", Required: true, RequiredMsg: "error: --node is required"},
							{Name: "at", Kind: FlagString, Usage: "time of day, HH:MM 24h server-local (required)", Required: true, RequiredMsg: "error: --at is required"},
							{Name: "models", Kind: FlagString, DefString: "", Usage: "comma-separated models (required for warmup/unload)"},
							{Name: "days", Kind: FlagString, DefString: "", Usage: "comma-separated days 0=Sun..6=Sat (empty = every day)"},
							{Name: "enabled", Kind: FlagBool, Usage: "enable immediately"},
						},
						Run: func(ctx *RunCtx) int {
							return runSchedulesCreate(ctx.Flags, ctx.String("action"), ctx.String("node"), ctx.String("at"), ctx.String("models"), ctx.String("days"), ctx.Bool("enabled"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "patch",
						Short:     "update a schedule (only flags you pass are changed)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "enabled", Kind: FlagBool, Usage: "enable or disable"},
							{Name: "action", Kind: FlagString, Usage: "warmup, unload, drain, or undrain"},
							{Name: "node", Kind: FlagString, Usage: "target node name"},
							{Name: "models", Kind: FlagString, Usage: "comma-separated models (empty clears)"},
							{Name: "at", Kind: FlagString, Usage: "time of day, HH:MM 24h server-local"},
							{Name: "days", Kind: FlagString, Usage: "comma-separated days 0=Sun..6=Sat (empty = every day)"},
						},
						Run: func(ctx *RunCtx) int { return runSchedulesPatch(ctx, ctx.Args[0]) },
					},
					{
						Name:      "delete",
						Short:     "delete a schedule",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm deletion without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runSchedulesDelete(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
						},
					},
				},
			},
			{
				Name:      "routing",
				Short:     "manage routing rules and global routing strategy",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "rules",
						Short:     "list/add/remove/toggle routing rules",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "list",
								Short:     "list routing rules",
								NeedsAuth: true,
								Run:       func(ctx *RunCtx) int { return runRoutingRulesList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "add",
								Short:     "add a routing rule",
								NeedsAuth: true,
								Flags: []FlagSpec{
									{Name: "id", Kind: FlagString, Usage: "rule id (required)", Required: true, RequiredMsg: "error: --id is required"},
									{Name: "condition", Kind: FlagString, Usage: "match condition (required)", Required: true, RequiredMsg: "error: --condition is required"},
									{Name: "target", Kind: FlagString, DefString: "", Usage: "target node name"},
									{Name: "strategy", Kind: FlagString, DefString: "", Usage: "per-rule strategy override"},
									{Name: "priority", Kind: FlagInt, DefInt: 0, Usage: "rule priority (higher wins)"},
									{Name: "enabled", Kind: FlagBool, Usage: "enable immediately"},
								},
								Run: func(ctx *RunCtx) int {
									return runRoutingRulesAdd(ctx.Flags, ctx.String("id"), ctx.String("condition"), ctx.String("target"), ctx.String("strategy"), ctx.Int("priority"), ctx.Bool("enabled"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "remove",
								Short:     "remove a routing rule",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "id"}},
								Flags: []FlagSpec{
									{Name: "yes", Kind: FlagBool, Usage: "confirm removal without prompting"},
								},
								Run: func(ctx *RunCtx) int {
									return runRoutingRulesRemove(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "toggle",
								Short:     "toggle a routing rule's enabled state",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "id"}},
								Run:       func(ctx *RunCtx) int { return runRoutingRulesToggle(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
						},
					},
					{
						Name:      "strategy",
						Short:     "get/set the global routing strategy",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "get",
								Short:     "show the global routing strategy",
								NeedsAuth: true,
								Run:       func(ctx *RunCtx) int { return runRoutingStrategyGet(ctx.Flags, ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "set",
								Short:     "set the global routing strategy",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "strategy"}},
								Run:       func(ctx *RunCtx) int { return runRoutingStrategySet(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
							},
						},
					},
				},
			},
			{
				Name:      "cloud",
				Short:     "manage cloud overflow providers and view budget status",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "providers",
						Short:     "list/add/update/delete/reorder/test cloud providers",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "list",
								Short:     "list cloud providers (does not display the API key)",
								NeedsAuth: true,
								Run:       func(ctx *RunCtx) int { return runCloudProvidersList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
							},
							{
								Name:      "add",
								Short:     "add a cloud provider",
								NeedsAuth: true,
								Flags: []FlagSpec{
									{Name: "name", Kind: FlagString, Usage: "provider config name (required)", Required: true, RequiredMsg: "error: --name is required"},
									{Name: "provider", Kind: FlagString, Usage: "provider type, e.g. openai, anthropic, openrouter (required)", Required: true, RequiredMsg: "error: --provider is required"},
									{Name: "base-url", Kind: FlagString, DefString: "", Usage: "provider API base URL (required if --enabled)"},
									{Name: "api-key", Kind: FlagString, DefString: "", Usage: "provider API key (required if --enabled) - never echoed back by \"list\""},
									{Name: "default-model", Kind: FlagString, DefString: "", Usage: "default model for this provider"},
									{Name: "cost-per-1k", Kind: FlagString, DefString: "", Usage: "cost per 1K tokens in USD, for savings tracking"},
									{Name: "priority", Kind: FlagInt, DefInt: 0, Usage: "fallback priority (lower tries first)"},
									{Name: "enabled", Kind: FlagBool, Usage: "enable immediately"},
								},
								Run: func(ctx *RunCtx) int {
									return runCloudProvidersAdd(ctx.Flags, ctx.String("name"), ctx.String("provider"), ctx.String("base-url"), ctx.String("api-key"), ctx.String("default-model"), ctx.String("cost-per-1k"), ctx.Int("priority"), ctx.Bool("enabled"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "update",
								Short:     "update a cloud provider (omit --api-key to keep the stored key)",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "name"}},
								Flags: []FlagSpec{
									{Name: "provider", Kind: FlagString, DefString: "", Usage: "provider type, e.g. openai, anthropic, openrouter"},
									{Name: "base-url", Kind: FlagString, DefString: "", Usage: "provider API base URL"},
									{Name: "api-key", Kind: FlagString, DefString: "", Usage: "provider API key (omit to keep the currently stored key)"},
									{Name: "default-model", Kind: FlagString, DefString: "", Usage: "default model for this provider"},
									{Name: "cost-per-1k", Kind: FlagString, DefString: "", Usage: "cost per 1K tokens in USD, for savings tracking"},
									{Name: "priority", Kind: FlagInt, DefInt: 0, Usage: "fallback priority (lower tries first)"},
									{Name: "enabled", Kind: FlagBool, Usage: "enable this provider"},
								},
								Run: func(ctx *RunCtx) int {
									return runCloudProvidersUpdate(ctx, ctx.Args[0])
								},
							},
							{
								Name:      "delete",
								Short:     "delete a cloud provider",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "name"}},
								Flags: []FlagSpec{
									{Name: "yes", Kind: FlagBool, Usage: "confirm deletion without prompting"},
								},
								Run: func(ctx *RunCtx) int {
									return runCloudProvidersDelete(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "reorder",
								Short:     "set cloud provider fallback priority order",
								NeedsAuth: true,
								Args:      []ArgSpec{{Name: "names"}},
								Run: func(ctx *RunCtx) int {
									return runCloudProvidersReorder(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr)
								},
							},
							{
								Name:      "test",
								Short:     "verify a base-url+api-key pair authenticates, without saving it",
								NeedsAuth: true,
								Flags: []FlagSpec{
									{Name: "provider", Kind: FlagString, Usage: "provider type (required)", Required: true, RequiredMsg: "error: --provider is required"},
									{Name: "base-url", Kind: FlagString, Usage: "provider API base URL (required)", Required: true, RequiredMsg: "error: --base-url is required"},
									{Name: "api-key", Kind: FlagString, Usage: "provider API key to test (required)", Required: true, RequiredMsg: "error: --api-key is required"},
								},
								Run: func(ctx *RunCtx) int {
									return runCloudProvidersTest(ctx.Flags, ctx.String("provider"), ctx.String("base-url"), ctx.String("api-key"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						Name:      "budget-status",
						Short:     "show global and per-key cloud spend vs budget caps",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runCloudBudgetStatus(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "favorites",
				Short:     "manage your starred model list",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "list",
						Short:     "list starred model ids",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runFavoritesList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "add",
						Short:     "star a model",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "model-id"}},
						Run:       func(ctx *RunCtx) int { return runFavoritesAdd(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "remove",
						Short:     "unstar a model",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "model-id"}},
						Run:       func(ctx *RunCtx) int { return runFavoritesRemove(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:  "model-config",
				Short: "manage per-node model parameter profiles",
				Long: "store.ModelConfig has ~40 optional per-runtime sampling/load-time fields, so\n" +
					"\"set\" takes a JSON body via --from-json (a literal JSON string or\n" +
					"@path/to/file.json) rather than dozens of individual flags - see\n" +
					"internal/cli/modelconfig.go for the full field list and rationale.",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "get",
						Short:     "get a model's parameter profile on one node",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "model", Kind: FlagString, Usage: "model name (required)", Required: true, RequiredMsg: "error: --model is required"},
							{Name: "node", Kind: FlagString, Usage: "node name (required)", Required: true, RequiredMsg: "error: --node is required"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelConfigGet(ctx.Flags, ctx.String("model"), ctx.String("node"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "set",
						Short:     "create/update a model's parameter profile (full JSON body)",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "from-json", Kind: FlagString, Usage: "JSON body (literal string, or @path/to/file.json) - must include \"model\" and \"node\" (required)", Required: true, RequiredMsg: "error: --from-json is required"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelConfigSet(ctx.Flags, ctx.String("from-json"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "delete",
						Short:     "reset a model on a node to backend defaults",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "model", Kind: FlagString, Usage: "model name (required)", Required: true, RequiredMsg: "error: --model is required"},
							{Name: "node", Kind: FlagString, Usage: "node name (required)", Required: true, RequiredMsg: "error: --node is required"},
						},
						Run: func(ctx *RunCtx) int {
							return runModelConfigDelete(ctx.Flags, ctx.String("model"), ctx.String("node"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "list",
						Short:     "list every configured model parameter profile",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runModelConfigList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "capabilities",
						Short:     "show which parameter fields take effect per runtime",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runModelConfigCapabilities(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "catalog",
				Short:     "show the fleet-aware HF/local model catalog with per-node fit",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runCatalog(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "fit",
				Short: "show which models fit each node and which quantization to pull",
				Long: "With no argument, lists every built-in catalog model for each node: whether it fits the node's total VRAM and free disk, and\n" +
					"the quantization to pull (flagged \"tight\" when it uses most of the VRAM). With an owner/name Hugging Face repo, shows the\n" +
					"same for that repo; this queries the server once per node. Sizes are estimates; \"-\" means unknown. On vLLM and TGI nodes\n" +
					"a curated model shows its Hugging Face equivalent (full precision, approximate size) when it has one; pulling it only\n" +
					"downloads, so relaunch the runtime to serve it. Read-only: nothing is pulled or changed.",
				Footer:    authFlags + "\n\nSee also: marbor nodes fit (downloaded models), marbor catalog (raw catalog).",
				NeedsAuth: true,
				Args:      []ArgSpec{{Name: "owner/name", Optional: true}},
				Flags: []FlagSpec{
					{Name: "node", Kind: FlagString, DefString: "", Usage: "only this node (default: every node)"},
					{Name: "ctx", Kind: FlagInt, DefInt: 0, Usage: "context window in tokens for VRAM sizing (only with owner/name; default 8192)"},
				},
				Examples: []string{
					"marbor fit",
					"marbor fit --node gpu-1",
					"marbor fit unsloth/Qwen3-8B-GGUF --node gpu-1 --ctx 16384",
				},
				Run: runFit,
			},
			{
				Name:      "backup",
				Short:     "manage marbor.db backups",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "now",
						Short:     "trigger an on-demand backup and download it (gzip, .db.gz)",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "output", Kind: FlagString, DefString: "", Usage: "local file path to save to (default: server-suggested filename)"},
							{Name: "force", Kind: FlagBool, Usage: "replace the output file if it already exists (default: refuse)"},
						},
						Run: func(ctx *RunCtx) int {
							return runBackupNow(ctx.Flags, ctx.String("output"), ctx.Bool("force"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "list",
						Short:     "list backup files on the server, with the last backup result",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "check", Kind: FlagBool, Usage: "exit 3, with the reasons on stderr, when something needs attention: no backups or no directory, a scheduled backup that never succeeded or is overdue, a failed, refused or cancelled backup, a damaged or unverified file, a note or notice, entries that could not be listed, a backup running over an hour, a retention problem, leftover files, or a restore that failed or finished with a note (for cron and monitoring)"},
						},
						Run: func(ctx *RunCtx) int { return runBackupList(ctx.Flags, ctx.Bool("check"), ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "ack-restore",
						Short:     "clear the remembered result of the last restore",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runBackupAck(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "download",
						Short:     "download a stored backup file from the server",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}},
						Flags: []FlagSpec{
							{Name: "output", Kind: FlagString, DefString: "", Usage: "local file path to save to (default: the backup's own name)"},
							{Name: "force", Kind: FlagBool, Usage: "replace the output file if it already exists (default: refuse)"},
						},
						Run: func(ctx *RunCtx) int {
							return runBackupDownload(ctx.Flags, ctx.Args[0], ctx.String("output"), ctx.Bool("force"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "restore",
						Short:     "restore marbor.db from a backup file (marbor restarts)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "filename"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm restore without prompting"},
							{Name: "wait", Kind: FlagBool, Usage: "wait for marbor to restart (up to 5 minutes) and exit nonzero unless the restore is reported as done"},
						},
						Run: func(ctx *RunCtx) int {
							return runBackupRestore(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Bool("wait"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "delete",
						Short:     "delete a stored backup file from the server (cannot be undone)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "name"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm deletion without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runBackupDelete(ctx.Flags, ctx.Args[0], ctx.Bool("yes"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "upload",
						Short:     "upload a local .db or .db.gz file as a restorable backup",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "file", Kind: FlagString, Usage: "local .db or .db.gz file path (required)", Required: true, RequiredMsg: "error: --file is required"},
						},
						Run: func(ctx *RunCtx) int { return runBackupUpload(ctx.Flags, ctx.String("file"), ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "analytics",
				Short:     "hourly analytics + per-model stats",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "show",
						Short:     "show analytics (raw JSON)",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runAnalyticsShow(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "export",
						Short:     "export analytics to a local file",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "type", Kind: FlagString, DefString: "hourly", Usage: "hourly (default) or models"},
							{Name: "format", Kind: FlagString, DefString: "", Usage: "csv or json (default json)"},
							{Name: "output", Kind: FlagString, DefString: "", Usage: "local file path to save to (default: server-suggested filename)"},
						},
						Run: func(ctx *RunCtx) int {
							return runAnalyticsExport(ctx.Flags, ctx.String("type"), ctx.String("format"), ctx.String("output"), ctx.Stdout, ctx.Stderr)
						},
					},
				},
			},
			{
				Name:      "savings",
				Short:     "show cloud-vs-local savings summary",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runSavings(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "metrics",
				Short: "dashboard metrics",
				Sub: []*Command{
					{
						Name:      "summary",
						Short:     "show the dashboard summary strip (nodes, active requests, latency, tokens/min)",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runMetricsSummary(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "pulls",
				Short:     "list every active model pull job across the fleet",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runPulls(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:      "warmup",
				Short:     "global warmup engine status and manual controls",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "status",
						Short:     "show global warmup engine status",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runWarmupStatus(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "predictive",
						Short:     "enable/disable the predictive prewarm engine",
						NeedsAuth: true,
						Sub: []*Command{
							{
								Name:      "set",
								Short:     "enable/disable the predictive prewarm engine",
								NeedsAuth: true,
								Flags: []FlagSpec{
									{Name: "enabled", Kind: FlagBool, Usage: "enable the predictive engine"},
								},
								Run: func(ctx *RunCtx) int {
									return runWarmupPredictiveSet(ctx.Flags, ctx.Bool("enabled"), ctx.Stdout, ctx.Stderr)
								},
							},
						},
					},
					{
						Name:      "ping",
						Short:     "manually trigger a warmup cycle now",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runWarmupPing(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "predictive",
				Short:     "show recent predictive prewarm decisions",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "decisions",
						Short:     "show recent predictive prewarm decisions",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runPredictiveDecisions(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "prefix-locality",
				Short:     "show prefix-locality routing hit and miss counts",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "stats",
						Short:     "show prefix-locality routing hit and miss counts",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runPrefixLocalityStats(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "system-info",
				Short:     "show control-plane host system info and per-node GPU summary",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runSystemInfo(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:  "config",
				Short: "control-plane configuration operations",
				Sub: []*Command{
					{
						Name:      "reload",
						Short:     "re-sync live router/auth state from SQLite",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runConfigReload(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "settings",
				Short:     "get/set the full control-plane config",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "get",
						Short:     "print the current settings (secrets masked)",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runSettingsGet(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:  "set",
						Short: "apply a settings payload from a local JSON file",
						Long: "Fields left out of the file keep their current value. A list field is replaced\n" +
							"as a whole, never merged: a payload that carries routing.cloud_only_models\n" +
							"overwrites the entire list, so read it with 'settings get' first and send the\n" +
							"full list you want.\n" +
							"\n" +
							"routing.cloud_only_models names models that must never run on a local node.\n" +
							"A request for a listed model skips local routing and the queue and goes to your\n" +
							"cloud provider; if no provider is available the request fails with a 503 and\n" +
							"is never run locally. Each entry is an exact model name (llama3 also matches\n" +
							"llama3:latest, but not llama3:8b) or a name ending in one * that matches a\n" +
							"prefix (qwen*), compared against the name as sent, tag included, so llama3*\n" +
							"does match llama3:8b because that name starts with llama3. Names are compared\n" +
							"ignoring case, a bare * is not allowed, and spellings such as library/llama3\n" +
							"or a digest form are not matched, so list the name your clients send. Keys\n" +
							"marked local-only receive a 503 for a listed model. The list is\n" +
							"empty by default and changes take effect immediately, with no restart. The\n" +
							"list is saved first: if the save fails the server answers 500 and changes\n" +
							"nothing. If the stored list cannot be read at startup, requests that name a\n" +
							"model are refused with a 503 until the list is saved again. While that\n" +
							"is the case, settings get shows routing.cloud_only_list_unreadable: true;\n" +
							"that field is read-only and ignored on save.",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "file", Kind: FlagString, Usage: "local JSON file with the (partial) settings payload (required)", Required: true, RequiredMsg: "error: --file is required"},
						},
						Examples: []string{
							"echo '{\"routing\":{\"cloud_only_models\":[\"llama3\",\"qwen*\"]}}' > cloud-only.json && marbor settings set --file cloud-only.json",
						},
						Run: func(ctx *RunCtx) int { return runSettingsSet(ctx.Flags, ctx.String("file"), ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "benchmark",
				Short:     "run/inspect in-dashboard hardware benchmark jobs",
				NeedsAuth: true,
				Footer:    authFlags,
				Sub: []*Command{
					{
						Name:      "run",
						Short:     "start a benchmark job",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "node"}, {Name: "model"}},
						Flags: []FlagSpec{
							{Name: "n", Kind: FlagInt, DefInt: 10, Usage: "number of cold/warm samples (1-50, default 10)"},
						},
						Run: func(ctx *RunCtx) int {
							return runBenchmarkRun(ctx.Flags, ctx.Args[0], ctx.Args[1], ctx.Int("n"), ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "progress",
						Short:     "show a point-in-time snapshot of a running benchmark job",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "job-id"}},
						Run:       func(ctx *RunCtx) int { return runBenchmarkProgress(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "cancel",
						Short:     "cancel an in-flight benchmark job",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "job-id"}},
						Run:       func(ctx *RunCtx) int { return runBenchmarkCancel(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "runs",
						Short:     "show persisted benchmark run history",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runBenchmarkRuns(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "spill",
				Short:     "show per-key, per-provider local-vs-cloud request counts",
				NeedsAuth: true,
				Footer:    authFlags,
				Run:       func(ctx *RunCtx) int { return runSpill(ctx.Flags, ctx.Stdout, ctx.Stderr) },
			},
			{
				Name:      "activity",
				Short:     "show unified fleet activity feed (drain, agent, runtime, node, warmup, schedule, predictive, config)",
				Long:      "Times are shown in UTC (RFC3339 Z) - the Admin API stores every audit event in UTC. The dashboard renders the same instants in the operator's configured timezone; this CLI shows the raw UTC value.",
				NeedsAuth: true,
				Footer:    authFlags,
				Flags: []FlagSpec{
					{Name: "limit", Kind: FlagInt, DefInt: 100, Usage: "max events to show (1-200, default 100)"},
					{Name: "kind", Kind: FlagString, DefString: "", Usage: "filter by kind: drain, agent, runtime, node, warmup, schedule, predictive, config, or all (default all)"},
					{Name: "from", Kind: FlagString, DefString: "", Usage: "filter from time (RFC3339, e.g. 2026-08-26T00:00:00Z)"},
					{Name: "to", Kind: FlagString, DefString: "", Usage: "filter to time (RFC3339, e.g. 2026-08-26T23:59:59Z)"},
					{Name: "before", Kind: FlagString, DefString: "", Usage: "paginate before time (RFC3339, exclusive)"},
					{Name: "action", Kind: FlagString, DefString: "", Usage: "filter by exact action (e.g. drain_node)"},
					{Name: "user", Kind: FlagString, DefString: "", Usage: "filter by operator username (prefix match)"},
					{Name: "target", Kind: FlagString, DefString: "", Usage: "filter by target (substring, e.g. gpu-node-02)"},
					{Name: "source_ip", Kind: FlagString, DefString: "", Usage: "filter by source IP (substring)"},
				},
				Run: func(ctx *RunCtx) int {
					return runActivity(ctx.Flags, ctx.Int("limit"), ctx.String("kind"), ctx.String("from"), ctx.String("to"), ctx.String("action"), ctx.String("user"), ctx.String("target"), ctx.String("source_ip"), ctx.String("before"), ctx.Stdout, ctx.Stderr)
				},
			},
			{
				// NeedsAuth is set on this group (not just its children)
				// so writeHelp's group-help shape prints authFlagsRows -
				// matching printRequestsUsage's old output.
				Name:      "requests",
				Short:     "inspect routing decisions for past requests",
				NeedsAuth: true,
				Sub: []*Command{
					{
						Name:      "explain",
						Short:     "show why the router picked the node it did for one request",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "request-id"}},
						Run:       func(ctx *RunCtx) int { return runRequestsExplain(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "list",
						Short:     "show the in-memory request log, newest first",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runRequestsList(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "live",
						Short:     "show the same bounded request ring in its raw live-widget shape",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runRequestsLive(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			{
				Name:      "audit",
				Short:     "inspect the persisted, filterable request audit log",
				Long:      "Distinct from \"activity\", which covers operator actions (drain/agent/runtime/node/warmup); \"audit\" covers individual proxied requests.",
				NeedsAuth: true,
				Footer:    authFlags,
				Flags: []FlagSpec{
					{Name: "limit", Kind: FlagInt, DefInt: 100, Usage: "max entries to show (1-1000, default 100)"},
					{Name: "model", Kind: FlagString, DefString: "", Usage: "filter by exact model name"},
					{Name: "key", Kind: FlagString, DefString: "", Usage: "filter by exact API key name"},
					{Name: "node", Kind: FlagString, DefString: "", Usage: "filter by exact node name"},
					{Name: "status", Kind: FlagString, DefString: "", Usage: "filter by status category: success, client_error, or server_error"},
					{Name: "cloud", Kind: FlagString, DefString: "", Usage: "filter by cloud fallback: true or false"},
					{Name: "since", Kind: FlagString, DefString: "", Usage: "filter from time (RFC3339)"},
					{Name: "until", Kind: FlagString, DefString: "", Usage: "filter to time (RFC3339)"},
					{Name: "before-id", Kind: FlagInt, DefInt: 0, Usage: "page back: show entries older than this row id (taken from the previous page's footer)"},
					{Name: "after-id", Kind: FlagInt, DefInt: 0, Usage: "page forward: show entries newer than this row id (cannot be combined with --before-id)"},
				},
				Run: func(ctx *RunCtx) int {
					cur := auditCursorArgs{
						before: ctx.Int("before-id"), beforeSet: ctx.IsSet("before-id"),
						after: ctx.Int("after-id"), afterSet: ctx.IsSet("after-id"),
					}
					return runAudit(ctx.Flags, ctx.Int("limit"), ctx.String("model"), ctx.String("key"), ctx.String("node"), ctx.String("status"), ctx.String("cloud"), ctx.String("since"), ctx.String("until"), cur, ctx.Stdout, ctx.Stderr)
				},
			},
			{
				Name:      "users",
				Short:     "manage dashboard users",
				NeedsAuth: true,
				Sub: []*Command{
					{
						Name:      "list",
						Short:     "list users",
						NeedsAuth: true,
						Run: func(ctx *RunCtx) int {
							return runUsersList(ctx.Flags, ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "create",
						Short:     "create a user (password printed once)",
						NeedsAuth: true,
						Flags: []FlagSpec{
							{Name: "user", Kind: FlagString, Usage: "username for the new user (required)", Required: true, RequiredMsg: "error: --user is required"},
							{Name: "email", Kind: FlagString, Usage: "email for the new user"},
							{Name: "role", Kind: FlagString, Usage: "role: admin or user"},
						},
						Run: func(ctx *RunCtx) int {
							return runUsersCreate(ctx.Flags, ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "approve",
						Short:     "approve a pending user",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "api-key-name", Kind: FlagString, Usage: "API key name to assign"},
							{Name: "create-key", Kind: FlagBool, Usage: "create an API key for the user"},
							{Name: "key-rate-limit", Kind: FlagInt, Usage: "rate limit for the new key (per hour)"},
							{Name: "key-daily-limit", Kind: FlagInt, Usage: "daily limit for the new key"},
							{Name: "key-monthly-limit", Kind: FlagInt, Usage: "monthly limit for the new key"},
							{Name: "key-models", Kind: FlagString, Usage: "comma-separated allowed models for the new key"},
						},
						Run: func(ctx *RunCtx) int {
							return runUsersApprove(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "suspend",
						Short:     "suspend a user and revoke sessions",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm suspension without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runUsersSuspend(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "reset-password",
						Short:     "reset a user's password (printed once)",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Run: func(ctx *RunCtx) int {
							return runUsersResetPassword(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr)
						},
					},
					{
						Name:      "patch",
						Short:     "update a user's email or role",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "email", Kind: FlagString, Usage: "new email"},
							{Name: "role", Kind: FlagString, Usage: "new role: admin or user"},
						},
						Run: func(ctx *RunCtx) int {
							return runUsersPatch(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "delete",
						Short:     "delete a user",
						NeedsAuth: true,
						Args:      []ArgSpec{{Name: "id"}},
						Flags: []FlagSpec{
							{Name: "yes", Kind: FlagBool, Usage: "confirm deletion without prompting"},
						},
						Run: func(ctx *RunCtx) int {
							return runUsersDelete(ctx.Flags, ctx.Args[0], ctx.Stdout, ctx.Stderr, ctx)
						},
					},
					{
						Name:      "pending-count",
						Short:     "show the number of users awaiting approval",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runUsersPendingCount(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "change-password",
						Short:     "change your own password (interactive, masked prompts)",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runUsersChangePassword(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
					{
						Name:      "skip-password-change",
						Short:     "dismiss the forced-password-change prompt (not available for the default admin login)",
						NeedsAuth: true,
						Run:       func(ctx *RunCtx) int { return runUsersSkipPasswordChange(ctx.Flags, ctx.Stdout, ctx.Stderr) },
					},
				},
			},
			completionCmd(),
		},
	}

	return finalize(r)
}

// completionCmd returns the "completion" top-level command node. It is
// Hidden (omitted from the root command table generated by writeRootHelp/the
// hand-written usage const) but still fully reachable via dispatch:
// Command.lookup (registry.go) matches by Name/Aliases with no Hidden check,
// so "marbor completion bash" walks and dispatches exactly like any
// other command - Hidden means "not advertised", never "unreachable". Its
// Run (runCompletion, completion.go) is pure and local: the generated script
// is baked from the current registry tree at generation time, so it never
// contacts marbor or requires credentials.
func completionCmd() *Command {
	return &Command{
		Name:  "completion",
		Short: "generate a shell completion script (bash, zsh, or fish)",
		Long: "Generates a static completion script for the requested shell by walking\n" +
			"the current command tree. The script never contacts marbor or\n" +
			"requires credentials, so it keeps working even when marbor is\n" +
			"unreachable or the operator isn't logged in.",
		Hidden: true,
		Args:   []ArgSpec{{Name: "shell"}},
		Examples: []string{
			`source <(marbor completion bash)`,
			`marbor completion zsh > "${fpath[1]}/_marbor"`,
			`marbor completion fish > ~/.config/fish/completions/marbor.fish`,
		},
		Run: runCompletion,
	}
}
