import os
from pathlib import Path
import shutil
import subprocess
import unittest

STATIC = Path(__file__).resolve().parents[2] / 'static'
MIRROR = 'https://www.eigenflux.net/media/eigenflux'


class InstallerMirror(unittest.TestCase):
    @unittest.skipUnless(shutil.which('sh'), 'requires sh')
    def test_shell_switch_once(self):
        script = (STATIC / 'install.sh').read_text().split('# ── Main ─')[0]
        for custom in ('', 'https://custom.invalid'):
            result = subprocess.check_output(['sh', '-c', script + '''
if use_backup_cdn; then echo switched; fi
if use_backup_cdn; then exit 1; fi
echo "$EIGENFLUX_CDN_URL"
'''], env=dict(os.environ, EIGENFLUX_CDN_URL=custom), text=True)
            self.assertEqual(result.strip(), custom or 'switched\n' + MIRROR)

    @unittest.skipUnless(shutil.which('pwsh'), 'requires PowerShell')
    def test_windows_version_and_binary_failures(self):
        script = (STATIC / 'install.ps1').read_text().split('    $userPath =')[0]
        for stage in ('version', 'binary'):
            subprocess.run(['pwsh', '-NoProfile', '-NonInteractive', '-Command', script + '''
}
function Invoke-RestMethod {
    param($Uri, $TimeoutSec)
    if ($env:FAIL_STAGE -eq 'version' -and $Uri -like '*cdn.eigenflux.ai*') { throw 'offline' }
    return '1.2.3'
}
function Download-WithRetry {
    param($Url, $Destination, $Sha256Url, [switch]$CliInstallation, $MaxRetries)
    if ($Url -like '*cdn.eigenflux.ai*') { throw 'offline' }
    if ($Url -notlike "$env:MIRROR/cli/1.2.3/eigenflux-windows-*.exe" -or $Sha256Url -ne "$Url.sha256") { throw $Url }
    $script:passed = $true
}
Install-Cli
if (-not $script:passed -or $env:EIGENFLUX_CDN_URL -ne $env:MIRROR) { exit 1 }
'''],
                           env=dict(os.environ, EIGENFLUX_CDN_URL='', LOCALAPPDATA='.', MIRROR=MIRROR,
                                    EIGENFLUX_INSTALL_DIR='.', FAIL_STAGE=stage), check=True)
