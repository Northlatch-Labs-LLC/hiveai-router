# Hive installer for Windows — run in PowerShell:
#
#   irm https://releases.weir.social/hiveai-router/install.ps1 | iex
#
# Downloads the release binary for this architecture, verifies the
# SHA256 checksum, and installs to ~\.hiveai\bin (no admin rights).
$ErrorActionPreference = "Stop"

$ReleaseBase = if ($env:HIVEAI_RELEASE_BASE) { $env:HIVEAI_RELEASE_BASE } else { "https://releases.weir.social/hiveai-router" }
$Version = if ($env:HIVEAI_VERSION) { $env:HIVEAI_VERSION } else { "latest" }

$Arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  "ARM64" { "arm64" }
  default { "amd64" }
}

if ($Version -eq "latest") {
  $Version = (Invoke-RestMethod -Uri "$ReleaseBase/latest-version").Trim()
  if (-not $Version) { throw "could not resolve latest version" }
}

$BaseUrl = "$ReleaseBase/download/$Version"
$ZipName = "hiveai-router_$($Version.TrimStart('v'))_windows_$Arch.zip"

Write-Host "-> downloading Hive $Version for windows/$Arch..."
$Tmp = New-Item -ItemType Directory -Force -Path (Join-Path $env:TEMP "hive-install-$(Get-Random)")
Invoke-WebRequest -Uri "$BaseUrl/$ZipName" -OutFile "$Tmp\hive.zip"

Write-Host "-> verifying checksum..."
$Checksums = Invoke-RestMethod -Uri "$BaseUrl/checksums.txt"
$Want = ($Checksums -split "`n" | Where-Object { $_ -match [regex]::Escape($ZipName) }) -split " " | Select-Object -First 1
if (-not $Want) { throw "no checksum entry for $ZipName — refusing to install" }
$Got = (Get-FileHash "$Tmp\hive.zip" -Algorithm SHA256).Hash.ToLower()
if ($Got -ne $Want.ToLower()) { throw "checksum mismatch (want $Want, got $Got)" }

$Dest = Join-Path $env:USERPROFILE ".hive\bin"
New-Item -ItemType Directory -Force -Path $Dest | Out-Null
Expand-Archive -Path "$Tmp\hive.zip" -DestinationPath $Tmp -Force
$Bin = Get-ChildItem -Path $Tmp -Recurse -Filter "hiveai-router.exe" | Select-Object -First 1
if (-not $Bin) { throw "archive did not contain hiveai-router.exe" }
Copy-Item $Bin.FullName (Join-Path $Dest "hiveai-router.exe") -Force
Remove-Item $Tmp -Recurse -Force

Write-Host ""
Write-Host "OK  HiveAI Router $Version installed: $Dest\hiveai-router.exe"
Write-Host ""
Write-Host "  Add to PATH (once):  [Environment]::SetEnvironmentVariable('Path', `$env:Path + ';$Dest', 'User')"
Write-Host "  Then start with:     hive"
Write-Host "  The terminal prints a pairing code; your browser asks for it once."
