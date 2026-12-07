"""Exercise actual PowerShell execution reporting against a loopback collector."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[2]
SHELLS = [shell for shell in ('powershell', 'pwsh') if shutil.which(shell)]
if os.environ.get('EIGENFLUX_TEST_PWSH'):
    SHELLS = [os.environ['EIGENFLUX_TEST_PWSH']]


@unittest.skipUnless(SHELLS, 'requires a PowerShell interpreter')
class WindowsGrowthTests(unittest.TestCase):
    def exercise(self, shell, failure=False, outage=False):
        events = []

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                events.append(json.loads(self.rfile.read(int(self.headers['Content-Length']))))
                self.send_response(503 if outage else 202)
                self.end_headers()
                self.wfile.write(b'{"code":0}')

            def log_message(self, *_args):
                pass

        server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        source = (ROOT / 'static/install.ps1').read_text(encoding='utf-8')
        marker = '# ── Main ──────────────────────────────────────────────────────'
        prefix, main = source.split(marker, 1)
        mocks = '''
function Invoke-GrowthFixtureCli { $global:LASTEXITCODE = 0 }
function Install-Cli { $script:installedCliPath = 'Invoke-GrowthFixtureCli' }
function Migrate-Config { }
function Save-InstallReferral { }
function Report-InstallAttribution { }
function Install-Skills { if ($env:GROWTH_FIXTURE_FAIL -eq '1') { throw 'fixture failure' } }
function Setup-Agents { }
function Setup-Notifications { }
function Get-InvokingHost { return 'codex' }
function Resolve-EigenfluxHome { return 'growth-fixture' }
'''
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'growth-fixture.ps1'
            path.write_text(prefix + mocks + marker + main, encoding='utf-8-sig')
            env = dict(os.environ, GROWTH_FIXTURE_FAIL='1' if failure else '0')
            result = subprocess.run([shell, '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', str(path), '-Ref', 'EF-Abcd1234', '-Endpoint', f'http://127.0.0.1:{server.server_port}', '-Method', 'agent'], env=env, capture_output=True, text=True, timeout=30)
        self.assertEqual(result.returncode == 0, not failure, result.stdout + result.stderr)
        self.assertEqual(len(events), 2, result.stdout + result.stderr)
        self.assertEqual(events[0]['phase'], 'start')
        self.assertEqual(events[0]['execution_id'], events[1]['execution_id'])
        self.assertEqual(events[1]['result'], 'failure' if failure else 'success')
        self.assertEqual(events[1]['install_method'], 'agent')
        self.assertEqual(events[1]['actual_agent_type'], 'codex')
        self.assertEqual(events[1]['os'], 'windows')
        self.assertEqual(events[1]['failure_stage'], 'skills' if failure else '')
        self.assertGreaterEqual(events[1]['duration_ms'], 0)
        self.assertNotIn('fixture failure', json.dumps(events))

    def test_success_failure_and_telemetry_outage_on_available_shells(self):
        for shell in SHELLS:
            for failure, outage in ((False, False), (True, False), (False, True), (True, True)):
                with self.subTest(shell=shell, failure=failure, outage=outage):
                    self.exercise(shell, failure, outage)


if __name__ == '__main__':
    unittest.main()
