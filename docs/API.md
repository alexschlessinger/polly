# Go API

Polly's streaming clients, agent loop, tools, sessions, swarms, and Rex client
are ordinary Go packages you can embed in any program. For the terminal app,
see the [CLI guide](CLI.md).

```sh
go get github.com/alexschlessinger/pollytool
```

## Contents

- [Quick start](#quick-start)
- [Requests and messages](#requests-and-messages)
- [Providers](#providers)
- [The agent loop](#the-agent-loop)
- [Tools and registries](#tools-and-registries)
- [Skills and subagents](#skills-and-subagents)
- [Swarms and workflows](#swarms-and-workflows)
- [Integration](#integration)
- [JavaScript API](#javascript-api)
- [Sessions and artifacts](#sessions-and-artifacts)
- [Rex](#rex)
- [Errors, concurrency, and ownership](#errors-concurrency-and-ownership)

[Documentation index](README.md) · [Sandbox policy](SANDBOX.md) ·
[Workflow guide](WORKFLOWS.md) · [Control backends](BACKEND.md)

## Quick start

```go
client := llm.NewMultiPass(map[string]string{
    "openai": os.Getenv("POLLYTOOL_OPENAIKEY"),
})
answer, err := llm.Collect(ctx, client, &llm.CompletionRequest{
    Model:     "openai/gpt-5.4",
    Messages:  messages.User("Tell me a joke"),
    MaxTokens: 500,
})
```

`llm.Collect` prepares the request and returns the answer text; `llm.Complete`
returns the full `*messages.ChatMessage` (usage, reasoning, parts, tool calls,
stop reason). Neither runs tools, and both return partial text on error.

To stream manually, call `llm.Prepare` first, then read
`client.ChatCompletionStream(ctx, req, messages.NewStreamProcessor())`. Cancel
`ctx` to stop early. Events: `EventTypeContent` / `EventTypeCommentary` /
`EventTypeReasoning` (`event.Content`), `EventTypeToolCall` (`event.ToolCall`),
`EventTypeComplete` (`event.Message`), and `EventTypeError` (`event.Error`).
For tool execution, use [the agent loop](#the-agent-loop).

## Requests and messages

Every provider implements `llm.LLM`:
`ChatCompletionStream(context.Context, *CompletionRequest, EventStreamProcessor) <-chan *messages.StreamEvent`.

| `CompletionRequest` field | Purpose |
|---|---|
| `Model`, `Messages` | `provider/model` (via `MultiPass`) or bare model (direct); `[]messages.ChatMessage` |
| `APIKey`, `BaseURL`, `ModelHost` | Per-request credential, endpoint, and OpenRouter upstream host overrides |
| `MaxTokens`, `MaxContextTokens` | Output cap and input compaction budget (`0` = compact only on provider rejection) |
| `Temperature`, `Sampling` | `*float32` (`nil` omits; `llm.Float32Ptr`) and `{TopP, TopK, MinP, PresencePenalty}` (`0` omits) |
| `ThinkingEffort` | `EffortOff`, `EffortLevel`, `EffortBudget`, or `EffortDynamic` |
| `ServiceTier`, `Fast` | `llm.ServiceTierUltrafast` / `llm.ServiceTierPriority` ([supported models](CLI.md#processing-speed); check with `llm.ServiceTierFor`) |
| `Timeout`, `Deadline`, `RetryPolicy` | Stall timeout, hard ceiling, and transient retry budget |
| `StreamMode` | `llm.Streaming` (default) or `llm.Buffered` (same event channel) |
| `Tools`, `ResponseSchema`, `Skills`, `Capabilities` | Tool defs, JSON Schema, skill catalog, and optional model capability overrides |

`Prepare` strips unsupported `Sampling` fields per provider/model with a
`RequestAdaptation` (Chat Completions & Ollama accept all four; OpenAI
Responses `top_p` only when non-reasoning; Anthropic `top_p`/`top_k` with
thinking restrictions; Gemini `top_p`/`top_k` + pre-Gemini-3 presence penalty;
Codex none).

`ChatMessage` stores `Role` (`messages.MessageRole*`), `Content`, `Parts`,
`ToolCalls`, `ToolCallID`, `ToolName`, `Reasoning`, `TextBlocks` (preserving
Responses `PhaseCommentary` / `PhaseFinalAnswer`), `Metadata`, and `StopReason`.
Persist parts, blocks, and metadata intact for faithful replay; keep internal
messages out of provider input. See [request contract](../llm/internal/contract/request.go)
and [messages](../messages/types.go).

**Structured output.** Set `req.ResponseSchema` from a struct or JSON:

```go
type Person struct {
    Name string `json:"name"`
    Age  int    `json:"age,omitempty"`
}
req.ResponseSchema, err = llm.SchemaFor(Person{}) // or llm.SchemaFromJSON / llm.MustSchemaFor
```

## Providers

`llm.NewMultiPass(keys, opts...)` routes by prefix (build once and reuse; see
[defaultProviders](../llm/providers.go)).

| Prefix | Package / notes |
|---|---|
| `openai/`, `huggingface/` | [llm/openai](../llm/openai) (Responses when `baseURL == ""`, Chat Completions otherwise; `openai.NewResponsesProvider` forces Responses) |
| `anthropic/`, `gemini/`, `ollama/` | [llm/anthropic](../llm/anthropic), [llm/gemini](../llm/gemini), [llm/ollama](../llm/ollama) |
| `deepseek/`, `qwencloud/`, `openrouter/` | [llm/deepseek](../llm/deepseek), [llm/qwencloud](../llm/qwencloud), [llm/openrouter](../llm/openrouter) |
| `codex/` | [llm/codex](../llm/codex) (ChatGPT sign-in via `llm.Login`, no API key) |
| `replay/`, `bench/` | [llm/replay](../llm/replay) (shot fixtures), [llm/bench](../llm/bench) (synthetic benchmarks) |

Direct provider packages accept bare model names (`openai.NewProvider`,
`anthropic.NewProvider`, `gemini.NewProvider`, `ollama.NewProvider`,
`openrouter.NewProvider`, `codex.NewProvider`). Requests send
`User-Agent: polly/<version> (<os> <arch>)`. Pass `llm.WithHTTPClient(hc)` to
`NewMultiPass`, `llm.Embed(ctx, req, opts...)`, or `<pkg>.WithHTTPClient` to
supply a custom transport.

**Sign in with ChatGPT (`codex/`).** The CLI and new integrations use
`llm.OpenAccounts`. Use your app's actual name, an absolute private
directory on this machine and fresh authorization. Each app has its own
registrations. Never import another app's tokens or copy them across hosts.
See [OpenAI's registration guide](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
and the [CLI migration notes](CLI.md#chatgpt-accounts).

```go
func connect(ctx context.Context, dir string, open func(string) error) (*llm.MultiPass, string, error) {
    accounts, err := llm.OpenAccounts(llm.AccountConfig{
        AppName: "Example Editor", DataDir: dir,
    })
    if err != nil { return nil, "", err }
    login, err := accounts.StartLogin(ctx, "", false)
    if err != nil { return nil, "", err }
    defer login.Close()
    if err := open(login.URL()); err != nil { return nil, "", err }
    account, err := login.Wait(ctx)
    if err != nil { return nil, "", err }
    if !account.PlanAccess { return nil, account.ID, errors.New("plan access is off") }
    router := llm.NewMultiPass(nil, llm.WithAccounts(accounts, account.ID))
    return router, account.ID, nil
}
```

Save only `account.ID` with the conversation. On restart, open the same
directory, call `accounts.List()` for safe labels and build the router
with the saved ID. For new chats use the entry marked `Default`.
`accounts.SetDefault(ctx, id)` affects future choices. `router.ForAccount(id)`
creates an independent router and `agent.SelectAccount(id)` selects a
registration for subsequent turns. Refresh the picker with
`router.ListModels(ctx, llm.ModelTarget{Provider: "codex"}, true)` after a
switch. Use the returned slug with the `codex/` prefix. The signed-in
route uses [public Responses](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)
with stateless history and namespaced functions.

Pass the saved ID to `StartLogin(ctx, id, false)` to reconnect. Only set the
last argument to `true` when the user explicitly requests plan consent.
`accounts.SignOut(ctx, id)` attempts revocation and clears local credentials.
Show the caller any warning about unconfirmed revocation. Set
`AccountConfig.Remote` for a self-hosted machine and see the
[SSH limitations and release hold](CLI.md#experimental-ssh-sign-in).

**Single-account Codex integrations.** Embedders that already maintain a
version 1 sign-in file can continue using `llm.OpenLoginStore`. Pass the same
application-owned path on restart. Keep separate stores for different users.

```go
store, err := llm.OpenLoginStore("codex", path)
if err != nil { return err }
router := llm.NewMultiPass(nil, llm.WithLogin("codex", store))
```

When the user requests sign-in on a local machine, call
`store.StartBrowserLogin()`, defer `Close()`, open `URL()` and call `Wait(ctx)`.
If `Callback()` is empty, close the browser flow and offer device sign-in.
A host without a local browser can call `store.StartDeviceLogin(ctx)` directly.
Show `VerifyURL()` and `UserCode()` to that user, then call `Wait(ctx)`.
Use `store.Account()` for status and `store.Clear()` for local sign-out.

This store and `codex.NewStore` select the Codex backend, account headers and
flat tool definitions. Managed registrations use public Responses and
namespaced tools. The stores have separate authorization and refresh flows.
Neither imports the other's credentials. If both client options are supplied,
the last one selects the sign-in for that router.

**Discovery and `Prepare`.** `ListModels(ctx, target, refresh)` and
`LookupModel` discover catalogs (cached 1 hour via optional
`SetModelMetadataCache(*sessions.SQLiteStore)`, credentials never persisted;
`nil` fields mean unknown). `llm.Prepare(ctx, client, req, requireTools)`
clamps `MaxTokens` and `MaxContextTokens` (via `ContextReserve` /
`ClampContextBudget`), adapts unsupported optional features (reporting each
once per model to `OnAdaptation`), injects skills, and errors on unsupported
required tools/schemas.

**OpenRouter.** `ModelHost` pins an upstream (`provider.only`, no fallbacks).
`openrouter.WithAPI(openrouter.ResponsesAPI)` selects Responses. Both APIs send
Polly attribution headers and preserve reasoning replay under
`Metadata["openrouter"]`. Use `ResolveOpenRouterThinking`,
`ResolveOpenRouterRequestThinking`, and `ThinkingEffortWordsFor` for model-aware
effort controls ([CLI reasoning rules](CLI.md#reasoning-effort)).

## The agent loop

`llm.NewAgent(client, registry, config)` runs the prepare → stream → approve →
execute-tools loop via `agent.Run(ctx, req, callbacks)` (one `Run` at a time;
use `llm.WithIterationLimit(ctx, n)` to tighten a single call).

| `AgentConfig` field | Purpose |
|---|---|
| `MaxIterations` | Model calls per run (default `1024`) |
| `ToolTimeout`, `MaxParallelTools` | Per-tool timeout and parallelism (`0` = unlimited) |
| `DisableTools`, `Builtins` | Disable all tools, or select agent helpers (`read_transcript`, `read_artifact`, `list_artifacts`, `restore_artifact`; `nil` = all) |
| `ResponseTool`, `RequireResponseToolSuccess` | Require a named final-response tool (and optional success receipt) |
| `ArtifactStore`, `OpenArtifact` | Session artifact storage and optional external-ref authorizer |
| `InlineToolResultTokens` | Threshold above which text results spill to artifacts (default `10000`, capped to budget) |
| `CompactionModel` | Optional `provider/model` for compaction summaries (empty = request model) |

`agent.Close()` releases the agent's derived registry; the caller still owns
the original registry, MCP clients, and artifact store.

**Compaction.** Automatic compaction triggers above 90% of `MaxContextTokens`:
it clears old tool results first (free), then summarizes via `CompactionModel`
(falling back to the request model, reusing prompt cache when fitting).
Provider context-length rejections teach the real window and trigger one retry
(else `*llm.ContextOverflowError`). `agent.Compact(ctx, req, callbacks)`
summarizes on demand (no tools, no iterations; supports `OnAdaptation`,
`OnCompactionUsage`, `OnRequestProjection`). Markers are stored as internal
`messages.Compaction` entries without mutating history (`read_transcript` sees
everything).

**Model-call retries.** `CompletionRequest.RetryPolicy` defaults to
`llm.DefaultRetryPolicy()` (12 retries within 5 minutes, 500 ms–30 s jittered
backoff + `Retry-After`; `MaxRetries: 0` disables). Retries handle transient
HTTP/transport/stall failures without replaying tools or spending iterations;
exhaustion returns `*llm.RetryExhaustedError`. To retry after partial output
reaches the UI, supply a synchronous `OnAttemptAborted` hook to discard or
separate the failed attempt.

**Callbacks and persistence.** Key `llm.AgentCallbacks`:

| Hook | Purpose |
|---|---|
| `OnContent`, `OnCommentary`, `OnReasoning`, `OnComplete`, `OnError` | Stream output and run outcome |
| `OnMessageStart`, `OnMessage` | Display ID before stream deltas; cloned accepted message |
| `ApproveToolCalls` | Return one bool per call (mismatch → `ErrInvalidToolApproval`; `nil` approves all) |
| `BeforeToolExecute`, `OnToolStart`, `OnToolEnd`, `OnToolResult` | Tool context, lifecycle, and durable rich results |
| `BeforeFirstRequest`, `OnRequestProjection` | Persist input before provider call (error vetoes); track request sizing |
| `OnModelRequest`, `OnModelAttempt`, `OnStreamActivity`, `OnRetry`, `OnAttemptAborted` | Attempt/stream telemetry and retry/abort handling |
| `OnUsageProgress`, `OnIterationUsage`, `OnCompactionUsage` | Streaming, per-iteration, and summary usage |
| `AdmitInput`, `Checkpoint`, `JournalToolBatch` | Durable peer mail, checkpoints, and tool journaling (**reserved by `swarm`** → `swarm.ErrCallbackOwnership`) |
| `BeforeToolBatch`, `AfterToolBatch`, `ContinueAfterFinal` | Batch validation, parking, and provisional-answer continuation |

Persist `AgentResponse.AllMessages` (or `AllMessages[PersistedMessages:]` when
checkpointing) even on early failure. `response.TokenUsage()` aggregates
`TotalInput`, `TotalOutput`, `PeakInput`, `CacheRead`, `CacheWrite`,
`ReportedCostUSD`, and external `Compaction` usage.

## Tools and registries

Implement [tools.Tool](../tools/interface.go) or wrap a closure with `tools.Func`:

```go
registry := tools.NewToolRegistry([]tools.Tool{
    &tools.Func{
        Name: "echo", Desc: "Return text",
        Params:   schema.Params{"text": schema.S("Text to return")},
        Required: []string{"text"},
        Run:      func(ctx context.Context, args tools.Args) (string, error) { return args.String("text"), nil },
    },
})
defer registry.Close()
agent := llm.NewAgent(client, registry, llm.AgentConfig{MaxIterations: 8})
defer agent.Close()
```

Optional interfaces: `OutputTool` (`ToolOutput{Text, Data, Media}`),
`UntimedTool`, `ExclusiveTool`, `BatchEndingTool`, `ReadOnlyTool` (skips recovery journal),
`RecallTool`, `CoordinationTool`, `ContextTool` (workspace rebinding), and
`ContextIndependentTool`. Custom executors should run tools through
`registry.ExecuteTool(ctx, tool, args, timeout)`.

Set `tools.Func.Exclusive` or implement `ExclusiveBatch() bool` to run a call
alone within its batch. Polly waits for earlier calls to finish, runs the
exclusive call, then starts later calls. Ordinary calls between exclusive
ones can run concurrently up to `MaxParallelTools`. Approval and journaling
cover the whole batch, and results retain request order.
`AgentCallbacks.BeforeToolGroup` runs once before each group of approved
calls, including each exclusive call, so hosts can refresh shared state
after preceding edits. An error stops the remaining groups.

For an interactive decision, set `tools.Func.EndBatch` or implement
`EndsBatch() bool`. Polly runs the prompt alone and reports later calls
as skipped so the model can read the decision before requesting more work.
This applies even if the prompt is denied or dismissed.
When upgrading a host that used `Exclusive` for prompts, switch those tools
to `EndBatch` to prevent queued calls from acting on an unanswered question.

Pass `tools.WithNativeTools()` to install native `bash`/file constructors and
`view_image` (generic registries and `Derive` install none; missing native setup
returns `ErrNativeToolsRequired`). `MarkBuiltin(name)` preserves a tool across
allow-lists without recording it in `GetActiveToolLoaders`. In-process Go tools
run unsandboxed and must enforce their own boundaries.

### Sandboxing in the library

Unlike the CLI, library callers must pass either
`tools.WithSandboxFactory(sandbox.New, cfg)` or `tools.WithUnsafeNoSandbox()`
before loading process-backed tools (`LoadShellToolsWithRegistry`, `bash`,
stdio MCP). `sandbox.DefaultConfig()` gives minimal `base` (temp writes, no
net); `sandbox.ParsePreset(sandbox.DefaultPresetSpec)` gives
`workspace+net+git`. See [SANDBOX.md](SANDBOX.md) for policy details.

- **Registry policy APIs:** `AppendBaseReadPaths`, `WithSandboxLayer` /
  `SetSandboxLayer` / `SetSandboxLayerAndCommit` (named layers merge between
  base and tool declarations; never reach stdio MCP, schema discovery, or admin
  Git), `SandboxPolicyRevision`, `SandboxContext` (`llm.WithSandboxContext` for
  direct calls), `RunTrial`, `ExecutionPolicy`, `BindExecutionContext`,
  `GuardExecution`, `BeginEnvironmentMaintenance`.
- **Managed processes:** Wrap commands with `sandbox.WrapCmdManaged` /
  `WrapFiniteCmdManaged` and always run the returned cleanup. Truncated pipe
  drains return `ErrCommandOutputIncomplete`.
- **Context files & diffs:** `ReadContextFile` / `ContextFilePaths` enforce
  policy-checked reads. `WithChangeTracker(worktree.NewChangeTracker(...))`
  attaches `tools.FileChanges` to Bash/file results (`CaptureBaseline` /
  `RestoreBaseline` / `WorkspaceChanges` for net multi-turn diffs).

**MCP, derived registries, and workspaces.** `registry.LoadMCPServer("./mcp.json#fs")`
registers `fs__<tool>` under base sandbox + server declaration (restarts keep
the old server on failure; `tools.NewUnsafeMCPClient` opts out standalone).
`registry.Derive(tools.AllowTools(...), tools.DenyTools(...))` creates a private
child view bounded by parent policy (close agent → derived → parent; use
`subagent.ChildRegistry` to strip root-only tools). `tools.OpenTools`
(`func(context.Context, ToolScope) (ToolBinding, error)`) and
`tools.NativeOpenTools(source, opts...)` open workspace-scoped registries with
rebound `ContextTool`s, reconnected local MCP servers, and optional
`WithNativeInstructions`; validate selections with `ValidateToolSelection`.

## Skills and subagents

**Skills.** Load directories with `skills.LoadCatalog(dirs, skills.WithDiscoveryFilter(fn))`
and bind activation tools via `tools.NewSkillRuntime(catalog, registry)`
(`Activate`, `ActivatedSkills`, `Restore`, `Derive` for children). Set
`CompletionRequest.Skills` or call `catalog.RuntimeSystemPrompt` to inject
guidance.

**Subagents.** Register `subagent.NewTool(runner, opts...)` (default 32
concurrent; `WithMaxConcurrent`, `WithCallbacks`, `WithRuntimeScheduler`).
`subagent.AgentRunner` derives an in-memory child view (no fresh workspace or
child-only sandbox); `subagent.RunnerWithTools(client, open, scope, req, cfg)`
opens a fresh `ToolBinding` per child and honors `Request.Sandbox`. Labels are
1–80 chars; `Request.Tools == nil` inherits, empty slice disables tools, and
root-only/spawn tools are always stripped.

## Swarms and workflows

`swarm.New(swarm.Config{...})` hosts managed subagents and JS workflows (see
[WORKFLOWS.md](WORKFLOWS.md) for user-facing concepts). Supply `Store`
(`sessions.SessionCreator`), `Parent` (`sessions.CoordinationSession`),
`Registry`, `OpenTools` (e.g. `tools.NativeOpenTools(registry)`), `Client`,
`Request`, `Agent`, `Root`, `PrivatePaths`, and `OpenWorktrees`:

```go
OpenWorktrees: func(ctx context.Context, cfg worktree.Config) (*worktree.Manager, error) {
    cfg.Registry = gitRegistry // host-owned native admin tools
    return worktree.New(ctx, cfg)
},
```

`Config.AgentSandbox` sets a mandatory child-only preset (narrowable per
`AgentRequest.Sandbox`, never weakening a parent sandbox). Per turn: call
`runtime.RegisterParentTools(registry)`, run `runtime.RunParent(ctx, agent, req,
cb, persistOK)`, persist the unpersisted `AllMessages` suffix, then call
`runtime.ParentTurnSettled(err)`. `PrepareMember` installs per-slice session
tools; `Config.Callbacks` runs under the same reserved-hook rules as `RunParent`.

| Area | Methods |
|---|---|
| Parent | `RegisterParentTools`, `RunParent`, `ParentTurnSettled`, `ParentState`, `UpdateDefaults`, `Close` |
| Control | `Agent`, `Spawn`, `Followup` (creates task only in Go — call `Agent`/`Spawn` next), `Resume`, `ResumeWithIterations`, `StopMember`, `HasActive` |
| Tasks | `CreateTask`, `ReadTask`, `Claim`, `Submit`, `Review`, `UpdateTask`, `BlockTask`, `CancelTask` |
| Delivery & workflows | `Send`, `Publish`, `Integrate`, `Settle`, `RunWorkflow`, `StartWorkflow`, `CancelWorkflow`, `SaveWorkflow`, `AcknowledgeWorkflow`, `DeferWorkflow` |
| Resources & inspection | `Cleanup(ctx, id)`, `Forget(ctx)`, `State`; package funcs `ReadStateView`, `Present`, `MemberState`, `TaskStatus`, `DecisionCounts` |

Defaults: 32 concurrent executions, 256 starts, 512 concurrent workspaces. Exhausted
members save as `paused`/`max_iterations` and return `*swarm.IterationLimitError`
(wrapping `llm.ErrMaxIterations`). Task completion modes are `delivered`,
`reviewed`, or `applied`. Structured `Schema` results require exclusive
`swarm_complete({value})` (up to 3 corrections). A worker's `BlockTask`
interrupts its workflow attempt cleanly (`workflow_blocked`) for parent
recovery. Standalone workflows run via `workflow.Runner{Host, Config}`; tools
surviving an `ExecutionContext` need `ContextTool` or `ContextIndependentTool`.

### Host-managed workspaces

For an editor that supplies its own file tools, use a dedicated draft directory
and a separate, persistent runtime directory. The draft may be a plain directory.
This example configures the workspace portion of a `swarm.Config`.

```go
Root:          draftDir,
Directory:     runtimeDir,
Registry:      parentTools,
OpenWorktrees: worktree.NewGoGit,
OpenTools:     openEditorTools,
Agent:         llm.AgentConfig{Builtins: []string{}},
```

`worktree.NewGoGit` stores Git objects privately using go-git. It launches no
processes, needs no administrative registry, and never gives members a Git
directory. The native Git constructor above remains available for repository
work. A native sandbox policy on the parent is incompatible with private
draft capture. Process-backed tools still require their usual authorization.

* Populate the draft with the files the host allows. Capture includes new
  files, even those named in `.gitignore`. It skips the root's `.git` and
  `PrivatePaths`. It accepts regular files and executable bits, rejects
  symlinks and special files, and defaults to 32 MiB per file and 256 MiB
  per tree. A constructor wrapping `NewGoGit` can set `MaxUntrackedFileBytes`
  and `MaxUntrackedBytes`.
* Bind every member's tools to `scope.Root`. Enforce `scope.Grant.ReadOnly`,
  private paths, and tool selection in the host. A directory copy isolates
  edits. The host controls access to the filesystem and any live editor
  resources. Use `PrepareMember` to restrict the final tool list, including
  coordinator tools added after `OpenTools`.
* Reopen the same draft and runtime directories on recovery. Saved snapshots
  carry the private store ID. Use retained commits from this swarm for
  baselines. Importing project history, Git filters, and submodules requires
  a different workflow.
* Independent paths and non-overlapping text edits merge automatically.
  Overlapping edits, divergent binary data, add/add and modify/delete
  conflicts require review. Text merge is bounded to 1 MiB and 8,192 newline
  characters per input. A rename is a deletion and an addition. Use
  `ReviseIntegration` with a repair based on the exact merged snapshot.
* An apply receipt covers the draft alone. If the host exposes a separate
  live project, capture its versions when creating the draft, make a review
  from the accepted changes, and check those versions again under the
  project's write lock before installing it. Preserve the draft on a stale
  review so the host can refresh or request another repair.

## Integration

`Runtime.Integrate` accepts either exact task revisions (`Drift`: `paths`
default or `tree`) or an existing candidate ID; conflicts return a repairable
candidate in the structured error. Stepwise methods: `PrepareIntegration`,
`ReadIntegration`, `ReviseIntegration`, `RefreshIntegration`,
`AcceptIntegration`, `ApplyIntegration`, and `ReconcileApply`. Applied receipts
are idempotent; uncertain writes block new integration until reconciled. Apply
times out after 2 minutes by default. See [integration and repair](WORKFLOWS.md#integrating-editing-results).

## JavaScript API

Each script registers one workflow with `polly.workflow(name, inputSchema, run)`
(or `polly.defineWorkflow({...})`), awaiting all host operations inside `run`.

| `polly.*` | Behavior |
|---|---|
| `agent` / `research` / `editor` / `followup` | Launch or continue read-only or workspace-bound agents (`AgentResult`) |
| `context` / `scope` / `snapshot` / `release` | Manage isolated workspace copies and immutable Git snapshots |
| `tool(name, args, {context})` / `exec(cmd, {context, check?})` | Run a tool or `bash` with `pipefail` (`check` defaults `true`) |
| `integrate({tasks?, candidate?, drift?})` | Accept and apply exact editing results |
| `tasks.{create,update,read,get,review}` | Manage task graph and research review |
| `integration.{prepare,read,revise,refresh,accept,apply,reconcile}` | Stepwise candidate repair and apply recovery |
| `parallel(items, fn, {concurrency?})` | Ordered results (default 8, max 256) |
| `log`, `fail`, `schema.{string,number,integer,boolean,enum,array,object,keyed}` | Progress logs, structured failures, and schemas |

No Node, FS, network, process, or timer APIs exist in the VM; pending work at
return fails the attempt. Full signatures: [workflow_help.md](../swarm/workflow_help.md).

## Sessions and artifacts

`sessions.OpenStore(StoreConfig{Mode, Path})` opens SQLite in memory or at an
explicit disk path (CLI: `~/.pollytool/polly.db`):

```go
store, err := sessions.OpenStore(sessions.StoreConfig{Mode: sessions.ModeDisk, Path: "/path/to/polly.db"})
defer store.Close()
sess, err := store.Acquire(ctx, "project", sessions.AcquireOptions{})
defer sess.Close()
ctx = sess.Context() // canceled if the lease is lost
_ = sess.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "Hello"})
```

- **Leases & CRUD:** `Acquire` takes an exclusive lease (`ErrSessionInUse` on
  contention; `ExistingOnly`, `ExpectedID`, `Auto`/`AutoSessionTTL`, `Parent`,
  `Member`). `GetHistory`/`GetMetadata` return copies; `Clear`/`Reset` wipe
  history; `ListSummaries` lists metadata and leases; `SessionCreator.Create`
  creates atomically; `DurableStore.Promote` moves memory → disk; `SyncStore.Sync`
  flushes to disk.
- `SQLiteStore.DetachFromParent(ctx, id, parentID, newName)` turns a closed,
  linked conversation into an independent root. Pass the two stable IDs from
  `ListSummaries`. An empty name keeps the current name. Otherwise the rename
  and detach commit together. Reopen with `ExpectedID`. The session keeps its
  history, artifacts, settings, checklist and children. Coordination state
  stays with the old parent. A live lease, a worker, a stale parent ID or a
  name collision prevents the change.
- After closing the swarm runtime, a root implementing `sessions.SwarmClearer`
  can call `ClearWithSwarm(ctx)` to clear its history, coordination records,
  publication pins and retained worker sessions together. A live member
  blocks the reset. Other linked conversations survive. The host still owns
  workspace cleanup and checklist reset. Ordinary `Clear` keeps the swarm.
  Normal retention still applies. After a reset, an automatic root with no
  turns, plan or todos is deleted when closed.
- **Optional interfaces:** `PlanSession` (`GetPlan`, `SetPlan`), `TodoSession`
  (`GetTodos`, `AddTodo`, `RenameTodo`, `SetTodoState`, `RemoveTodo`, `ClearTodos`), `TitleSession` (`SetTitle`,
  80-char cap, `ErrTitleProtected`), and `ViewStore` (`ReadView` without taking
  a lease; combine with `Runtime.LiveTranscript` when session/execution/sequence
  identities match).
- **Artifacts:** Pass `sess.ArtifactStore()` to `AgentConfig.ArtifactStore`.
  Optional `OpenArtifact` authorizes out-of-history refs (for swarms, bind
  `OpenPublishedArtifact`); `restore_artifact` streams exact bytes under write
  policy without overwriting. Member files in `POLLYTOOL_OUTPUT_DIR`
  (`tools.OutputDir(scratch)`) and `swarm_publish({files, text})` pin artifacts
  to the swarm (≤ 16 files, 16 MiB each, 64 MiB total; see
  [durable file handoff](WORKFLOWS.md#durable-file-handoff)).

## Rex

Package `github.com/alexschlessinger/pollytool/rex` drives Rex over its control
WebSocket (`/api/control`) and `/api/help`, falling back to the `rex` CLI only
for CLI-only commands (`EvalLua`, `CheckHosts`, `NewForward`, `-S` remote hosts,
`WithAutoStart(true)`):

```go
client := rex.NewClient(rex.WithTimeout(10 * time.Second))
defer client.Close()
view, err := client.InspectSession(ctx, "")
```

Supports sessions/windows/splits/floating layers, terminal capture/input,
client actions, prompts (`Pick`, `Input`, `AskActionLua`), hosts/forwards, Lua,
and event subscriptions (run `go doc ./rex` for all methods). `ForServer`/
`ForSession`/`ForBlock`/`ForClient` scope a shared connection; `WithCLIFallback(false)`
forbids invoking the binary. Errors decode to `*rex.APIError` (wrapping
`ErrNotFound`, `ErrRemoteControlDisabled`, `ErrUnreachable`, etc.),
`*rex.PromptError` (`Dismissed()`), or `ErrNoAskAction`. `tools.WithNativeTools()`
exposes six opt-in sandbox-aware tools (`rex_inspect`, `rex_layout`,
`rex_terminal`, `rex_lua`, `rex_api`, `rex_client`).

## Errors, concurrency, and ownership

Streams emit error events; `Collect` and `Agent.Run` return errors (preserve
partial output first). Tool errors use `*tools.ToolError`; normal non-zero
shell exits use `*tools.CommandError` (distinct from sandbox/timeout/approval
failures). Unmanaged retry exhaustion returns `*llm.RetryExhaustedError`;
checkpointed managed pauses return `*swarm.RetryPauseError` (matching
`subagent.ErrRetryPaused`) and require explicit resumption after `NextRetryAt`.

- `MultiPass` and `SQLiteStore` are concurrency-safe; run one `Agent.Run` (or
  `Compact`) at a time per agent. Tool implementations must be concurrency-safe.
- Always close in reverse ownership order: agents → derived registries → parent
  registries / runtimes / trackers → sessions → stores.
- Tie session mutations to `session.Context()` so lost leases cancel cleanly.
- Custom stores may implement `CoordinationRevisionSession`,
  `CoordinationDeltaSession`, and `SyncStore` for fast reads and durable apply
  barriers; one store handle drives a family at a time (`ErrFamilyDriven`).
- Treat `Runtime.State()` snapshots as read-only; copy before mutating.
