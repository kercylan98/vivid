// Package stream 实现单次消费的需求驱动管线。
package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// Cursor 串行读取，Close 可与等待中的 Next 并发。回调需响应 Context。
type Cursor[T any] struct {
	pull     func(context.Context) (T, error)
	release  func()
	gate     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	claimed  atomic.Bool
	mu       sync.Mutex
	terminal error
}

func New[T any](pull func(context.Context) (T, error), release func()) *Cursor[T] {
	ctx, cancel := context.WithCancel(context.Background())
	return &Cursor[T]{pull: pull, release: release, gate: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
}

func (c *Cursor[T]) Claim() bool { return c != nil && c.claimed.CompareAndSwap(false, true) }

func (c *Cursor[T]) Close() { c.end(context.Canceled) }

func (c *Cursor[T]) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.terminal = err
		release := c.release
		c.release = nil
		c.pull = nil
		c.mu.Unlock()
		c.cancel()
		if release != nil {
			defer func() {
				if p := recover(); p != nil {
					c.mu.Lock()
					c.terminal = fmt.Errorf("stream close panic: %v", p)
					c.mu.Unlock()
				}
			}()
			release()
		}
	})
}

func (c *Cursor[T]) Err() error { c.mu.Lock(); defer c.mu.Unlock(); return c.terminal }

// Context 随当前游标结束而取消，供消费回调关联管线生命周期。
func (c *Cursor[T]) Context() context.Context { return c.ctx }

func (c *Cursor[T]) Next(ctx context.Context) (value T, err error) {
	if ctx == nil {
		return value, errors.New("stream context is nil")
	}
	if err = ctx.Err(); err != nil {
		return value, err
	}
	select {
	case <-ctx.Done():
		return value, ctx.Err()
	case <-c.ctx.Done():
		return value, c.Err()
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	c.mu.Lock()
	terminal, pull := c.terminal, c.pull
	c.mu.Unlock()
	if terminal != nil {
		return value, terminal
	}
	call, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer func() { stop(); cancel() }()
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("stream callback panic: %v", p)
		}
		if err != nil {
			c.end(err)
			err = c.Err()
		}
	}()
	value, err = pull(call)
	if terminal := c.Err(); terminal != nil {
		err = terminal
	} else if call.Err() != nil {
		err = call.Err()
	}
	return
}

func Slice[T any](values []T) *Cursor[T] {
	values = append([]T(nil), values...)
	index := 0
	return New(func(context.Context) (T, error) {
		if index == len(values) {
			var zero T
			return zero, io.EOF
		}
		value := values[index]
		var zero T
		values[index] = zero
		index++
		return value, nil
	}, nil)
}

func Channel[T any](values <-chan T) *Cursor[T] {
	return New(func(ctx context.Context) (T, error) {
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case value, ok := <-values:
			if !ok {
				return value, io.EOF
			}
			return value, nil
		}
	}, nil)
}

func Map[A, B any](in *Cursor[A], fn func(context.Context, A) (B, error)) *Cursor[B] {
	return New(func(ctx context.Context) (B, error) {
		value, err := in.Next(ctx)
		if err != nil {
			var zero B
			return zero, err
		}
		return fn(ctx, value)
	}, in.Close)
}

func Filter[T any](in *Cursor[T], fn func(context.Context, T) (bool, error)) *Cursor[T] {
	return New(func(ctx context.Context) (T, error) {
		for {
			value, err := in.Next(ctx)
			if err != nil {
				return value, err
			}
			keep, err := fn(ctx, value)
			if err != nil {
				return value, err
			}
			if keep {
				return value, nil
			}
		}
	}, in.Close)
}

func FlatMap[A, B any](in *Cursor[A], fn func(context.Context, A) ([]B, error)) *Cursor[B] {
	var pending []B
	return New(func(ctx context.Context) (B, error) {
		for len(pending) == 0 {
			value, err := in.Next(ctx)
			if err != nil {
				var zero B
				return zero, err
			}
			pending, err = fn(ctx, value)
			if err != nil {
				var zero B
				return zero, err
			}
		}
		value := pending[0]
		pending = pending[1:]
		if len(pending) == 0 {
			pending = nil
		}
		return value, nil
	}, in.Close)
}

func Take[T any](in *Cursor[T], count int) *Cursor[T] {
	return New(func(ctx context.Context) (T, error) {
		if count == 0 {
			in.Close()
			var zero T
			return zero, io.EOF
		}
		value, err := in.Next(ctx)
		if err == nil {
			count--
		}
		return value, err
	}, in.Close)
}

func Batch[T any](in *Cursor[T], size int) *Cursor[[]T] {
	return New(func(ctx context.Context) ([]T, error) {
		values := make([]T, 0, size)
		for len(values) < size {
			value, err := in.Next(ctx)
			if err != nil {
				if errors.Is(err, io.EOF) && len(values) > 0 {
					return values, nil
				}
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	}, in.Close)
}

type item[T any] struct {
	value T
	err   error
}

// Buffer 只在首次读取时启动一个生产任务，队列有界，关闭传播到整个上游。
func Buffer[T any](in *Cursor[T], size int) *Cursor[T] {
	ctx, cancel := context.WithCancel(context.Background())
	queue := make(chan item[T], size)
	var once sync.Once
	return New(func(call context.Context) (T, error) {
		once.Do(func() {
			go func() {
				defer close(queue)
				for {
					value, err := in.Next(ctx)
					select {
					case queue <- item[T]{value, err}:
					case <-ctx.Done():
						return
					}
					if err != nil {
						return
					}
				}
			}()
		})
		select {
		case <-call.Done():
			var zero T
			return zero, call.Err()
		case entry, ok := <-queue:
			if !ok {
				var zero T
				return zero, io.EOF
			}
			return entry.value, entry.err
		}
	}, func() { cancel(); in.Close() })
}

// MapAsync 同时保留最多 parallelism 个工作项，结果按输入顺序输出。
func MapAsync[A, B any](in *Cursor[A], parallelism int, fn func(context.Context, A) (B, error)) *Cursor[B] {
	ctx, cancel := context.WithCancel(context.Background())
	order := make(chan chan item[B], parallelism)
	slots := make(chan struct{}, parallelism)
	var once sync.Once
	output := New(func(call context.Context) (B, error) {
		once.Do(func() {
			go func() {
				defer close(order)
				for {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						return
					}
					value, err := in.Next(ctx)
					result := make(chan item[B], 1)
					select {
					case order <- result:
					case <-ctx.Done():
						return
					}
					if err != nil {
						result <- item[B]{err: err}
						return
					}
					go func(value A) {
						var valueOut B
						var err error
						defer func() {
							if p := recover(); p != nil {
								err = fmt.Errorf("stream callback panic: %v", p)
							}
							result <- item[B]{valueOut, err}
						}()
						valueOut, err = fn(ctx, value)
					}(value)
				}
			}()
		})
		var result chan item[B]
		select {
		case <-call.Done():
			var zero B
			return zero, call.Err()
		case next, ok := <-order:
			if !ok {
				var zero B
				return zero, io.EOF
			}
			result = next
		}
		select {
		case <-call.Done():
			var zero B
			return zero, call.Err()
		case entry := <-result:
			<-slots
			return entry.value, entry.err
		}
	}, func() { cancel(); in.Close() })
	return output
}
