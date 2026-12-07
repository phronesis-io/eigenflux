"""Exercise the changed-file gate with the same shell settings as Actions."""
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parents[2]


class WorkflowGateTest(unittest.TestCase):
    def gate(self, filenames, status=0, event="push"):
        workflow = (ROOT / ".github/workflows/release-installer.yml").read_text()
        lines = workflow.split("        run: |\n", 1)[1].splitlines()
        body = []
        for line in lines:
            if line.strip() and not line.startswith("          "):
                break
            body.append(line)
        script = textwrap.dedent("\n".join(body))
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            stub = directory / "git"
            stub.write_text('#!/bin/sh\nif [ -n "$TEST_FILES" ]; then printf "%s\\n" "$TEST_FILES"; fi\nexit "$TEST_STATUS"\n')
            stub.chmod(0o755)
            output = directory / "output"
            output.touch()
            env = dict(os.environ, PATH=f"{temp}:/usr/bin:/bin", RUNNER_TEMP=temp,
                       GITHUB_OUTPUT=str(output), RELEASE_EVENT=event, BEFORE_SHA="1" * 40, AFTER_SHA="2" * 40, TEST_FILES=filenames, TEST_STATUS=str(status))
            result = subprocess.run(["bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script],
                                    env=env, capture_output=True, text=True)
            return result.returncode, output.read_text()

    def test_script_change_publishes_even_after_many_other_files(self):
        files = "\n".join(f"other/file-{i}" for i in range(350)) + "\nstatic/install.sh"
        self.assertEqual(self.gate(files), (0, "installer=true\n"))

    def test_unrelated_changes_do_not_publish(self):
        self.assertEqual(self.gate(""), (0, ""))

    def test_git_failure_does_not_publish(self):
        code, output = self.gate("static/install.sh", 1)
        self.assertNotEqual(code, 0)
        self.assertEqual(output, "")

    def test_manual_retry_uses_current_main_without_a_push_diff(self):
        self.assertEqual(self.gate("", status=1, event="workflow_dispatch"), (0, "installer=true\n"))

    def test_only_changed_release_jobs_enter_concurrency(self):
        workflow = (ROOT / ".github/workflows/release-installer.yml").read_text()
        self.assertNotRegex(workflow, r"(?m)^concurrency:")
        gate, release = workflow.split("  release-installer:\n", 1)
        self.assertIn("  check-installer:\n", gate)
        self.assertNotIn("pull_request_target:", workflow)
        self.assertIn("  push:\n    branches: [main]", workflow)
        self.assertIn("  workflow_dispatch:", workflow)
        self.assertIn('git diff --name-only "$BEFORE_SHA" "$AFTER_SHA" -- static/install.sh .github/workflows/release-installer.yml', gate)
        self.assertNotIn("concurrency:", gate)
        self.assertIn("installer: ${{ steps.changed.outputs.installer }}", gate)
        self.assertIn("    needs: check-installer\n", release)
        self.assertIn("    if: needs.check-installer.outputs.installer == 'true'\n", release)
        self.assertIn("    concurrency:\n      group: release-installer\n      cancel-in-progress: false", release)

    def test_locked_replacement_requires_published_cli(self):
        workflow = (ROOT / ".github/workflows/release-installer.yml").read_text()
        gate = workflow.split("      - name: Require a CLI with locked installation replacement\n", 1)[1].split("      - name:", 1)[0]
        code = textwrap.dedent(gate.split("<<'PY'\n", 1)[1].split("          PY", 1)[0])
        for version, accepted in (("0.6.3", False), ("0.6.4", True), ("0.6.5", True), ("invalid", False)):
            with self.subTest(version=version):
                result = subprocess.run(["python3", "-", version], input=code, text=True, capture_output=True)
                self.assertEqual(result.returncode == 0, accepted)
        self.assertLess(workflow.index("Require a CLI with locked installation replacement"), workflow.index("Publish and verify install.sh"))
