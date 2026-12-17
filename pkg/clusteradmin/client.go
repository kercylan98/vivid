// Package clusteradmin 提供显式引入的本地集群运维工具，不属于业务 Actor 的日常接口。
package clusteradmin

import (
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/actor"
	"github.com/kercylan98/vivid/internal/clusterstore"
)

// Client 绑定本地系统，生命周期由系统管理；不提供远程运维认证或部署进程的能力。
type Client struct{ management *actor.ClusterManagement }

func New(system vivid.ActorSystem) (*Client, error) {
	management, err := actor.NewClusterManagement(system)
	if err != nil {
		return nil, err
	}
	return &Client{management: management}, nil
}

// Shard 选择本地业务分片的运维入口，复用状态、成员接纳及变更操作。
// 原 Client 仍管理控制组；返回句柄不创建副本，也不授予写入资格。
func (c *Client) Shard(id uint32) (*Client, error) {
	management, err := c.management.Shard(id)
	if err != nil {
		return nil, err
	}
	return &Client{management: management}, nil
}

// Ready 等待本次启动的初始加入结果。它属于启动编排和诊断，不是业务请求前置条件。
// 省略或非正超时持续等待；超时或关闭 Future 仅结束本次等待，不取消节点加入。
func (c *Client) Ready(timeout ...time.Duration) vivid.Future[vivid.ClusterJoinResult] {
	return c.management.Ready(timeout...)
}

// Snapshot 查询本地成员及可达性观察。它用于诊断和管理，不提供写入或接管授权。
// 等待规则与 Ask 相同，返回的快照不随后续成员变化而更新。
func (c *Client) Snapshot(timeout ...time.Duration) vivid.Future[vivid.ClusterSnapshot] {
	return c.management.Snapshot(timeout...)
}

// NodeRequest 登记新节点的稳定编号、广告地址及地域；超时默认 5 秒，包含内部排队。
type NodeRequest = clusterstore.CoordinationLearnerRequest

// NodePreparation 是本地已应用的准备状态；仅 NodeReserved 提供首次启动凭据。
// 结果不是线性一致读，不表示节点已经在线、追平或取得投票权。
type NodePreparation = clusterstore.CoordinationLearnerPreparation

// NodeError 保留准备结果未知时的日志位置，供查询和诊断使用，不证明操作已提交。
type NodeError = clusterstore.CoordinationLearnerError

type NodePhase = clusterstore.CoordinationLearnerPhase

const (
	NodeUnregistered = clusterstore.CoordinationLearnerUnregistered
	NodeRegistered   = clusterstore.CoordinationLearnerRegistered
	NodeReserved     = clusterstore.CoordinationLearnerReserved
	NodeAdmitted     = clusterstore.CoordinationLearnerAdmitted
	NodeRemoved      = clusterstore.CoordinationLearnerRemoved
)

// Status 查询本地协调副本的观察，不提供持续健康或多数派授权；等待规则与 Ask 相同。
func (c *Client) Status(timeout ...time.Duration) vivid.Future[vivid.CoordinationStatus] {
	return c.management.Status(timeout...)
}

// Configuration 查询本地稳定配置与在途变更，不保证远端已同步。
func (c *Client) Configuration(timeout ...time.Duration) vivid.Future[vivid.CoordinationConfiguration] {
	return c.management.Configuration(timeout...)
}

// PrepareNode 在本地 Leader 准备新接收节点，不创建远端进程；引导凭据须通过可信通道传递。
// 不自动转发或重试，结果未知后先查询 Node。
func (c *Client) PrepareNode(request NodeRequest) vivid.Future[NodePreparation] {
	return c.management.PrepareNode(request)
}

// Node 查询准备进度，不写入、不证明历史请求结果；等待规则与 Ask 相同。
func (c *Client) Node(id uint64, timeout ...time.Duration) vivid.Future[NodePreparation] {
	return c.management.Node(id, timeout...)
}

// AddNode 在本地 Leader 等待目标确认准备凭据并接纳为非投票副本，内部复核当前配置。
// timeout 默认 5 秒，包含排队和确认；不自动重试，超时或关闭 Future 不撤销在途操作。
// 结果未知后查询 Node 与 Configuration，不能盲目重发；晋升通过 ChangeMembers 完成。
func (c *Client) AddNode(id uint64, timeout ...time.Duration) vivid.Future[vivid.CoordinationConfigurationResult] {
	var budget time.Duration
	if len(timeout) > 0 {
		budget = timeout[0]
	}
	return c.management.AddNode(id, budget)
}

// ReplaceMember 保存持久化替换意图；目标须先准备；可在启动目标前声明，随后通过 AddNode 接纳。
// 成功只表示意图已提交，进度通过 Configuration 查询；不自动重试未知请求。
func (c *Client) ReplaceMember(request vivid.CoordinationMemberReplacement) vivid.Future[vivid.CoordinationMemberReplacementStatus] {
	return c.management.ReplaceMember(request)
}

// ChangeMembers 提交完整角色配置；保留版本核对和多数派约束，不自动转发或重试。
func (c *Client) ChangeMembers(request vivid.CoordinationConfigurationChange) vivid.Future[vivid.CoordinationConfigurationResult] {
	return c.management.ChangeMembers(request)
}

// DrainVirtualActors 永久关闭本节点的虚拟激活与准入，并等待实例结束及归属释放。
// 省略超时使用系统 StopTimeout，非正值一直等待；超时不撤销排空，不迁移业务状态。
// 必须在本系统 Actor 的消息处理、创建及收尾回调之外调用，避免等待自身完成。
func (c *Client) DrainVirtualActors(timeout ...time.Duration) error {
	return c.management.DrainVirtualActors(timeout...)
}

// LookupOwnership 一致性查询虚拟归属，不激活业务；省略或非正超时使用虚拟路由预算。
func (c *Client) LookupOwnership(kind, name string, timeout ...time.Duration) vivid.Future[vivid.VirtualActorOwnership] {
	return c.management.LookupOwnership(kind, name, timeout...)
}

// RevokeOwnership 仅用于调用方已停止或可靠隔离旧所有者后的人工恢复。
// 按完整快照和代次撤销，不停止旧实例或重发未知写入；等待规则与 LookupOwnership 相同。
func (c *Client) RevokeOwnership(expected vivid.VirtualActorOwnership, timeout ...time.Duration) vivid.Future[bool] {
	return c.management.RevokeOwnership(expected, timeout...)
}
