# Cross-compile MCPTRACKER for every supported device into dist\ (Windows).
# Needs only Go (https://go.dev/dl). No C compiler required.
$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot
New-Item -ItemType Directory -Force dist | Out-Null
$env:CGO_ENABLED = '0'

$targets = @(
  @('linux',   'amd64', '',  'mcptracker-linux-amd64'),
  @('linux',   'arm64', '',  'mcptracker-linux-arm64'),
  @('linux',   'arm',   '7', 'mcptracker-linux-armv7'),
  @('linux',   'arm',   '6', 'mcptracker-linux-armv6'),
  @('windows', 'amd64', '',  'mcptracker-windows-amd64.exe'),
  @('darwin',  'arm64', '',  'mcptracker-macos-arm64'),
  @('darwin',  'amd64', '',  'mcptracker-macos-amd64')
)
foreach ($t in $targets) {
  Write-Host "-> $($t[3])"
  $env:GOOS = $t[0]; $env:GOARCH = $t[1]; $env:GOARM = $t[2]
  go build -trimpath -ldflags '-s -w' -o "dist/$($t[3])" .
  if ($LASTEXITCODE -ne 0) { throw "build failed for $($t[3])" }
}
Remove-Item Env:GOOS, Env:GOARCH, Env:GOARM -ErrorAction SilentlyContinue
Get-ChildItem dist | Select-Object Name, @{N='MB';E={[math]::Round($_.Length/1MB,1)}}
