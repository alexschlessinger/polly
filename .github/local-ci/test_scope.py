import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import scope


class ScopeTests(unittest.TestCase):
    def select(self, *paths, head="f" * 40):
        return scope.select(paths, head, lambda: {"sessions", "tools/sandbox"})

    def test_subset_only_for_unrelated_ui_outside_mac_dependencies(self):
        path = "cmd/polly/internal/tui/dialog.go"
        self.assertEqual(self.select(path, "docs/CLI.md"), (False, "none", "1"))
        self.assertEqual(self.select(path, head="e" * 40), (False, "none", "0"))
        self.assertEqual(scope.select([path], "f" * 40, lambda: {"cmd/polly/internal/tui"}),
                         (True, "none", ""))
        self.assertTrue(scope.select([path], "f" * 40, set)[0])

    def test_platform_and_ambiguous_changes_keep_mac(self):
        for path in ("cmd/polly/state_darwin.go", "cmd/polly/sandbox.go", "cmd/polly/internal/tui/testdata/input",
                     "cmd/polly/internal/engine/host.go", "other.go"):
            with self.subTest(path=path):
                self.assertTrue(self.select(path)[0])
        self.assertEqual(self.select(), (True, "all", ""))

    def test_sensitive_changes_add_only_affected_race_packages(self):
        self.assertEqual(self.select("swarm/workspace.go", "sessions/store.go", "sessions/cleanup.go"),
                         (True, "./sessions ./swarm", ""))
        self.assertEqual(self.select("tools/sandbox/exec.go"), (True, "./swarm ./tools", ""))
        self.assertEqual(self.select("llm/codex/adapter.go"), (True, "./llm ./llm/codex", ""))
        self.assertEqual(self.select("sessions/x.go\n-args"), (True, "./sessions", ""))

    def test_race_command_uses_only_selected_packages_or_full_list(self):
        script = Path(__file__).resolve().parents[1] / "ci.sh"
        with tempfile.TemporaryDirectory() as directory:
            go = Path(directory, "go")
            go.write_text('#!/bin/sh\necho "$CGO_ENABLED $*"\n')
            go.chmod(0o700)
            env = dict(os.environ, PATH=directory + os.pathsep + os.environ["PATH"])
            env.pop("POLLYTOOL_RACE_PACKAGES", None)

            def command():
                return subprocess.check_output([script, "race"], text=True, env=env).strip()

            full = command()
            self.assertIn("./swarm", full)
            self.assertIn("./llm/codex", full)
            env["POLLYTOOL_RACE_PACKAGES"] = "all"
            self.assertEqual(command(), full)
            env["POLLYTOOL_RACE_PACKAGES"] = scope.race_targets(["sessions/store.go", "swarm/agent.go"])
            self.assertEqual(command(), "1 test -race ./sessions ./swarm")

    def test_ci_changes_and_audits_run_everything(self):
        for path in ("go.mod", ".github/ci.sh", "go.sum"):
            self.assertEqual(self.select("cmd/polly/main.go", path), (True, "all", ""))
        for sha in ("0" * 40, "", "bogus"):
            self.assertEqual(self.select("cmd/polly/main.go", head=sha), (True, "all", ""))

    @patch.dict(os.environ, GITHUB_EVENT_NAME="pull_request", PR_BASE="base", PR_HEAD="f" * 40)
    @patch("scope.subprocess.check_output")
    def test_missing_dependencies_or_wrong_merge_run_everything(self, git):
        git.side_effect = ["base\nwrong\n", "base\n" + "f" * 40 + "\n",
                           b"cmd/polly/main.go\0", subprocess.CalledProcessError(1, "go list")]
        self.assertEqual(scope.plan(), (True, "all", ""))
        self.assertEqual(scope.plan(), (True, "all", ""))

    def test_non_pr_runs_everything(self):
        for event in ("workflow_dispatch", "push"):
            with patch.dict(os.environ, GITHUB_EVENT_NAME=event):
                self.assertEqual(scope.plan(), (True, "all", ""))
