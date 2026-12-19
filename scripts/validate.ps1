[CmdletBinding()]
param(
    [ValidateSet('Vet', 'Test', 'Checkptr', 'Race', 'Acceptance', 'Load', 'MultiRegion', 'StorageMix', 'Sharding', 'ShardingMix', 'ShardingExpansion')]
    [string] $Mode = 'Acceptance',
    [ValidateRange(1, 100)] [int] $Count = 1,
    [ValidatePattern('^(off|0|[1-9][0-9]{0,17})$')] [string] $Seed = '1',
    [ValidateRange(1, 4)] [int] $PackageParallelism = 1,
    [ValidateRange(1, 8)] [int] $MaxProcs = 2,
    [ValidateRange(1, 90)] [int] $TimeoutMinutes = 15,
    [ValidateRange(1, 256)] [int] $StorageRounds = 8,
    [ValidateRange(5, 1800)] [int] $LoadSeconds = 120,
    [ValidateRange(2, 256)] [int] $LoadActors = 8,
    [ValidateRange(1, 16)] [int] $LoadWorkers = 2,
    [ValidateRange(0, 100)] [int] $RegionDelayMilliseconds = 50,
    [ValidateRange(1, 32768)] [int] $StorageMixRecords = 128,
    [ValidateRange(64, 1048576)] [int] $StorageMixValueBytes = 4096,
    [ValidateRange(4, 4096)] [int] $StorageMixOperations = 16,
    [ValidateRange(1, 100)] [int] $StorageMixDelayMilliseconds = 10,
    [ValidateRange(1, 134217728)] [int] $StorageMixCapacityBytes = 16777216,
    [ValidateRange(1, 4)] [int] $ShardingMixShards = 2,
    [ValidateSet(1, 3)] [int] $ShardingMixReplicas = 3,
    [ValidateRange(1, 4096)] [int] $ShardingMixRecords = 32,
    [ValidateRange(64, 1048576)] [int] $ShardingMixValueBytes = 4096,
    [ValidateRange(64, 61440)] [int] $ShardingMixStateBytes = 1024,
    [ValidateRange(1, 1024)] [int] $ShardingMixOperations = 8,
    [ValidateRange(1, 134217728)] [int] $ShardingMixCapacityBytes = 16777216,
    [ValidateRange(15, 1800)] [int] $ExpansionSeconds = 60,
    [string] $TempDirectory = '',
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
    goTempDir = $null; osTempDir = $null; goCache = $null
    seed = $Seed; storageSeed = $(if ($Seed -eq 'off') { '24301' } else { $Seed }); count = $Count
    packageParallelism = $PackageParallelism; maxProcs = $MaxProcs
    timeoutMinutes = $TimeoutMinutes; storageRounds = $StorageRounds
    loadSeconds = $LoadSeconds; loadActors = $LoadActors; loadWorkers = $LoadWorkers
    loadReport = $null; heapProfile = $null
    regionDelayMilliseconds = $RegionDelayMilliseconds; multiRegionReport = $null
    storageMixRecords = $StorageMixRecords; storageMixValueBytes = $StorageMixValueBytes
    storageMixOperations = $StorageMixOperations; storageMixDelayMilliseconds = $StorageMixDelayMilliseconds
    storageMixCapacityBytes = $StorageMixCapacityBytes
    storageMixReport = $null; storageMixChart = $null
    shardingMixShards = $ShardingMixShards; shardingMixReplicas = $ShardingMixReplicas
    shardingMixRecords = $ShardingMixRecords; shardingMixValueBytes = $ShardingMixValueBytes
    shardingMixStateBytes = $ShardingMixStateBytes; shardingMixOperations = $ShardingMixOperations
    shardingMixCapacityBytes = $ShardingMixCapacityBytes
    shardingMixReport = $null; shardingMixChart = $null
    expansionSeconds = $ExpansionSeconds; expansionReport = $null
    command = @(); exitCode = $null; packagesPassed = 0; testsPassed = 0
    failedTests = @(); failedPackages = @(); runtimeFailures = @(); missingScenarios = @(); error = $null
}

function Get-SourceManifest {
    # 固定正式验证范围与相对路径顺序，统一文本换行后计算源码指纹。
    $sources = @(
        Get-ChildItem -LiteralPath $repo -File -Filter '*.go'
        foreach ($directory in @('internal', 'pkg', 'examples')) {
            Get-ChildItem -LiteralPath (Join-Path $repo $directory) -File -Filter '*.go' -Recurse
        }
    )
    $files = [string[]](@('go.mod', 'go.sum', 'scripts/validate.ps1') + @(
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
foreach ($name in @('GOTOOLCHAIN', 'GOMAXPROCS', 'GOTMPDIR', 'VIVID_STORAGE_ACCEPTANCE_ROUNDS', 'VIVID_STORAGE_ACCEPTANCE_SEED',
    'VIVID_LOAD_ACCEPTANCE_DURATION', 'VIVID_LOAD_ACCEPTANCE_ACTORS', 'VIVID_LOAD_ACCEPTANCE_WORKERS', 'VIVID_LOAD_ACCEPTANCE_SEED',
    'VIVID_LOAD_ACCEPTANCE_HEAP_PROFILE', 'VIVID_MULTIREGION_ACCEPTANCE', 'VIVID_MULTIREGION_DELAY_MS',
    'VIVID_STORAGE_MIX_ACCEPTANCE', 'VIVID_STORAGE_MIX_RECORDS', 'VIVID_STORAGE_MIX_VALUE_BYTES',
    'VIVID_STORAGE_MIX_OPERATIONS', 'VIVID_STORAGE_MIX_DELAY_MS', 'VIVID_STORAGE_MIX_CAPACITY_BYTES',
    'VIVID_SHARDING_MIX_ACCEPTANCE', 'VIVID_SHARDING_MIX_SHARDS', 'VIVID_SHARDING_MIX_REPLICAS',
    'VIVID_SHARDING_MIX_RECORDS', 'VIVID_SHARDING_MIX_VALUE_BYTES', 'VIVID_SHARDING_MIX_STATE_BYTES',
    'VIVID_SHARDING_MIX_OPERATIONS', 'VIVID_SHARDING_MIX_CAPACITY_BYTES',
    'VIVID_SHARDING_EXPANSION_ACCEPTANCE', 'VIVID_SHARDING_EXPANSION_SECONDS')) {
    $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}

try {
    Set-Location $repo
    # Go 1.27 的 t.TempDir 优先使用 GOTMPDIR；TEMP/TMP 不能覆盖它，构建与实盘 WAL 须明确使用同一根目录。
    if ([string]::IsNullOrWhiteSpace($TempDirectory)) {
        $TempDirectory = $env:GOTMPDIR
        if ([string]::IsNullOrWhiteSpace($TempDirectory)) { $TempDirectory = [IO.Path]::GetTempPath() }
    }
    $TempDirectory = [IO.Path]::GetFullPath($TempDirectory)
    New-Item -ItemType Directory -Force -Path $TempDirectory | Out-Null
    $env:GOTMPDIR = $TempDirectory
    # 显式入口之外始终禁用地域演练，避免继承调用方环境而隐式增加运行成本。
    Remove-Item Env:VIVID_MULTIREGION_ACCEPTANCE -ErrorAction SilentlyContinue
    Remove-Item Env:VIVID_STORAGE_MIX_ACCEPTANCE -ErrorAction SilentlyContinue
    Remove-Item Env:VIVID_SHARDING_MIX_ACCEPTANCE -ErrorAction SilentlyContinue
    Remove-Item Env:VIVID_SHARDING_EXPANSION_ACCEPTANCE -ErrorAction SilentlyContinue
    if ($Mode -eq 'ShardingExpansion') {
        if ($Count -ne 1) { throw '在线扩容验收使用一个持续集群，Count 必须为 1。' }
        if ($TimeoutMinutes * 60 -lt $ExpansionSeconds + 120) { throw '超时须比扩容负载时长至少多 120 秒。' }
        $env:VIVID_SHARDING_EXPANSION_ACCEPTANCE = '1'
        $env:VIVID_SHARDING_EXPANSION_SECONDS = "$ExpansionSeconds"
    }
    if ($Mode -eq 'ShardingMix') {
        if ($Count -ne 1) { throw '分片混合验收使用一个集群运行，Count 必须为 1。' }
        $env:VIVID_SHARDING_MIX_ACCEPTANCE = '1'
        $env:VIVID_SHARDING_MIX_SHARDS = "$ShardingMixShards"
        $env:VIVID_SHARDING_MIX_REPLICAS = "$ShardingMixReplicas"
        $env:VIVID_SHARDING_MIX_RECORDS = "$ShardingMixRecords"
        $env:VIVID_SHARDING_MIX_VALUE_BYTES = "$ShardingMixValueBytes"
        $env:VIVID_SHARDING_MIX_STATE_BYTES = "$ShardingMixStateBytes"
        $env:VIVID_SHARDING_MIX_OPERATIONS = "$ShardingMixOperations"
        $env:VIVID_SHARDING_MIX_CAPACITY_BYTES = "$ShardingMixCapacityBytes"
    }
    if ($Mode -eq 'StorageMix') {
        if ($Count -ne 1) { throw '混合存储验收使用一个集群运行，Count 必须为 1。' }
        $env:VIVID_STORAGE_MIX_ACCEPTANCE = '1'
        $env:VIVID_STORAGE_MIX_RECORDS = "$StorageMixRecords"
        $env:VIVID_STORAGE_MIX_VALUE_BYTES = "$StorageMixValueBytes"
        $env:VIVID_STORAGE_MIX_OPERATIONS = "$StorageMixOperations"
        $env:VIVID_STORAGE_MIX_DELAY_MS = "$StorageMixDelayMilliseconds"
        $env:VIVID_STORAGE_MIX_CAPACITY_BYTES = "$StorageMixCapacityBytes"
    }
    if ($Mode -eq 'MultiRegion') {
        if ($Count -ne 1) { throw '三地域演练使用一个集群连续运行，Count 必须为 1。' }
        $env:VIVID_MULTIREGION_ACCEPTANCE = '1'
        $env:VIVID_MULTIREGION_DELAY_MS = "$RegionDelayMilliseconds"
    }
    if ($Mode -eq 'Load') {
        if ($Count -ne 1) { throw '持续负载使用一个集群连续运行，Count 必须为 1。' }
        if ($LoadWorkers -gt $LoadActors) { throw 'LoadWorkers 不能超过 LoadActors。' }
        if ($TimeoutMinutes * 60 -lt $LoadSeconds + 120) { throw '测试超时须比负载时长至少多 120 秒，供启动、恢复和关闭使用。' }
        $env:VIVID_LOAD_ACCEPTANCE_DURATION = "${LoadSeconds}s"
        $env:VIVID_LOAD_ACCEPTANCE_ACTORS = "$LoadActors"
        $env:VIVID_LOAD_ACCEPTANCE_WORKERS = "$LoadWorkers"
        $env:VIVID_LOAD_ACCEPTANCE_SEED = $(if ($Seed -eq 'off') { '1' } else { $Seed })
        $env:VIVID_LOAD_ACCEPTANCE_HEAP_PROFILE = Join-Path $OutputDirectory 'heap.pprof'
    }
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
    $goEnvironment = (& go env -json GOOS GOARCH CGO_ENABLED GOTMPDIR GOCACHE | Out-String) | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0) { throw '无法读取 Go 构建环境。' }
    $summary.goos = $goEnvironment.GOOS
    $summary.goarch = $goEnvironment.GOARCH
    $summary.cgoEnabled = $goEnvironment.CGO_ENABLED
    $summary.goTempDir = $goEnvironment.GOTMPDIR
    $summary.osTempDir = [IO.Path]::GetTempPath()
    $summary.goCache = $goEnvironment.GOCACHE

    $packages = @('.', './internal/...', './pkg/...', './examples/...')
    if ($Mode -eq 'Vet') {
        $stdoutPath = Join-Path $OutputDirectory 'stdout.log'
        $goArguments = @('vet') + $packages
    } else {
        $goArguments = @('test', '-json', "-p=$PackageParallelism", "-parallel=$MaxProcs", "-timeout=${TimeoutMinutes}m", "-count=$Count", "-shuffle=$Seed")
        switch ($Mode) {
            'Checkptr' {
                $goArguments += '-gcflags=all=-d=checkptr=2'
                $packages = @('.', './internal/remoting', './internal/gossip/...', './internal/clusterstore', './internal/actor', './internal/topic', './internal/stream', './internal/delivery', './internal/mailbox', './internal/future', './pkg/testkit', './pkg/metrics/...', './pkg/observability/...')
            }
            'Race' { $goArguments += '-race' }
            'Acceptance' {
                $packages = @('.', './internal/actor', './internal/topic', './internal/stream', './internal/delivery', './internal/mailbox', './internal/future', './internal/clusterstore', './pkg/bootstrap', './internal/gossip', './pkg/clusteradmin', './pkg/testkit', './pkg/metrics/...')
                $goArguments += '-run=^(TestClient_NodeLifecycle|TestSystem_ClusterFacade|TestVirtualEnvironment_.*|TestVirtualKind_.*|TestVirtualCalls_.*|TestReceiveQuota_.*|TestReceiveBudget_.*|TestRequestOutcome_.*|TestIsOverloaded.*|TestExchange.*|TestUDP.*|TestGossipUDP.*|TestOwnedVirtual_ExecutionConditionDoesNotCacheAuthorization|TestTopic_.*|TestStream_.*|TestAsync_.*|TestAsyncMailbox_.*|TestFuture_ObserveConcurrentCompletion|TestDelivery.*|TestConsumer_.*|TestKit_.*|TestProbe_.*|TestHistogram_.*|TestPrometheus_.*|TestOutbox_.*|TestMailboxAdmission_.*|TestBoundedMailbox_.*|TestProtocolRoundTripAndBounds|TestClusterStore_.*|TestStoragePolicy_.*|TestClusterStorage_.*|TestSharding_.*|TestShardedBackup_.*|TestClusterSharding_.*|TestVirtualSharding_.*|TestBusiness.*|TestClusterNodeAdmission_.*|TestMembership_.*|TestActor_Gossip(RestartHistoryBounded|SameAddressRestart|PartitionRecovery)|TestClusterAcceptance(NetworkMatrix|Storage.*)|Test.*ProcessCrash|TestRaftCheckpoint_(Interrupted|ReleasesCapacity)|TestRaftConfigurationRetirement_.*|TestClusterBackup_.*|TestVirtualSession_.*Reclaim.*|TestVirtualState_TCPPartitionRestoresAndFencesInFlightWrite|TestVirtualFailover_TCPPartitionFencesOldOwnerAndAutomaticallyRejoins)$'
            }
            'Load' {
                $packages = @('./internal/actor')
                $goArguments += '-run=^TestClusterAcceptance_ContinuousLoad$'
            }
            'MultiRegion' {
                $packages = @('./internal/actor')
                $goArguments += '-run=^TestClusterAcceptance_MultiRegion$'
            }
            'StorageMix' {
                $packages = @('./internal/actor')
                $goArguments += '-run=^TestClusterAcceptance_StorageMix$'
            }
            'Sharding' {
                $packages = @('.', './internal/actor', './internal/clusterstore', './pkg/clusteradmin')
                $goArguments += '-run=^(TestSharding_.*|TestClusterSharding_.*|TestVirtualSharding_.*|TestShard.*|TestShardedBackup_.*|TestClusterBackup_Shards.*)$'
            }
            'ShardingMix' {
                $packages = @('./internal/actor')
                $goArguments += '-run=^TestClusterAcceptance_ShardingMix$'
            }
            'ShardingExpansion' {
                $packages = @('./internal/actor')
                $goArguments += '-run=^TestClusterAcceptance_ShardingExpansion$'
            }
        }
        $goArguments += $packages
    }
    $summary.command = @('go') + $goArguments
    Write-Host "Go $Mode; seed=$Seed count=$Count GOMAXPROCS=$MaxProcs; GOTMPDIR=$($summary.goTempDir); logs=$OutputDirectory"
    & go @goArguments 1> $stdoutPath 2> $stderrPath
    $exitCode = $LASTEXITCODE
    $summary.exitCode = $exitCode
    $summary.sourceChangedDuringRun = (Get-SourceManifest).sha256 -ne $summary.sourceSHA256
    if ($summary.sourceChangedDuringRun) { throw '运行期间正式范围源码发生变化，本次结果不能对应单一源码指纹。' }

    if ($Mode -ne 'Vet') {
        $passedTests = [Collections.Generic.HashSet[string]]::new()
        $loadOutput = [Text.StringBuilder]::new()
        $regionOutput = [Text.StringBuilder]::new()
        $storageMixOutput = [Text.StringBuilder]::new()
        $shardingMixOutput = [Text.StringBuilder]::new()
        $expansionOutput = [Text.StringBuilder]::new()
        foreach ($line in [IO.File]::ReadLines($stdoutPath)) {
            $event = $line | ConvertFrom-Json
            if ($Mode -eq 'Load' -and $event.Test -eq 'TestClusterAcceptance_ContinuousLoad' -and $event.Output) {
                [void]$loadOutput.Append($event.Output)
            }
            if ($Mode -eq 'MultiRegion' -and $event.Test -eq 'TestClusterAcceptance_MultiRegion' -and $event.Output) {
                [void]$regionOutput.Append($event.Output)
            }
            if ($Mode -eq 'StorageMix' -and $event.Test -eq 'TestClusterAcceptance_StorageMix' -and $event.Output) {
                [void]$storageMixOutput.Append($event.Output)
            }
            if ($Mode -eq 'ShardingMix' -and $event.Test -eq 'TestClusterAcceptance_ShardingMix' -and $event.Output) {
                [void]$shardingMixOutput.Append($event.Output)
            }
            if ($Mode -eq 'ShardingExpansion' -and $event.Test -eq 'TestClusterAcceptance_ShardingExpansion' -and $event.Output) {
                [void]$expansionOutput.Append($event.Output)
            }
            if ($event.Action -eq 'pass') {
                if ($event.Test) { $summary.testsPassed++; [void]$passedTests.Add($event.Test) }
                else { $summary.packagesPassed++ }
            } elseif ($event.Action -eq 'fail') {
                if ($event.Test) { $summary.failedTests += "$($event.Package)/$($event.Test)" }
                else { $summary.failedPackages += $event.Package }
            }
            if ($summary.runtimeFailures.Count -lt 8 -and $event.Output -match '(?m)^(fatal error:|panic:|WARNING: DATA RACE)') {
                $failure = "$($event.Package): $($event.Output.Trim())"
                $summary.runtimeFailures += $failure.Substring(0, [Math]::Min(2048, $failure.Length))
            }
        }
        # 进程中断或测试失败先报告原始原因，不能被后续必需场景检查覆盖。
        if ($exitCode -ne 0) {
            $failures = @($summary.failedPackages) + @($summary.failedTests) + @($summary.runtimeFailures)
            throw "go $Mode 退出码 $exitCode；失败详情：$($failures -join '; ')；检查 stdout 与 stderr 日志。"
        }
        if ($Mode -eq 'Load') {
            # 长报告可能被 go test -json 拆成多个 Output 事件，拼接后按完整日志行提取。
            $loadMatches = [regex]::Matches($loadOutput.ToString(), 'VIVID_LOAD_REPORT (\{[^\r\n]*\})')
            if ($loadMatches.Count -ne 1) {
                throw '持续负载测试没有产生唯一负载报告。'
            }
            $report = $loadMatches[0].Groups[1].Value | ConvertFrom-Json
            $summary.loadReport = 'load-report.json'
            $report | ConvertTo-Json -Depth 12 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.loadReport)
            if (-not $passedTests.Contains('TestClusterAcceptance_ContinuousLoad')) {
                throw '持续负载测试未通过；保留负载报告用于诊断。'
            }
            $loadSeed = $(if ($Seed -eq 'off') { '1' } else { $Seed })
            if ($report.duration_seconds -ne $LoadSeconds -or $report.actors -ne $LoadActors -or
                $report.workers -ne $LoadWorkers -or "$($report.seed)" -ne $loadSeed) {
                throw '负载报告参数与本次调用不一致。'
            }
            if (-not (@($report.samples | Where-Object { $_.after_gc -and $_.phase -eq 'baseline' }).Count) -or
                -not (@($report.samples | Where-Object { $_.after_gc -and $_.phase -eq 'stopped' }).Count)) {
                throw '负载报告缺少基线或停止后的 GC 采样。'
            }
            if (-not (Test-Path -LiteralPath $env:VIVID_LOAD_ACCEPTANCE_HEAP_PROFILE) -or
                (Get-Item -LiteralPath $env:VIVID_LOAD_ACCEPTANCE_HEAP_PROFILE).Length -eq 0) {
                throw '持续负载未生成停止后的堆剖析。'
            }
            $summary.heapProfile = 'heap.pprof'
        }
        if ($Mode -eq 'MultiRegion') {
            $regionMatches = [regex]::Matches($regionOutput.ToString(), 'VIVID_MULTIREGION_REPORT (\{[^\r\n]*\})')
            if ($regionMatches.Count -ne 1) { throw '三地域演练没有产生唯一报告。' }
            $report = $regionMatches[0].Groups[1].Value | ConvertFrom-Json
            $summary.multiRegionReport = 'multiregion-report.json'
            $report | ConvertTo-Json -Depth 12 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.multiRegionReport)
            if (-not $passedTests.Contains('TestClusterAcceptance_MultiRegion')) { throw '三地域演练未通过；保留报告用于诊断。' }
            if ($report.delay_milliseconds -ne $RegionDelayMilliseconds -or
                $report.routing_timeout_milliseconds -ne (6000 + $RegionDelayMilliseconds * 300) -or
                $report.jitter_milliseconds -ne [Math]::Floor($RegionDelayMilliseconds * 2 / 5)) {
                throw '三地域报告延迟参数与本次调用不一致。'
            }
            $expectedPhases = @('all_regions', 'region_partition', 'region_recovery', 'coordinator_restart', 'coordinator_recovery')
            if (($report.phases.name -join ',') -ne ($expectedPhases -join ',') -or
                $report.isolated_region -notin @(0, 1, 2) -or $report.restarts -ne 1 -or $report.takeovers -ne 1 -or
                $report.failbacks -ne 1 -or $report.cross_region_reads -ne 6 -or $report.continued_writes -ne 2 -or
                $report.intraregion_checks -ne 1 -or $report.minority_rejections -ne 2 -or
                $report.audited -lt 3 -or $report.kv_records -lt 3 -or $report.rejected_connections -le 0 -or
                ($RegionDelayMilliseconds -gt 0 -and $report.delayed_frames -le 0)) {
                throw '三地域报告缺少完整故障阶段、自动接管、原 WAL 重启或数据核对证据。'
            }
            $attempts = 0
            foreach ($phase in $report.phases) {
                if ($phase.regions.Count -ne 3) { throw '三地域报告节点分组不完整。' }
                for ($region = 0; $region -lt 3; $region++) {
                    $progress = $phase.regions[$region]
                    $attempts += $progress.attempts
                    if ($phase.name -in @('region_partition', 'coordinator_restart') -and $region -eq $report.isolated_region) { continue }
                    if ($progress.actor_acked -lt 1 -or $progress.kv_acked -lt 1) {
                        throw "阶段 $($phase.name) 地域 $region 没有实际确认 Actor 与 KV 写入。"
                    }
                }
            }
            if ($attempts -ne $report.audited) { throw '三地域演练未逐项核对全部业务操作。' }
        }
        if ($Mode -eq 'StorageMix') {
            $mixMatches = [regex]::Matches($storageMixOutput.ToString(), 'VIVID_STORAGE_MIX_REPORT (\{[^\r\n]*\})')
            if ($mixMatches.Count -ne 1) { throw '混合存储验收没有产生唯一报告。' }
            $report = $mixMatches[0].Groups[1].Value | ConvertFrom-Json
            $summary.storageMixReport = 'storage-mix-report.json'
            $report | ConvertTo-Json -Depth 14 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.storageMixReport)
            if (-not $passedTests.Contains('TestClusterAcceptance_StorageMix')) { throw '混合存储验收未通过；保留原始报告用于诊断。' }
            if ($report.records -ne $StorageMixRecords -or $report.value_bytes -ne $StorageMixValueBytes -or
                $report.operations_per_kind_per_phase -ne $StorageMixOperations -or $report.delay_milliseconds -ne $StorageMixDelayMilliseconds -or
                $report.storage_policy.Bytes -ne $StorageMixCapacityBytes -or $report.storage_policy.Entries -ne [Math]::Max(32768, $StorageMixRecords + 8) -or
                $report.storage_policy.ValueBytes -ne 1048576 -or $report.storage_policy.ActorStateBytes -ne 65536 -or
                $report.prefill_bytes -gt $StorageMixCapacityBytes) {
                throw '混合存储报告参数与本次调用不一致。'
            }
            $expected = @('baseline', 'slow_persistence', 'persistence_recovered', 'compaction', 'coordinator_stopped', 'coordinator_recovered', 'host_partition', 'host_recovered')
            if (($report.phases.name -join ',') -ne ($expected -join ',') -or $report.compactions -ne 3 -or
                $report.original_wal_restarts -ne 1 -or $report.automatic_takeovers -ne 1 -or
                $report.audited_records -ne $StorageMixRecords -or $report.audited_actors -ne [Math]::Min(8, $StorageMixRecords) -or
                $report.synthetic_persistence_completion_waits -lt 1 -or $report.persistence_calls -lt 1 -or $report.resources.Count -ne 9) {
                throw '混合存储报告缺少压缩、真实持久化、原 WAL 重启、接管或最终模型核对证据。'
            }
            foreach ($phase in $report.phases) {
                foreach ($kind in @('shared_store_write', 'actor_state_save', 'ownership_check')) {
                    $series = $phase.series.$kind
                    if ($series.latency_nanoseconds.Count -ne $StorageMixOperations -or $series.confirmed -lt 1 -or
                        $series.confirmed + $series.unknown + $series.failed -ne $StorageMixOperations -or $phase.seconds -le 0 -or
                        ($kind -eq 'ownership_check' -and $series.unknown -ne 0)) {
                        throw "阶段 $($phase.name) 的 $kind 缺少实际完成与完整延迟样本。"
                    }
                }
            }
            # 离线图表直接使用同份原始报告，不加载远程脚本或估算尾延迟。
            $payload = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes(($report | ConvertTo-Json -Depth 14 -Compress)))
            $chart = @'
<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Vivid 混合存储验收</title><style>
:root{color-scheme:light dark;font-family:system-ui,sans-serif}body{margin:auto;padding:24px;max-width:1150px}p{line-height:1.7}svg{width:100%;height:auto;border:1px solid #8885;border-radius:8px}text{fill:currentColor;font-size:12px}table{border-collapse:collapse;width:100%;font-size:13px}th,td{text-align:right;border-bottom:1px solid #8885;padding:8px}th:first-child,td:first-child{text-align:left}.scroll{overflow:auto}select{padding:8px}small{opacity:.75}h1{font-size:24px}.legend span{display:inline-block;margin:12px}
</style><h1>Vivid 混合存储验收</h1><p id="parameters"></p>
<p>同一 TCP/WAL 共识组中并发运行集群共享存储写入、虚拟 Actor 状态保存与归属一致性复核。延迟包含失败及结果未知的原请求，不包含后续只读核对；吞吐按本阶段墙钟时间计算确认操作数。有限样本不代表容量上限或尾延迟保证。慢持久化阶段延迟真实 Save/Sync 完成后的发布边界，并非物理磁盘延迟模型。</p>
<label>比较指标 <select id="measure"><option value="median">请求延迟中位数（毫秒）</option><option value="throughput">确认吞吐（次/秒）</option><option value="samples">实际延迟样本数</option></select></label>
<div class="legend"><span style="color:#4788ef">● 共享存储写入</span><span style="color:#dc8534">● Actor 状态保存</span><span style="color:#32aa83">● 归属复核</span></div><div id="operations"></div>
<h2>资源采样</h2><div class="legend"><span style="color:#4788ef">● 堆分配（MiB）</span><span style="color:#dc8534">● WAL（MiB）</span></div><div id="memory"></div><p>自然堆采样，未主动 GC；WAL 大小不包含独立快照目录。压缩后 WAL 下降不表示完整持久化占用下降。</p>
<div class="scroll"><table><thead><tr><th>阶段/操作</th><th>样本</th><th>确认</th><th>未知</th><th>失败</th><th>只读核对</th><th>最小 ms</th><th>中位 ms</th><th>最大 ms</th><th>确认/秒</th></tr></thead><tbody id="rows"></tbody></table></div>
<h2>资源明细</h2><div class="scroll"><table><thead><tr><th>采样阶段</th><th>堆 MiB</th><th>堆对象</th><th>goroutine</th><th>WAL MiB</th></tr></thead><tbody id="resources"></tbody></table></div><script>
const report=JSON.parse(atob('__PAYLOAD__')), kinds=['shared_store_write','actor_state_save','ownership_check'], colors=['#4788ef','#dc8534','#32aa83'];
const median=a=>{const x=[...a].sort((a,b)=>a-b);return x.length%2?x[x.length>>1]:(x[x.length/2-1]+x[x.length/2])/2}, fix=n=>Number(n).toFixed(3);
document.getElementById('parameters').textContent=`预填 ${report.records} 条 × ${report.value_bytes} 字节，含键前缀共 ${report.prefill_bytes} 字节；组容量 ${report.storage_policy.Bytes} 字节、${report.storage_policy.Entries} 条。每阶段每类 ${report.operations_per_kind_per_phase} 次。持久化完成延迟 ${report.delay_milliseconds} 毫秒，实际经过 ${report.synthetic_persistence_completion_waits} 次；压缩 ${report.compactions} 节点，原 WAL 重启 ${report.original_wal_restarts} 次，自动接管 ${report.automatic_takeovers} 次。`;
function bars(target,labels,values,palette){const W=1050,H=labels.length*53+35,max=Math.max(1,...values.flat()),parts=[`<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="各阶段指标比较">`];labels.forEach((name,i)=>{parts.push(`<text x="8" y="${i*53+25}">${name}</text>`);values[i].forEach((n,j)=>{const y=i*53+8+j*13;parts.push(`<rect x="180" y="${y}" width="${n/max*730}" height="10" fill="${palette[j]}"/><text x="${185+n/max*730}" y="${y+10}">${fix(n)}</text>`)});});parts.push('</svg>');document.getElementById(target).innerHTML=parts.join('')}
function draw(){const mode=document.getElementById('measure').value;bars('operations',report.phases.map(p=>p.name),report.phases.map(p=>kinds.map(k=>mode==='median'?median(p.series[k].latency_nanoseconds)/1e6:mode==='throughput'?p.series[k].confirmed/p.seconds:p.series[k].latency_nanoseconds.length)),colors)}
document.getElementById('measure').onchange=draw;draw();bars('memory',report.resources.map(p=>p.phase),report.resources.map(p=>[p.heap_alloc_bytes/2**20,p.wal_bytes/2**20]),colors);
document.getElementById('rows').innerHTML=report.phases.flatMap(p=>kinds.map(k=>{const s=p.series[k],a=s.latency_nanoseconds;return `<tr><td>${p.name}/${k}</td><td>${a.length}</td><td>${s.confirmed}</td><td>${s.unknown}</td><td>${s.failed}</td><td>${s.read_checks}</td><td>${fix(Math.min(...a)/1e6)}</td><td>${fix(median(a)/1e6)}</td><td>${fix(Math.max(...a)/1e6)}</td><td>${fix(s.confirmed/p.seconds)}</td></tr>`})).join('');
document.getElementById('resources').innerHTML=report.resources.map(p=>`<tr><td>${p.phase}</td><td>${fix(p.heap_alloc_bytes/2**20)}</td><td>${p.heap_objects}</td><td>${p.goroutines}</td><td>${fix(p.wal_bytes/2**20)}</td></tr>`).join('');
</script></html>
'@
            $summary.storageMixChart = 'storage-mix-chart.html'
            $chart.Replace('__PAYLOAD__', $payload) | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.storageMixChart)
        }
        if ($Mode -eq 'ShardingExpansion') {
            $matches = [regex]::Matches($expansionOutput.ToString(), 'VIVID_SHARDING_EXPANSION_REPORT (\{[^\r\n]*\})')
            if ($matches.Count -ne 1) { throw '在线扩容验收没有唯一报告。' }
            $report = $matches[0].Groups[1].Value | ConvertFrom-Json
            $summary.expansionReport = 'sharding-expansion-report.json'
            $report | ConvertTo-Json -Depth 24 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.expansionReport)
            if (-not $passedTests.Contains('TestClusterAcceptance_ShardingExpansion') -or
                $report.requested_seconds -ne $ExpansionSeconds -or $report.duration_seconds -lt $ExpansionSeconds -or
                $report.shards -ne 2 -or $report.actors -ne 4 -or $report.completed_replacements -ne 2 -or
                $report.restarts -ne 3 -or $report.drained_hosts -ne 1 -or -not $report.cold_client_verified -or
                $report.audited_records -ne 4 -or $report.audited_actors -ne 4 -or $report.resources.Count -lt 8 -or
                ($report.phases.name -join ',') -ne 'baseline,replacement_declared,source_restarted,replicas_replaced,host_drained,replicas_restarted,steady') {
                throw '在线扩容缺少持续业务、替换恢复、原节点退出、冷调用方发现或最终模型审计证据。'
            }
            foreach ($phase in $report.phases) {
                if ($phase.seconds -le 0 -or $phase.series.Count -ne 6) { throw '在线扩容阶段不完整。' }
                foreach ($series in $phase.series) {
                    if ($series.attempted -lt 1 -or $series.confirmed -lt 1 -or
                        $series.latency_nanoseconds.Count -ne $series.attempted -or
                        $series.confirmed + $series.unknown + $series.failed -ne $series.attempted) {
                        throw "阶段 $($phase.name) 缺少逐片混合请求和真实确认。"
                    }
                }
            }
        }
        if ($Mode -eq 'ShardingMix') {
            $matches = [regex]::Matches($shardingMixOutput.ToString(), 'VIVID_SHARDING_MIX_REPORT (\{[^\r\n]*\})')
            if ($matches.Count -ne 1) { throw '分片混合验收没有产生唯一报告。' }
            $report = $matches[0].Groups[1].Value | ConvertFrom-Json
            $summary.shardingMixReport = 'sharding-mix-report.json'
            $report | ConvertTo-Json -Depth 24 | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.shardingMixReport)
            if (-not $passedTests.Contains('TestClusterAcceptance_ShardingMix')) { throw '分片混合验收未通过；保留报告用于诊断。' }
            if ($report.shards -ne $ShardingMixShards -or $report.replicas_per_shard -ne $ShardingMixReplicas -or
                $report.records_per_shard -ne $ShardingMixRecords -or $report.value_bytes -ne $ShardingMixValueBytes -or
                $report.state_padding_bytes -ne $ShardingMixStateBytes -or $report.storage_policy.Bytes -ne $ShardingMixCapacityBytes -or
                $report.operations_per_kind_per_healthy_shard_phase -ne $ShardingMixOperations -or $report.layout -ne 'disjoint-replica-sets') {
                throw '分片混合报告参数与本次调用不一致。'
            }
            if (($report.phases.name -join ',') -ne 'baseline,shard_unavailable,shard_recovered,compaction,wal_restarted' -or
                ($report.recoveries.name -join ',') -ne 'quorum_restore,snapshot_wal_restore' -or
                $report.original_wal_restarts -ne ([Math]::Floor($ShardingMixReplicas / 2) + 1 + $ShardingMixReplicas) -or
                $report.compactions -ne $ShardingMixShards * $ShardingMixReplicas -or
                $report.audited_records -ne $ShardingMixShards * $ShardingMixRecords -or $report.audited_actors -ne $ShardingMixShards -or
                $report.resources.Count -ne 6 -or $report.prefill_bytes_per_shard.Count -ne $ShardingMixShards -or
                $report.observations.Count -ne 4 * $ShardingMixShards) {
                throw '分片混合报告缺少独立故障、恢复、压缩或最终数据核对证据。'
            }
            foreach ($phase in $report.phases) {
                if ($phase.shards.Count -ne $ShardingMixShards -or $phase.seconds -le 0) { throw '阶段分片清单不完整。' }
                foreach ($shard in $phase.shards) {
                    $unavailable = $phase.name -eq 'shard_unavailable' -and $shard.id -eq 0
                    $expected = $(if ($unavailable) { 1 } else { $ShardingMixOperations })
                    foreach ($kind in @('shared_store_write', 'actor_state_save', 'ownership_check')) {
                        $series = $shard.series.$kind
                        if ($series.latency_nanoseconds.Count -ne $expected -or $series.confirmed + $series.unknown + $series.failed -ne $expected -or
                            ($unavailable -and $series.confirmed -ne 0) -or (-not $unavailable -and $series.confirmed -lt 1) -or
                            ($kind -eq 'ownership_check' -and $series.unknown -ne 0)) {
                            throw "阶段 $($phase.name) 分片 $($shard.id) $kind 缺少完整样本与真实进展。"
                        }
                    }
                }
            }
            foreach ($recovery in $report.recoveries) {
                if ($recovery.shard -ne 0 -or $recovery.seconds -le 0) { throw '分片恢复计时不完整。' }
            }
            foreach ($observation in $report.observations) {
                $expected = $(if ($observation.phase -eq 'shard_unavailable' -and $observation.shard -eq 0) { 'unavailable' } else { 'available' })
                if ($observation.check.State -ne $expected -or -not $observation.check.Group) {
                    throw '分片多数派诊断与实际故障状态不符。'
                }
            }
            # 图表直接读取已验证的同一份报告，失败与未知原请求也保留在延迟样本中。
            $payload = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes(($report | ConvertTo-Json -Depth 24 -Compress)))
            $chart = @'
<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Vivid 分片混合与恢复验收</title>
<style>:root{color-scheme:light dark;font:14px system-ui}body{max-width:1200px;margin:auto;padding:24px}p{line-height:1.7}svg{width:100%;height:auto}text{fill:currentColor;font-size:12px}table{border-collapse:collapse;width:100%}td,th{padding:8px;border-bottom:1px solid #8885;text-align:right}td:first-child,th:first-child{text-align:left}.scroll{overflow:auto}select{padding:8px}</style>
<h1>分片混合负载与恢复验收</h1><p id="parameters"></p><p>同一进程内真实 TCP/WAL，副本按片独立部署；每片并发共享存储 CAS、Actor 状态保存和归属复核。片零失去多数派时，每类只发送一个请求，其他片实际处理业务。恢复只读核对后继续新操作。有限样本不代表容量上限、P99、真实地域或物理断电结论。</p>
<label>图表 <select id="measure"><option value="median">原请求中位延迟 ms</option><option value="confirmed">确认吞吐 次/秒</option></select></label><div id="chart"></div><div class="scroll"><table><thead><tr><th>阶段 / 分片 / 操作</th><th>样本</th><th>确认</th><th>未知</th><th>失败</th><th>核对</th><th>最小 ms</th><th>中位 ms</th><th>最大 ms</th></tr></thead><tbody id="rows"></tbody></table></div><h2>恢复</h2><div id="recovery"></div><h2>资源</h2><p>自然堆采样，未主动GC；disk_other_bytes 为副本目录中除 WAL 外的文件总量，含独立快照、锁文件及临时文件。不把压缩后 WAL 下降解释为总磁盘占用下降。</p><div class="scroll"><table><thead><tr><th>阶段</th><th>堆 MiB</th><th>堆对象</th><th>goroutine</th><th>WAL MiB</th><th>其他磁盘 MiB</th></tr></thead><tbody id="resources"></tbody></table></div>
<script>const r=JSON.parse(atob('__PAYLOAD__')),kinds=['shared_store_write','actor_state_save','ownership_check'],colors=['#4788ef','#dc8534','#32aa83'],median=a=>{const s=[...a].sort((a,b)=>a-b);return s.length%2?s[s.length>>1]:(s[s.length/2-1]+s[s.length/2])/2},fix=n=>Number(n).toFixed(3),rows=r.phases.flatMap(p=>p.shards.flatMap(s=>kinds.map((k,i)=>({phase:p,shard:s,kind:k,s:s.series[k],color:colors[i]}))));document.getElementById('parameters').textContent=`${r.shards} 片 × ${r.replicas_per_shard} 副本；每片 ${r.records_per_shard} 条 × ${r.value_bytes} 字节，Actor 状态填充 ${r.state_padding_bytes} 字节，每健康阶段每片每类 ${r.operations_per_kind_per_healthy_shard_phase} 次。布局 ${r.layout}。`;
function draw(){const mode=document.getElementById('measure').value,values=rows.map(x=>mode==='median'?median(x.s.latency_nanoseconds)/1e6:x.s.confirmed/x.phase.seconds),max=Math.max(1,...values);document.getElementById('chart').innerHTML=`<svg viewBox="0 0 1150 ${rows.length*25+10}" role="img" aria-label="逐阶段逐片操作指标">${rows.map((x,i)=>`<text x="0" y="${i*25+18}">${x.phase.name}/${x.shard.id}/${x.kind}</text><rect x="470" y="${i*25+4}" width="${values[i]/max*570}" height="16" fill="${x.color}"/><text x="${475+values[i]/max*570}" y="${i*25+17}">${fix(values[i])}</text>`).join('')}</svg>`}document.getElementById('measure').onchange=draw;draw();document.getElementById('rows').innerHTML=rows.map(x=>{const a=x.s.latency_nanoseconds;return `<tr><td>${x.phase.name}/${x.shard.id}/${x.kind}</td><td>${a.length}</td><td>${x.s.confirmed}</td><td>${x.s.unknown}</td><td>${x.s.failed}</td><td>${x.s.read_checks}</td><td>${fix(Math.min(...a)/1e6)}</td><td>${fix(median(a)/1e6)}</td><td>${fix(Math.max(...a)/1e6)}</td></tr>`}).join('');document.getElementById('recovery').textContent=r.recoveries.map(x=>`${x.name}: ${fix(x.seconds)}s (${x.replicas} replicas; ${x.scope})`).join('；');document.getElementById('resources').innerHTML=r.resources.map(x=>`<tr><td>${x.phase}</td><td>${fix(x.heap_alloc_bytes/2**20)}</td><td>${x.heap_objects}</td><td>${x.goroutines}</td><td>${fix(x.wal_bytes/2**20)}</td><td>${fix(x.disk_other_bytes/2**20)}</td></tr>`).join('');</script></html>
'@
            $summary.shardingMixChart = 'sharding-mix-chart.html'
            $chart.Replace('__PAYLOAD__', $payload) | Set-Content -Encoding utf8 -LiteralPath (Join-Path $OutputDirectory $summary.shardingMixChart)
        }
        if ($Mode -eq 'Sharding') {
            $required = @(
                '^TestSharding_ConfigurationAndClone$',
                '^TestSharding_ManifestWALAndSnapshotIdentity$',
                '^TestClusterSharding_TCPRegionalAdmissionMigrationAndRestart$',
                '^TestShardedBackup_PublicBundleRecoveryAndValidation$',
                '^TestClusterSharding_StoreIsolationAndRevisionScope$',
                '^TestVirtualSharding_TCPStatePartitionAndSessionIsolation$'
            )
            foreach ($pattern in $required) {
                if (-not (@($passedTests) -match $pattern)) { $summary.missingScenarios += $pattern }
            }
            if ($summary.missingScenarios.Count -gt 0) {
                throw "分片验收场景未成功执行：$($summary.missingScenarios -join ', ')"
            }
        }
        if ($Mode -eq 'Acceptance') {
            # go test 在表达式未命中测试时也成功；逐项检查，避免验收场景被静默删除。
            $required = @(
                '^TestClient_NodeLifecycle$',
                '^TestSystem_ClusterFacade$',
                '^TestTopic_LocalAtomicAdmissionAndOwnership$',
                '^TestConsumer_ForwardDuringRestart$',
                '^TestKit_RemoteProbeUsesRealCodecAndSender$',
                '^TestKit_CleanupStopsOwnedSystemAndProbe$',
                '^TestProbe_OverflowIsSticky$',
                '^TestHistogram_ConcurrentSnapshotIsCoherent$',
                '^TestPrometheus_FullStatisticsAndStableFormat$',
                '^TestPrometheus_ActorMetricsThroughHTTP$',
                '^TestTopic_ActorRestartReleasesUnacknowledged$',
                '^TestDelivery_ActorRestartRedeliversUnconfirmed$',
                '^TestDelivery_ConsumerRegisteredDuringRestart$',
                '^TestDelivery_StreamClosePreservesPending$',
                '^TestStream_CloseCancelsBlockedSink$',
                '^TestStream_CloseCancelsActorSink$',
                '^TestAsync_RequestCorrelationAndReentrancy$',
                '^TestAsync_CapacityIncludesReadyContinuationsAndRunningTasks$',
                '^TestAsync_CancelAndCallbackQueueHoldAdmission$',
                '^TestAsync_DeferredReplyTCPAndOnce$',
                '^TestAsync_DeferredTimeoutAndActorCleanup$',
                '^TestAsync_RestartDropsOldContinuationAndHandles$',
                '^TestAsync_AdmissionRejectsBeforeDispatchAndSharesReplyBudget$',
                '^TestAsync_CustomMailboxAndInvalidOptions$',
                '^TestAsync_VirtualIdleRetainsPendingAndBoundedContinuation$',
                '^TestAsync_VirtualOwnershipFencesCompletion$',
                '^TestAsync_CallbackPanicUsesSupervision$',
                '^TestAsync_TaskContextDistinguishesDeadlineAndCancel$',
                '^TestAsync_TCPRequestCancellationDoesNotRepeatBusiness$',
                '^TestAsync_RequestTimeoutAndStopWhileNonReentrant$',
                '^TestAsyncMailbox_PausePriorityAndOrdinaryFairness$',
                '^TestAsyncMailbox_SuspensionDoesNotUndoExplicitPause$',
                '^TestFuture_ObserveConcurrentCompletion$',
                '^TestDelivery_TCPLostConfirmationNeverRedeliversWithinSession$',
                '^TestDelivery_TCPReceiverCreditAndMultipleProducers$',
                '^TestDelivery_TCPPartitionRecovery$',
                '^TestDelivery_DurableProducerReopenKeepsIdentityAndOrder$',
                '^TestDelivery_SystemRestartAndActorRestartCleanup$',
                '^TestDelivery_StreamSinkWaitsForBusinessConfirmation$',
                '^TestOutbox_ProcessCrash$',
                '^TestOutbox_RecoveryLockAndCorruption$',
                '^TestDeliveryProducer_StorageFailureStopsWithoutFalseConfirmation$',
                '^TestMailboxAdmission_LocalAskTryTellAndSystemStop$',
                '^TestMailboxAdmission_CustomConsumerForwarding$',
                '^TestMailboxAdmission_PrelaunchConsumerWaitsForRegistration$',
                '^TestMailboxAdmission_PlainTellDoesNotInjectFutureErrors$',
                '^TestMailboxAdmission_TCPAskRejectsImmediately$',
                '^TestMailboxAdmission_VirtualLocalAndRoutedBackpressure$',
                '^TestBoundedMailbox_ConcurrentAdmissionAndRejection$',
                '^TestTopic_TCPFanoutAndPartialFailure$',
                '^TestTopic_LostReplyCancellationAndStop$',
                '^TestTopic_TCPProtocolBoundary$',
                '^TestTopic_GossipRestartRefreshesTargetInstance$',
                '^TestTopic_ActorRestartRollbackAndReplacement$',
                '^TestTopic_TCPPartitionRecovery$',
                '^TestTopic_StreamSourceAndActorSink$',
                '^TestTopic_StreamPublisher$',
                '^TestStream_MapAsyncOrderAndBound$',
                '^TestStream_CancelClosesBlockedSource$',
                '^TestStream_ActorSinkWaitsForReply$',
                '^TestProtocolRoundTripAndBounds$',
                '^TestStoragePolicy_IdentityRecoveryAndSnapshotInstall$',
                '^TestStoragePolicy_BackupAllowsNewGroupCapacity$',
                '^TestClusterStore_CapacityPolicyLearnerSnapshotAndRestart$',
                '^TestClusterStore_PublicTCPAndRecovery$',
                '^TestClusterStore_TCPLostReplyNeverRetries$',
                '^TestClusterStore_TCPPartitionAndLeaderRecovery$',
                '^TestClusterStore_TCPStateCapacity$',
                '^TestBusinessStore_CapacityIsolation$',
                '^TestBusinessStore_EntryIsolation$',
                '^TestClusterNodeAdmission_BindsCurrentConfiguration$',
                '^TestClusterNodeAdmission_DoesNotFollowChangedConfiguration$',
                '^TestMembership_ReclaimsAndRevalidates$',
                '^TestMembership_ResponseIsolation$',
                '^TestMembership_CapacityAndRestartHistory$',
                '^TestMembership_DirectRefreshAndPartitionReentry$',
                '^TestActor_GossipRestartHistoryBounded$',
                '^TestActor_GossipSameAddressRestart$',
                '^TestActor_GossipPartitionRecovery$',
                '^TestClusterAcceptanceNetworkMatrix$',
                '^TestClusterAcceptanceStorageFailure$',
                '^TestClusterAcceptanceStorageCapacity$',
                '^TestClusterAcceptanceStorageSoak$',
                '^Test.*ProcessCrash$',
                '^TestRaftCheckpoint_Interrupted$',
                '^TestRaftCheckpoint_ReleasesCapacity$',
                '^TestRaftConfigurationRetirement_',
                '^TestClusterBackup_',
                '^TestSharding_ConfigurationAndClone$',
                '^TestSharding_ManifestWALAndSnapshotIdentity$',
                '^TestClusterSharding_TCPRegionalAdmissionMigrationAndRestart$',
                '^TestShardedBackup_PublicBundleRecoveryAndValidation$',
                '^TestClusterSharding_StoreIsolationAndRevisionScope$',
                '^TestVirtualSharding_TCPStatePartitionAndSessionIsolation$',
                '^TestVirtualSession_.*Reclaim',
                '^TestClusterBackup_PublicStartRestoresBusiness$',
                '^TestClusterBackup_KVOnlyPublicRecovery$',
                '^TestClusterBackup_KVCapacityDoesNotBlockNewRegistration$',
                '^TestClusterBackup_RejectsInternalRecordsAndOldFormat$',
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
