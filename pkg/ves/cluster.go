package ves

import (
	"time"

	"github.com/kercylan98/vivid"
)

// ClusterMembersChangedEvent 在本地接受成员更新或自身状态迁移后发布。
// Snapshot 为变更后的只读快照；重复或迟到的旧版本不触发事件。
type ClusterMembersChangedEvent struct {
	Snapshot vivid.ClusterSnapshot
}

// ClusterReachabilityChangedEvent 在本地直接往返观察变化或过期时发布，不传播到其他节点。
// Snapshot 与成员事件共用 LocalID 和本地 Revision，可按相同规则处理交错结果。
type ClusterReachabilityChangedEvent struct {
	Snapshot vivid.ClusterSnapshot
}

// ClusterGossipTrafficRecord 为本节点实际处理的 Gossip 操作聚合，不表示 TCP 连接或对端接收确认。
// Direction 为 dispatch、receive 或 timeout；Transport 为 remoting 或 udp。
// dispatch 表示交给 Remoting 或 UDP 有界发送队列，receive 表示协议校验通过；timeout 仅指直接探测预算耗尽。
// Message 为 ping、pong、ack、probe、membership_request、membership_response；Purpose 保留协议原有的加入、周期、发现或退出原因。
type ClusterGossipTrafficRecord struct {
	PeerAddress     string
	Direction       string
	Transport       string
	Message         string
	Purpose         string
	Count           uint64
	FirstObservedAt time.Time
	LastObservedAt  time.Time
}

// ClusterGossipTrafficEvent 仅在显式启用时发布，每批最多 128 条，最多每秒一批。
// Dropped 表示本批因条目额度丢弃的操作数量；订阅和下游处理仍需自行限流。
// Records 及时间窗口均为本地观察，不包含消息内容，不证明全网流量完整。
type ClusterGossipTrafficEvent struct {
	LocalID      string
	LocalAddress string
	WindowStart  time.Time
	WindowEnd    time.Time
	Records      []ClusterGossipTrafficRecord
	Dropped      uint64
}
