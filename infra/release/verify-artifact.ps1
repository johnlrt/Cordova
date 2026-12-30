param(
  [Parameter(Mandatory=$true)][string]$ReleaseDir,
  [Parameter(Mandatory=$true)][string]$ArchiveFile,
  [string]$PublicKeyPath = "",
  [switch]$AllowNoTlog
)
$ErrorActionPreference = "Stop"
$SumsPath = Join-Path $ReleaseDir "SHA256SUMS"
$SigPath = Join-Path $ReleaseDir "SHA256SUMS.sig"
if (-not (Test-Path $SumsPath)) { throw "Missing SHA256SUMS in $ReleaseDir" }
if (-not (Test-Path $SigPath)) { throw "Missing required signature SHA256SUMS.sig in $ReleaseDir" }

$CosignKey = $env:COSIGN_PUBKEY
$PemKey = if ($PublicKeyPath) { $PublicKeyPath } else { $env:RELEASE_PUBKEY_PEM }
$BundlePath = Join-Path $ReleaseDir "SHA256SUMS.bundle"
if ($CosignKey -and (Get-Command cosign -ErrorAction SilentlyContinue)) {
  if (Test-Path $BundlePath) {
    & cosign verify-blob --key $CosignKey --bundle $BundlePath $SumsPath
  } elseif ($AllowNoTlog) {
    & cosign verify-blob --key $CosignKey --insecure-ignore-tlog --signature $SigPath $SumsPath
  } else {
    throw "Missing required transparency-log bundle $BundlePath (pass -AllowNoTlog to explicitly skip tlog verification)"
  }
  if ($LASTEXITCODE -ne 0) { throw "cosign signature verification failed for $SumsPath" }
} elseif ($PemKey -and (Test-Path $PemKey) -and (Get-Command openssl -ErrorAction SilentlyContinue)) {
  $KeyText = (& openssl pkey -pubin -in $PemKey -text -noout 2>$null) | Out-String
  if ($KeyText -match "(?i)ed25519") {
    & openssl pkeyutl -verify -rawin -pubin -inkey $PemKey -sigfile $SigPath -in $SumsPath
  } else {
    & openssl dgst -sha256 -verify $PemKey -signature $SigPath $SumsPath
  }
  if ($LASTEXITCODE -ne 0) { throw "openssl signature verification failed for $SumsPath" }
} else {
  throw "Signature verification required (provide COSIGN_PUBKEY+cosign or -PublicKeyPath/RELEASE_PUBKEY_PEM+openssl)"
}

$TargetName = Split-Path $ArchiveFile -Leaf
$TargetPath = $ArchiveFile
if (-not (Test-Path $TargetPath)) {
  $FallbackPath = Join-Path $ReleaseDir $TargetName
  if (Test-Path $FallbackPath) {
    $TargetPath = $FallbackPath
  } else {
    throw "Missing archive $ArchiveFile (also checked $FallbackPath)"
  }
}
$ActualHash = (Get-FileHash -Algorithm SHA256 -Path $TargetPath).Hash.ToLowerInvariant()
$MatchesFound = 0
foreach ($line in Get-Content $SumsPath) {
  if ($line -match "^([0-9a-fA-F]{64})\s+\*?(.+)$") {
    $h = $Matches[1].ToLowerInvariant()
    $f = $Matches[2].Trim()
    if ($f -eq $TargetName) {
      if ($h -ne $ActualHash) { throw "SHA256 mismatch for $TargetName ($ActualHash != $h)" }
      $MatchesFound++
    }
  }
}
if ($MatchesFound -ne 1) { throw "Expected exactly 1 entry for $TargetName in SHA256SUMS, found $MatchesFound" }
Write-Host "PASS: verified signature and SHA-256 for $TargetName"
