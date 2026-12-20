"""Keep native Mac checks whenever a change can reach a tested package."""

import os
from pathlib import Path
import re
import subprocess


CLI_DIRS = {"cmd/polly", "cmd/polly/internal/panes", "cmd/polly/internal/tui"}
PLATFORM = re.compile(r"darwin|linux|windows|unix|_other|arm64|amd64|sandbox|platform|syscall|worktree|workflow")
# Choose only from fixed package names. Local, audit and main runs keep
# ci.sh's full race list, including packages without a targeted trigger.
RACE_TARGETS = {
    "sessions/": ("./sessions",),
    "swarm/": ("./swarm",),
    "workflow/": ("./workflow",),
    "worktree/": ("./worktree",),
    "subagent/": ("./subagent",),
    "tools/": ("./tools",),
    "tools/sandbox/": ("./swarm",),
    "internal/scratch/": ("./tools", "./swarm"),
    "control/": ("./cmd/polly/internal/engine",),
    "llm/": ("./llm",),
    "llm/codex/": ("./llm/codex",),
    "cmd/polly/internal/engine/": ("./cmd/polly/internal/engine",),
}


def race_targets(paths):
    if any(path.startswith((".github/", "go.mod", "go.sum")) for path in paths):
        return "all"
    packages = {pkg for path in paths for prefix, targets in RACE_TARGETS.items()
                if path.startswith(prefix) for pkg in targets}
    return " ".join(sorted(packages)) or "none"


def mac_packages():
    # Use the same package list as test-macos, including its test dependencies.
    output = subprocess.check_output([".github/ci.sh", "mac-deps"], text=True)
    root = Path.cwd()
    return {str(Path(line).relative_to(root)) for line in output.splitlines() if line}


def select(paths, head, dependencies=mac_packages):
    """Return whether to run macOS, the race targets and the optional fixture half."""
    if not paths or not re.fullmatch("[a-f0-9]{40}", head):
        return True, "all", ""
    if int(head[:8], 16) * 5 < 2**32:
        return True, "all", ""
    race = race_targets(paths)
    sources = [path for path in paths if not (path.startswith("docs/") and path.endswith(".md"))]
    if not sources or any(not path.endswith(".go") or str(Path(path).parent) not in CLI_DIRS
                          or PLATFORM.search(path) for path in sources):
        return True, race, ""
    packages = dependencies()
    if not packages or any(str(Path(path).parent) in packages for path in sources):
        return True, race, ""
    # Alternate the complementary halves of the checkout fixture by revision.
    return False, race, str(int(head[-1], 16) % 2)


def plan():
    if os.getenv("GITHUB_EVENT_NAME") != "pull_request":
        return True, "all", ""
    try:
        base, head = os.environ["PR_BASE"], os.environ["PR_HEAD"]
        parents = subprocess.check_output(["git", "rev-parse", "HEAD^1", "HEAD^2"], text=True)
        if parents.splitlines() != [base, head]:
            return True, "all", ""
        files = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", "HEAD^1", "HEAD", "--"])
        return select([os.fsdecode(name) for name in files.split(b"\0") if name], head)
    except (KeyError, OSError, ValueError, subprocess.CalledProcessError):
        return True, "all", ""


if __name__ == "__main__":
    mac, race, subset = plan()
    print("macOS", mac, "race", race, "checkout scenarios", subset or "all")
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print("mac=" + str(mac).lower(), file=output)
        print("race=" + race, file=output)
        print("subset=" + subset, file=output)
