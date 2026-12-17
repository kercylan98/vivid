[CmdletBinding()]
param(
    [string] $OutputDirectory = (Join-Path ([IO.Path]::GetTempPath()) ('vivid-runtime-' + [guid]::NewGuid())),
    [ValidateRange(1, 16)] [int] $MaxProcs = 4
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path $PSScriptRoot -Parent
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Path $OutputDirectory -Force | Out-Null
$previous = Get-Location
$savedProcs = $env:GOMAXPROCS
$savedReport = $env:VIVID_GOSSIP_MEASUREMENT_REPORT
$summary = [ordered]@{ status='failed'; commit=''; sourceSHA256=''; sourceChangedDuringRun=$null; toolchain=''; maxProcs=$MaxProcs; error=$null }
function Fingerprint {
    $manifest = [Text.StringBuilder]::new()
    $files = @(git ls-files --cached --others --exclude-standard | Where-Object {
        $_ -match '\.go$|^go\.(mod|sum)$|^scripts/measure-cluster-runtime.ps1$' -and -not $_.StartsWith('.openidea/')
    } | Sort-Object -Unique)
    foreach ($file in $files) {
        $text = [IO.File]::ReadAllText((Join-Path $repo $file)).Replace("`r`n", "`n").Replace("`r", "`n")
        $hash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($text))).ToLowerInvariant()
        [void]$manifest.Append("$file`t$hash`n")
    }
    [IO.File]::WriteAllText((Join-Path $OutputDirectory 'source.txt'), $manifest.ToString())
    return [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($manifest.ToString()))).ToLowerInvariant()
}
try {
    Set-Location $repo
    $env:GOMAXPROCS = "$MaxProcs"
    $summary.commit = (git rev-parse HEAD) -join ''
    $summary.toolchain = (go version) -join ' '
    $summary.sourceSHA256 = Fingerprint
    $env:VIVID_GOSSIP_MEASUREMENT_REPORT = Join-Path $OutputDirectory 'gossip.json'
    go test ./internal/actor '-run=^TestGossipMeasurements$' '-count=1' '-timeout=3m' -v 2>&1 | Tee-Object (Join-Path $OutputDirectory 'gossip.log')
    if ($LASTEXITCODE -ne 0) { throw 'Gossip measurements failed.' }
    go test ./internal/gossip '-run=^$' '-bench=^(BenchmarkGossipExchangeEncode|BenchmarkUDPAuthenticatedPacket)$' '-benchtime=200ms' '-count=3' -benchmem 2>&1 | Tee-Object (Join-Path $OutputDirectory 'gossip-bench.log')
    if ($LASTEXITCODE -ne 0) { throw 'Gossip encoding measurements failed.' }
    go test ./internal/mailbox '-run=^$' '-bench=^BenchmarkReceiveBudget_ReserveRelease$' '-benchtime=200ms' '-count=3' -benchmem 2>&1 | Tee-Object (Join-Path $OutputDirectory 'receive-bench.log')
    if ($LASTEXITCODE -ne 0) { throw 'Receive budget measurements failed.' }
    go test ./internal/actor '-run=^$' '-bench=^(BenchmarkVirtualOwnership(Condition|ValidationTCP)|BenchmarkVirtualActorRoundTripTCP)$' '-benchtime=200ms' '-count=3' -benchmem '-timeout=2m' 2>&1 | Tee-Object (Join-Path $OutputDirectory 'virtual-bench.log')
    if ($LASTEXITCODE -ne 0) { throw 'Virtual validation measurements failed.' }
    $summary.sourceChangedDuringRun = $summary.sourceSHA256 -ne (Fingerprint)
    if ($summary.sourceChangedDuringRun) { throw 'Sources changed during measurements.' }
    $summary.status = 'passed'
} catch {
    $summary.error = $_.Exception.Message
    Write-Error $_ -ErrorAction Continue
} finally {
    $summary.finishedUtc = [DateTime]::UtcNow.ToString('o')
    $summary | ConvertTo-Json -Depth 8 | Set-Content (Join-Path $OutputDirectory 'summary.json')
    $env:GOMAXPROCS = $savedProcs
    $env:VIVID_GOSSIP_MEASUREMENT_REPORT = $savedReport
    Set-Location $previous
}
if ($summary.status -ne 'passed') { exit 1 }
