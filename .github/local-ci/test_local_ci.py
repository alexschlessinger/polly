import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


class EntrypointTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        runner = root / "actions-runner"
        runner.mkdir()
        script = runner / "run.sh"
        script.write_text('#!/bin/bash\n[[ "$1" == --jitconfig && "$2" == fixture ]] || exit 2\necho started\n')
        script.chmod(0o700)
        self.env = dict(os.environ, HOME=str(root), POLLY_CI_CONFIG_TIMEOUT="1")
        self.command = ["/bin/bash", str(Path(__file__).with_name("entrypoint.sh")), "runner"]

    def test_missing_config_with_open_stdin_exits_instead_of_hanging(self):
        with subprocess.Popen(self.command, env=self.env, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as process:
            try:
                self.assertEqual(process.wait(timeout=5), 1)
                _, error = process.communicate()
            finally:
                if process.poll() is None:
                    process.kill()
            self.assertIn("configuration missing or timed out", error)

    def test_empty_config_fails_and_valid_config_starts_runner(self):
        for config, expected in [("", 1), ("\n", 1), ("fixture\n", 0)]:
            result = subprocess.run(self.command, env=self.env, input=config,
                                    capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, expected, result.stderr)
            if expected == 0:
                self.assertEqual(result.stdout.strip(), "started")


CROSS_TARGETS = {("linux", "amd64"), ("linux", "arm64"), ("darwin", "amd64"), ("darwin", "arm64"), ("windows", "amd64")}


def cross_targets(calls):
    return {(call["env"]["GOOS"], call["env"]["GOARCH"]) for call in calls if call["env"]["GOOS"]}


class CommandTests(unittest.TestCase):
    def run_ci(self, mode):
        """Run ci.sh with a probe in place of go and return the recorded go invocations."""
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / ".github/local-ci").mkdir(parents=True)
            (root / ".github/local-ci/test_fixture.py").write_text(
                "import unittest\nclass Fixture(unittest.TestCase):\n def test_fixture(self): pass\n")
            script = root / ".github/ci.sh"
            shutil.copyfile(Path(__file__).parents[1] / "ci.sh", script)
            script.chmod(0o700)
            (root / "bin").mkdir()
            go = root / "bin/go"
            go.write_text(f"#!{sys.executable}\n" +
                          "import json,os,sys\n" +
                          "with open(os.environ['CI_PROBE_LOG'],'a') as out:\n" +
                          " out.write(json.dumps({'args':sys.argv[1:],'env':{k:os.getenv(k) for k in ['CGO_ENABLED','GOOS','GOARCH','POLLYTOOL_REQUIRE_SANDBOX_TESTS']}})+'\\n')\n")
            go.chmod(0o700)
            logfile = root / "calls.jsonl"
            env = dict(os.environ, PATH=str(root / "bin") + os.pathsep + os.environ["PATH"], CI_PROBE_LOG=str(logfile))
            subprocess.run([str(script), mode], env=env, check=True, capture_output=True, text=True)
            calls = [json.loads(line) for line in logfile.read_text().splitlines()]
        for call in calls:
            if "-o" in call["args"]:
                output = Path(call["args"][call["args"].index("-o") + 1])
                self.assertFalse(output.parent.exists(), "cross-build temporary directory leaked")
        return calls

    def test_all_runs_sandbox_suite_once_then_race_and_every_cross_target(self):
        calls = self.run_ci("all")
        self.assertEqual(len(calls), 9)
        [suite] = [call for call in calls if call["args"] == ["test", "./..."]]
        self.assertEqual(suite["env"]["POLLYTOOL_REQUIRE_SANDBOX_TESTS"], "1")
        self.assertEqual(suite["env"]["CGO_ENABLED"], "0")
        [race] = [call for call in calls if "-race" in call["args"]]
        self.assertEqual(race["env"]["CGO_ENABLED"], "1")
        self.assertLess(calls.index(suite), calls.index(race))
        self.assertEqual(cross_targets(calls), CROSS_TARGETS)

    def test_warm_compiles_every_mode_without_running_tests(self):
        calls = self.run_ci("warm")
        tests = [call for call in calls if call["args"][0] == "test"]
        self.assertEqual(len(tests), 2)
        for call in tests:
            self.assertEqual(call["args"][call["args"].index("-run") + 1], "^$")
        [race] = [call for call in tests if "-race" in call["args"]]
        self.assertEqual(race["env"]["CGO_ENABLED"], "1")
        self.assertEqual(cross_targets(calls), CROSS_TARGETS)


if __name__ == "__main__":
    unittest.main()
