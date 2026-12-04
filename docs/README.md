# Documentation

Start with the [project overview and quick start](../README.md).

## Using Polly

| Guide | Find |
|---|---|
| [CLI and TUI](CLI.md) | Setup, commands, sessions, panels, terminal multiplexers, models, tools, and themes |
| [Sandboxing](SANDBOX.md) | Activation, home access, presets, profiles, build storage, and cleanup |
| [Extra project directories](SANDBOX.md#extra-project-directories) | Extra project context with `--add-dir`, read-only under a sandbox |
| [Swarms and workflows](WORKFLOWS.md) | Delegation, result delivery, review, integration, and recovery |
| [Headless screenshots](SCREENSHOTS.md) | Scripted off-screen TUI captures and replayable fixtures |
| [Control backends](BACKEND.md) | `--backend`: running turns in a JSON-RPC control daemon such as `polly-zig serve`, `--attach`, `--stop`, `--workspace` |

## Building with Polly

| Reference | Find |
|---|---|
| [Go API](API.md) | Clients, agents, tools, sessions, workflows, and Rex |
| [JavaScript workflow reference](../swarm/workflow_help.md) | Complete signatures and examples, also available through `workflow_help()` |
| [Local CI](../.github/local-ci/README.md) | Docker checks and the configured macOS/Linux runner setup |
| [Contributor instructions](../AGENTS.md) | Repository layout, conventions, and required checks |

## Design notes

- [Frontend surfaces and contracts](SURFACES.md): the six user-facing surfaces and the three central contracts (`TurnUI`, `replCommandContext` + `managedCommandUI`, and `panes.Opener`).
- [Session todos and plan mode](PLAN.md): how progress is recorded, what plan approval freezes, and how to resume without replaying work.
- [Main transcript display modes](TRANSCRIPT_MODES.md): current activity rendering and the proposed two-state design, with code references and acceptance scenarios.
