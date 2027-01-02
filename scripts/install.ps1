# Installs access for the current user. It needs no administrator rights and starts nothing.
#   $env:ACCESS_BIN       where to put it (default %LOCALAPPDATA%\Programs\access)
#   $env:ACCESS_RELEASES  where to download from
& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # Windows PowerShell downloads slowly with it
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $url = if ($env:ACCESS_RELEASES) { $env:ACCESS_RELEASES } elseif ($env:AXS_RELEASES) { $env:AXS_RELEASES } else { '@RELEASES@' }
  $dir = if ($env:ACCESS_BIN) { $env:ACCESS_BIN } elseif ($env:AXS_BIN) { $env:AXS_BIN } else { Join-Path $env:LOCALAPPDATA 'Programs\access' }
  $arch = if ("$env:PROCESSOR_ARCHITECTURE $env:PROCESSOR_ARCHITEW6432" -match 'ARM64') { 'arm64' } else { 'amd64' }
  $name = "access-windows-$arch.exe"

  $tmp = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
  New-Item -ItemType Directory $tmp | Out-Null
  try {
    Invoke-WebRequest -UseBasicParsing "$url/SHA256SUMS" -OutFile "$tmp/sums"
    Invoke-WebRequest -UseBasicParsing "$url/$name" -OutFile "$tmp/access.exe"
    $want = Get-Content "$tmp/sums" | ForEach-Object { , ($_ -split '\s+\*?') } | Where-Object { $_[1] -eq $name } | ForEach-Object { $_[0] }
    $have = (Get-FileHash -Algorithm SHA256 "$tmp/access.exe").Hash
    if (-not $want -or $want -ne $have) { throw 'access was not installed: the download does not match its checksum' }
    New-Item -ItemType Directory -Force $dir | Out-Null
    $exe = Join-Path $dir 'access.exe'
    if (Test-Path $exe) { # a running program can be renamed, but not replaced
      Remove-Item "$exe.old" -Force -ErrorAction SilentlyContinue
      if (Test-Path "$exe.old") { throw "access was not installed: close every access window, then try again" }
      Rename-Item $exe 'access.exe.old'
    }
    Move-Item "$tmp/access.exe" $exe
  } finally {
    Remove-Item -Recurse -Force $tmp
  }

  $path = [Environment]::GetEnvironmentVariable('Path', 'User')
  if (($path -split ';') -notcontains $dir) {
    [Environment]::SetEnvironmentVariable('Path', (@($path, $dir) | Where-Object { $_ }) -join ';', 'User')
    $env:Path = "$env:Path;$dir"
  }
  Write-Host "Installed access to $exe"
  Write-Host 'Next: access up HOST, for a machine you can already reach with ssh.'
}
