param(
  [Parameter(Mandatory=$true)][string]$ReleaseDir,
  [Parameter(Mandatory=$true)][string]$ArchiveFile
)
$ErrorActionPreference = "Stop"
$SumsPath = Join-Path $ReleaseDir "SHA256SUMS"
if (-not (Test-Path $SumsPath)) { throw "Missing SHA256SUMS in $ReleaseDir" }

$TargetName = Split-Path $ArchiveFile -Leaf
$ActualHash = (Get-FileHash -Algorithm SHA256 -Path $ArchiveFile).Hash.ToLowerInvariant()
$Matched = $false
foreach ($line in Get-Content $SumsPath) {
  if ($line -match "^([0-9a-fA-F]{64})\s+\*?(.+)$") {
    $h = $Matches[1].ToLowerInvariant()
    $f = $Matches[2].Trim()
    if ($f -eq $TargetName) {
      if ($h -ne $ActualHash) { throw "SHA256 mismatch for $TargetName ($ActualHash != $h)" }
      $Matched = $true
    }
  }
}
if (-not $Matched) { throw "Archive $TargetName not listed in SHA256SUMS" }
Write-Host "PASS: verified SHA-256 for $TargetName"
