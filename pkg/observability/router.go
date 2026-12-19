package observability

import "time"

// RouterState 在 Router 的串行边界发布，查询无需向 Router 发送消息。
// Routed 只记录投递尝试；邮箱拒绝和业务结果由对应阶段单独报告。
type RouterState struct {
	Availability      Availability `json:"availability"`
	UpdatedAt         time.Time    `json:"updatedAt"`
	Targets           int          `json:"targets"`
	Received          uint64       `json:"received"`
	Routed            uint64       `json:"routed"`
	Rejected          uint64       `json:"rejected"`
	Broadcasts        uint64       `json:"broadcasts"`
	DiscoveryAt       time.Time    `json:"discoveryAt"`
	DiscoveryComplete bool         `json:"discoveryComplete"`
	DiscoveryFailed   bool         `json:"discoveryFailed"`
	WorkerFailed      bool         `json:"workerFailed"`
}
