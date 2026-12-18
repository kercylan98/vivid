package observability

import (
	"context"
	"errors"
	"sync/atomic"
)

type exportItem struct {
	event   Event
	bytes   int
	barrier chan struct{}
}
type exportState struct {
	queue    chan exportItem
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	bytes    atomic.Int64
	errors   atomic.Uint64
	exported atomic.Uint64
}

func (o *Observer) startExport() {
	ctx, cancel := context.WithCancel(context.Background())
	o.export = &exportState{queue: make(chan exportItem, o.options.ExportQueue), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go o.exportLoop()
}

// 调用时由 o.mu 保护统计；只做非阻塞入队，exporter 不在生产者线程运行。
func (o *Observer) enqueueExport(e Event, size int) {
	x := o.export
	for {
		bytes := x.bytes.Load()
		if bytes+int64(size) > int64(o.options.MaxBytes) {
			o.coverage.ExportDropped++
			return
		}
		if x.bytes.CompareAndSwap(bytes, bytes+int64(size)) {
			break
		}
	}
	select {
	case x.queue <- exportItem{event: e, bytes: size}:
	default:
		x.bytes.Add(-int64(size))
		o.coverage.ExportDropped++
	}
}

func (o *Observer) exportLoop() {
	x := o.export
	defer close(x.done)
	for {
		var item exportItem
		select {
		case <-x.ctx.Done():
			return
		case item = <-x.queue:
		}
		if item.barrier != nil {
			close(item.barrier)
			continue
		}
		batch := make([]Event, 0, 64)
		batch = append(batch, item.event)
		x.bytes.Add(-int64(item.bytes))
		var barrier chan struct{}
	drain:
		for len(batch) < 64 {
			select {
			case item = <-x.queue:
				if item.barrier != nil {
					barrier = item.barrier
					break drain
				}
				batch = append(batch, item.event)
				x.bytes.Add(-int64(item.bytes))
			default:
				break drain
			}
		}
		for _, exporter := range o.options.Exporters {
			if x.ctx.Err() != nil {
				return
			}
			// 每个 exporter 得到自己的切片，不能改写后继 exporter 的批次。
			if err := callExport(x.ctx, exporter, append([]Event(nil), batch...)); err != nil {
				x.errors.Add(1)
			}
		}
		x.exported.Add(uint64(len(batch)))
		if barrier != nil {
			close(barrier)
		}
	}
}

func callExport(ctx context.Context, exporter Exporter, events []Event) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("observability: exporter panic")
		}
	}()
	return exporter.Export(ctx, events)
}

// Flush 只等待调用前已入队的记录，ctx 截止不创建替代 worker 或重发导出。
func (o *Observer) Flush(ctx context.Context) error {
	if ctx == nil {
		return ErrOptions
	}
	if o == nil || o.export == nil {
		return nil
	}
	x := o.export
	barrier := make(chan struct{})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-x.done:
		return nil
	case <-x.ctx.Done():
		return x.ctx.Err()
	case x.queue <- exportItem{barrier: barrier}:
	}
	select {
	case <-barrier:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-x.done:
		return nil
	case <-x.ctx.Done():
		return x.ctx.Err()
	}
}

// Close 停止接纳观测，等待有界刷新后取消后台工作；忽略取消的 exporter 不会阻塞本方法。
// 同一 observer 关闭后不能重新启用；仍允许读取已保留快照。
func (o *Observer) Close(ctx context.Context) error {
	if ctx == nil {
		return ErrOptions
	}
	if o == nil {
		return nil
	}
	o.closed.Store(true)
	if o.export == nil {
		return nil
	}
	err := o.Flush(ctx)
	o.export.cancel()
	if err != nil {
		return err
	}
	select {
	case <-o.export.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
