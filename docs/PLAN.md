# Plan mode and session todos

For commands and examples, see the [CLI guide](CLI.md#planning-and-todos).

**Plan mode** (`/plan`) and **session todos** (`/todo`) are independent tools:

- A **plan** is a freeform Markdown document saved in `~/.pollytool/plans/<name>.md` and drafted in read-only plan mode before implementation.
- A **todo** is a terse, session-owned checklist item managed via `update_todos` and inspected read-only via `/todo`.

## Plan mode (`/plan`)

- **Toggle & repeat:** Bare `/plan` toggles plan mode on and off. `/plan <goal>` enters plan mode (if off) and starts investigating `<goal>`. Plan mode is repeatable within a session: exiting and re-entering resumes an unaccepted draft; accepting marks it accepted (still readable with `/plan view`), and the next `/plan` allocates a fresh file.
- **Exact subcommands:** `/plan review`, `/plan accept`, `/plan grill`, `/plan edit`, `/plan view`, and `/plan exit` match only on exact single-word arguments, so multi-word goals starting with a keyword (e.g. `/plan review the auth flow`) work as planning goals.
- **Read-only enforcement:**
  - In **sandboxed sessions**, plan mode binds Polly's read-only sandbox (`ExecutionGrant{ReadOnly: true}`), exposing `read_file`, `list_dir`, `view_image`, `ask_user`, read-only `bash`, read-only subagents (when swarm is active), agent read builtins (`read_transcript`, `read_artifact`, `list_artifacts`), and the plan tools (`read_plan`, `write_plan`, `propose_plan`). `write_file`, `edit_file`, MCP, and shell tools are omitted.
  - In **unsandboxed sessions**, `bash`, shell tools, MCP, and subagents are omitted so plan mode stays read-only even without a sandbox, keeping `read_file`, `list_dir`, `view_image`, `ask_user`, agent read builtins, and the plan tools.
- **Editing & reviewing:**
  - Polly reads and writes the plan file with `read_plan` and `write_plan`, and calls `propose_plan` when ready for review. You can edit the file directly or via `/plan edit` (`$VISUAL`/`$EDITOR`).
  - Both `propose_plan` and `/plan review` open a rendered, scrollable Markdown review dialog (reusing Polly's `ask_user` dialog and host-pane bridge) with:
    - **Implement** — exit plan mode and start implementing in the current session with full context.
    - **Implement (subagent)** *(when swarm is available)* — exit plan mode and spawn a background swarm worker with the approved plan, keeping focus in the parent.
    - **Grill me** — stay in plan mode and have Polly interview you one question at a time via `ask_user` to resolve open design decisions, assumptions, and edge cases, then update the draft. Also available anytime via `/plan grill`.
    - **Revise…** — send inline revision feedback directly back to Polly in plan mode (`Esc` dismisses back to chat while staying in plan mode).
    - **Edit in editor** — open `$VISUAL`/`$EDITOR` on the plan file and dismiss back to plan mode.
    - **Exit plan mode** — turn plan mode off without starting work.
  - `/plan accept` immediately accepts the current non-empty plan file on disk and starts implementing.
  - `/plan view` opens the current or last plan file in the same scrollable Markdown viewer (read-only; close with `Esc` or `q`).
- **Resume:** Reopening a session left in plan mode resumes in plan mode on the same draft file without starting work.

## Session todos (`/todo`)

- For multi-step work or an explicit checklist request, Polly calls `update_todos` (`list`, `add`, `rename`, `status`).
- Todo titles are kept **terse** (2–6 word imperative phrases, capped at 120 bytes) so the checklist stays scannable.
- `/todo` is read-only. In the TUI, incomplete tasks appear as compact `✓`/`☐` marks in the divider above the composer alongside the `PLAN` badge when plan mode is active. Clicking the marks, pressing `Shift-Tab` + `Enter`, or running `/todo` opens the floating/docked checklist panel (which also offers **Review draft** while planning or **View plan** when a plan exists).
- In the line frontend, `/todo` prints a plain-text checklist and the prompt shows `PLAN> ` while plan mode is active.
