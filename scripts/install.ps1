# Bootstrap only; installation is implemented in Go.
param(
    [string]$Version = 'latest',
    [string]$Repo = 'zengzhifei/gbin',
    [string]$ProfilePath = $PROFILE,
    [switch]$DryRun
)
$ErrorActionPreference = 'Stop'
$arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
if ($arch -eq 'x64') { $arch = 'amd64' }
if ($arch -notin @('amd64', 'arm64')) { throw "Unsupported architecture: $arch" }
$base = if ($Version -eq 'latest') { "https://github.com/$Repo/releases/latest/download" } else { "https://github.com/$Repo/releases/download/$Version" }
$tmp = Join-Path ([IO.Path]::GetTempPath()) ('gbin-' + [guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $manifestPath = Join-Path $tmp 'checksums.txt'
    Invoke-WebRequest "$base/checksums.txt" -UseBasicParsing -OutFile $manifestPath
    $manifest = Get-Content -Raw $manifestPath
    $lines = @($manifest -split "`n" | Where-Object { $_ -match "^[a-fA-F0-9]{64}\s+gbin_[^/\\]+_windows_$arch\.zip\s*$" })
    if ($lines.Count -ne 1) { throw 'Platform archive missing or ambiguous in checksums.txt' }
    $parts = $lines[0].Trim() -split '\s+'
    $expected, $archive = $parts[0], $parts[1]
    if ($archive.Contains('..')) { throw 'Invalid archive name' }
    $download = Join-Path $tmp $archive
    Invoke-WebRequest "$base/$archive" -UseBasicParsing -OutFile $download
    if ((Get-FileHash -Algorithm SHA256 $download).Hash -ne $expected) { throw 'SHA256 verification failed' }
    Expand-Archive $download -DestinationPath $tmp
    $exe = Join-Path (Join-Path $tmp ([IO.Path]::GetFileNameWithoutExtension($archive))) 'gbin.exe'
    $installArgs = @('install', '--shell', 'powershell', '--profile', $ProfilePath)
    if ($DryRun) { $installArgs += '--dry-run' }
    & $exe @installArgs
    if ($LASTEXITCODE -ne 0) { throw "gbin install failed ($LASTEXITCODE)" }
} finally {
    Remove-Item -Recurse -Force $tmp
}
