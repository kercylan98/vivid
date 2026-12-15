# 集群验收

在仓库根目录使用 PowerShell 7、ripgrep（`rg`）和 Go 1.27：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode Acceptance
```

短验收覆盖网络延迟与抖动、单向帧中断、反复断连、存储故障和容量边界，以及已有进程崩溃、配置退休、会话回收、备份恢复和分区后旧所有者隔离场景。脚本逐项确认关键测试已成功执行；表达式未命中测试会失败。

重复故障验收可显式增加轮数，种子同时用于 Go 测试顺序和存储故障序列：

```powershell
pwsh -NoProfile -File ./scripts/validate.ps1 -Mode Acceptance -Count 20 -Seed 42 -StorageRounds 64 -MaxProcs 2 -TimeoutMinutes 90
```

`Count` 范围 1–100，`StorageRounds` 范围 1–256，`MaxProcs` 范围 1–8；默认包并发为 1，默认每包超时 15 分钟。长稳模式重复有界故障场景，存储长稳场景循环写入、压缩与关闭重开；它不代表跨机器持续业务负载或物理断电验证。

日志默认写入系统临时目录，也可传入 `-OutputDirectory`。`stdout.jsonl` 保留 `go test -json` 原始事件，`stderr.log` 保留诊断，`summary.json` 记录提交、工作区修改状态、源码 SHA256、实际工具链、GOOS/GOARCH/CGO、参数、结果及缺失场景。`source.json` 列出根包、internal、pkg、examples 的 Go 文件及 go.mod/go.sum，按统一换行计算文本指纹；运行期间该范围源码变化会失败。本地未提交修改也会参与指纹及运行。

GitHub Actions 的 `Test` 工作流分别运行 Linux/Windows 常规测试、指针检查和独立 Linux race；`Cluster acceptance` 在推送与 PR 时执行短验收，手动触发可选 `soak`、重复次数、种子和 CPU 额度。长稳默认至少重复 20 次、存储故障 64 轮，每包超时 90 分钟，整个作业上限 120 分钟；未配置定时任务。结果与原始日志保留为 Actions artifacts 14 天。

所有脚本使用 `GOTOOLCHAIN=local` 并验证实际版本为 Go 1.27。公开 `setup-go` 若无法获取该工具链，工作流明确失败并保存错误记录，不自动降低版本。Linux race 需要 CGO 和 C 编译器；本机缺少它们时不能将常规测试结果当作 race 结果。
