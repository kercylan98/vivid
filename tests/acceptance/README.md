# 集群验收

在仓库根目录使用 PowerShell 7、Git 和 Go 1.27：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode Acceptance
```

短验收覆盖网络延迟与抖动、单向帧中断、反复断连、存储故障和容量边界，以及已有进程崩溃、配置退休、会话回收、备份恢复和分区后旧所有者隔离场景。脚本逐项确认关键测试已成功执行；表达式未命中测试会失败。

业务 Topic 与流处理验收包含：真实 TCP 三节点广播与部分拒绝、消费确认后的额度释放、回执丢失后不重投、集群名称与启动实例隔离、断链恢复、Actor 重启与创建回滚清理，以及 Topic → Stream → Actor 的背压链路。流处理还验证异步并发上限与输出顺序、取消、错误和 panic 收尾。它们使用临时在线事件，不提供历史重放或持久消息队列的验收结论。

重复故障验收可显式增加轮数，种子同时用于 Go 测试顺序和存储故障序列：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode Acceptance -Count 20 -Seed 42 -StorageRounds 64 -MaxProcs 2 -TimeoutMinutes 90
```

`Count` 范围 1–100，`StorageRounds` 范围 1–256，`MaxProcs` 范围 1–8；默认包并发为 1，默认每包超时 15 分钟。长稳模式重复有界故障场景，存储长稳场景循环写入、压缩与关闭重开；它不代表跨机器持续业务负载或物理断电验证。

持续模拟负载使用同一个集群，在多个虚拟 Actor 连续写入状态期间穿插宿主分区、恢复和协调节点重启，无需业务应用：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode Load -LoadSeconds 120 -LoadActors 8 -LoadWorkers 2 -Seed 1
```

`LoadSeconds` 范围 5–1800，`LoadActors` 范围 2–256，`LoadWorkers` 范围 1–16 且不超过 Actor 数；`Count` 必须为 1。时长是负载阶段的下限，启动、故障恢复和关闭另需时间；`TimeoutMinutes` 须比负载时长至少多 2 分钟。每个 Actor 只有一个写入者，每次业务写入只发送一次；结果未知时只读核对已保存状态，再使用新操作编号继续，避免通过重放掩盖重复写入问题。报告记录写入、核对及各故障阶段进度，并采样实际堆内存、goroutine 和 WAL 大小。资源采样用于观察趋势，单次短时运行不能证明不存在泄漏，也不代表容量上限或真实跨地域、断电验证。

资源报告的 `after_gc: false` 表示自然运行采样，`after_gc: true` 表示主动 GC 后采样；后者在初始业务进展后、约每分钟的完整故障循环结束时及全部系统停止后采集。GC 期间业务继续运行，这些采样用于检查存活堆，不作为吞吐或延迟基准。协调节点重启共用网络夹具的清理入口，只保留当前系统；独立回归通过弱引用检查旧系统可以回收。

日志默认写入系统临时目录，也可传入 `-OutputDirectory`。`stdout.jsonl` 保留 `go test -json` 原始事件，`stderr.log` 保留诊断，`summary.json` 记录提交、工作区修改状态、源码 SHA256、实际工具链、GOOS/GOARCH/CGO、参数、结果及缺失场景。持续负载另保存 `load-report.json` 和停止后 GC 的 `heap.pprof`；脚本确认测试实际通过、报告参数一致且具有初始及停止后的 GC 采样与堆剖析。可用 `go tool pprof -top -inuse_space <输出目录>/heap.pprof` 分析采样到的保留来源；采样剖析不是逐对象精确计量。`source.json` 列出根包、internal、pkg、examples 的 Go 文件、go.mod/go.sum 及验收脚本，按统一换行计算文本指纹；运行期间该范围源码变化会失败。本地未提交修改也会参与指纹及运行。

GitHub Actions 的 `Test` 工作流分别运行 Linux/Windows 常规测试、指针检查和独立 Linux race；`Cluster acceptance` 在推送与 PR 时执行短验收，手动触发可选 `soak`、`load`、`multiregion` 或 `storagemix`。`soak` 默认至少重复 20 次、存储故障 64 轮，每包超时 90 分钟；`load` 使用独立时长、Actor 数和写入者参数，默认持续 120 秒。整个作业上限 120 分钟；未配置定时任务。结果与原始日志保留为 Actions artifacts 14 天。

所有脚本使用 `GOTOOLCHAIN=local` 并验证实际版本为 Go 1.27。公开 `setup-go` 若无法获取该工具链，工作流明确失败并保存错误记录，不自动降低版本。Linux race 需要 CGO 和 C 编译器；本机缺少它们时不能将常规测试结果当作 race 结果。

混合存储验收先预填共享存储，再在同一真实 TCP/WAL 共识组内并发执行共享存储 CAS、虚拟 Actor 状态保存与归属一致性复核：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode StorageMix -StorageMixRecords 128 -StorageMixValueBytes 4096 -StorageMixOperations 16 -StorageMixDelayMilliseconds 10
```

`StorageMixRecords` 为 1–32768，`StorageMixValueBytes` 为 64–1048576；`StorageMixOperations` 为每阶段每类 4–4096 次操作；`StorageMixDelayMilliseconds` 为 1–100 毫秒。`StorageMixCapacityBytes` 默认 16777216（16 MiB），最多 134217728（128 MiB）；全部协调副本、宿主和调用方使用同一策略，记录数额度至少为预填数量加八，其他保护值使用默认值。预填前计算命名空间前缀、键与值的总量，超出声明容量立即失败。默认场景约预填 512 KiB 值数据；所有预填均实际复制并刷盘，不用虚构记录代替数据。此入口不会在短验收中隐式运行，`Count` 必须为 1。

例如检查超过默认 16 MiB 的实际预填、压缩与恢复路径：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode StorageMix -StorageMixRecords 600 -StorageMixValueBytes 32768 -StorageMixCapacityBytes 33554432 -StorageMixOperations 4
```

阶段包括健康基线、持久化完成延迟、恢复、并行压缩、一个协调节点停机、原 WAL 重启、宿主隔离自动接管及恢复。持久化延迟通过测试专用 Metrics 回调在真实 Save/Sync 完成后延迟发布边界，不替换或跳过刷盘，也不是存储设备的延迟模型。每次业务写入只发送一次，未知结果只读核对旧值或本次新值，然后使用新的操作编号。最后逐条核对预填记录及每个 Actor 的完整状态链。

输出 `storage-mix-report.json` 和无需网络的 `storage-mix-chart.html`：保留每阶段每类原请求的全部延迟样本、确认/未知/失败次数、只读核对次数及阶段墙钟时间，并采样自然堆、goroutine 和 WAL 大小。图表可切换延迟中位数、确认吞吐和实际样本数；失败或未知请求的原始延迟仍计入样本，后续只读核对时间不算作原写入延迟。WAL 采样不含独立快照目录，不能把压缩后 WAL 下降解释成完整磁盘占用下降。有限次数的单机验收只用于比较资源竞争与恢复成本，不证明容量上限、P95/P99 保证或真实地域、物理断电行为。

可靠投递与背压验收覆盖真实 TCP 的消费额度、丢失确认后的同序号去重、断链恢复、磁盘待发队列独占/损坏拒绝/进程非正常退出恢复，以及 Actor 创建回滚、成功/失败重启和系统重建。包含有界邮箱的执行中额度、多生产者竞争、暂停下系统优先级、远程 Ask 拒绝及虚拟路由过载；Stream.ToDelivery 以业务确认推进。主入口仍为 `scripts/validate.ps1 -Mode Acceptance`，脚本逐项核对核心测试实际成功。

异步业务验收包括关联与重入、真实 TCP 延迟回复及取消、共享在途准入、未退出任务保留额度、显式暂停与普通消息公平调度、续接 panic 监督恢复、成功重启隔离、停止清理和虚拟 Actor 空闲/失权边界。取消与超时不重发业务，延迟回复只完成一次。

GitHub Actions 的 storagemix 配置提供 standard 与 xpanded 两档，分别使用 128 × 4 KiB 默认容量及 600 × 32 KiB / 32 MiB 容量；两平台独立保留原始报告和交互图表，不在普通推送时自动增加该负载。

混合报告仅把写入结果未知协议错误及无法判断结果的 Ask 超时计入 unknown；明确拒绝、已收到的业务失败和只读归属复核失败计入 failed。每类样本数等于 confirmed + unknown + failed；所有写入错误后仍只读核对，原业务请求不重发。

分片验收使用 `./scripts/validate.ps1 -Mode Sharding -OutputDirectory ./validation/sharding`，覆盖声明与持久化身份、独立 TCP/WAL 恢复、共享存储分片与完整版本、逐片会话隔离、地域约束和全分片备份恢复；缺失关键场景时脚本失败。它是有限正确性验收，不是横向吞吐或地域延迟基准。

分片混合负载与恢复容量验收使用显式入口，不在短验收或常规测试中自动增加成本：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode ShardingMix -ShardingMixShards 2 -ShardingMixReplicas 3 -ShardingMixRecords 32 -ShardingMixValueBytes 4096 -ShardingMixStateBytes 1024 -ShardingMixOperations 8
```

`ShardingMixShards` 为 1–4，`ShardingMixReplicas` 为 1 或 3；各片使用独立副本集合，总副本数为两者乘积。`ShardingMixRecords` 为每片实际预填记录数（1–4096），`ShardingMixValueBytes` 为单值字节数（64–1048576），`ShardingMixStateBytes` 为每个 Actor 除状态链 JSON 外实际保存的字符串填充字节（64–61440），`ShardingMixOperations` 为每个健康阶段、每片、每类请求数（1–1024）。`ShardingMixCapacityBytes` 为每片共享存储容量保护（默认 16 MiB，最多 128 MiB），预填包含规范键开销；不适配该容量的参数会失败。`Count` 必须为 1。

一个集群同时运行每片的共享存储 CAS、虚拟 Actor 状态保存和归属多数派复核。阶段为 `baseline`、`shard_unavailable`、`shard_recovered`、`compaction`、`wal_restarted`。故障阶段实际停止片零的投票多数，该片每类仅发送一个独立请求并要求拒绝或结果未知；其他片仍须实际完成三类请求。单片部署没有其他业务片，其故障阶段不产生其他片进展证据。未知写入仅保存候选状态，恢复后只读核对旧值或本次新值，再生成新操作；不重发原业务。全部记录及 Actor 状态链最终逐项核对。

原 WAL 恢复与压缩后片零全部副本重启，均从开始启动副本起计时，不含停止耗时；前者计至一致性读取与未知结果核对完成，后者计至一致性读取完成，报告 `scope` 明确记录边界，不将启动返回当作业务可用。诊断同时使用实际 `Check` 多数派读取及可用本地副本 `Observe`；故障期不能因本地仍保留 Leader 角色便宣称可用。各片独立且同进程、磁盘、CPU 与网络共享，该演练不表示物理资源隔离或真实跨地域。

输出 `sharding-mix-report.json` 和 `sharding-mix-chart.html`。原始 JSON 保留逐阶段、逐片、三类操作的全部请求延迟、确认/未知/失败次数与只读核对数，另有每片预填字节、诊断快照、压缩数量、原 WAL 重启数量、恢复耗时及自然堆/goroutine/WAL/快照文件采样。图表从同份报告生成，支持中位延迟与阶段确认吞吐，保留失败请求原延迟；后续核对等待不计入原请求延迟。`disk_other_bytes` 统计副本目录中除 WAL 外的文件，包含快照、锁文件及临时文件；有限样本不能用来承诺容量上限、P95/P99、无泄漏或物理断电持久化。

建议在其他测试结束后依次比较同样每片负载：1 片 × 3 副本、2 片 × 3 副本、2 片 × 3 副本并增大状态填充至 16384 字节、4 片 × 1 副本。分片数变化时总业务量也按片数增长，不能将总吞吐变化直接解释为等负载加速比。GitHub Actions 的 `shardingmix` 手动配置提供上述 `single`、`partitioned`、`large-state`、`many` 四档，分别保存两平台原始证据；不默认随推送执行。

在线扩缩容持续验收使用 `./scripts/validate.ps1 -Mode ShardingExpansion -ExpansionSeconds 60`。`Count` 必须为 1，时长为持续负载下限（15–1800 秒），正式验收至少 60 秒。两片从各一个投票副本开始，运行四个虚拟 Actor 与四条共享记录，持续进行状态保存、CAS 与归属复核。新节点编号和地域不在初始目录预声明，通过多数派准备、Learner 接纳及持久化替换意图完成副本转移；覆盖原 Leader 在等待接纳时原 WAL 重启、旧副本全部退出、旧宿主排空、新代次恢复、目标副本原 WAL 重启，以及保留原目录的新客户端通过存活 Gossip 入口发现当前副本。进程部署由夹具显式执行，不声称框架自动部署。

`sharding-expansion-report.json` 保留每个阶段、每片和每类操作的全部请求延迟、尝试/确认/未知/失败及只读核对次数；每条独立工作通道每次尝试后等待 40 ms，未排队的目标请求不算积压。自然堆、goroutine、WAL、实际在途、峰值在途、本地共识排队及待提交写入均实际采样。最长确认间隙是独立通道两次成功之间的墙钟间隔，不是 P99 或全部业务的停机时间。所有未知写入只读核对旧值或候选新值，不重发；最终审计全部记录的值/完整版本与 Actor 状态链。GitHub Actions 的 `expansion` 为显式手动入口，使用 `load_seconds`（至少 60 秒），不默认随推送增加成本。
