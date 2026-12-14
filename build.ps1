# Run from a Developer PowerShell for Visual Studio 2022.
param([switch]$Package)
$ErrorActionPreference = 'Stop'
Push-Location (Join-Path $PSScriptRoot native)
try {
    $env:CGO_ENABLED = '1'
    $env:GOARCH = 'amd64'
    $env:CC = 'x86_64-w64-mingw32-gcc'
    go test -mod=readonly ./...
    if ($LASTEXITCODE) { throw 'Go tests failed' }
    go build -mod=readonly -buildmode=c-shared '-ldflags=-extldflags=-static-libgcc' -o tailbridge.dll .
    if ($LASTEXITCODE) { throw 'Go build failed' }
    $objdump = Get-Command x86_64-w64-mingw32-objdump.exe, objdump.exe -ErrorAction SilentlyContinue |
        Select-Object -First 1
    if (!$objdump) { throw 'Install MinGW binutils (objdump) to check tailbridge.dll imports' }
    $details = & $objdump.Source -p tailbridge.dll
    if ($LASTEXITCODE) { throw 'Could not inspect tailbridge.dll' }
    $imports = foreach ($line in $details) {
        if ($line -match 'DLL Name:\s*(\S+)') { $Matches[1] }
    }
    if (!$imports) { throw 'No imports found for tailbridge.dll' }
    Write-Host "tailbridge.dll imports: $($imports -join ', ')"
    $missing = $imports | Where-Object { $_ -match '^lib(gcc|winpthread|stdc\+\+|ssp).*\.dll$' }
    if ($missing) { throw "Unpackaged MinGW dependencies: $($missing -join ', ')" }
} finally { Pop-Location }

$project = Join-Path $PSScriptRoot Browser.csproj
$options = @('/restore', '/p:Configuration=Debug', '/p:Platform=x64')
if ($Package) {
    $subject = 'CN=XboxTailBrowser'
    $cert = Get-ChildItem Cert:\CurrentUser\My -CodeSigningCert |
        Where-Object { $_.Subject -eq $subject -and $_.HasPrivateKey -and $_.NotAfter -gt (Get-Date) } |
        Select-Object -First 1
    if (!$cert) {
        $cert = New-SelfSignedCertificate -Type Custom -Subject $subject -KeyUsage DigitalSignature -HashAlgorithm SHA256 `
            -CertStoreLocation Cert:\CurrentUser\My -FriendlyName 'Xbox Tail Browser development' `
            -TextExtension @('2.5.29.37={text}1.3.6.1.5.5.7.3.3', '2.5.29.19={text}')
    }
    $options += @('/p:GenerateAppxPackageOnBuild=true', '/p:AppxBundle=Never',
        '/p:UapAppxPackageBuildMode=SideloadOnly', '/p:AppxPackageSigningEnabled=true',
        "/p:PackageCertificateThumbprint=$($cert.Thumbprint)")
}
msbuild $project @options
if ($LASTEXITCODE) { throw 'UWP build failed' }
if ($Package) {
    $packages = Get-ChildItem (Join-Path $PSScriptRoot AppPackages) -Recurse -File |
        Where-Object { $_.Directory.Name -like '*_Test' -and $_.Extension -in '.appx', '.msix' }
    if (!$packages) { throw 'No sideload package found in AppPackages' }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    foreach ($packageFile in $packages) {
        $archive = [System.IO.Compression.ZipFile]::OpenRead($packageFile.FullName)
        try {
            foreach ($name in 'AppxManifest.xml', 'TailBrowser.exe', 'tailbridge.dll', 'AppxSignature.p7x') {
                $entry = $archive.GetEntry($name)
                if (!$entry -or !$entry.Length) { throw "Missing or empty $name in $($packageFile.Name)" }
                Write-Host "Verified $name ($($entry.Length) bytes)"
            }
        } finally { $archive.Dispose() }
        Write-Host "Xbox package: $($packageFile.FullName)"
        Get-FileHash -Algorithm SHA256 -LiteralPath $packageFile.FullName | Format-List
    }
}
