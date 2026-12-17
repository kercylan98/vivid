[CmdletBinding()]
param(
    [ValidateRange(0.1, 60)] [double] $Seconds = 2,
    [ValidateRange(1, 10)] [int] $Samples = 3,
    [ValidateRange(1, 16)] [int] $MaxProcs = 4,
    [string] $Label = 'current',
    [string] $SourceCommit = '',
    [string] $RemotingOptions = '{}',
    [string] $Scenario = '',
    [string] $OutputDirectory = (Join-Path ([IO.Path]::GetTempPath()) ('vivid-remoting-' + [guid]::NewGuid()))
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path $PSScriptRoot -Parent
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Path $OutputDirectory -Force | Out-Null
$binary = Join-Path $OutputDirectory $(if ($IsWindows) { 'transport.test.exe' } else { 'transport.test' })
$summaryPath = Join-Path $OutputDirectory 'summary.json'
$summary = [ordered]@{
    status = 'failed'; label = $Label; startedUtc = [DateTime]::UtcNow.ToString('o')
    sourceSHA256 = $null; sourceChangedDuringRun = $null; toolchain = $null; commit = $null
    seconds = $Seconds; samples = $Samples; maxProcs = $MaxProcs
    remotingOptions = ($RemotingOptions | ConvertFrom-Json); scenario = $Scenario
    processCpuSeconds = $null; processWallSeconds = $null; peakWorkingSetBytes = $null
    processCpuScope = 'Entire compiled test process, including setup, warmup, sampling and cleanup; compilation excluded'
    report = 'transport-report.json'; exitCode = $null; error = $null
}

function Get-RemotingSource {
    # 连同夹具及参数脚本固定源码；换行统一后按路径排序，不将绝对路径写入公开证据。
    $paths = [string[]]@('go.mod', 'go.sum', 'scripts/remoting-benchmark.ps1')
    $paths += @(Get-ChildItem -LiteralPath $repo -File -Filter '*.go' | ForEach-Object Name)
    foreach ($directory in @('internal', 'pkg')) {
        $paths += @(Get-ChildItem -LiteralPath (Join-Path $repo $directory) -Recurse -File -Filter '*.go' | ForEach-Object {
            [IO.Path]::GetRelativePath($repo, $_.FullName).Replace('\', '/')
        })
    }
    $paths = [string[]]$paths
    [Array]::Sort($paths, [StringComparer]::Ordinal)
    $manifest = [Text.StringBuilder]::new()
    foreach ($path in $paths) {
        $content = [IO.File]::ReadAllText((Join-Path $repo $path)).Replace("`r`n", "`n").Replace("`r", "`n")
        $hash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($content))).ToLowerInvariant()
        [void]$manifest.Append("$path`t$hash`n")
    }
    return [ordered]@{
        sha256 = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($manifest.ToString()))).ToLowerInvariant()
        files = $manifest.ToString()
    }
}

$previousLocation = Get-Location
$environment = @{}
$variables = @('GOMAXPROCS', 'VIVID_REMOTING_BENCHMARK_REPORT', 'VIVID_REMOTING_BENCHMARK_DURATION', 'VIVID_REMOTING_BENCHMARK_SAMPLES', 'VIVID_REMOTING_BENCHMARK_LABEL', 'VIVID_REMOTING_BENCHMARK_OPTIONS', 'VIVID_REMOTING_BENCHMARK_FILTER')
foreach ($variable in $variables) { $environment[$variable] = [Environment]::GetEnvironmentVariable($variable) }
try {
    Set-Location $repo
    $source = Get-RemotingSource
    $summary.sourceSHA256 = $source.sha256
    $source | ConvertTo-Json -Depth 10 | Set-Content (Join-Path $OutputDirectory 'source.json')
    $summary.toolchain = (go version) -join ' '
    $summary.commit = $SourceCommit
    if (-not $summary.commit -and (Test-Path -LiteralPath (Join-Path $repo '.git'))) { $summary.commit = (git rev-parse HEAD) -join '' }
    $env:GOMAXPROCS = "$MaxProcs"
    $env:VIVID_REMOTING_BENCHMARK_REPORT = Join-Path $OutputDirectory 'transport-report.json'
    $env:VIVID_REMOTING_BENCHMARK_DURATION = $Seconds.ToString([Globalization.CultureInfo]::InvariantCulture) + 's'
    $env:VIVID_REMOTING_BENCHMARK_SAMPLES = "$Samples"
    $env:VIVID_REMOTING_BENCHMARK_LABEL = $Label
    $env:VIVID_REMOTING_BENCHMARK_OPTIONS = $RemotingOptions
    $env:VIVID_REMOTING_BENCHMARK_FILTER = $Scenario
    go test -c -o $binary ./internal/actor
    if ($LASTEXITCODE -ne 0) { throw 'Transport measurement binary failed to compile.' }
    $process = [Diagnostics.Process]::new()
    $process.StartInfo = [Diagnostics.ProcessStartInfo]::new($binary)
    $process.StartInfo.ArgumentList.Add('-test.run=^TestRemotingTransportMeasurements$')
    $process.StartInfo.ArgumentList.Add('-test.v')
    $process.StartInfo.ArgumentList.Add('-test.timeout=30m')
    $process.StartInfo.WorkingDirectory = $repo
    $process.StartInfo.UseShellExecute = $false
    $process.StartInfo.CreateNoWindow = $true
    $process.StartInfo.RedirectStandardOutput = $true
    $process.StartInfo.RedirectStandardError = $true
    $watch = [Diagnostics.Stopwatch]::StartNew()
    [void]$process.Start()
    $stdout = $process.StandardOutput.ReadToEndAsync()
    $stderr = $process.StandardError.ReadToEndAsync()
    $peakWorkingSet = 0L
    while (-not $process.WaitForExit(100)) {
        $process.Refresh()
        if (-not $process.HasExited) { $peakWorkingSet = [Math]::Max($peakWorkingSet, $process.WorkingSet64) }
    }
    $watch.Stop()
    $summary.processCpuSeconds = $process.TotalProcessorTime.TotalSeconds
    $summary.processWallSeconds = $watch.Elapsed.TotalSeconds
    $summary.peakWorkingSetBytes = $peakWorkingSet
    $summary.exitCode = $process.ExitCode
    [IO.File]::WriteAllText((Join-Path $OutputDirectory 'stdout.log'), $stdout.GetAwaiter().GetResult())
    [IO.File]::WriteAllText((Join-Path $OutputDirectory 'stderr.log'), $stderr.GetAwaiter().GetResult())
    $summary.sourceChangedDuringRun = (Get-RemotingSource).sha256 -ne $source.sha256
    if ($summary.exitCode -ne 0) { throw 'Transport measurements failed; retain raw logs for diagnosis.' }
    if ($summary.sourceChangedDuringRun) { throw 'Sources changed during transport measurement.' }
    $report = Get-Content (Join-Path $OutputDirectory 'transport-report.json') -Raw | ConvertFrom-Json
    if ($report.scenarios.Count -lt 1 -or $report.scenarios.Count -ne $(if ($Scenario) { $Samples } else { 6 * $Samples })) { throw 'Missing transport scenarios.' }
    foreach ($scenarioReport in $report.scenarios) {
        if ($scenarioReport.unknown -ne 0 -or $scenarioReport.invalid -ne 0 -or $scenarioReport.target_order_errors -ne 0 -or $scenarioReport.confirmed -lt 1) { throw 'Transport model audit failed.' }
        $sampleCount = ($scenarioReport.flows_results | ForEach-Object { $_.rtt_nanoseconds.Count } | Measure-Object -Sum).Sum
        if ($sampleCount -ne $scenarioReport.confirmed -or $scenarioReport.attempted -ne $scenarioReport.confirmed) { throw 'Transport samples do not match confirmed operations.' }
    }
    $summary.status = 'passed'
} catch {
    $summary.error = $_.Exception.Message
    Write-Error $_ -ErrorAction Continue
} finally {
    $summary.finishedUtc = [DateTime]::UtcNow.ToString('o')
    $summary | ConvertTo-Json -Depth 20 | Set-Content $summaryPath
    foreach ($variable in $variables) { [Environment]::SetEnvironmentVariable($variable, $environment[$variable]) }
    Set-Location $previousLocation
}
Write-Output "Remoting $Label $($summary.status); summary=$summaryPath"
if ($summary.status -ne 'passed') { exit 1 }
