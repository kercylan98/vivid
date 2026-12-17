package vivid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	pipeline "github.com/kercylan98/vivid/internal/stream"
)

// Stream 是单次消费的类型化管线。连接算子即转移所有权，分支须创建独立源。
// 默认在下游读取时才推进；仅 Buffer 和 MapAsync 启动有界后台任务。
// 回调须响应 Context，且不得直接使用 ActorContext；业务状态仍在 Actor 邮箱中操作。
type Stream[T any] struct{ cursor *pipeline.Cursor[T] }

// NewStream 创建自定义需求驱动源；返回 io.EOF 表示正常结束。close 可与 next 并发执行。
func NewStream[T any](next func(context.Context) (T, error), close func()) *Stream[T] {
	if next == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[T]{cursor: pipeline.New(next, close)}
}

// StreamFromSlice 复制切片，元素内的指针和引用仍由调用方按不可变对象使用。
func StreamFromSlice[T any](values []T) *Stream[T] { return &Stream[T]{cursor: pipeline.Slice(values)} }

// StreamFromChannel 不关闭调用方 channel；发送方需自行响应取消，避免永久阻塞。
func StreamFromChannel[T any](values <-chan T) *Stream[T] {
	if values == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[T]{cursor: pipeline.Channel(values)}
}

// StreamFromTopic 接管订阅，在请求下一条输入时确认前一条；关闭管线时取消订阅。
// 类型不符会终止管线。Buffer、Batch、MapAsync 会预取，Ack 表示管线已读取该输入。
func StreamFromTopic[T any](subscription TopicSubscription) *Stream[T] {
	if subscription == nil {
		panic(ErrorIllegalArgument)
	}
	var mu sync.Mutex
	var previous TopicEvent
	var closed bool
	return NewStream(func(ctx context.Context) (T, error) {
		mu.Lock()
		old := previous
		previous = nil
		mu.Unlock()
		if old != nil {
			old.Ack()
		}
		event, err := subscription.Next(ctx)
		if err != nil {
			var zero T
			return zero, err
		}
		value, ok := event.Message().(T)
		if !ok {
			event.Ack()
			var zero T
			return zero, ErrorFutureMessageTypeMismatch
		}
		mu.Lock()
		if !closed {
			previous = event
		}
		mu.Unlock()
		return value, nil
	}, func() { mu.Lock(); closed = true; previous = nil; mu.Unlock(); subscription.Close() })
}

func (s *Stream[T]) take() *pipeline.Cursor[T] {
	if s == nil || !s.cursor.Claim() {
		panic(ErrorStreamConsumed)
	}
	return s.cursor
}

// Close 取消管线，释放上游；可重复调用，无法强行中断忽略 Context 的用户回调。
func (s *Stream[T]) Close() {
	if s != nil && s.cursor != nil {
		s.cursor.Close()
	}
}

// Map 按输入顺序转换类型，不预取上游。
func (s *Stream[T]) Map[U any](fn func(context.Context, T) (U, error)) *Stream[U] {
	if fn == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[U]{cursor: pipeline.Map(s.take(), fn)}
}

// Filter 保留满足条件的输入，不启动后台任务。
func (s *Stream[T]) Filter(fn func(context.Context, T) (bool, error)) *Stream[T] {
	if fn == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[T]{cursor: pipeline.Filter(s.take(), fn)}
}

// FlatMap 将每条输入展开为切片；不会修改返回切片，回调后需保持其内容不变。
func (s *Stream[T]) FlatMap[U any](fn func(context.Context, T) ([]U, error)) *Stream[U] {
	if fn == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[U]{cursor: pipeline.FlatMap(s.take(), fn)}
}

// Take 最多消费 count 条；count 为零时不读取源。
func (s *Stream[T]) Take(count int) *Stream[T] {
	if count < 0 {
		panic(ErrorIllegalArgument)
	}
	return &Stream[T]{cursor: pipeline.Take(s.take(), count)}
}

// StreamBatch 按 size 聚合，源正常结束时输出最后一个不足大小的批次。
func StreamBatch[T any](s *Stream[T], size int) *Stream[[]T] {
	if size < 1 {
		panic(ErrorIllegalArgument)
	}
	return &Stream[[]T]{cursor: pipeline.Batch(s.take(), size)}
}

// Buffer 配置有限预取队列，另有生产和消费中的元素。
func (s *Stream[T]) Buffer(capacity int) *Stream[T] {
	if capacity < 1 {
		panic(ErrorIllegalArgument)
	}
	return &Stream[T]{cursor: pipeline.Buffer(s.take(), capacity)}
}

// MapAsync 有限并发转换，结果保留输入顺序；回调须并发安全并响应取消。
func (s *Stream[T]) MapAsync[U any](parallelism int, fn func(context.Context, T) (U, error)) *Stream[U] {
	if parallelism < 1 || fn == nil {
		panic(ErrorIllegalArgument)
	}
	return &Stream[U]{cursor: pipeline.MapAsync(s.take(), parallelism, fn)}
}

// ForEach 同步运行，每条处理完成后才请求下一条，首个错误或 panic 终止整个管线。
func (s *Stream[T]) ForEach(ctx context.Context, consume func(context.Context, T) error) (err error) {
	if ctx == nil || consume == nil {
		return ErrorIllegalArgument
	}
	cursor := s.take()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(cursor.Context(), cancel)
	defer func() { stop(); cancel() }()
	defer func() {
		cursor.Close()
		if terminal := cursor.Err(); err == nil && terminal != nil && !errors.Is(terminal, io.EOF) && !errors.Is(terminal, context.Canceled) {
			err = terminal
		}
	}()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("stream sink panic: %v", p)
		}
	}()
	for {
		value, err := cursor.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := consume(ctx, value); err != nil {
			return err
		}
	}
}

// Collect 最多收集 limit 条，源超过限制时返回 ErrorIllegalArgument，防止无界收集。
func (s *Stream[T]) Collect(ctx context.Context, limit int) ([]T, error) {
	if limit < 1 {
		return nil, ErrorIllegalArgument
	}
	var values []T
	err := s.ForEach(ctx, func(_ context.Context, value T) error {
		if len(values) == limit {
			return ErrorIllegalArgument.WithMessage("stream collect limit exceeded")
		}
		values = append(values, value)
		return nil
	})
	return values, err
}

// ToActor 顺序 Ask，目标在业务处理结束后 Reply 才推进；超时和取消不撤回已发送消息，不重投。
// 应在 Actor 消息线程之外运行，并显式传入系统或独立 ActorLiaison。
func (s *Stream[T]) ToActor(ctx context.Context, system ActorLiaison, target ActorRef) error {
	if system == nil || target == nil {
		return ErrorIllegalArgument
	}
	return s.ForEach(ctx, func(ctx context.Context, value T) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		timeout := []time.Duration(nil)
		if deadline, ok := ctx.Deadline(); ok {
			timeout = []time.Duration{time.Until(deadline)}
		}
		future := system.Ask(target, value, timeout...)
		stop := context.AfterFunc(ctx, func() { future.Close(ctx.Err()) })
		defer stop()
		return future.Wait()
	})
}

// ToTopic 逐条发布，当前条目的所有节点接纳后才读取下一条；部分拒绝或结果未知立即结束。
func (s *Stream[T]) ToTopic(ctx context.Context, topic Topic) error {
	if topic == nil {
		return ErrorIllegalArgument
	}
	return s.ForEach(ctx, func(ctx context.Context, value T) error { _, err := topic.Publish(ctx, value); return err })
}

// ToDelivery 逐条等待消费者显式确认后推进。取消不删除生产者已经接纳的消息，生产者由调用方关闭。
func (s *Stream[T]) ToDelivery(ctx context.Context, producer DeliveryProducer) error {
	if producer == nil {
		return ErrorIllegalArgument
	}
	return s.ForEach(ctx, func(ctx context.Context, value T) error { return producer.Send(ctx, value) })
}
