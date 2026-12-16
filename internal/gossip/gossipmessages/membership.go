package gossipmessages

import "github.com/kercylan98/vivid/internal/gossip/endpoint"

// MembershipRequest 只核实目标地址当前实例，不携带转发视图或业务授权。
type MembershipRequest struct {
	ClusterName string
	OriginID    string
	Sequence    uint64
}

// MembershipResponse 回显本次请求，旧响应不能接纳到新的观察窗口。
type MembershipResponse struct {
	ClusterName string
	OriginID    string
	Sequence    uint64
	Info        *endpoint.Information
	Revision    uint64
}
