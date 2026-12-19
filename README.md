# Vivid

English | [简体中文](README.zh-CN.md)

[![Go Reference](https://pkg.go.dev/badge/github.com/kercylan98/vivid.svg)](https://pkg.go.dev/github.com/kercylan98/vivid)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](https://golang.org)
[![Go Report Card](https://goreportcard.com/badge/github.com/kercylan98/vivid)](https://goreportcard.com/report/github.com/kercylan98/vivid)
[![GitHub release](https://img.shields.io/github/release/kercylan98/vivid.svg)](https://github.com/kercylan98/vivid/releases)
[![GitHub stars](https://img.shields.io/github/stars/kercylan98/vivid.svg?style=social&label=Stars)](https://github.com/kercylan98/vivid)

**Vivid** is a high-performance, type-safe Actor model library for Go. It provides Actor systems, message passing, remote communication, and supervision strategies for building scalable, highly concurrent distributed applications.

> **Note:** Vivid is under active development, and APIs may change. Review the [release notes](https://github.com/kercylan98/vivid/releases) before using it in production.

## Contents

- [Features](#features)
- [Requirements and installation](#requirements-and-installation)
- [Architecture overview](#architecture-overview)
- [Use cases](#use-cases)
- [Documentation and Wiki](#documentation-and-wiki)
- [Version compatibility](#version-compatibility)
- [Security and contributing](#security-and-contributing)
- [License and resources](#license-and-resources)

## Features

- **Actor model:** Actor systems, contexts, references, Tell/Ask, and PipeTo.
- **Location-transparent delivery:** Unified ActorRef addressing with automatic local and remote routing.
- **Virtual Actors:** Create logical references with `kind.Ref(key)`; activation is local without cluster configuration and uses cluster ownership when a cluster is configured. No separate routing switch is required.
- **Routers and services:** Worker Pools, explicit Groups and discovered service Groups with round robin, random, consistent hash and custom selection; ordinary Tell/Ask, bounded mailboxes and lifecycle-bound local/cluster service registration. See [the guide](docs/content/docs/basics/router.mdx) and [example](examples/router).
- **Remote communication:** Built-in Remoting for communication between Actors on different nodes.
- **Supervision:** OneForOne and OneForAll strategies with restart, stop, resume, and escalation.
- **Scheduling:** Once, Loop, and Cron tasks.
- **Behavior stack and stashing:** Stash/Unstash and behavior switching for state machines.
- **Lifecycle and monitoring:** Lifecycle hooks, Watch/Unwatch, metrics, and an event stream.
- **Testing and observability:** TestKit with automatic cleanup, bounded message probes, and Prometheus metric scraping.
- **Application publish/subscribe:** Cluster Topics, bounded subscription queues, per-node admission results, and consumption acknowledgements.
- **Typed stream processing:** Demand-driven transformations, bounded prefetch and asynchronous mapping, with Topic sources and Actor sinks.
- **Reliable delivery and backpressure:** Point-to-point acknowledgements, ordered retransmission, bounded pending delivery, and optional recovery from disk; bounded Actor mailboxes and local TryTell admission.
- **Asynchronous application programming:** Request and task continuations within the mailbox, configurable reentrancy, bounded in-flight work, and one-time deferred replies.
- **Cluster shared storage:** Namespace isolation, strongly consistent reads, versioned updates, and conditional deletes, backed by built-in persistence and majority replication.
- **Extensibility:** Custom mailboxes, type-safe messages, and error chains.

## Requirements and installation

- **Go:** 1.27 or later.
- **Install:**

```bash
go get github.com/kercylan98/vivid
```

Direct Go dependencies are used as follows:

| Use | Modules |
| --- | --- |
| Runtime: identifiers, Cron scheduling, and platform-specific system calls | `github.com/google/uuid`, `github.com/robfig/cron/v3`, `golang.org/x/sys` |
| OpenTelemetry adapter in `pkg/observability/otel` | `go.opentelemetry.io/otel`, `go.opentelemetry.io/otel/trace` |
| Repository tests | `github.com/stretchr/testify` |

The OpenTelemetry adapter is imported separately from the runtime. [go.mod](go.mod) records direct and indirect Go dependencies and their versions; the packages your application imports determine its build dependencies. The documentation site's Node.js dependencies are listed separately in [docs/package.json](docs/package.json).

## Architecture overview

### Actor system

```mermaid
graph TB
    AS[ActorSystem] --> |manages| AC1[Actor 1]
    AS --> |manages| AC2[Actor 2]
    AS --> |manages| AC3[Actor 3]
    AC1 --> |creates child| AC1_1[Child Actor 1-1]
    AC1 --> |creates child| AC1_2[Child Actor 1-2]
    AC2 --> |creates child| AC2_1[Child Actor 2-1]
    AS --> |provides| ES[EventStream]
    AS --> |provides| SC[Scheduler]
    AS --> |provides| MC[Metrics]
    AS --> |optional| RS[Remoting Server]
    RS -.-> |network communication| RS2[Remote Node]
    RS2 --> |manages| RAC[Remote Actor]
    style AS fill:#e1f5ff
    style RS fill:#fff4e1
    style RS2 fill:#fff4e1
```

### Message passing

```mermaid
sequenceDiagram
    participant Sender as Sender Actor
    participant Mailbox as Mailbox
    participant Receiver as Receiver Actor
    participant Context as ActorContext
    Sender->>Mailbox: Tell/Ask message
    Mailbox->>Context: Dispatch message
    Context->>Receiver: OnReceive(ctx)
    Receiver->>Context: Handle message
    Context->>Sender: Reply (optional, Ask pattern)
```

## Use cases

- Distributed systems, highly concurrent services, and communication between microservices.
- State machines, event-driven applications, scheduled tasks, fault tolerance, and automatic recovery.

## Documentation and Wiki

| Resource | Link |
|----------|------|
| **Wiki** | [English Wiki](https://kercylan98.github.io/vivid/docs) |
| **API reference** | [pkg.go.dev](https://pkg.go.dev/github.com/kercylan98/vivid) |
| **Deployment practices** | [Single node, clusters, Kubernetes, and multiple regions](docs/content/docs/cluster/deployment-guides/index.mdx) |
| **Release notes** | [Releases](https://github.com/kercylan98/vivid/releases) |

## Version compatibility

From **1.0.0**, Vivid follows [Semantic Versioning](https://semver.org/): MAJOR for incompatible changes, MINOR for backward-compatible additions, and PATCH for backward-compatible fixes. Compatibility is not guaranteed before 1.0.0.

## Security and contributing

- **Security:** Report vulnerabilities through [GitHub Security Advisories](https://github.com/kercylan98/vivid/security/advisories). Use issues for non-sensitive reports.
- **Contributing:** Fork the repository, create a feature branch, commit your changes (preferably using [Conventional Commits](https://www.conventionalcommits.org/)), and open a pull request. Run `go test ./...` and `go vet ./...` to validate all Go packages. CI covers Linux, Windows, pointer checks, and race detection on Linux.

## License and resources

- **License:** [MIT](LICENSE).
- [Actor model (Wikipedia)](https://en.wikipedia.org/wiki/Actor_model) · [Original paper](https://www.ijcai.org/Proceedings/73/Papers/027B.pdf).
