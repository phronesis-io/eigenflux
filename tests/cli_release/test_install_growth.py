"""Execute installer diagnostic hooks without installing or contacting services."""
import json
import pathlib
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


class GrowthExecutionTests(unittest.TestCase):
    def run_installer_exit(self, exit_code, network_fails=False):
        source = (ROOT / "static/install.sh").read_text()
        hooks = source.split("growth_execution_report() {", 1)[1].split("# ── Main", 1)[0]
        hooks = "growth_execution_report() {" + hooks
        with tempfile.TemporaryDirectory() as directory:
            output = pathlib.Path(directory) / "reports.jsonl"
            fake_curl = '''curl() {
  while [ "$#" -gt 0 ]; do
    if [ "$1" = -d ]; then shift; printf '%%s\\n' "$1" >> "$GROWTH_FIXTURE_REPORTS"; fi
    shift
  done
  return %d
}
''' % (22 if network_fails else 0)
            script = "set -e\n" + fake_curl + hooks + '''
INSTALL_REF=EF-Abcd1234
INVOKING_HOST=codex
EIGENFLUX_API_URL=http://127.0.0.1:1
growth_execution_start
GROWTH_STAGE=skills
exit %d
''' % exit_code
            result = subprocess.run(["sh", "-c", script], env={"PATH": "/usr/bin:/bin", "GROWTH_FIXTURE_REPORTS": str(output)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, exit_code, result.stderr)
            events = [json.loads(line) for line in output.read_text().splitlines()]
            self.assertEqual(len(events), 2)
            self.assertEqual(events[0]["phase"], "start")
            self.assertEqual(events[0]["execution_id"], events[1]["execution_id"])
            self.assertEqual(events[1]["result"], "success" if exit_code == 0 else "failure")
            self.assertEqual(events[1]["error_code"], str(exit_code))
            self.assertEqual(events[1]["failure_stage"], "skills" if exit_code else "")
            self.assertNotIn("email", json.dumps(events))
            return events[0]["execution_id"]

    def test_success_failure_and_reporting_outage_preserve_exit_status(self):
        first = self.run_installer_exit(0)
        second = self.run_installer_exit(7)
        self.run_installer_exit(0, network_fails=True)
        self.run_installer_exit(9, network_fails=True)
        self.assertNotEqual(first, second)


if __name__ == "__main__":
    unittest.main()
