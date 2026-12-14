# Pollytool (polly)

My [LLM](https://en.wikipedia.org/wiki/Stochastic_parrot) harness.
There are many like it. This one is mine.

Polly is a terminal assistant with tools, saved conversations, and subagents.
Run it as a full-screen TUI, pipe it a prompt, or embed it in your own Go program.

<p>
  <img src=".assets/tornado.png" alt="polly TUI with viewed image strips beside an agent panel" width="49%">
  <img src=".assets/tornado-2.png" alt="polly TUI with a finished answer beside an agent panel" width="49%">
</p>

## Install

Requires Go 1.27+ and Git on your `PATH`:

```bash
go build -o polly ./cmd/polly/
```

## Quick start

```bash
polly                                      # open the full-screen TUI
polly -m openai/gpt-5.4 -p "Explain this repo"
echo "Hello?" | polly                      # prompt from stdin
git diff | polly ask "Explain this change" # piped stdin attached to prompt
polly -f image.jpg -p "What's in this image?"
polly --sandbox default                    # run with workspace + net + Git sandbox
```

Your first interactive launch opens `/setup` to pick a provider, model, theme,
and default sandbox (saved to `~/.pollytool/config`; **flags → environment →
config**). API keys come from `POLLYTOOL_<PROVIDER>KEY` environment variables
and are never written to disk; ChatGPT plans work without a key via
`polly --login codex`. [Sign in again after upgrading and choose a workspace](docs/CLI.md#chatgpt-accounts). The default model is `anthropic/claude-opus-5`.

## Highlights

- **TUI & terminal multiplexers:** Collapsible tool runs, inline Kitty/Sixel
  images, `@file` attachments, `/plan` mode and `/todo` checklists, live
  dockable panels, and automatic native panes/tabs/`/wall` in Rex, tmux, and
  Zellij ([CLI & TUI guide](docs/CLI.md#tui)).
- **One-shot & sessions:** Clean Markdown or `--schema`-validated JSON on
  stdout with live progress on stderr (`--stream`, `--quiet`, `--metadata`);
  automatic SQLite sessions (`-L`, `-c`, `~/.pollytool/polly.db`)
  ([One-shot](docs/CLI.md#one-shot-output) · [Sessions](docs/CLI.md#sessions)).
- **Multi-provider models:** OpenAI, Anthropic, Gemini, Codex (ChatGPT login),
  OpenRouter, DeepSeek, Qwen Cloud, Hugging Face, and Ollama, with catalog
  discovery, reasoning effort, Fast/Ultrafast tiers, and automatic context
  compaction ([Models](docs/CLI.md#models)).
- **Tools, MCP & skills:** Built-in Bash, file, image, recall, and opt-in Rex
  tools; custom executable shell tools (`--schema`/`--execute`); Claude
  Desktop-format MCP configs (`-t mcp.json`); and Agent Skills (`SKILL.md`,
  shipping `feature-workflow`, `simplify`, `theme-designer`, and
  `sandbox-setup`) ([Tools](docs/CLI.md#tools) · [Skills](docs/CLI.md#skills)).
- **Subagents & workflows:** Research agents, isolated Git-snapshot editing
  agents (`/spawn`, `/wall`, Git 2.40+), and deterministic JavaScript workflows
  (`/workflow`) ([Swarms & workflows](docs/WORKFLOWS.md)).
- **Opt-in sandboxing:** Native macOS/Linux sandboxes (`--sandbox default`,
  `readonly`, `private-home`, `--agent-sandbox`), `--add-dir`, and
  `/sandbox-init` ([Sandboxing](docs/SANDBOX.md)).
- **Themes:** Terminal-palette `default` plus four built-in themes
  (`amber-parrot`, `azure-parrot`, `midnight-parrot`, `verdant-parrot`) with
  live reload ([Themes](docs/CLI.md#themes)).

<img src=".assets/themes.png" width="49%" alt="polly's masthead and status bar in the default, amber-parrot, azure-parrot, and verdant-parrot themes">

## Go library

Embed Polly's streaming clients, agent loop, tools, sessions, or swarms directly
(`go get github.com/alexschlessinger/pollytool`):

```go
client := llm.NewMultiPass(map[string]string{
    "openai": os.Getenv("POLLYTOOL_OPENAIKEY"),
})
answer, err := llm.Collect(ctx, client, &llm.CompletionRequest{
    Model:     "openai/gpt-5.4",
    Messages:  messages.User("Explain this repo"),
    MaxTokens: 500,
})
```

[Go API reference →](docs/API.md)

## Documentation

Run `polly --help` for every flag and `POLLYTOOL_*` environment variable, or
browse the [documentation index](docs/README.md):

| Guide | Covers |
|---|---|
| [CLI and TUI](docs/CLI.md) | Setup, keys, commands, multiplexers, models, tools, skills, themes, and subcommands |
| [Swarms and workflows](docs/WORKFLOWS.md) | Subagent delegation, review, integration, and JavaScript workflows |
| [Sandboxing](docs/SANDBOX.md) | Presets, workspace profiles, build storage, and platform behavior |
| [Go API](docs/API.md) | Embedding clients, agents, tools, sessions, swarms, and Rex |
| [Control backends](docs/BACKEND.md) | Running turns in a JSON-RPC daemon (`--backend`, `--workspace`, `--attach`, `--stop`) |
| [Headless screenshots](docs/SCREENSHOTS.md) | Scripted off-screen TUI captures and replayable fixtures |

## See also

[Soulshack](https://github.com/pkdindustries/soulshack): IRC chatbot built on Polly.

## License

MIT
