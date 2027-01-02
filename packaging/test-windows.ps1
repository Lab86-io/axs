# Exercise the real installer with local downloads and a fresh user prefix.
$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
[IO.Directory]::CreateDirectory($root) | Out-Null
try {
  $env:ACCESS_BIN = Join-Path $root 'Test [Access]'
  $env:ACCESS_RELEASES = $root
  $env:ACCESS_NO_PATH = '1'
  $cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  $name = "access-windows-$($cpu.ToLowerInvariant()).exe"
  $source = Join-Path $root $name
  go build -o $source ./cmd/access
  if ($LASTEXITCODE -ne 0) { throw 'Build failed' }
  $sum = (Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash
  $sums = Join-Path $root 'SHA256SUMS'
  Set-Content -LiteralPath $sums -Value "$sum  $name" -Encoding ascii
  function Invoke-WebRequest([string] $Uri, [string] $OutFile, [switch] $UseBasicParsing) {
    [IO.File]::Copy($Uri, $OutFile)
  }
  & ./scripts/install.ps1
  & ./scripts/install.ps1
  $installed = Join-Path $env:ACCESS_BIN 'access.exe'
  Set-Content -LiteralPath $sums -Value "bad  $name" -Encoding ascii
  try {
    & ./scripts/install.ps1
    throw 'The installer accepted a bad checksum'
  } catch {
    if ($_.Exception.Message -notlike '*does not match its checksum*') { throw }
  }
  if ((Get-FileHash -LiteralPath $installed -Algorithm SHA256).Hash -ne $sum) {
    throw 'Installed program changed'
  }
} finally {
  Remove-Item -LiteralPath $root -Recurse -Force
}
