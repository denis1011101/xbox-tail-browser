# Run from a Developer PowerShell for Visual Studio 2022.
$ErrorActionPreference = 'Stop'
Push-Location (Join-Path $PSScriptRoot native)
try {
    $env:CGO_ENABLED = '1'
    $env:GOARCH = 'amd64'
    $env:CC = 'x86_64-w64-mingw32-gcc'
    go build -buildmode=c-shared -o tailbridge.dll .
    if ($LASTEXITCODE) { throw 'Go build failed' }
} finally { Pop-Location }
msbuild (Join-Path $PSScriptRoot Browser.csproj) /restore /p:Configuration=Debug /p:Platform=x64
if ($LASTEXITCODE) { throw 'UWP build failed' }
