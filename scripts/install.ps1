# Installs axs for the current user. It needs no administrator rights and starts nothing.
#   $env:AXS_BIN       where to put it (default %LOCALAPPDATA%\Programs\axs)
#   $env:AXS_RELEASES  where to download from
& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # Windows PowerShell downloads slowly with it
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $url = if ($env:AXS_RELEASES) { $env:AXS_RELEASES } else { '@RELEASES@' }
  $dir = if ($env:AXS_BIN) { $env:AXS_BIN } else { Join-Path $env:LOCALAPPDATA 'Programs\axs' }
  $arch = if ("$env:PROCESSOR_ARCHITECTURE $env:PROCESSOR_ARCHITEW6432" -match 'ARM64') { 'arm64' } else { 'amd64' }
  $name = "axs-windows-$arch.exe"

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
  New-Item -ItemType Directory $tmp | Out-Null
  try {
    Invoke-WebRequest -UseBasicParsing "$url/SHA256SUMS" -OutFile "$tmp/sums"
    Invoke-WebRequest -UseBasicParsing "$url/$name" -OutFile "$tmp/axs.exe"
    $want = Get-Content "$tmp/sums" | ForEach-Object { , ($_ -split '\s+\*?') } | Where-Object { $_[1] -eq $name } | ForEach-Object { $_[0] }
    $have = (Get-FileHash -Algorithm SHA256 "$tmp/axs.exe").Hash
    if (-not $want -or $want -ne $have) { throw 'axs was not installed: the download does not match its checksum' }
    New-Item -ItemType Directory -Force $dir | Out-Null
    $exe = Join-Path $dir 'axs.exe'
    if (Test-Path $exe) { # a running program can be renamed, but not replaced
      Remove-Item "$exe.old" -Force -ErrorAction SilentlyContinue
      if (Test-Path "$exe.old") { throw "axs was not installed: close every axs window, then try again" }
      Rename-Item $exe 'axs.exe.old'
    }
    Move-Item "$tmp/axs.exe" $exe
  } finally {
    Remove-Item -Recurse -Force $tmp
  }

  $path = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (($path -split ';') -notcontains $dir) {
    [Environment]::SetEnvironmentVariable('Path', (@($path, $dir) | Where-Object { $_ }) -join ';', 'User')
    $env:Path = "$env:Path;$dir"
  }
  Write-Host "Installed axs to $exe"
  Write-Host 'Next: axs up HOST, for a machine you can already reach with ssh.'
}
