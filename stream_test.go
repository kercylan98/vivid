package vivid_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/actor"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestStream_PullPipelineAndBatch(t *testing.T) {
	var pulls atomic.Int64
	source := vivid.NewStream(func(context.Context) (int, error) { value := int(pulls.Add(1)); return value, nil }, nil)
	flow := source.Filter(func(_ context.Context, v int) (bool, error) { return v%2 == 0, nil }).Map(func(_ context.Context, v int) (string, error) { return fmt.Sprint(v), nil }).Take(3)
	require.Zero(t, pulls.Load(), "算子构造不得读取源")
	values, err := flow.Collect(context.Background(), 3)
	require.NoError(t, err)
	require.Equal(t, []string{"2", "4", "6"}, values)
	require.Equal(t, int64(6), pulls.Load())
	require.Panics(t, func() { _, _ = source.Collect(context.Background(), 1) }, "连接后源的消费权已经转移")
	batches, err := vivid.StreamBatch(vivid.StreamFromSlice([]int{1, 2, 3, 4, 5}), 2).Collect(context.Background(), 3)
	require.NoError(t, err)
	require.Equal(t, [][]int{{1, 2}, {3, 4}, {5}}, batches)
	flattened, err := vivid.StreamFromSlice([]int{1, 2, 3}).FlatMap(func(_ context.Context, v int) ([]int, error) {
		if v == 2 {
			return nil, nil
		}
		return []int{v, v}, nil
	}).Collect(context.Background(), 4)
	require.NoError(t, err)
	require.Equal(t, []int{1, 1, 3, 3}, flattened)
}
func TestStream_CompletionErrorsAndRelease(t *testing.T) {
	business := errors.New("business failed")
	for _, kind := range []string{"source", "map", "sink", "panic", "limit", "take zero", "empty"} {
		t.Run(kind, func(t *testing.T) {
			var releases atomic.Int64
			source := vivid.NewStream(func(context.Context) (int, error) {
				if kind == "source" {
					return 0, business
				}
				if kind == "empty" {
					return 0, io.EOF
				}
				return 1, nil
			}, func() { releases.Add(1) })
			switch kind {
			case "map":
				err := source.Map(func(context.Context, int) (int, error) { return 0, business }).ForEach(context.Background(), func(context.Context, int) error { return nil })
				require.ErrorIs(t, err, business)
			case "sink":
				err := source.ForEach(context.Background(), func(context.Context, int) error { return business })
				require.ErrorIs(t, err, business)
			case "panic":
				err := source.Map(func(context.Context, int) (int, error) { panic("broken") }).ForEach(context.Background(), func(context.Context, int) error { return nil })
				require.ErrorContains(t, err, "broken")
			case "take zero":
				values, err := source.Take(0).Collect(context.Background(), 1)
				require.NoError(t, err)
				require.Empty(t, values)
			case "empty":
				values, err := source.Collect(context.Background(), 1)
				require.NoError(t, err)
				require.Empty(t, values)
			default:
				_, err := source.Collect(context.Background(), 1)
				if kind == "source" {
					require.ErrorIs(t, err, business)
				} else {
					require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
				}
			}
			source.Close()
			require.Equal(t, int64(1), releases.Load())
		})
	}
}
func TestStream_BufferDemandAndCancel(t *testing.T) {
	var pulls atomic.Int64
	entered := make(chan struct{}, 8)
	source := vivid.NewStream(func(ctx context.Context) (int, error) {
		value := int(pulls.Add(1))
		entered <- struct{}{}
		return value, nil
	}, nil)
	flow := source.Buffer(2)
	require.Zero(t, pulls.Load())
	blocked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- flow.ForEach(context.Background(), func(ctx context.Context, v int) error { close(blocked); <-release; return errors.New("stop") })
	}()
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("sink did not run")
	}
	// 队列两条，生产者一条，当前消费者一条；阻塞端不能无限拉取。
	for range 4 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("buffer failed to fill")
		}
	}
	require.Equal(t, int64(4), pulls.Load())
	close(release)
	require.Error(t, <-done)
}
func TestStream_MapAsyncOrderAndBound(t *testing.T) {
	var active, maximum atomic.Int64
	gates := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	entered := make(chan int, 8)
	flow := vivid.StreamFromSlice([]int{0, 1, 2, 3, 4, 5}).MapAsync(3, func(ctx context.Context, v int) (int, error) {
		current := active.Add(1)
		defer active.Add(-1)
		for old := maximum.Load(); current > old; old = maximum.Load() {
			if maximum.CompareAndSwap(old, current) {
				break
			}
		}
		entered <- v
		if v < 3 {
			select {
			case <-gates[v]:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		return v * 2, nil
	})
	done := make(chan []int, 1)
	fail := make(chan error, 1)
	go func() { values, err := flow.Collect(context.Background(), 6); done <- values; fail <- err }()
	for range 3 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("parallel work not started")
		}
	}
	require.Equal(t, int64(3), maximum.Load())
	close(gates[2])
	close(gates[1])
	close(gates[0])
	require.Equal(t, []int{0, 2, 4, 6, 8, 10}, <-done)
	require.NoError(t, <-fail)
	require.LessOrEqual(t, maximum.Load(), int64(3))
}
func TestStream_CancelClosesBlockedSource(t *testing.T) {
	for _, mode := range []string{"pull", "buffer", "async"} {
		t.Run(mode, func(t *testing.T) {
			entered := make(chan struct{})
			exited := make(chan struct{})
			source := vivid.NewStream(func(ctx context.Context) (int, error) {
				close(entered)
				defer close(exited)
				<-ctx.Done()
				return 0, ctx.Err()
			}, nil)
			flow := source
			if mode == "buffer" {
				flow = flow.Buffer(1)
			}
			if mode == "async" {
				flow = flow.MapAsync(2, func(_ context.Context, v int) (int, error) { return v, nil })
			}
			done := make(chan error, 1)
			go func() { done <- flow.ForEach(context.Background(), func(context.Context, int) error { return nil }) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("source did not start")
			}
			flow.Close()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("Close failed to release sink")
			}
			select {
			case <-exited:
			case <-time.After(time.Second):
				t.Fatal("source ignored pipeline cancellation")
			}
		})
	}
}

func TestStream_CloseCancelsBlockedSink(t *testing.T) {
	flow := vivid.StreamFromSlice([]int{1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- flow.ForEach(ctx, func(call context.Context, _ int) error {
			close(entered)
			<-call.Done()
			return call.Err()
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("sink did not start")
	}
	flow.Close()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("Close did not cancel the sink Context")
	}
	require.NoError(t, ctx.Err(), "管线关闭不能取消调用方 Context")
}
func TestStream_ContextAndChannel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := vivid.StreamFromChannel(make(chan int)).Collect(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
	ch := make(chan int, 2)
	ch <- 1
	ch <- 2
	close(ch)
	values, err := vivid.StreamFromChannel(ch).Collect(context.Background(), 2)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, values)
}
func TestStream_ActorSinkWaitsForReply(t *testing.T) {
	s := actor.NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))))
	require.NoError(t, s.Start())
	t.Cleanup(func() { require.NoError(t, s.Stop(time.Second)) })
	values := make(chan int, 3)
	release := make(chan struct{})
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			values <- value
			if value == 1 {
				<-release
			}
			ctx.Reply(true)
		}
	}))
	require.NoError(t, err)
	var pulls atomic.Int64
	source := vivid.NewStream(func(context.Context) (int, error) {
		value := int(pulls.Add(1))
		if value > 2 {
			return 0, io.EOF
		}
		return value, nil
	}, nil)
	done := make(chan error, 1)
	go func() { done <- source.ToActor(context.Background(), s, ref) }()
	require.Equal(t, 1, <-values)
	require.Equal(t, int64(1), pulls.Load())
	close(release)
	require.Equal(t, 2, <-values)
	require.NoError(t, <-done)
}

func TestStream_CloseCancelsActorSink(t *testing.T) {
	s := actor.NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()))
	require.NoError(t, s.Start())
	t.Cleanup(func() { require.NoError(t, s.Stop(time.Second)) })
	values := make(chan int, 2)
	ref, err := s.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if value, ok := ctx.Message().(int); ok {
			values <- value
		}
	}))
	require.NoError(t, err)
	flow := vivid.StreamFromSlice([]int{1, 2})
	done := make(chan error, 1)
	go func() { done <- flow.ToActor(context.Background(), s, ref) }()
	select {
	case value := <-values:
		require.Equal(t, 1, value)
	case <-time.After(time.Second):
		t.Fatal("actor sink did not start")
	}
	flow.Close()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the pending Ask")
	}
	require.Empty(t, values, "关闭后不能发送下一条输入")
}

func TestStream_CloseCallbackPanic(t *testing.T) {
	source := vivid.NewStream(func(context.Context) (int, error) { return 0, io.EOF }, func() { panic("close failed") })
	_, err := source.Collect(context.Background(), 1)
	require.ErrorContains(t, err, "close failed")
	// 已发生的清理错误在重复 Close 时不会再执行回调。
	source.Close()
}
func TestStream_AsyncFailureCancelsRemainingWork(t *testing.T) {
	business := errors.New("async failure")
	entered, finished := make(chan int, 3), make(chan int, 3)
	release := make(chan struct{})
	flow := vivid.StreamFromSlice([]int{0, 1, 2}).MapAsync(3, func(ctx context.Context, value int) (int, error) {
		entered <- value
		defer func() { finished <- value }()
		if value == 0 {
			<-release
			return 0, business
		}
		<-ctx.Done()
		return value, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { _, err := flow.Collect(context.Background(), 3); done <- err }()
	for range 3 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("work not started")
		}
	}
	close(release)
	require.ErrorIs(t, <-done, business)
	for range 3 {
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Fatal("async callback leaked")
		}
	}
}
func TestStream_SourceAndSinkPanicsRelease(t *testing.T) {
	for _, kind := range []string{"source", "sink"} {
		t.Run(kind, func(t *testing.T) {
			var releases atomic.Int64
			flow := vivid.NewStream(func(context.Context) (int, error) {
				if kind == "source" {
					panic("source failed")
				}
				return 1, nil
			}, func() { releases.Add(1) })
			err := flow.ForEach(context.Background(), func(context.Context, int) error { panic("sink failed") })
			require.ErrorContains(t, err, kind+" failed")
			require.Equal(t, int64(1), releases.Load())
		})
	}
}

func TestStream_FlatMapPreservesCallbackSlice(t *testing.T) {
	output := []int{1, 2, 3}
	values, err := vivid.StreamFromSlice([]int{0}).FlatMap(func(context.Context, int) ([]int, error) { return output, nil }).Collect(context.Background(), 3)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3}, values)
	require.Equal(t, []int{1, 2, 3}, output)
}

func TestStream_ZeroValueAndInvalidOptions(t *testing.T) {
	var empty vivid.Stream[int]
	require.Panics(t, func() { _, _ = empty.Collect(context.Background(), 1) })
	require.Panics(t, func() { vivid.StreamFromSlice([]int{1}).Buffer(0) })
	require.Panics(t, func() { vivid.StreamBatch(vivid.StreamFromSlice([]int{1}), 0) })
	require.Panics(t, func() {
		vivid.StreamFromSlice([]int{1}).MapAsync(0, func(_ context.Context, v int) (int, error) { return v, nil })
	})
}
