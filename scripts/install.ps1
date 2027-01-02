# Installs access for the current user. It needs no administrator rights and starts nothing.
#   $env:ACCESS_BIN       where to put it (default %LOCALAPPDATA%\Programs\access)
#   $env:ACCESS_RELEASES  where to download from
#   $env:ACCESS_NO_PATH=1  leave the user PATH unchanged
& {
  $ErrorActionPreference = 'Stop'
  $installed = $false
  $ProgressPreference = 'SilentlyContinue' # Windows PowerShell downloads slowly with it
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $url = if ($env:ACCESS_RELEASES) { $env:ACCESS_RELEASES } else { '@RELEASES@' }
  $dir = if ($env:ACCESS_BIN) { $env:ACCESS_BIN } else { Join-Path $env:LOCALAPPDATA 'Programs\access' }
  $cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  $arch = switch ($cpu) {
    'ARM64' { 'arm64' }
    'AMD64' { 'amd64' }
    default { throw "Access needs x64 or ARM64 Windows. Found $cpu." }
  }
  $name = "access-windows-$arch.exe"

  New-Item -ItemType Directory -Force $dir | Out-Null
  $tmp = Join-Path $dir ([IO.Path]::GetRandomFileName())
  New-Item -ItemType Directory $tmp | Out-Null
  try {
    Invoke-WebRequest -UseBasicParsing "$url/SHA256SUMS" -OutFile "$tmp/sums"
    Invoke-WebRequest -UseBasicParsing "$url/$name" -OutFile "$tmp/access.exe"
    $want = @(Get-Content -LiteralPath "$tmp/sums" | ForEach-Object { , ($_ -split '\s+\*?') } | Where-Object { $_[1] -eq $name } | ForEach-Object { $_[0] })
    $have = (Get-FileHash -Algorithm SHA256 -LiteralPath "$tmp/access.exe").Hash
    if ($want.Count -ne 1 -or $want[0] -ne $have) { throw 'access was not installed: the download does not match its checksum' }
    $version = & "$tmp/access.exe" version
    if ($LASTEXITCODE -ne 0 -or $version -notlike 'access/*') { throw 'Could not verify the downloaded program' }
    $exe = Join-Path $dir 'access.exe'
    $replacing = Test-Path -LiteralPath $exe
    if ($replacing) {
      $item = Get-Item -LiteralPath $exe
      if ($item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "$exe is a directory or link. Choose a different ACCESS_BIN."
      }
      Move-Item -LiteralPath $exe -Destination "$tmp/previous.exe"
    }
    try {
      Move-Item -LiteralPath "$tmp/access.exe" -Destination $exe
    } catch {
      if ($replacing) { Move-Item -LiteralPath "$tmp/previous.exe" -Destination $exe }
      throw
    }
    $installed = $true
  } finally {
    if ($installed -or !(Test-Path -LiteralPath "$tmp/previous.exe")) {
      Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    } else { Write-Warning "Previous program preserved in $tmp" }
  }

  $path = [Environment]::GetEnvironmentVariable('Path', 'User')
  if ($env:ACCESS_NO_PATH -ne '1' -and ($path -split ';') -notcontains $dir) {
    [Environment]::SetEnvironmentVariable('Path', (@($path, $dir) | Where-Object { $_ }) -join ';', 'User')
    $env:Path = "$env:Path;$dir"
  }
  Write-Host "Installed $version to $exe"
  Write-Host 'Next: access up HOST, for a machine you can already reach with ssh.'
}
