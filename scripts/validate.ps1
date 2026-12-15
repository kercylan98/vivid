[CmdletBinding()]
param(
    [ValidateSet('Vet', 'Test', 'Checkptr', 'Race', 'Acceptance')]
    [string] $Mode = 'Acceptance',
    [ValidateRange(1, 100)] [int] $Count = 1,
    [ValidatePattern('^(off|0|[1-9][0-9]{0,17})$')] [string] $Seed = '1',
    [ValidateRange(1, 4)] [int] $PackageParallelism = 1,
    [ValidateRange(1, 8)] [int] $MaxProcs = 2,
    [ValidateRange(1, 90)] [int] $TimeoutMinutes = 15,
    [ValidateRange(1, 256)] [int] $StorageRounds = 8,
    [string] $OutputDirectory = (Join-Path ([IO.Path]::GetTempPath()) ('vivid-validation-' + [guid]::NewGuid()))
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$repo = Split-Path $PSScriptRoot -Parent
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
New-Item -ItemType Directory -Force -Path $OutputDirectory | Out-Null
$summaryPath = Join-Path $OutputDirectory 'summary.json'
$stdoutPath = Join-Path $OutputDirectory 'stdout.jsonl'
$stderrPath = Join-Path $OutputDirectory 'stderr.log'
$summary = [ordered]@{
    mode = $Mode; status = 'failed'; startedUtc = [DateTime]::UtcNow.ToString('o')
    commit = $null; dirty = $null; sourceSHA256 = $null; sourceChangedDuringRun = $null
    toolchain = $null; goos = $null; goarch = $null; cgoEnabled = $null
    seed = $Seed; storageSeed = $(if ($Seed -eq 'off') { '24301' } else { $Seed }); count = $Count
    packageParallelism = $PackageParallelism; maxProcs = $MaxProcs
    timeoutMinutes = $TimeoutMinutes; storageRounds = $StorageRounds
    command = @(); exitCode = $null; packagesPassed = 0; testsPassed = 0
    failedTests = @(); missingScenarios = @(); error = $null
}

function Get-SourceManifest {
    # 固定正式验证范围与相对路径顺序，统一文本换行后计算源码指纹。
    $sources = @(
        Get-ChildItem -LiteralPath $repo -File -Filter '*.go'
        foreach ($directory in @('internal', 'pkg', 'examples')) {
            Get-ChildItem -LiteralPath (Join-Path $repo $directory) -File -Filter '*.go' -Recurse
        }
    )
    $files = [string[]](@('go.mod', 'go.sum') + @(
        $sources | ForEach-Object { [IO.Path]::GetRelativePath($repo, $_.FullName).Replace('\', '/') }
    ))
    [Array]::Sort($files, [StringComparer]::Ordinal)
    $entries = @()
    $combined = [Text.StringBuilder]::new()
    foreach ($file in $files) {
        $content = [IO.File]::ReadAllText((Join-Path $repo $file)).Replace("`r`n", "`n").Replace("`r", "`n")
        $bytes = [Text.Encoding]::UTF8.GetBytes($content)
        $hash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData($bytes)).ToLowerInvariant()
        $entries += [ordered]@{ path = $file; sha256 = $hash }
        [void]$combined.Append("$file`t$hash`n")
    }
    $digest = [Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($combined.ToString()))
    return [ordered]@{
        sha256 = [Convert]::ToHexString($digest).ToLowerInvariant()
        normalization = 'UTF-8 text without BOM, CRLF/CR to LF; ordinal relative path order; path<TAB>sha256<LF>'
        files = $entries
    }
}
$exitCode = 1
$previousDirectory = Get-Location
$savedEnvironment = @{}
foreach ($name in @('GOTOOLCHAIN', 'GOMAXPROCS', 'VIVID_STORAGE_ACCEPTANCE_ROUNDS', 'VIVID_STORAGE_ACCEPTANCE_SEED')) {
    $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}

try {
    Set-Location $repo
    # 禁止自动换用其他工具链；开发者本机及 CI 均须实际提供 Go 1.27。
    $env:GOTOOLCHAIN = 'local'
    $env:GOMAXPROCS = "$MaxProcs"
    $env:VIVID_STORAGE_ACCEPTANCE_ROUNDS = "$StorageRounds"
    if ($Seed -ne 'off') { $env:VIVID_STORAGE_ACCEPTANCE_SEED = $Seed }
    else { Remove-Item Env:VIVID_STORAGE_ACCEPTANCE_SEED -ErrorAction SilentlyContinue }
    $summary.commit = (& git rev-parse HEAD 2>$null | Out-String).Trim()
    $summary.dirty = [bool]((& git status --porcelain --untracked-files=normal | Out-String).Trim())
    $sourceManifest = Get-SourceManifest
    $summary.sourceSHA256 = $sourceManifest.sha256
    $sourceManifest | ConvertTo-Json -Depth 6 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory 'source.json')
    $summary.toolchain = (& go version 2>&1 | Out-String).Trim()
    if ($LASTEXITCODE -ne 0 -or $summary.toolchain -notmatch '^go version go1\.27(?:\.|\s)') {
        throw "需要 Go 1.27 本地工具链，实际为：$($summary.toolchain)。不会降级到其他 Go 版本。"
    }
    $goEnvironment = (& go env -json GOOS GOARCH CGO_ENABLED | Out-String) | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0) { throw '无法读取 Go 构建环境。' }
    $summary.goos = $goEnvironment.GOOS
    $summary.goarch = $goEnvironment.GOARCH
    $summary.cgoEnabled = $goEnvironment.CGO_ENABLED

    $packages = @('.', './internal/...', './pkg/...', './examples/...')
    if ($Mode -eq 'Vet') {
        $stdoutPath = Join-Path $OutputDirectory 'stdout.log'
        $goArguments = @('vet') + $packages
    } else {
        $goArguments = @('test', '-json', "-p=$PackageParallelism", "-parallel=$MaxProcs", "-timeout=${TimeoutMinutes}m", "-count=$Count", "-shuffle=$Seed")
        switch ($Mode) {
            'Checkptr' {
                $goArguments += '-gcflags=all=-d=checkptr=2'
                $packages = @('./internal/clusterstore', './internal/actor')
            }
            'Race' { $goArguments += '-race' }
            'Acceptance' {
                $packages = @('./internal/actor', './internal/clusterstore', './pkg/bootstrap')
                $goArguments += '-run=^(TestClusterAcceptance.*|Test.*ProcessCrash|TestRaftCheckpoint_(Interrupted|ReleasesCapacity)|TestRaftConfigurationRetirement_.*|TestVirtualBackup_.*|TestVirtualSession_.*Reclaim.*|TestVirtualActorBackup_.*|TestVirtualState_TCPPartitionRestoresAndFencesInFlightWrite|TestVirtualFailover_TCPPartitionFencesOldOwnerAndAutomaticallyRejoins)$'
            }
        }
        $goArguments += $packages
    }
    $summary.command = @('go') + $goArguments
    Write-Host "Go $Mode; seed=$Seed count=$Count GOMAXPROCS=$MaxProcs; logs=$OutputDirectory"
    & go @goArguments 1> $stdoutPath 2> $stderrPath
    $exitCode = $LASTEXITCODE
    $summary.exitCode = $exitCode
    $summary.sourceChangedDuringRun = (Get-SourceManifest).sha256 -ne $summary.sourceSHA256
    if ($summary.sourceChangedDuringRun) { throw '运行期间正式范围源码发生变化，本次结果不能对应单一源码指纹。' }

    if ($Mode -ne 'Vet') {
        $passedTests = [Collections.Generic.HashSet[string]]::new()
        foreach ($line in [IO.File]::ReadLines($stdoutPath)) {
            $event = $line | ConvertFrom-Json
            if ($event.Action -eq 'pass') {
                if ($event.Test) { $summary.testsPassed++; [void]$passedTests.Add($event.Test) }
                else { $summary.packagesPassed++ }
            } elseif ($event.Action -eq 'fail') {
                $summary.failedTests += "$($event.Package)/$($event.Test)"
            }
        }
        if ($Mode -eq 'Acceptance') {
            # go test 在表达式未命中测试时也成功；逐项检查，避免验收场景被静默删除。
            $required = @(
                '^TestClusterAcceptanceNetworkMatrix$',
                '^TestClusterAcceptanceStorageFailure$',
                '^TestClusterAcceptanceStorageCapacity$',
                '^TestClusterAcceptanceStorageSoak$',
                '^Test.*ProcessCrash$',
                '^TestRaftCheckpoint_Interrupted$',
                '^TestRaftCheckpoint_ReleasesCapacity$',
                '^TestRaftConfigurationRetirement_',
                '^TestVirtualBackup_',
                '^TestVirtualSession_.*Reclaim',
                '^TestVirtualActorBackup_PublicStartRestoresBusiness$',
                '^TestVirtualState_TCPPartitionRestoresAndFencesInFlightWrite$',
                '^TestVirtualFailover_TCPPartitionFencesOldOwnerAndAutomaticallyRejoins$'
            )
            foreach ($pattern in $required) {
                if (-not (@($passedTests) -match $pattern)) { $summary.missingScenarios += $pattern }
            }
            if ($summary.missingScenarios.Count -gt 0) {
                throw "验收场景未成功执行：$($summary.missingScenarios -join ', ')"
            }
        }
    }
    if ($exitCode -ne 0) { throw "go $Mode 退出码 $exitCode；检查 stdout 与 stderr 日志。" }
    $summary.status = 'passed'
} catch {
    $summary.error = $_.Exception.Message
    $exitCode = 1
    Write-Host "::error::$($summary.error)"
    foreach ($path in @($stdoutPath, $stderrPath)) {
        if (Test-Path -LiteralPath $path) { Get-Content -LiteralPath $path -Tail 60 | Write-Host }
    }
} finally {
    $summary.finishedUtc = [DateTime]::UtcNow.ToString('o')
    $summary | ConvertTo-Json -Depth 6 | Set-Content -Encoding utf8 -LiteralPath $summaryPath
    foreach ($name in $savedEnvironment.Keys) {
        [Environment]::SetEnvironmentVariable($name, $savedEnvironment[$name], 'Process')
    }
    Set-Location $previousDirectory
}
Write-Host "$Mode $($summary.status); summary=$summaryPath"
exit $exitCode
