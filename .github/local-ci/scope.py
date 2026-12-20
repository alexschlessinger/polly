"""Keep native Mac checks whenever a change can reach a tested package."""

import os
from pathlib import Path
import re
import subprocess


CLI_DIRS = {"cmd/polly", "cmd/polly/internal/panes", "cmd/polly/internal/tui"}
PLATFORM = re.compile(r"darwin|linux|windows|unix|_other|arm64|amd64|sandbox|platform|syscall|worktree|workflow")
RACE_PATHS = ("sessions/", "swarm/", "workflow/", "worktree/", "subagent/", "tools/",
              "internal/scratch/", "control/", "llm/", "cmd/polly/internal/engine/",
              ".github/", "go.mod", "go.sum")


def mac_packages():
    # Use the same package list as test-macos, including its test dependencies.
    output = subprocess.check_output([".github/ci.sh", "mac-deps"], text=True)
    root = Path.cwd()
    return {str(Path(line).relative_to(root)) for line in output.splitlines() if line}


def select(paths, head, dependencies=mac_packages):
    """Return whether to run macOS, whether to check races and the optional fixture half."""
    if not paths or not re.fullmatch("[a-f0-9]{40}", head):
        return True, True, ""
    if int(head[:8], 16) * 5 < 2**32:
        return True, True, ""
    race = any(path.startswith(RACE_PATHS) for path in paths)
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
        return True, True, ""
    try:
        base, head = os.environ["PR_BASE"], os.environ["PR_HEAD"]
        parents = subprocess.check_output(["git", "rev-parse", "HEAD^1", "HEAD^2"], text=True)
        if parents.splitlines() != [base, head]:
            return True, True, ""
        files = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", "HEAD^1", "HEAD", "--"])
        return select([os.fsdecode(name) for name in files.split(b"\0") if name], head)
    except (KeyError, OSError, ValueError, subprocess.CalledProcessError):
        return True, True, ""


if __name__ == "__main__":
    mac, race, subset = plan()
    print("macOS", mac, "race", race, "checkout scenarios", subset or "all")
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print("mac=" + str(mac).lower(), file=output)
        print("race=" + str(race).lower(), file=output)
        print("subset=" + subset, file=output)
