"""Exercise PowerShell stable-channel fallback without installing software."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]


def installer_version_function():
    source = (ROOT / 'static/install.ps1').read_text(encoding='utf-8')
    start = source.index('function Get-LatestCliVersion {')
    return source[start:source.index('\n}', start) + 2]


class WindowsReleaseLane(unittest.TestCase):
    def test_manual_download_uses_installer_version_channel(self):
        guide = (ROOT / 'docs/dev/cli-release.md').read_text(encoding='utf-8')
        section = guide.split('## Windows downloads and verification', 1)[1]
        example = section.split('```powershell', 1)[1].split('```', 1)[0]
        # Keep the example on the same resolver tested below, even on hosts without PowerShell.
        self.assertIn(installer_version_function(), example)
        self.assertIn('$version = Get-LatestCliVersion', example)

    def test_version_channel_fallback_is_404_only(self):
        shell = shutil.which('powershell') or shutil.which('pwsh')
        if not shell:
            self.skipTest('PowerShell required')
        fixture = installer_version_function() + '''
class ReleaseLaneHttpException : System.Exception {
 [object]$Response
 ReleaseLaneHttpException([int]$code) : base('HTTP failure') {
  $this.Response = [pscustomobject]@{StatusCode=$code}
 }
}
$script:calls = @()
function Invoke-RestMethod {
 param($Uri, $TimeoutSec)
 $script:calls += $Uri
 if ($Uri -like '*/cli/v2/latest/version.txt') {
  switch ($env:MODE) {
   ok { return '1.0.6' }
   malformed { return '<html>' }
   network_error { throw 'network error' }
   default {
    $code = if ($env:MODE -eq 'absent') { 404 } else { 503 }
    throw [ReleaseLaneHttpException]::new($code)
   }
  }
 }
 return '1.0.5'
}
$CdnUrl = 'https://cdn.invalid'
try { $value=Get-LatestCliVersion; Write-Output "VALUE=$value" } catch { Write-Output 'FAILED' }
Write-Output "CALLS=$($script:calls.Count)"
'''
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'fixture.ps1'
            path.write_text(fixture, encoding='utf-8-sig')
            for mode, expected, count in [('ok', '1.0.6', 1), ('absent', '1.0.5', 2),
                                          ('server_error', None, 1), ('network_error', None, 1), ('malformed', None, 1)]:
                with self.subTest(mode=mode):
                    result=subprocess.run([shell,'-NoProfile','-File',str(path)],env=dict(os.environ,MODE=mode),capture_output=True,text=True)
                    self.assertEqual(result.returncode,0,result.stderr)
                    self.assertIn(f'CALLS={count}',result.stdout)
                    self.assertIn(f'VALUE={expected}' if expected else 'FAILED',result.stdout)
