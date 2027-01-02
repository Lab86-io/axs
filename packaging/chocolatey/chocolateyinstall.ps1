# Chocolatey creates a shim for the selected executable only.
$ErrorActionPreference = 'Stop'
$cpu = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
if ($cpu -notin 'ARM64', 'AMD64') { throw "Access needs x64 or ARM64 Windows. Found $cpu." }
Copy-Item -LiteralPath (Join-Path $PSScriptRoot "$cpu.bin") -Destination (Join-Path $PSScriptRoot 'access.exe') -Force
