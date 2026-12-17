package vivid

import "context"

// Topic 提供同名集群中的临时广播；不保存历史、不重投，成功表示节点接纳，尚未完成业务处理。
// Publish 同步等待，默认总预算为 5 秒；成员发现视图决定本次目标，不提供全局订阅屏障。
type Topic interface {
	Publish(ctx context.Context, message Message) (TopicPublishResult, error)
	// Subscribe 创建本节点的独立消费队列。必须 Close；系统停止也会关闭。
	Subscribe(options ...TopicSubscriptionOption) (TopicSubscription, error)
	// SubscribeActor 投递 TopicEvent 到本系统 Actor 的邮箱，每次确认后才投递下一条。
	// Actor 收尾或失败初始化后自动取消；成功重启保留订阅并丢弃旧实例的未确认事件。不可使用远程或解析引用。
	SubscribeActor(owner EventStreamContext, options ...TopicSubscriptionOption) (TopicSubscription, error)
}

// TopicSubscription 保留有限条待消费及待确认事件；满时发布者收到明确拒绝。
// Close 丢弃未完成事件，不能撤销已开始的业务处理。
// 成功接纳不检查业务解码结果，Next 解码失败会返回错误并关闭订阅。
// Next 仅允许一个消费者，不得与 SubscribeActor 的自动消费混用。
type TopicSubscription interface {
	Next(ctx context.Context) (TopicEvent, error)
	Close()
	Done() <-chan struct{}
}

// TopicEvent 在 Ack 前持续占用订阅和节点额度。Ack 可重复调用，不代表持久化或恰好一次处理。
type TopicEvent interface {
	Topic() string
	Message() Message
	Ack()
}

type TopicSubscriptionOptions struct {
	Capacity int // 默认 64 条，包含已经交给消费者但尚未确认的事件
	MaxBytes int // 默认 1 MiB，按序列化负载计量
}

type TopicSubscriptionOption func(*TopicSubscriptionOptions)

func WithTopicSubscriptionCapacity(capacity int) TopicSubscriptionOption {
	return func(o *TopicSubscriptionOptions) { o.Capacity = capacity }
}

func WithTopicSubscriptionMaxBytes(bytes int) TopicSubscriptionOption {
	return func(o *TopicSubscriptionOptions) { o.MaxBytes = bytes }
}

// TopicPublishResult 按地址排序；部分节点成功时仍返回其他节点的错误，不回滚或重试。
type TopicPublishResult struct{ Nodes []TopicNodeResult }

type TopicNodeResult struct {
	Address     string
	InstanceID  string
	Subscribers int   // 当前节点接纳的订阅数，零表示本次没有订阅者
	Error       error // 超时或断线为 ErrorTopicOutcomeUnknown，可能已经接纳
}
