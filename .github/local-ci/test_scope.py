import os
import subprocess
import unittest
from unittest.mock import patch

import scope


class ScopeTests(unittest.TestCase):
    def select(self, *paths, head="f" * 40):
        return scope.select(paths, head, lambda: {"sessions", "tools/sandbox"})

    def test_subset_only_for_unrelated_ui_outside_mac_dependencies(self):
        path = "cmd/polly/internal/tui/dialog.go"
        self.assertEqual(self.select(path, "docs/CLI.md"), (False, False, "1"))
        self.assertEqual(self.select(path, head="e" * 40), (False, False, "0"))
        self.assertEqual(scope.select([path], "f" * 40, lambda: {"cmd/polly/internal/tui"}),
                         (True, False, ""))
        self.assertTrue(scope.select([path], "f" * 40, set)[0])

    def test_platform_and_ambiguous_changes_keep_mac(self):
        for path in ("cmd/polly/state_darwin.go", "cmd/polly/sandbox.go", "cmd/polly/internal/tui/testdata/input",
                     "cmd/polly/internal/engine/host.go", "other.go"):
            with self.subTest(path=path):
                self.assertTrue(self.select(path)[0])
        self.assertEqual(self.select(), (True, True, ""))

    def test_sensitive_changes_and_audits_run_everything(self):
        for path in ("swarm/workspace.go", "go.mod", ".github/ci.sh", "sessions/session.go", "tools/sandbox/exec.go"):
            self.assertEqual(self.select("cmd/polly/main.go", path), (True, True, ""))
        for sha in ("0" * 40, "", "bogus"):
            self.assertEqual(self.select("cmd/polly/main.go", head=sha), (True, True, ""))

    @patch.dict(os.environ, GITHUB_EVENT_NAME="pull_request", PR_BASE="base", PR_HEAD="f" * 40)
    @patch("scope.subprocess.check_output")
    def test_missing_dependencies_or_wrong_merge_run_everything(self, git):
        git.side_effect = ["base\nwrong\n", "base\n" + "f" * 40 + "\n",
                           b"cmd/polly/main.go\0", subprocess.CalledProcessError(1, "go list")]
        self.assertEqual(scope.plan(), (True, True, ""))
        self.assertEqual(scope.plan(), (True, True, ""))

    def test_non_pr_runs_everything(self):
        for event in ("workflow_dispatch", "push"):
            with patch.dict(os.environ, GITHUB_EVENT_NAME=event):
                self.assertEqual(scope.plan(), (True, True, ""))
