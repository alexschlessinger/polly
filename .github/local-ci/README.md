# Local CI

Run Polly’s Linux checks in Docker from a local checkout. Windows is cross-compiled.

## Run checks locally

From a checkout with Docker running:

```bash
.github/local-ci/linux.sh all
.github/local-ci/linux.sh test HEAD
```

This builds the pinned image and tests the selected **committed revision**.
Uncommitted edits are excluded. It works on Linux/macOS with ARM64 or amd64 Docker;
no Tart or GitHub credentials are needed.

Source arrives through `git archive` on stdin. The test container has no host
mounts, Docker socket, or external network. Dependencies and warmed compile caches
are baked into the image; each job runs its own tests and cannot update the image.

Both platforms call [`.github/ci.sh`](../ci.sh), which also runs in a prepared shell:

| Argument | Checks |
|---|---|
| `test` | Python local CI harness tests, CGO-free build, vet, full Go suite with required sandbox tests |
| `test-macos` | Sandbox, scratch, Rex, control, and engine sandbox tests with the macOS sandbox required |
| `race` | Race checks for tools, sessions, CLI, LLM, subagent, swarm, workflow, and worktree packages |
| `cross` | CGO-free CLI builds for Linux/macOS amd64/arm64 and Windows amd64 |
| `warm` | Compile-only pass that fills the caches the other modes read; the Docker image build runs it |
| `all` | `test`, `race`, and `cross`, stopping on failure |

Linux runs the full `test` suite and macOS runs `test-macos`, including in the
Tart VM. The workflow runs `race` for about one run in five (run ids ending in 0 or 5)
and on every manual dispatch; `ci.sh all` always includes it.

The maintainers’ Tart and Docker runner provisioning lives in the private [deploy-linksnaps repository](https://github.com/pkdindustries/deploy-linksnaps/tree/main/ci/runners/polly).
