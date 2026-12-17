package vivid

import (
	"context"
	"time"
)

// ReliableDelivery 提供有界的点对点可靠通道；本地与远程使用同一协议及业务 Codec。
// 不依赖集群或协调节点，名称在接收系统内唯一；连接认证沿用 Remoting。
type ReliableDelivery interface {
	Consumer(name string, options ...DeliveryConsumerOption) (DeliveryConsumer, error)
	ConsumerActor(name string, owner EventStreamContext, options ...DeliveryConsumerOption) (DeliveryConsumer, error)
	Producer(address, consumer string, options ...DeliveryProducerOption) (DeliveryProducer, error)
}

// DeliveryConsumer 保留未确认事件。只允许一个 Next 调用者，Actor 消费不能再调用 Next。
// Close 不撤销已开始的业务处理；Actor 重启、消费者重建或会话过期后可能重新交付，业务须使用稳定消息身份去重。
type DeliveryConsumer interface {
	Next(ctx context.Context) (DeliveryEvent, error)
	Close()
	Done() <-chan struct{}
}

// DeliveryEvent 只有 Confirm 后才释放接收额度并推进该生产者的下一条。
// Confirm 不会持久化业务副作用；旧消费实例或已过期会话返回 ErrorDeliveryStale。
type DeliveryEvent interface {
	Message() Message
	ProducerID() string
	Sequence() uint64
	Confirm() error
}

// DeliveryProducer 单次编码并保存待发消息，按顺序重传到确认；每个生产者最多一条在远端未确认。
// Enqueue 只等待本地接纳，满时立即拒绝；Wait 的取消不移除已接纳消息。
// Close 停止重传并等待收尾，磁盘待发消息保留，可从原路径重新打开。
type DeliveryProducer interface {
	Enqueue(ctx context.Context, message Message) (DeliveryReceipt, error)
	Send(ctx context.Context, message Message) error
	Stats() DeliveryProducerStats
	Close() error
	Done() <-chan struct{}
	Err() error
}

// DeliveryReceipt 的身份在磁盘恢复后保持不变；Wait 超时表示确认未知，不能另行重发业务消息。
type DeliveryReceipt interface {
	ProducerID() string
	Sequence() uint64
	Wait(ctx context.Context) error
	Done() <-chan struct{}
}

type DeliveryProducerStats struct {
	Pending, PendingBytes int
	Confirmed             uint64
	LastError             error // 最近一次传输或背压错误；后台仍可恢复，终止状态通过 Err 查询
}

type DeliveryProducerOptions struct {
	Capacity, MaxBytes int
	RetryInterval      time.Duration
	OutboxPath         string // 可选独占磁盘文件；恢复时目标地址与名称必须相同
}
type DeliveryProducerOption func(*DeliveryProducerOptions)

func WithDeliveryProducerCapacity(n int) DeliveryProducerOption {
	return func(o *DeliveryProducerOptions) { o.Capacity = n }
}
func WithDeliveryProducerMaxBytes(n int) DeliveryProducerOption {
	return func(o *DeliveryProducerOptions) { o.MaxBytes = n }
}
func WithDeliveryRetryInterval(d time.Duration) DeliveryProducerOption {
	return func(o *DeliveryProducerOptions) { o.RetryInterval = d }
}
func WithDeliveryOutbox(path string) DeliveryProducerOption {
	return func(o *DeliveryProducerOptions) { o.OutboxPath = path }
}

type DeliveryConsumerOptions struct{ Capacity, MaxBytes int }
type DeliveryConsumerOption func(*DeliveryConsumerOptions)

func WithDeliveryConsumerCapacity(n int) DeliveryConsumerOption {
	return func(o *DeliveryConsumerOptions) { o.Capacity = n }
}
func WithDeliveryConsumerMaxBytes(n int) DeliveryConsumerOption {
	return func(o *DeliveryConsumerOptions) { o.MaxBytes = n }
}
