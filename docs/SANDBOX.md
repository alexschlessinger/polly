# Sandboxing

Polly restricts tool commands and file access with native Linux (`bwrap`) and
macOS (`sandbox-exec`) sandboxes. **Sandboxing is opt-in. Home is readable by
default; writes, known credentials, and Polly's runtime storage are
restricted.**

```sh
polly --sandbox default               # workspace + network + Git
polly --sandbox workspace             # workspace writes only
polly --sandbox readonly              # no writes or network
polly --sandbox default+private-home  # hide ungranted home paths
```

## Contents

- [Activation and presets](#activation-and-presets)
- [Paths and home access](#paths-and-home-access)
- [Profiles, build setup, and storage](#profiles-build-setup-and-storage)
- [Credentials and environment](#credentials-and-environment)
- [Tool configuration and policy merging](#how-policies-merge)
- [Agents and snapshots](#agents-and-snapshots)
- [Git protection](#workspace-git-protection)
- [Platforms, trials, and limits](#platforms-trials-and-limits)

[Documentation index](README.md) · [CLI guide](CLI.md) ·
[Library setup](API.md#sandboxing-in-the-library)

## Activation and presets

Any preset, path grant/denial, or `--allownet` (from flags, `POLLYTOOL_*` env
vars, or `~/.pollytool/config`) enables sandboxing; with none of them, commands
run unsandboxed. Once requested, sandboxing **fails closed** — missing
backends, invalid policies, or failed startup probes error out, and tool
metadata can never opt out.

- Naming no preset (`--sandbox=`, empty `POLLYTOOL_SANDBOX`, or a lone
  `--readpath`/`--writepath`/`--denypath`/`--allownet`) expands to
  `workspace+net+git`. (In the Go library, `sandbox.DefaultConfig()` and
  `ParsePreset("")` stay minimal `base`.)
- `--add-dir` and saved workspace profiles do **not** enable sandboxing on
  their own.
- `--nosandbox` refuses to coexist with parent policy settings (override an
  exported `POLLYTOOL_NOSANDBOX=true` with `--nosandbox=false`), but allows
  `--agent-sandbox`. `/setup` sandbox changes apply on the next launch.

Join presets with `+` (order doesn't matter):

| Preset | Effect |
|---|---|
| `default` | `workspace+net+git` |
| `base` | Temp-dir writes only; no network |
| `readonly` | Deny all file writes, including temp files |
| `workspace` | Writable cwd with read-only Git metadata (rejects home, filesystem/volume roots, and private sandbox roots) |
| `git` | Requires `workspace`; allows Git data writes while protecting hooks, config, and routing |
| `net` | Outbound network access |
| `private-home` | Hide home except explicit grants, Git config/includes, and home-based `PATH` install prefixes |
| `ssh` / `sshkeys` | Expose SSH agent + config + `known_hosts` (keys masked) / expose all of `~/.ssh` read-only |
| `rex` | Pass `REX_SESSION`, `REX_BLOCK`, `REX_RUNTIME_DIR` and expose the single resolved local Rex socket; never in `default` |

## Paths and home access

| Flag | Env var | Purpose |
|---|---|---|
| `--readpath` / `--writepath` / `--denypath` | `POLLYTOOL_READPATHS` / `WRITEPATHS` / `DENYPATHS` | Add read grants, write grants, or read/write denials (repeatable, supports `~`) |
| `--allownet` | `POLLYTOOL_ALLOWNET` | Allow network access |
| `--nosandboxprofile` | `POLLYTOOL_NOSANDBOXPROFILE` | Ignore this workspace's saved profile for one launch |
| `--add-dir` | — | Add a read-only project directory for this session |

Grants must exist when prepared (missing grants are dropped; replaced/symlink-redirected
grants fail closed). Home itself cannot be granted, a writable ancestor never
makes home writable, and policies exposing writes to Polly's config are
refused.

Without `private-home`, ordinary home files are readable while home writes
still need explicit grants; credentials, Polly runtime storage, managed
environments, and sibling scratch stay masked in both modes. Automatic skill,
attachment, and linked-worktree gitdir read grants respect denials and
canonical boundaries. Plan mode enforces read-only dispatch even without a
sandbox, scoping draft access solely to `~/.pollytool/plans/`.

### Extra project directories

`polly --sandbox default --add-dir ../shared` (or `/add-dir [path]` in a
session) persists extra read-only project directories on the session and passes
them to children without widening writes. Existing directories are required;
root, home/ancestors, temp dirs, workspace-internal paths, and credential masks
are refused (use `--readpath` for credentials). Live `/add-dir` updates file,
Bash, and shell tools immediately; restart stdio MCP servers with `/tools
restart <server>` to pick up the new base policy.

## Profiles, build setup, and storage

Standing workspace exceptions live in
`~/.pollytool/workspaces/<repo-key>/sandbox.json` (shared by linked worktrees;
regular owned file ≤ 256 KiB; loaded whenever sandboxing is active):

| Command | Purpose |
|---|---|
| `/sandbox-init [notes]` | Activate `sandbox-setup` (≤ 20 iterations, root turn only): prepare isolated build storage (`sandbox_prepare`), diagnose (`sandbox_trial`), propose extra grants (`sandbox_propose`), verify via ordinary Bash, and record commands in `AGENTS.md` |
| `/sandbox [show]` | Show live posture and profile/session-only rules |
| `/sandbox allow read\|write <path>` | Grant host read or write in workspace profile |
| `/sandbox allow env KEY=@cache/name` | Redirect a path-valued var into workspace-owned storage |
| `/sandbox allow passenv NAME [--members]` | Exempt a variable from env filtering (`--members` shares with swarm) |
| `/sandbox forget <num\|path\|NAME\|all>` | Remove profile or session-only rules |
| `/sandbox try [command]` | Run a one-off diagnostic trial and review candidate grants |

Profiles cannot grant root, home, Polly state, sibling scratch, credential
writes, install/executable dirs, startup files, Git config, or other repos.
Credential reads and passed credentials bind to the repo's `origin` (an origin
change requires re-approval). `env` redirects cannot override `HOME`, `PATH`,
temp vars, `POLLYTOOL_*`, code-loading hooks, or credentials.

**Managed storage and cleanup.** Allocations live under platform cache/data
dirs (`pollytool/ws/<repo>/managed/` and `pollytool/environments/<repo>/<checkout>/`,
overridable via absolute `XDG_CACHE_HOME`/`XDG_DATA_HOME`). Worktrees get
separate state/config; only concurrency-safe caches are shared.

| Kind | Lifetime | `/sandbox clean caches` | `/sandbox reset environment` |
|---|---|---|---|
| `@cache/name` | Disposable build/download caches | Clear | Clear |
| `@state/name` | Restorable dependencies & tool state | Keep | Clear |
| `@config/name` | Non-secret configuration | Keep | Keep |

Use `/sandbox storage` to inspect sizes and ownership. Cleanup requires an idle
session, stopped members, and an exclusive storage lease, and never removes
checkout `node_modules`, `.venv`, build outputs, or host installations.

## Credentials and environment

Default read/write masks (resolved through symlinks; explicit deeper grants
appear in `/sandbox` posture). Polly's private runtime root covers the local
`~/.pollytool/accounts/` directory, including temporary files, locks and the
SSH keyring wrapping key. The older `~/.pollytool/auth.json` remains masked.
Unsandboxed commands run with the user's permissions.

| Category | Default masked paths |
|---|---|
| SSH & GPG | `~/.ssh`, `~/.gnupg`, `~/.gpg` |
| Cloud & clusters | `~/.aws`, `~/.azure`, `~/.config/gcloud`, `~/.kube` |
| Package registries | `~/.npmrc`, `~/.pypirc`, `~/.gem/credentials`, `~/.cargo/credentials`, `~/.cargo/credentials.toml` |
| Other & key stores | `~/.docker/config.json`, `~/.config/gh`, `~/.netrc`, `~/.git-credentials`, `~/.codex/auth.json`, `~/.local/share/keyrings`, `~/Library/Keychains` |

**Environment filtering.** Launchers start with an empty environment and inject
filtered variables after containment. Default case-insensitive stripping drops
`POLLYTOOL_*`, `AWS_*`, credential names/suffixes (`_API_KEY`, `_APIKEY`,
`_TOKEN`, `_SECRET`, `_SECRET_KEY`, `_ACCESS_KEY`, `_PASSWORD`, `_PASSPHRASE`,
`_CREDENTIALS`, `_PRIVATE_KEY`), DB vars (`PGPASSWORD`, `PGPASSFILE`,
`MYSQL_PWD`, `REDISCLI_AUTH`, `DATABASE_URL`), and host session/socket vars
(SSH/GPG agents, D-Bus, `DOCKER_HOST`, `CONTAINER_HOST`, `XDG_RUNTIME_DIR`,
`WAYLAND_DISPLAY`, `PULSE_SERVER`). `passEnv` exempts exact names; a non-empty
`allowEnv` passes only those names; `env` applies last (configuration only, not
secrets). Name filtering is heuristic and does not scan arbitrary `.env` files.

## How policies merge

Shell tools and MCP configs may include `"sandbox": true` or a `"sandbox"`
object (boxed registries reject `false`; an unsandboxed launch ignores it):

```json
{ "sandbox": { "allowNetwork": true, "writablePaths": ["~/.cache/fetcher"], "passEnv": ["SERVICE_TOKEN"] } }
```

Supported fields: `allowNetwork`, `privateHome`, `denyDNS`, `writablePaths`,
`readPaths`, `denyPaths`, `denyWritePaths`, `allowEnv`, `passEnv`, `env`,
`allowUnixSockets`, `denyWrite`, `denyHostTemp`.

For Bash and shell tools, policies merge as **base → named layers (sorted,
including workspace profile) → tool declaration**:

- Booleans OR, lists append, `env` overlays by key, and `denyWrite` overrides
  all write grants. The deepest path rule wins (a read grant tied with a denial
  allows reads only; `denyWritePaths` keeps reads).
- Explicit child sandbox policies impose a **restrictive ceiling**: child
  presets and tool `allowEnv` lists intersect rather than widen. Child presets
  cannot escalate to `rex` unless the parent granted it.
- Grants freeze filesystem identities at preparation; `denyPaths` masks
  reevaluate per command (on Linux, a nonexistent denied path outside a private
  root is masked once created for a later command).
- Layer updates rebuild affected tools transactionally without disrupting
  in-flight calls.

| Consumer | Enforcement & workspace-profile layer |
|---|---|
| Bash & shell tools | Native process sandbox; workspace profile applied |
| Built-in Rex tools | In-process socket/net/env checks for direct API; process sandbox for CLI fallbacks (`rex_lua`, `hosts_check`, `-S`) |
| Native file/image tools & `AGENTS.md` | In-process path checks (no symlink follow); profile applied |
| Swarm members | Filtered member profile (`passenv` needs `--members`) |
| Stdio MCP servers | Process sandbox for server lifetime; **base + server declaration only** (no workspace profile) |
| Remote HTTP/SSE MCP & custom Go tools | Outside local sandbox (host/tool must enforce) |
| Shell `--schema` discovery & admin Git | Restricted dedicated policy; no workspace profile |

Session DB, WAL/SHM sidecars, and runtime roots are masked before loading tools
(library hosts supply `swarm.Config.PrivatePaths`).

## Agents and snapshots

### Child-only sandbox policies

`--agent-sandbox <preset>` (`POLLYTOOL_AGENT_SANDBOX` in env/config) sandboxes
children even when the parent is unsandboxed (`--nosandbox` allowed). Parents
may narrow further via `spawn_agent`'s `sandbox` parameter or workflow agent
options (empty, unknown, or `false` errors).

Child policies always **intersect** with the parent and child-default presets —
never restoring denied network, filesystem, socket, or credential access, and
failing closed if the backend is unavailable. `read_only: true` protects the
checkout while keeping scratch writable; the `readonly` preset denies scratch
writes too. Child presets persist across follow-ups and refreshes. Network
denial restricts child tools, not the host's provider API calls.

**Workspace binding.** Each member binds tools, skills (reloaded from its
checkout, never falling back to parent), instructions, and local MCP servers to
its isolated checkout and private scratch (`/private/tmp/polly-<uid>/` on
macOS, `$TMPDIR/polly-<uid>/` elsewhere; `TMPDIR`/`TMP`/`TEMP`,
`POLLYTOOL_OUTPUT_DIR`, and nested `POLLYTOOL_SCRATCH_ROOT` point inside it).
Parent checkouts, sibling workspaces/scratch, and runtime data stay hidden.
Remote MCP requires `contextIndependent: true`. Process groups are killed on
release/shutdown (Unix).

### Swarm snapshot limits

Snapshots capture tracked edits and non-ignored new files via private Git
indexes without touching the parent index, `HEAD`, or branch (Git-backed
research uses snapshots too; only non-Git research reads live files). Capture
rejects conflicted/sparse/split indexes, submodules, LFS/content filters,
unsafe Git routes, and special files. New-file guards: **32 MiB/file**,
**256 MiB total**. Runtime-private paths are excluded before staging. Only the
parent integrates. See [WORKFLOWS.md](WORKFLOWS.md#integrating-editing-results).

## Workspace Git protection

`workspace` keeps discovered Git metadata (including nested repos, submodules,
and linked worktrees) read-only; `workspace+git` / `default` allows Git data
writes while protecting hooks, config, and routing (falling back to whole-tree
protection if protection entries cannot be created; child setup never creates
missing entries). Bare checkouts, symlinked/hard-linked metadata, and unsafe
hook/config layouts are refused. Audits use only trusted system Git (or
validated Homebrew Git on macOS) checked against final writable grants. TUI
change tracking uses private Git indexes under `~/.pollytool/changes/`.

## Platforms, trials, and limits

| Behavior | Linux (`bwrap`) | macOS (`sandbox-exec`) |
|---|---|---|
| Requirements | Trusted `/usr/bin/bwrap` (or root-owned NixOS `/run/current-system/sw/bin/bwrap`) + userns | Trusted `/usr/bin/sandbox-exec` + `/usr/bin/perl` |
| Isolation | Read-only root, mount/PID/IPC/net namespaces, seccomp, dropped caps | Allow-by-default Seatbelt profile on shared host FS/kernel |
| `private-home` | Disposable home tmpfs with grants mounted back (ungranted writes vanish unless `denyWrite`) | Deny reads/writes except grants (ungranted writes denied) |
| Temp storage | Private `/tmp` & `/run` (`denyHostTemp` withholds host grants only) | Shared host temp unless withheld |
| Sockets & IPC | Blocks AF_UNIX/AF_VSOCK/io_uring without socket grants; granted socket enables broader AF_UNIX | Exact socket-path grants; Mach services remain reachable |
| `denyDNS` | Hides default resolver (hardcoded DNS still possible) | Blocks port 53 & system resolver (not all DoH) |

**Observing denials (`/sandbox try`).** Runs a command once under a candidate
policy without changing session state (macOS streams tagged `log stream`
denials verified by canary; Linux `private-home` reports tmpfs writes; Linux
readable-home has no automatic denial list). All proposed grants start
unselected, and successful trials must still be re-verified under the ordinary
saved policy. Inspect active posture via `/sandbox`, per-tool policies via
`/tools list`, and stripped variable *names* via `--debug`. Every model request
receives a non-persisted `<sandbox_context>` summary.

**Limitations:**

- Same-user, shared-kernel containment — not a VM (no CPU, memory, or process
  limits).
- Readable home exposes arbitrary personal files and unrecognized secrets; use
  `private-home` or explicit `--denypath` to narrow it.
- SSH presets do not allow `known_hosts` writes; GPG signing requires external
  or explicit agent setup.
- Running stdio MCP servers keep their launch policy until restarted; remote
  MCP and custom Go tools are outside local containment.
- Detached background processes can escape process-group teardown where the OS
  permits; pipe capture stops draining 1s after exit.
- Frozen grants must be rebuilt after legitimate file replacement; Linux
  nonexistent `denyPaths` outside private roots only mask later commands.
