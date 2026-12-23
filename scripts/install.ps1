$ErrorActionPreference = "Stop"

$Repo = if ($env:AERO_ANDROID_REPO) { $env:AERO_ANDROID_REPO } else { "yingshuaichen/aero-android" }
$InstallDir = if ($env:AERO_ANDROID_INSTALL_DIR) { $env:AERO_ANDROID_INSTALL_DIR } else { Join-Path $HOME ".local\bin" }
$Arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq "Arm64") { "arm64" } else { "amd64" }

if ($env:AERO_ANDROID_VERSION) {
  $Tag = $env:AERO_ANDROID_VERSION
} else {
  try {
    $Resp = Invoke-WebRequest -UseBasicParsing -Uri "https://github.com/$Repo/releases/latest" -MaximumRedirection 0 -ErrorAction SilentlyContinue
    $Loc = $Resp.Headers["Location"]
    if ($Loc -and $Loc -match "/releases/tag/([^/?#]+)") {
      $Tag = $Matches[1]
    }
  } catch {
    if ($_.Exception.Response -and $_.Exception.Response.Headers.Location) {
      $Loc = $_.Exception.Response.Headers.Location.ToString()
      if ($Loc -match "/releases/tag/([^/?#]+)") { $Tag = $Matches[1] }
    }
  }
  if (-not $Tag) {
    $Rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest"
    $Tag = $Rel.tag_name
  }
}

if (-not $Tag) { throw "Failed to resolve latest release tag from $Repo" }

$Archive = "aero-android-$Tag-windows-$Arch.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Tag"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("aero-android-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

try {
  $ZipPath = Join-Path $TmpDir $Archive
  $SumsPath = Join-Path $TmpDir "SHA256SUMS.txt"
  Write-Host "[aero-android] downloading $Archive..."
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Archive" -OutFile $ZipPath
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS.txt" -OutFile $SumsPath

  $Line = Get-Content $SumsPath | Where-Object { $_ -match ("\s+" + [regex]::Escape($Archive) + "$") } | Select-Object -First 1
  if (-not $Line) { throw "SHA256SUMS.txt missing checksum entry for $Archive" }
  $Expected = ($Line -split "\s+")[0].ToLowerInvariant()
  $Actual = (Get-FileHash -Algorithm SHA256 -Path $ZipPath).Hash.ToLowerInvariant()
  if ($Actual -ne $Expected) { throw "SHA-256 verification failed for $Archive" }

  Expand-Archive -Path $ZipPath -DestinationPath $TmpDir -Force
  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  Copy-Item (Join-Path $TmpDir "aero-android.exe") (Join-Path $InstallDir "aero-android.exe") -Force
  Write-Host "[aero-android] installed $Tag -> $(Join-Path $InstallDir 'aero-android.exe')"
} finally {
  Remove-Item -Path $TmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
