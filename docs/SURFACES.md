# Frontend surfaces and contracts

Polly runs one agent and session loop behind six user-facing surfaces, separated by three central contracts: `TurnUI`, `replCommandContext` + `managedCommandUI`, and `panes.Opener`.

Scope: surface responsibilities, capability resolution, and seam invariants in `cmd/polly`. Main-transcript folding lives in [TRANSCRIPT_MODES.md](TRANSCRIPT_MODES.md), user controls in [CLI.md](CLI.md), and scripted captures in [SCREENSHOTS.md](SCREENSHOTS.md).

## The six surfaces

| Surface | Entry / driver | Output & input model |
|---|---|---|
| **Managed TUI** | `managedREPL` + `gotuiTurnUI` | Full-screen `tcell`/`gotui` cell grid on an interactive TTY; tabs, inline activity disclosure, themed Markdown, composer, modals, and inline images. |
| **Hosted panes & dialogs** | `panes.Opener` (Rex, tmux, Zellij) + `polly pane` | Detached satellite terminals and host-native prompts owned by `managedREPL` over a local socket; degrades cleanly to float or own-screen chrome. |
| **Line ANSI** | `lineTurnUI` (`outputSurfaceLineANSI`, `interactive: true`) | Fallback interactive REPL on a TTY (`TERM != dumb`): incremental Markdown on stdout, transient live activity/warnings on stderr, stdin prompts. |
| **Line raw** | `lineTurnUI` (`outputSurfaceLineRaw`) | Piped stdout or `TERM=dumb`: plain unstyled text on stdout with zero renderer-owned SGR or image escapes so scripts capture clean output. |
| **One-shot** | `lineTurnUI` (`interactive: false`) | Single-prompt CLI runs (`polly "prompt"`, piped stdin, `--schema`): capability-resolved stdout with transient stderr status; no stdin prompts when stdin cannot answer. |
| **Headless / shot** | `--shot-script` + `headlessscreen.Screen` | Real `managedREPL` painted onto an off-screen cell grid with no TTY; scripted input/keys/waits and deterministic PNG captures via `screenimg`. |

### Surface invariants

- **Single capability resolution.** `outputCapabilities` is resolved once per run from stdout TTY status, terminal width, `TERM`, `COLORTERM`, `NO_COLOR`, and image protocol probes. Raw surfaces and `NO_COLOR` never emit renderer-owned SGR or inline image escapes.
- **Stdout vs. stderr separation in line and one-shot modes.** Assistant answers belong on stdout; live status, warnings, notices, and tool-media receipts ride stderr so captured stdout remains clean. When stdout and stderr share a terminal, writes coordinate through one cursor owner and park cleanly during stdin approval prompts.
- **No own-screen leakage for hosted panes.** Hosted panels (Agents, TODOs, Context) and dialogs (Help, Sessions, Setup, Login, Sandbox Try, Agent Approval) are satellite views of `managedREPL` state. When a host cannot dock, panels fall back to floating windows before dropping to Polly's own screen; when a pane proxy stalls or times out, Polly retires it and restores own-screen fallback without freezing the event loop.
- **One projection path for transcripts.** Main and inspected conversations project into `*replModel` via `projectConversationView` and paint on the event loop via `(*replModel).paintTranscriptRows`. Background projections never resolve theme-dependent reasoning previews off the event loop.

## The three central contracts

### 1. `TurnUI` — turn execution to display

`TurnUI` (`cmd/polly/turn_ui.go`) is the semantic event stream for a single turn:

- **Lifecycle and settlement:** `Start`, `Stop`, `FinishTextTurn`, `CompleteTurn`.
- **Content and reasoning:** `ShowThinking`, `ThinkingEnded`, `AppendAssistantText`.
- **Tools and approvals:** `AppendToolStart`, `ApproveToolCalls`, `AppendToolEnd`, `AppendToolResult`, `AppendToolMedia`.
- **Diagnostics and meters:** `AppendWarning`, `AppendNotice`, `RecordTurnTokens`, `RecordTurnCost`, `RecordContextUsage`.
- **Persistence coordination:** `UserMessagePersistenceStarted`, `UserMessagePersistenceFinished`, and `TurnPersistenceAllowed` (so a detached REPL turn can veto a stale write while concurrent history projections serialize cleanly).

Implementations embed `turnUIBase` for no-op defaults: `gotuiTurnUI` (managed TUI and headless shot), `lineTurnUI` (line ANSI, line raw, and one-shot, in `cmd/polly/line_turn_ui.go`), and `childTurnUI` (background swarm/subagent turns).

Optional capabilities are discovered by narrow interface assertion rather than no-op stubs:

- `attemptTurnUI` — opt-in replay/recovery after displayed output (`SupportsAttemptRecovery`, `ModelAttemptStarted`, `ModelAttemptAborted`).
- `retryStatusUI` — retry backoff status (`ModelRetry`).
- `aggregateTurnUI` — live turn aggregate wiring (`SetTurnAggregate`).
- `modelLabelTurnUI` — active model and speed label (`SetTurnModel`).
- `writingTurnUI` — explicit writing-phase cue (`ShowWriting`).

**Invariants:** Approval reads must never hold the turn mutex while waiting on user input, so sibling streams and stall watchdogs keep making progress. Explicit severity (warning/error vs. routine notice) is carried structurally rather than inferred by scanning rendered text.

### 2. `replCommandContext` and `managedCommandUI` — slash commands across frontends

Every slash command runs against `*replCommandContext` (`cmd/polly/repl_commands.go`), which splits cleanly into two parts:

1. **Core frontend-neutral fields** directly on `replCommandContext`: context, config, session settings, conversation state, command registry, raw command line, plain reply/input hooks, conversation reset/compact, turn submission, clipboard copy, external plan editor, and background storage work. Both the managed TUI and the fallback/writer REPL populate these so parsing, completion, validation, and session persistence follow one path.
2. **Managed-TUI surface** via a single `managed managedCommandUI` interface, implemented directly by `*managedREPL` (`var _ managedCommandUI = (*managedREPL)(nil)`). It covers styled markup replies, display clear, live settings/sandbox/title/plan UI refreshes, screenshots, image attachments, themes, popovers/modals, host pickers, tabs, agent spawns, the agent wall, and swarm inspection/maintenance.

**Invariants:** Non-managed frontends leave `managed == nil`. Commands that exist only in the managed TUI report a tailored unavailable message through `uiCommand`; commands with a text equivalent (`/help`, `/context`, `/todo`, `/login`, `/sandbox try`, `/plan review`) degrade cleanly to plain replies when `managed == nil` instead of mutating state the frontend cannot show.

### 3. `panes.Opener` — terminal-host integration

`panes.Opener` (`cmd/polly/internal/panes/host.go`) is the core multiplexer contract (`Words`, `Open`, `Close`, `Focus`, `Title`), discovered once at launch by `panes.Probe` (Rex, tmux, Zellij). Optional host capabilities are discovered by interface assertion:

- `WindowHost` — floating and docked side panels (`Float`, `Arrange`, `Dock`, `Docked`).
- `PopupHost` — transient focused overlays when floating panes are unavailable (`Popup`).
- `WallHost` — tiled multi-agent walls (`Tile`, `Grow`).
- `PromptHost` — host-native pick lists and text prompts (`Ask`).
- `Fronter` — bringing Polly's tab forward from another tab (`Front`).

**Invariants:** Hosts provide terminals and pickers, never session state or execution. Each hosted pane connects back via `polly pane` over a local socket bounded by `ConnectTimeout`, `WriteTimeout`, and `WriteBufferMax`, so a hung or closed terminal never blocks `managedREPL`. Stale environment variables for an unreachable multiplexer fall through during probing rather than blocking a reachable host.

## Implementation map

- **Capability resolution:** [`cmd/polly/output_capabilities.go`](../cmd/polly/output_capabilities.go)
- **`TurnUI` contract & implementations:** [`cmd/polly/turn_ui.go`](../cmd/polly/turn_ui.go), [`cmd/polly/line_turn_ui.go`](../cmd/polly/line_turn_ui.go), [`cmd/polly/repl_turn_ui.go`](../cmd/polly/repl_turn_ui.go), [`cmd/polly/subagent.go`](../cmd/polly/subagent.go)
- **Line & one-shot rendering:** [`cmd/polly/line_repl.go`](../cmd/polly/line_repl.go), [`cmd/polly/line_stream.go`](../cmd/polly/line_stream.go), [`cmd/polly/line_activity.go`](../cmd/polly/line_activity.go), [`cmd/polly/line_activity_layout.go`](../cmd/polly/line_activity_layout.go)
- **Managed TUI & transcript projection:** [`cmd/polly/repl_ui.go`](../cmd/polly/repl_ui.go), [`cmd/polly/repl_frame.go`](../cmd/polly/repl_frame.go), [`cmd/polly/repl_view.go`](../cmd/polly/repl_view.go), [`cmd/polly/repl_inspector.go`](../cmd/polly/repl_inspector.go)
- **Command seam:** [`cmd/polly/repl_commands.go`](../cmd/polly/repl_commands.go), [`cmd/polly/repl_command_registry.go`](../cmd/polly/repl_command_registry.go)
- **Host panes & headless shots:** [`cmd/polly/internal/panes/host.go`](../cmd/polly/internal/panes/host.go), [`cmd/polly/repl_panes.go`](../cmd/polly/repl_panes.go), [`cmd/polly/repl_pane_own.go`](../cmd/polly/repl_pane_own.go), [`cmd/polly/repl_pane_float.go`](../cmd/polly/repl_pane_float.go), [`cmd/polly/shot.go`](../cmd/polly/shot.go)
