# CLI and TUI guide

Running `polly` from a terminal: setup, one-shot prompts, sessions, the TUI,
planning, models, tools, skills, themes, and subcommands. New to Polly? Start
with the [quick start](../README.md#quick-start) or the
[documentation index](README.md).

## Contents

- [First run](#first-run)
- [One-shot output](#one-shot-output)
- [Sessions](#sessions)
- [TUI](#tui): [keys](#keys), [commands](#slash-commands), [composer & images](#composer-and-images), [transcript](#transcript), [panels & agents](#panels-and-subagents), [multiplexers](#terminal-multiplexers)
- [Planning and todos](#planning-and-todos)
- [Models](#models)
- [Tools](#tools)
- [Skills](#skills)
- [Themes](#themes)
- [Sandboxing](#sandboxing)
- [CLI reference](#cli-reference)

## First run

Launching `polly` interactively without `~/.pollytool/config` opens setup for
provider, model, credentials, endpoint, effort, theme, and default sandbox
(`Esc` skips). Reopen it any time with `/setup` or `polly --setup`, or seed
defaults non-interactively:

```sh
polly --setup --model openai/gpt-5.4 --effort high --theme default --nosandbox
```

Use `--sandbox <preset>` instead of `--nosandbox` for a sandboxed default. On a
first run without `--setup`, the same four flags save defaults and enter the
session.

**API keys.** Export `POLLYTOOL_<PROVIDER>KEY` (see [Models](#models)), or
enter a process-only override in `/setup` (`Ctrl-U` reverts to env). Keys are
never saved. Ollama, custom `--baseurl` OpenAI-compatible endpoints, and login
providers need no key.

**ChatGPT sign-in (`codex/`).** Run `polly --login codex` or use `/login`
in the terminal. See [ChatGPT accounts](#chatgpt-accounts) for the upgrade,
account picker, and experimental SSH setup.

**Configuration and scope.** Defaults live in `~/.pollytool/config` as
`POLLYTOOL_*` lines. **Precedence: flags → environment → config file.** Resumed
sessions keep their own settings unless overridden by a flag.

| Action | Scope |
|---|---|
| `/set <key> <value>` | Current session (persisted for resume) |
| `/theme [name]` | Current UI and `~/.pollytool/config` |
| `/setup` | Updates `~/.pollytool/config` (edited fields only once the file exists); applies model/host/context/effort to session, endpoint/key to process, theme to UI; sandbox applies next launch |
| `/sandbox allow\|forget` | Workspace profile (forgetting session-only grants isn't saved) |

## One-shot output

Pass `-p`, `ask`, `--ask`, or piped stdin to run one turn and exit:

```sh
polly -p "Explain this repository"
polly ask "Hello?"
cat notes.txt | polly
git diff | polly ask "Explain this change"   # stdin attached after prompt
polly -f image.jpg -f https://example.com/chart.png -p "Compare these"
polly -p "uppercase this" -t ./uppercase.sh -t filesystem.json
polly --schema person.schema.json -p "Extract a person from this text"
```

The final answer prints to **stdout** (raw Markdown when redirected). Live
activity and the dim end-of-turn summary print to **stderr** (suppressed when
stderr is redirected, `TERM=dumb`, or `--quiet`; `NO_COLOR` strips styling). On
a live TTY stderr, Polly also emits `OSC 7501` (Rex), `OSC 9;4` (taskbar
progress), and window titles. Hitting a token or iteration cap exits non-zero.

| Flag | Effect |
|---|---|
| `--stream` | Stream text to stdout as it arrives |
| `--quiet` | Suppress stderr status and notices |
| `--metadata` | Write JSON run outcome (`tokens_per_second`, `cost_usd`, `cost_estimated`) to stderr |
| `--schema <file>` | Validate stdout against a JSON Schema (works with `-f` images) |

## Sessions

TUI sessions save automatically in `~/.pollytool/polly.db`. Generated handles
like `quiet-otter` expire after seven idle days (empty ones are discarded on
exit); named sessions (`-c`) never expire. One-shot runs are stateless unless
you pass `-c`.

| Command | Effect |
|---|---|
| `polly -c project` / `polly -L` | Open a named session / resume the last active one |
| `polly --create project -m …` | Create a session with explicit settings |
| `polly -c project -p "Continue"` | Run a one-shot turn in a saved session |
| `cat notes.txt \| polly -c project --add` | Append stdin to a session without calling a model |
| `polly --show\|--reset\|--delete <name>` | Inspect settings, clear history, or delete a session |
| `polly --export <name> [--artifacts]` | Export as a [shot fixture](SCREENSHOTS.md#fixtures-seeded-sessions-and-scripted-turns) |
| `polly --list [--flat]` / `polly --purge` | List saved sessions / delete all after confirmation |

Changing `--system` resets a session's history. Without `--system`, Polly adds
coding defaults and loads `AGENTS.md` from the Git root to the working
directory (32 KiB/file, 64 KiB total). Polly's Git commits include
`Co-authored-by: polly/<model> <polly@pollytool>`. Use SQLite's
[online backup API](https://www.sqlite.org/backup.html) for live backups.

## TUI

Run `polly` with no prompt or piped stdin for the full-screen TUI (`TERM=dumb`
or a redirect selects the line frontend).

Sessions auto-title once their goal is clear (`/title` or `F2` in `/sessions`
locks a custom title; `/rename` changes the handle). Click status-bar fields to
open `/sessions` (session name), `/setup` (model), `/context` (context usage),
or the Agent panel (`Agents`). During a turn, the status bar shows elapsed
time, aggregate `tok/s`, cumulative spend (`~` = estimate), and an
informational Changes count (`+N −M`).

Keep multiple sessions open with `/new`, `/close`, `/sessions` (`Ctrl-G`), and
`Alt+1`…`9` / `Alt+]` / `Alt+[`. Hidden sessions keep running and notify when
done; picking a session open in another Polly switches to its tab inside a
multiplexer (or marks it unavailable outside one).

### Keys

| Key | Action |
|---|---|
| `Enter` / `Ctrl-J` | Send (queues mid-turn) / insert newline |
| `Tab` | Accept `@`/arg completion, complete `/command`, or cycle focus across open panels |
| `Shift-Tab` | Select inline transcript or panel actions (`Left`/`Right`, `Enter`, `Esc`) |
| `Alt-P` | Dock or float the focused panel |
| `Ctrl-C` / `Esc` | Dismiss UI; press twice to cancel a turn (`Ctrl-C` again or when idle quits) |
| `Ctrl-R` / `Ctrl-G` | Search input history / open session picker |
| `Ctrl-O` | Toggle all activity runs Collapsed ↔ Expanded in the focused view |
| `Ctrl-V` / `Ctrl-L` / `Ctrl-Z` | Attach clipboard image / clear display / suspend (`fg` resumes) |
| `Alt+1`…`9`, `Alt+]` / `Alt+[` | Switch open sessions |
| `Shift` + drag | Select terminal text |
| `y` / `n` / `a` | Approve, deny (`n`/`Enter`/`Esc`), or allow rest of `--confirm` batch |

Standard line-editing keys (`Ctrl-A`/`E`/`U`/`K`/`W`/`D`, `Alt-B`/`F`/`D`) work
in the composer; failed sends return as drafts.

### Slash commands

Run `/help` for a filterable command/skill launcher and full key reference, or
`/help <cmd>` for syntax.

| Category | Commands |
|---|---|
| Setup & settings | `/setup`, `/model`, `/set [key [value]]`, `/speed [default\|fast\|ultrafast]` |
| Sign-in | `/login [provider]`, `/account [use\|default\|reconnect\|enable] [ID]`, `/logout [provider] [ID]` |
| Sessions | `/sessions` (`/resume`), `/new`, `/close`, `/title [text]`, `/rename <name>` |
| Planning | `/plan [goal\|review\|accept\|grill\|edit\|view\|exit]`, `/todo` |
| Context & files | `/context [text]`, `/compact`, `/attach <path>`, `/add-dir [path]` |
| Display | `/theme [name]`, `/clear`, `/copy`, `/screenshot [path]` |
| Tools & agents | `/tools [list\|show\|restart]`, `/spawn [--read-only] [--review] <brief>`, `/workflow <script.js> <input.json>`, `/wall` |
| Sandbox | `/sandbox [show\|storage\|clean caches\|reset environment\|try\|allow\|forget]`, `/sandbox-init [notes]` |
| Reset & exit | `/reset confirm`, `/exit` (`/quit`) |

- `/model` picks from the current provider's catalog (falling back to `/setup`).
  Compatibility aliases `/keys`, `/effort`, and `/fast` also work.
- `/set` edits session keys: `model`, `modelhost`, `temp`, `topp`, `topk`,
  `minp`, `presencepenalty`, `maxtokens`, `maxcontext`, `compactmodel`,
  `effort`, `speed`, `tooltimeout` (`system` and `skilldir` are read-only).
- `/clear` clears only the screen; `/reset confirm` wipes saved history.
- `/copy` copies the last completed Markdown answer via OSC 52; `/screenshot`
  saves a PNG (default: temp dir `polly-screenshot.png`).

### Composer and images

Type `@` to fuzzy-attach workspace files (respecting `.gitignore`, never
widening sandbox access) or start with `/` for commands and skills (`/skill
name` activates a skill anywhere; `\@`, `\/`, and code spans stay literal).
Dragging or pasting only existing paths attaches them. Bare unresolved `@word`
and plain paths stay text; quoted `@"path"` and `@./path` error if missing.
Click a submitted prompt to inspect captured attachments. Limits: UTF-8 text
only, 256 KiB/file, 1 MiB total, 32 files/prompt. CLI and line mode treat `@`
and `/` literally.

**Images.** Assistant Markdown and tool images render inline via Kitty graphics
(Kitty, Ghostty, WezTerm, Rex) or Sixel (Windows Terminal 1.22+, foot), falling
back to captions. Override with `POLLYTOOL_IMAGE_PROTOCOL=kitty|sixel|none`.
Attach via `Ctrl-V`, `/attach`, `@path`, drag-and-drop, or `-f`. Limits: 16
images/prompt (100/request), 10 MB each, 16 MiB total, scaled to ≤ 1568 px
longest edge (GIF first frame; GIF/BMP → PNG).

### Transcript

Tool work folds into one row per run of related calls, **Collapsed** by default:

```text
▎ check the release                                                    5.3s
▸ Read 4 files
▸ Tests passed
▸ Viewed logo.png
I checked the release materials.
```

[Collapsed](../.assets/activity-story.png) · [One run open](../.assets/activity-read-evidence.png)

- Click a run row to list its calls and `∴ thought` rows with step timestamps;
  click a call for its syntax-highlighted output or colorized diff (paged at
  500 lines / 256 KiB on demand), or click a thought for provider reasoning
  text.
- Long collapsed turns cap at 5 rows in flight and fold to one summary row once
  settled.
- `Ctrl-O` toggles all runs Collapsed ↔ Expanded without opening closed details
  or losing manually opened items; `Shift-Tab` navigates inline controls by
  keyboard.
- Failed or canceled attempts appear separately as **not saved**.

### Panels and subagents

Live panels — **TODO** (`/todo`), **Agents** (status bar), and **Context**
(`/context`) — stack on the right above the composer. At ≥ 120 columns they
float over the transcript; press `Alt-P` (or click the border toggle) to dock
any panel as a persistent split (saved in `POLLYTOOL_PANES`, e.g.
`agents,todo,context`). `Tab` cycles focus, `Shift-Tab` picks panel actions,
typing or clicking outside returns to the composer, and `Esc` closes the focused
panel. Interactive dialogs (`/setup`, `/sessions`, `/theme`, `/help`,
`/model`, `/title`, `/login`), approvals, and model questions stay in Polly's
TUI (or Rex's command palette when `polly_ask` is configured).

- **Context (`/context`):** Live input budget gauge, role breakdown, 32-request
  history chart (Kitty/Sixel or Unicode fallback), cache-hit rate, last-turn
  `tok/s`/cost rollup, and cumulative parent + subagent tokens with a
  **Subagents ›** drill-down. `/context text` (line-mode default) prints the
  full report.
- **Agents & `/spawn`:** Delegate in chat or run
  `/spawn [--read-only] [--review] <brief>` (`--review` pairs with
  `--read-only`). Editing agents run in isolated Git 2.40+ snapshots integrated
  by the parent (defaults: `--swarm-concurrent 32`, `--swarm-executions 256`;
  quitting pauses work). In the Agent panel, idle agents fold into **Finished**
  after 5 minutes; press `Enter`/`Right` on an agent to open its live/saved
  transcript (`Left`/`Backspace` back; **Stop**/**Resume**/**Review** in the
  header). `/wall` tiles up to 9 agents in a multiplexer tab/window. Resumed
  sessions redraw the last 5 prompts (reach earlier agents via `/sessions`).
  See [Swarms and workflows](WORKFLOWS.md).

### Terminal multiplexers

On macOS and Linux, Polly auto-detects **Rex**, **tmux**, and **Zellij**
(innermost when nested) and degrades cleanly to in-TUI panels if a feature is
unsupported. Across all three, Polly delegates hosted panels
(hosted Context renders its chart in text; moving/resizing a float pins it),
opens sessions as tabs/windows (switching to already-open peers), mirrors
session titles, runs `/plan edit` in a split pane, and opens `/wall` in a
dedicated tab/window.

- **Rex:** `Alt-P` or Rex's Float Pane docks/floats panels (`POLLYTOOL_PANES`).
  Emits `OSC 7501` status automatically. Bringing tabs or `/wall` to front
  requires **Remote Control** enabled. For native command-palette prompts
  (`/sessions`, `/help`, `/model`, `/title`, and mirrored approvals after 15s
  idle or when unfocused), add to `init.lua` and run `rex config reload`:

  ```lua
  rex.action{
    name  = "polly_ask",
    title = "Polly: Ask",
    args  = { ask = "object" },
    run   = function(ctx, args)
      local ask = args.ask
      if type(ask) ~= "table" then return { why = "failed", detail = "only Polly runs this" } end
      local answer, why, detail
      if ask.items then
        answer, why, detail = rex.ui.pick(ask)
      else
        answer, why, detail = rex.ui.input(ask)
      end
      if answer == nil then return { why = why or "failed", detail = detail } end
      if type(answer) == "table" then return { text = answer.text } end
      if ask.items then return { id = answer } end
      return { text = answer }
    end,
  }
  ```

- **tmux:** 3.8+ uses native floating panes (`new-pane`) for panels; earlier
  versions use in-TUI floating panels, with native docked splits, windows,
  `/plan edit`, and `/wall`. Dock/float via `Alt-P`, `join-pane`, or
  `break-pane -W`.
- **Zellij:** Requires `zellij action list-panes`. Panels open as pinned floats
  or side-by-side embedded splits (use Zellij's float/embed key if it binds
  `Alt-P`). `/plan edit` always opens a split pane, including for GUI editors.

## Planning and todos

### Track work without a plan

Ask Polly to track outcomes on any multi-step task. Terse checklist items live
in the session database via `update_todos` and appear as `✓`/`☐` marks above the
composer. Click them or run `/todo` (read-only) to inspect status and blockers;
resuming restores the list without starting work.

### Plan first, then implement

Run `/plan` to toggle plan mode (or `/plan <goal>` to start investigating right
away). Plan mode runs read-only (using Polly's read-only sandbox when sandboxed,
or omitting `bash`/MCP/shell tools when unsandboxed) and lets Polly draft a
freeform Markdown plan in `~/.pollytool/plans/<name>.md` via `read_plan`,
`write_plan`, and `propose_plan` (plus `ask_user` for clarifying questions).

When Polly calls `propose_plan` — or when you run `/plan review` — a rendered
Markdown review dialog opens with **Implement**, **Implement (subagent)**,
**Grill me** (also `/plan grill`), **Revise…**, **Edit in editor** (`/plan edit`),
and **Exit plan mode** (`/plan exit` or `/plan`). Use `/plan accept` to approve
and start immediately, or `/plan view` to read the current or last plan. You can
run `/plan` again later in the same session for a fresh plan. See
[Plan mode and session todos](PLAN.md) for full details.

## Models

Pick models as `provider/model` (`-m`, `POLLYTOOL_MODEL`, `/model`, `/set
model`). `--baseurl` sets custom OpenAI-compatible or Ollama endpoints.

| Prefix | API key env var |
|---|---|
| `openai/` | `POLLYTOOL_OPENAIKEY` |
| `anthropic/` | `POLLYTOOL_ANTHROPICKEY` |
| `gemini/` | `POLLYTOOL_GEMINIKEY` |
| `qwencloud/` | `POLLYTOOL_QWENCLOUDKEY` |
| `deepseek/` | `POLLYTOOL_DEEPSEEKKEY` |
| `openrouter/` | `POLLYTOOL_OPENROUTERKEY` |
| `ollama/` | `POLLYTOOL_OLLAMAKEY` (optional) |
| `huggingface/` | `POLLYTOOL_HUGGINGFACEKEY` |
| `codex/` | None — sign in via `polly --login codex` |

**Discovery and host pinning.** `/setup` caches tool-capable catalogs for 1 hour
(`Ctrl-R` refreshes; manually typed IDs always work). On OpenRouter and Hugging
Face, `model:host` pins a host (bare names use Automatic; Ollama `model:tag` is
untouched). OpenRouter also accepts `--modelhost` / `/set modelhost`
(`automatic` clears).

**Sampling.** `temp`, `topp`, `topk`, `minp`, and `presencepenalty` work via
flags, `POLLYTOOL_*`, or `/set` (`0`/`default` = provider default; `topk`/`minp`
target local/gateway endpoints; unsupported params are omitted once with a
note; unavailable under `--backend`).

### Reasoning effort

Defaults to `high` (`--effort` / `--thinking`, `POLLYTOOL_EFFORT`, `/set
effort`). `/set effort` shows saved vs. effective effort (e.g. `off → low
(required)`) and keeps your preference across model switches:

| Condition | Effective behavior |
|---|---|
| Required thinking (known / unknown min) | Uses minimum / provider default with fallback note |
| Optional thinking / unknown policy with `off` | Disables thinking / provider default (labeled unknown) |
| `dynamic`, or unsupported saved effort on switch | Uses provider default (with adaptation note if switched) |
| Non-reasoning model or invalid explicit edit | Omits effort / rejects edit with valid choices |

Reasoning items replay only to the gateway and model that produced them.

### Processing speed

Set `default`, `fast`, or `ultrafast` via `/speed`, `--speed`, or
`POLLYTOOL_SPEED` (legacy `/fast`, `--fast`, `POLLYTOOL_FAST` still work):

| Mode | Request |
|---|---|
| `default` | Provider default |
| `fast` | OpenAI Priority or Codex Fast on supported models |
| `ultrafast` | OpenAI Responses (`gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-astra`, `gpt-6.1-sol`, no `--baseurl`) or Codex models whose catalog lists Ultrafast |

Unsupported tiers are omitted with a warning (never substituted) and re-applied
on compatible models. Paid tiers may have higher pricing and separate limits
([OpenAI Ultrafast guide](https://developers.openai.com/api/docs/guides/ultrafast-mode));
Polly estimates cost from base rates.

**Context limits and compaction.** New sessions auto-detect context windows
(reserving `--maxtokens`, default `32000`; fallback `256000`). `--maxcontext` /
`/set maxcontext` accepts a number, `auto`, or `0` (compact only on provider
rejection). Status turns amber at 75% and red if compaction can't shrink a
request. `/compact` summarizes on demand; auto-compaction runs above 90%
(pruning old tool output first, then summarizing) and adapts if a provider
rejects a request as too long. Override the summarizer with `--compactmodel` /
`/set compactmodel` / `POLLYTOOL_COMPACTMODEL`. Full history stays searchable
via `read_transcript`.

**Adaptation and retries.** Unsupported optional tools, sampling controls,
tiers, or media are adapted once per model without mutating history (required
`--schema` errors; see [Providers](API.md#providers)). Transient network, rate
limit, overload, and stall errors retry up to **12 times within 5 minutes**
(500 ms–30 s backoff + `Retry-After`). Configure with `--retries`
(`POLLYTOOL_RETRIES`, `0` disables), `--retry-budget` (`POLLYTOOL_RETRY_BUDGET`,
`5m`), `--timeout` (`POLLYTOOL_TIMEOUT`, `30m` stall), and `--deadline`
(`POLLYTOOL_DEADLINE`, `2h` ceiling). The TUI retries cleanly as a discarded
attempt without replaying tools; exhausted retries record a recoverable pause
requiring manual continuation.

## Tools

| Group | Built-in tools |
|---|---|
| Shell & files | `bash`, `read_file`, `write_file`, `edit_file`, `list_dir`, `restore_artifact` |
| Agents & session | `spawn_agent`, `set_session_title`, `update_todos`, `ask_user` (TUI) |
| Images & themes | `view_image`, `set_theme` (TUI) |
| Recall | `list_artifacts`, `read_artifact`, `read_transcript` |
| Rex (opt-in) | `rex_inspect`, `rex_layout`, `rex_terminal`, `rex_lua`, `rex_api`, `rex_client` |

Pass `--confirm` to approve each call. Any `-t` / `--tool` replaces defaults
(repeat for each tool; saved per session). `read_artifact` searches stored
artifacts; `restore_artifact` writes byte-exact local copies under write policy
(included in new default sessions; see
[durable file handoff](WORKFLOWS.md#durable-file-handoff)).

### Bash

Each call runs `bash -c` in a fresh shell (no persisted `cd`/exports, no
`pipefail` outside workflows). TUI diffs come from private Git snapshots.

### Rex tools

Six opt-in built-ins (`rex_inspect`, `rex_layout`, `rex_terminal`, `rex_lua`,
`rex_api`, `rex_client`) enable via `-t`. Local TUI features and five of the
six talk directly to Rex's API (only `rex_lua`, `hosts_check`, and `-S` remote
hosts invoke the `rex` binary). Under a sandbox, add the `rex` preset (e.g.
`--sandbox default+rex`).

### Shell tools

Load any executable implementing `--schema` and `--execute <json-args>` with
`-t ./uppercase.sh`:

```bash
#!/bin/bash
case "$1" in
  --schema) echo '{"title":"uppercase","description":"Uppercase text","type":"object","properties":{"text":{"type":"string"}},"required":["text"]}' ;;
  --execute) jq -r .text <<<"$2" | tr a-z A-Z ;;
esac
```

A top-level `sandbox` schema field customizes its execution policy.

### MCP servers

Load Claude Desktop-format configs with `-t mcp.json` or `-t mcp.json#server`
(tools expose as `server__tool`). Stdio servers use the base sandbox plus their
own declaration; SSE/streamable HTTP configs take `transport`, `url`,
`headers`, and `timeout`.

## Skills

A skill is a folder with a `SKILL.md`
([Agent Skills spec](https://agentskills.io/specification)).

| Flag | Effect |
|---|---|
| `--skilldir <dir>` | Replace automatic search dirs (repeatable; `POLLYTOOL_SKILLDIR`) |
| `--listskills` / `--noskills` | List discovered skills / disable skills |
| `-S <dir\|git\|url>` | Add and immediately activate a skill |

Automatic discovery scans `.agents/skills` from the Git root to cwd (cwd only
outside Git) plus `~/.pollytool/skills`, skipping masked paths and external
symlinks (`SKILL.md` ≤ 1 MiB). **Precedence:** `-S` → nearest project →
ancestor project → `~/.pollytool/skills` → built-ins (`~/.pollytool/builtin-skills`).
Activation loads `mcp/` servers and exposes `scripts/` to Bash; frontmatter
`command:` binds a slash command (e.g. `sandbox-setup` → `/sandbox-init`).

## Themes

Use `/theme [name]`, `--theme`, or `POLLYTOOL_THEME`. Selecting a theme updates
the UI and saves `POLLYTOOL_THEME`. Built-ins: `default` (terminal ANSI
palette) plus `amber-parrot`, `azure-parrot`, `midnight-parrot`, and
`verdant-parrot` (copied to `~/.pollytool/themes/` at startup). Custom themes
live in `~/.pollytool/themes/<name>.json` (paths containing `/` or `.json` also
work):

```json
{ "name": "solarized-ish", "colors": { "accent": "#268bd2", "muted": "palette:8" } }
```

| Group | Roles | Fallback |
|---|---|---|
| Semantic | `ok`, `err`, `run`, `accent`, `active`, `muted`, `code` | Built-in |
| Syntax | `syn-comment`, `syn-keyword`, `syn-string`, `syn-number`, `syn-func`, `syn-add`, `syn-del` | `muted`, `accent`, `ok`, `active`, `code`, `ok`, `err` |
| Bird | `polly-green`, `polly-light`, `polly-wing`, `polly-crown`, `polly-beak`, `polly-mouth`, `polly-face`, `polly-eye`, `polly-foot` | Built-in |
| Surface | `background`, `foreground` | Terminal default (TUI only; set together) |

Values accept `#rrggbb`, `#rgb`, `palette:0`–`255`, color names, or `inherit`
(except `accent`/`muted`). Active themes hot-reload within 1s; `set_theme`
previews first and writes on confirmation. `NO_COLOR` forces monochrome.

## Sandboxing

Sandboxing is opt-in: `--sandbox default` enables `workspace+net+git`; add
`private-home` to hide ungranted home paths. `--agent-sandbox <preset>`
(`POLLYTOOL_AGENT_SANDBOX`) sandboxes only children.

| Command | Purpose |
|---|---|
| `/sandbox-init [notes]` | Prepare build storage, test commands, and `AGENTS.md` |
| `/sandbox [show\|try [cmd]\|storage]` | Inspect posture, diagnose denials, or check storage |
| `/sandbox allow …` / `forget …` | Manage workspace profile exceptions |
| `/sandbox clean caches` / `reset environment` | Clear caches or restorable build state |

See [Sandboxing](SANDBOX.md) for presets, rules, and platform details.

## CLI reference

Run `polly --help` for every flag and `POLLYTOOL_*` env var.

- **Control backends (`--backend`):** Run turns in a JSON-RPC daemon
  (`exec://NAME`, `exec:///path`, `unix:///path.sock`) with `--workspace
  <local|ssh:HOST[:DIR]|docker:CONTAINER[:DIR]>`, `--attach [session]`, and
  `--stop [session]`. Sandboxes, `--confirm`, and store writes are refused. See
  [Control backends](BACKEND.md).
- **Headless screenshots:** `--shot-script <file|->`, `--shot-size <WxH>`,
  `--shot-fixture <file>`. See [Headless screenshots](SCREENSHOTS.md).
- **Embeddings (`polly embed`):** Embed via `-i`/`--input`, `-f`/`--file`,
  positional args, or line-per-input stdin. Flags: `-m`/`--model`
  (`POLLYTOOL_EMBED_MODEL`, default `openai/text-embedding-3-large`),
  `--dimensions`, `--task-type` (`POLLYTOOL_EMBED_TASKTYPE`, Gemini),
  `--baseurl`, `--timeout` (`2m`), `--raw` (one JSON float array per line).
- **TUI benchmark (`polly bench`):** Stresses the full in-memory stack with a
  deterministic synthetic provider:

  ```sh
  polly bench                              # interactive warp-speed TUI + autopilot
  polly bench --headless --turns 50 --json # off-screen terminfo render + JSON report
  ```

  Flags: `-d`/`--duration`, `-n`/`--turns`, `--frames`, `-s`/`--speed <1-64>`,
  `--fps <0-1000>`, `--expanded`, `--no-autopilot`, `--headless`, `--size
  <WxH>`, `--context-tokens <N>`, `--seed`, `--theme`, `--json`,
  `--cpuprofile`, `--memprofile`, `-o`/`--out`. Interactive keys (empty
  composer): `Space` pause, `+`/`-`/`0` speed, `a` autopilot, `r` reset, `c`
  clear, `Ctrl-O` disclosures, `q`/`Ctrl-C` quit.

## ChatGPT accounts

**Upgrade.** Authorize Polly again on each machine. Existing model choices
and conversations stay in place. Polly leaves `~/.pollytool/auth.json` alone.
Signing out here leaves older Polly and Penfield logins active.

Run `polly --login codex` and approve plan use in the browser. The browser
returns to `127.0.0.1` on a temporary port. The terminal link expires after
ten minutes. Keep the link private. Device codes and pasted redirects are
retired. Choose a `codex/` model from the authorized catalog in `/model`.
Identity-only sign-in shows **plan access off**. Requests stop until you
enable access or choose a different provider. There is no automatic switch
to API billing.

The first account with plan access becomes the default. `/login` or `/account`
opens the account picker. Match the ID even if two workspaces show the same
email address. Adding another account leaves an assigned chat on its current
account. In a text-only terminal, `/account` lists accounts.

| Action | Command |
|---|---|
| Add a registration | `polly --login codex` |
| List IDs, default and plan access | `polly --login codex --list-accounts` |
| Change the default for new conversations | `polly --login codex --default-account ID` or `/account default ID` |
| Switch one conversation and its history | `polly -c NAME --account ID` or `/account use ID` |
| Reconnect the same workspace | `polly --login codex --account ID` or `/account reconnect ID` |
| Ask for plan consent again | `polly --login codex --account ID --enable-plan` or `/account enable ID` |
| Sign out | `polly --logout codex --account ID` or `/logout codex ID` |

**History follows the chosen workspace.** An older conversation without a
saved account takes the current default the first time you open it, without
a prompt. That workspace may differ from the one originally used. To choose
a different workspace on first resume, pass `--account ID`. Subsequent
default changes leave existing tabs and background work alone. A missing
account requires reconnection or an explicit switch before sending history.
Switches preserve ordinary history and exclude other accounts' encrypted
reasoning from requests.

An account switch applies to future turns in the selected chat. Active runs
and existing swarm members keep their assigned workspace, including for
follow-ups. Start a new member to send future work to the new workspace.
A member created before sign-in adopts the parent chat's first available
account when it receives a new assignment.

Local credentials are stored privately under `~/.pollytool/accounts/`.
With no ID, `--logout codex` signs out the default and `/logout` uses the
current chat's account when assigned. If that selection is missing or signed
out, Polly lists the IDs you can sign out explicitly, including accounts used
only for identity. Sign-out clears the tokens and keeps the registration for
reconnection. If revocation could not be confirmed,
disconnect Polly in ChatGPT Settings.

### Experimental SSH sign-in

**Release on hold.** The [Sign in with ChatGPT terms](https://openai.com/policies/sign-in-with-chatgpt-terms/)
restrict persistent remote token storage. The [self-hosted VM guide](https://developers.openai.com/siwc/token-sharing-open-source/self-hosted-vms)
describes transferring a session. Polly needs independent sessions, so it
uses a new browser authorization for each machine. Keep the CLI and library
unreleased until the storage design is confirmed and both paths are verified
with authorized accounts. Use synthetic credentials for development.

Use only a self-hosted Linux machine you control. This flow is separate from
`--backend`. The remote process owns the callback, exchange, host ID and
renewal. Your laptop's credentials stay on the laptop.

* **From your laptop**, install Polly on both machines. Run
  `polly --login codex --ssh devbox` with your SSH destination in place
  of `devbox`. Polly checks the tunnel before opening your browser.
* **From an SSH shell**, run `polly --login codex` on the server. In a
  second laptop terminal run the printed `ssh -N ... -L ... HOST` command
  with your SSH destination. Keep it open while you open the printed
  loopback link locally. Close the tunnel after sign-in. The laptop needs
  only SSH and a browser.

The SSH prototype uses the [Linux user keyring](https://man7.org/linux/man-pages/man7/user-keyring.7.html)
for encrypted session tokens. The private remote directory holds the
registration, host ID and wrapping key. It never receives the tokens.
Restarting Polly reuses the grant while that keyring exists. The kernel
can discard it when the last process for the user exits, including after
disconnect, or when the machine reboots. Reconnect the saved ID if that
happens. Unsupported platforms, denied keyring access and quota errors stop
sign-in. There is no disk credential fallback.

For an occupied port, restart sign-in to choose a fresh port. If forwarding
is disabled, check the SSH server's local forwarding policy. After a dropped
connection, check `polly --login codex --list-accounts` on the server before
trying again. Never copy the laptop account directory to the server.
