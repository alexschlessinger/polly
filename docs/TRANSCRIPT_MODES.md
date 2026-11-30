# Main transcript: Collapsed and Expanded

The main TUI transcript is one chronological stream with two bulk states: **Collapsed** (the default) and **Expanded**. A fold changes how much of the work you see, not the order in which you see it. There is no summary strip above the work. [CLI.md § Transcript](CLI.md#transcript) describes the user-facing controls.

Scope: activity in the main TUI conversation. Prompts, assistant prose, the composer, the agent panel, the line frontend, and what gets recorded in session history follow their own contracts.

## What it looks like

Suppose Polly reads six different files in three batches, thinks between two of the batches, edits two files, and runs a test that fails. After the turn, the **entire folded activity** is three rows:

```text
▸ Read 6 files
▸ Edited 2 files
▸ Tests failed
```

Open only the reads. This is the **same transcript**, not a separate detail view. The times below are illustrative step starts, measured from the prompt:

```text
▾ Read 6 files
  read README.md                         0:02
  read docs/CLI.md

  ∴ thought · 4s                         0:05
  read cmd/polly/repl_model.go
  read cmd/polly/repl_view.go

  read cmd/polly/repl_keys.go            0:08
  read cmd/polly/repl_status.go
▸ Edited 2 files
▸ Tests failed
```

The two reads at `0:02` were requested together. `0:05` marks the next step, not the duration of the thought. Click `∴ thought · 4s` to open that step's retained text **there**, between the batches. Or leave the reads closed and open `Tests failed`: the test command and its status are visible immediately; its output still takes one more click.

## Behavior contract

### 1. Fold a chunk, not a turn or a batch

A **chunk** (run) is a contiguous run of related work in the transcript. A **step** tells us when something happened; a **chunk** tells us what folds together. They need not have the same boundaries.

- **Runs.** An edit, a test, and an agent launch end a run. Reads, commands, viewed images, and other tools share one, counted by kind; a run of one call names it. A failure marks its run and never splits it. Never join across visible prose, a notice, or a turn boundary.
- **Batches.** Calls asked together stay in one run, which counts all of them: a batch joins the run of its weightiest call (an agent launch, else an edit), and a test asked beside other commands is one of the commands.
- **Commands.** A command is named without its setup (a leading `cd` or leading shell options such as `set -e`). A script too long for its row shows its first commands, each with room to be read, then `…` for the rest.
- **Counts and outcomes.** File counts refer to distinct known paths, call counts to calls. While working, show the current action (`Thinking…`, `Reading…`, `Running tests…`). On settlement, leave a compact action or outcome; a failed call stays visible on its folded chunk after later work succeeds, and denied, canceled, and unknown remain distinct from success. On narrow terminals, shorten the label before sacrificing the failure cue; never wrap a header onto a second row.
- **Row budget.** A collapsed view gives a turn's activity five rows (`activityRowBudget = 5`). While the turn adds to it, the newest four runs keep their headers and one summary header stands for the earlier ones (`24 earlier runs · 4 agents, edited 11 files +377 −141, …`); once the answer or a notice follows, or the turn ends, the summary stands for all of them. It carries the cue for every failed call under it and opens onto the run headers, which open as usual. Expanded has no row budget.
- **Turn time.** A settled turn's time and outcome sit on its prompt's row, not on an activity row.

### 2. Expanded means calls visible, not thoughts reordered

- **One row per recorded call.** There is no newest-*N* cutoff in Expanded. Session retention, the [resumed history window](../cmd/polly/repl_hydrate.go), and output paging remain unchanged.
- **Step order and thoughts.** A thought is a row among its step's calls (`∴ thought · 4s`). One that led no call is the last row of the run before it, and stands alone only where there is no run to join. While the model thinks between calls the newest run's header says so (`Thinking… 4s`) once the thought is half a second old. A triangle only ever means a fold; a thought's text opens by clicking its row. Opening a streaming thought follows the turn's thinking until a thought is closed or the turn ends.
- **Parallel siblings.** Calls requested in one batch share one step-start marker in the right column; no blank row separates batches. Print the offset once when known; do not invent `0:00` when unknown.
- **Explicit detail.** Clicking a thought reveals only that step's retained provider-supplied text in place (preserving notices for trimmed or unsaved text). A call opens its own recorded output or diff; large text results stay paged (500-line / 256 KiB pages, loaded viewport-aware). Agent launches lead to their agent, viewed images to their image, and edits to their diff.

### 3. Two bulk states; local inspection is not another mode

| Action | Effect |
|---|---|
| Open a fresh main view | **Collapsed**. Activity headers are visible; inner details are closed. (Inspected agent views open **Expanded**.) |
| Activate a chunk's header or triangle | Toggle **only that chunk**. More than one sibling can be open. |
| `Ctrl-O` | Toggle **Collapsed ↔ Expanded** for all chunks in the addressed view and clear hand-made folds, one level only. If toggling opposite the last bulk state would change nothing on screen, apply the other. The status bar names `collapsed` or `expanded` after a press. |
| Activate a thought or call | Toggle **only that item's detail**. A page control changes the page, not the fold. |

Inner choices remain independent: a parent fold hides the contents without clearing inner flags. Reopening a chunk shows markers and calls, plus any thought, output, or diff the user explicitly opened; no bulk action opens closed bodies. Held scroll position and keyboard focus stay anchored to the same evidence across reflows.

## Implementation map

- **Bulk state & chunk folds:** [`disclosureDepth`](../cmd/polly/repl_placements.go) (`depthCollapsed`, `depthExpanded`), `chunkFolds`, click/keyboard hit targets, and anchored toggles live in [`cmd/polly/repl_placements.go`](../cmd/polly/repl_placements.go) and [`cmd/polly/repl_inline_keyboard.go`](../cmd/polly/repl_inline_keyboard.go).
- **Chunk grouping & headers:** [`cmd/polly/repl_activity_chunks.go`](../cmd/polly/repl_activity_chunks.go) groups steps and batches into runs; [`cmd/polly/repl_chunk_header.go`](../cmd/polly/repl_chunk_header.go) formats folded/expanded headers and narrow-width truncation; [`cmd/polly/repl_activity_budget.go`](../cmd/polly/repl_activity_budget.go) applies the five-row collapsed summary budget.
- **Step body & inline layout:** [`cmd/polly/repl_activity_steps.go`](../cmd/polly/repl_activity_steps.go) interleaves each step's thought and calls; [`cmd/polly/repl_inline_activity.go`](../cmd/polly/repl_inline_activity.go) lays out adjacent activity blocks; [`cmd/polly/repl_inline_tool.go`](../cmd/polly/repl_inline_tool.go) and [`cmd/polly/repl_tool_output.go`](../cmd/polly/repl_tool_output.go) render and page per-call outputs and diffs.
- **View-local persistence & replay:** [`cmd/polly/repl_hydrate.go`](../cmd/polly/repl_hydrate.go) derives the same chunks from saved history; [`cmd/polly/repl_view_state.go`](../cmd/polly/repl_view_state.go) preserves local choices across view projections; [`cmd/polly/repl_keys.go`](../cmd/polly/repl_keys.go) routes `Ctrl-O` to the focused pane only.
- **Coverage:** [`repl_activity_chunks_test.go`](../cmd/polly/repl_activity_chunks_test.go), [`repl_chunk_header_test.go`](../cmd/polly/repl_chunk_header_test.go), [`repl_chunk_folds_test.go`](../cmd/polly/repl_chunk_folds_test.go), [`repl_activity_budget_test.go`](../cmd/polly/repl_activity_budget_test.go), [`repl_activity_steps_test.go`](../cmd/polly/repl_activity_steps_test.go), [`repl_activity_handoff_test.go`](../cmd/polly/repl_activity_handoff_test.go), and [`repl_disclosure_perf_test.go`](../cmd/polly/repl_disclosure_perf_test.go).
