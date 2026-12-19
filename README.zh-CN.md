# Vivid

[English](README.md) | 简体中文

[![Go Reference](https://pkg.go.dev/badge/github.com/kercylan98/vivid.svg)](https://pkg.go.dev/github.com/kercylan98/vivid)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](https://golang.org)
[![Go Report Card](https://goreportcard.com/badge/github.com/kercylan98/vivid)](https://goreportcard.com/report/github.com/kercylan98/vivid)
[![GitHub release](https://img.shields.io/github/release/kercylan98/vivid.svg)](https://github.com/kercylan98/vivid/releases)
[![GitHub stars](https://img.shields.io/github/stars/kercylan98/vivid.svg?style=social&label=Stars)](https://github.com/kercylan98/vivid)

**Vivid** 是高性能、类型安全的 Go Actor 模型库，提供完整 Actor 系统、消息传递、远程通信与监督策略，用于构建可扩展、高并发的分布式应用。

> **注意**：项目处于活跃开发阶段，API 可能变更。生产使用前请查看 [更新日志](https://github.com/kercylan98/vivid/releases)。

## 目录

- [特性](#特性)
- [系统要求与安装](#系统要求与安装)
- [架构概览](#架构概览)
- [应用场景](#应用场景)
- [文档与 Wiki](#文档与-wiki)
- [版本兼容性](#版本兼容性)
- [安全与贡献](#安全与贡献)
- [许可证与资源](#许可证与资源)

## 特性

- **完整 Actor 模型**：Actor 系统、上下文、引用，Tell/Ask 与 PipeTo
- **网络透明投递**：通过 ActorRef 统一寻址，本地/远程自动路由
- **虚拟 Actor**：通过 `kind.Ref(key)` 创建逻辑引用；未配置集群时本地激活，配置集群后自动按集群归属路由，无需额外开关
- **Router 与服务发现**：Worker Pool、显式 Group 和服务 Group，支持轮询、随机、一致性哈希及自定义策略，沿用 Tell/Ask、有界邮箱和生命周期绑定的本地或集群服务登记。参见[指南](docs/content/docs/basics/router.zh.mdx)与[示例](examples/router)。
- **远程通信**：内置 Remoting，跨节点 Actor 通信
- **监督策略**：OneForOne/OneForAll，重启、停止、恢复、升级
- **调度**：Once、Loop、Cron 等
- **行为栈与暂存**：Stash/Unstash、行为切换，适合状态机
- **生命周期与监控**：生命周期钩子、Watch/Unwatch、Metrics、事件流
- **测试与观测**：自动清理的 TestKit、有界消息探针与 Prometheus 指标抓取
- **业务发布订阅**：集群 Topic、有界订阅队列、逐节点接纳结果与消费确认
- **类型化流处理**：需求驱动转换、有界预取与异步映射，接通 Topic 源及 Actor Sink
- **可靠投递与背压**：点对点确认、顺序重传、有界待发与可选磁盘恢复；有界 Actor 邮箱及本地 TryTell 准入
- **异步业务编程**：邮箱内请求与任务续接、可配置重入、有界在途额度和一次性延迟回复
- **集群共享存储**：命名空间隔离、强一致读取、版本更新与条件删除，复用内置持久化及多数派复制
- **可扩展**：自定义邮箱、类型安全消息、错误链

## 系统要求与安装

- **Go**：1.27+
- **安装**：

```bash
go get github.com/kercylan98/vivid
```

Go 直接依赖按以下用途使用：

| 用途 | 模块 |
| --- | --- |
| 运行时：标识符、Cron 调度与平台系统调用 | `github.com/google/uuid`、`github.com/robfig/cron/v3`、`golang.org/x/sys` |
| `pkg/observability/otel` 中的 OpenTelemetry 适配器 | `go.opentelemetry.io/otel`、`go.opentelemetry.io/otel/trace` |
| 仓库测试 | `github.com/stretchr/testify` |

OpenTelemetry 适配器与运行时分开导入。[go.mod](go.mod) 记录 Go 直接、间接依赖及其版本；应用实际导入的包决定构建依赖。文档站点的 Node.js 依赖单独记录在 [docs/package.json](docs/package.json)。

## 架构概览

### Actor 系统

```mermaid
graph TB
    AS[ActorSystem] --> |管理| AC1[Actor 1]
    AS --> |管理| AC2[Actor 2]
    AS --> |管理| AC3[Actor 3]
    AC1 --> |创建子 Actor| AC1_1[Child Actor 1-1]
    AC1 --> |创建子 Actor| AC1_2[Child Actor 1-2]
    AC2 --> |创建子 Actor| AC2_1[Child Actor 2-1]
    AS --> |提供| ES[EventStream]
    AS --> |提供| SC[Scheduler]
    AS --> |提供| MC[Metrics]
    AS --> |可选| RS[Remoting Server]
    RS -.-> |网络通信| RS2[Remote Node]
    RS2 --> |管理| RAC[Remote Actor]
    style AS fill:#e1f5ff
    style RS fill:#fff4e1
    style RS2 fill:#fff4e1
```

### 消息传递

```mermaid
sequenceDiagram
    participant Sender as 发送者 Actor
    participant Mailbox as 邮箱 (Mailbox)
    participant Receiver as 接收者 Actor
    participant Context as ActorContext
    Sender->>Mailbox: Tell/Ask 消息
    Mailbox->>Context: 分发消息
    Context->>Receiver: OnReceive(ctx)
    Receiver->>Context: 处理消息
    Context->>Sender: Reply (可选，Ask 模式)
```

## 应用场景

- 分布式系统、高并发服务、微服务间通信
- 状态机、事件驱动、定时/周期/Cron 任务、容错与自动恢复

## 文档与 Wiki

| 资源 | 链接 |
|------|------|
| **Wiki** | [中文 Wiki](https://kercylan98.github.io/vivid/zh/docs) |
| **API 文档** | [pkg.go.dev](https://pkg.go.dev/github.com/kercylan98/vivid) |
| **部署实践** | [单机、集群、Kubernetes 与多地域](docs/content/docs/cluster/deployment-guides/index.zh.mdx) |
| **更新日志** | [Releases](https://github.com/kercylan98/vivid/releases) |

## 版本兼容性

自 **1.0.0** 起遵循 [语义化版本](https://semver.org/lang/zh-CN/)：MAJOR 为不兼容变更，MINOR 为兼容新增，PATCH 为兼容修复。1.0.0 之前不保证兼容性。

## 安全与贡献

- **安全**：请通过 [GitHub Security Advisories](https://github.com/kercylan98/vivid/security/advisories) 报告漏洞；非敏感问题可提 Issue。
- **贡献**：Fork → 特性分支 → 提交（建议 [Conventional Commits](https://www.conventionalcommits.org/)）→ 发起 PR。运行 `go test ./...` 和 `go vet ./...` 验证全部 Go 包。CI 配置覆盖 Linux、Windows、指针检查及 Linux 竞争检查。

## 许可证与资源

- **许可证**：[MIT](LICENSE)
- [Actor 模型 (Wikipedia)](https://en.wikipedia.org/wiki/Actor_model) · [原始论文](https://www.ijcai.org/Proceedings/73/Papers/027B.pdf)
