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

GitHub Actions 的 `Test` 工作流分别运行 Linux/Windows 常规测试、指针检查和独立 Linux race；`Cluster acceptance` 在推送与 PR 时执行短验收，手动触发可选 `soak` 或 `load`。`soak` 默认至少重复 20 次、存储故障 64 轮，每包超时 90 分钟；`load` 使用独立时长、Actor 数和写入者参数，默认持续 120 秒。整个作业上限 120 分钟；未配置定时任务。结果与原始日志保留为 Actions artifacts 14 天。

所有脚本使用 `GOTOOLCHAIN=local` 并验证实际版本为 Go 1.27。公开 `setup-go` 若无法获取该工具链，工作流明确失败并保存错误记录，不自动降低版本。Linux race 需要 CGO 和 C 编译器；本机缺少它们时不能将常规测试结果当作 race 结果。

可靠投递与背压验收覆盖真实 TCP 的消费额度、丢失确认后的同序号去重、断链恢复、磁盘待发队列独占/损坏拒绝/进程非正常退出恢复，以及 Actor 创建回滚、成功/失败重启和系统重建。包含有界邮箱的执行中额度、多生产者竞争、暂停下系统优先级、远程 Ask 拒绝及虚拟路由过载；Stream.ToDelivery 以业务确认推进。主入口仍为 `scripts/validate.ps1 -Mode Acceptance`，脚本逐项核对核心测试实际成功。

异步业务验收包括关联与重入、真实 TCP 延迟回复及取消、共享在途准入、未退出任务保留额度、显式暂停与普通消息公平调度、续接 panic 监督恢复、成功重启隔离、停止清理和虚拟 Actor 空闲/失权边界。取消与超时不重发业务，延迟回复只完成一次。
