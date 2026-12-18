package actor

import (
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/mailbox"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

type observationForwardResult struct {
	trace  observability.TraceContext
	result *vivid.PipeResult
}

func TestObservationPipeTo_InterleavedBusinessKeepsCapturedIdentity(t *testing.T) {
	for _, mode := range []string{"actor", "future", "completed-future", "entrust"} {
		t.Run(mode, func(t *testing.T) {
			system, _ := operationObservedSystem(t)
			releaseWork, releaseB := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-releaseWork:
				default:
					close(releaseWork)
				}
				select {
				case <-releaseB:
				default:
					close(releaseB)
				}
			}()
			results := make(chan observationForwardResult, 1)
			sink, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if result, ok := ctx.Message().(*vivid.PipeResult); ok {
					results <- observationForwardResult{ctx.Observation(), result}
				}
			}))
			require.NoError(t, err)
			worker, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if message, ok := ctx.Message().(string); ok && message == "work" {
					<-releaseWork
					ctx.Reply("finished-A")
				}
			}))
			require.NoError(t, err)
			startedA, startedB := make(chan observability.TraceContext, 1), make(chan observability.TraceContext, 1)
			pending := make(chan vivid.Future[vivid.Message], 1)
			owner, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				switch ctx.Message() {
				case "A":
					trace := ctx.Observation()
					if mode == "entrust" {
						ctx.Entrust(time.Second, vivid.EntrustTaskFN(func() (vivid.Message, error) { <-releaseWork; return "finished-A", nil })).PipeTo(sink.ToActorRefs())
					} else if mode == "actor" {
						ctx.PipeTo(worker, "work", sink.ToActorRefs(), time.Second)
					} else {
						future := ctx.Ask(worker, "work", time.Second)
						if mode == "future" {
							future.PipeTo(sink.ToActorRefs())
						} else {
							pending <- future
						}
					}
					startedA <- trace
				case "B":
					startedB <- ctx.Observation()
					<-releaseB
				}
			}))
			require.NoError(t, err)
			system.Tell(owner, "A")
			traceA := receiveRetryResult(t, startedA)
			system.Tell(owner, "B")
			traceB := receiveRetryResult(t, startedB)
			require.NotEqual(t, traceA.TraceID, traceB.TraceID)
			close(releaseWork)
			if mode == "completed-future" {
				future := receiveRetryResult(t, pending)
				require.NoError(t, future.Wait())
				future.PipeTo(sink.ToActorRefs())
			}
			result := receiveRetryResult(t, results)
			require.Equal(t, "finished-A", result.result.Message)
			require.NoError(t, result.result.Error)
			require.True(t, result.trace.IsValid())
			require.Equal(t, traceA.TraceID, result.trace.TraceID)
			require.NotEqual(t, traceB.TraceID, result.trace.TraceID)
			close(releaseB)
		})
	}
}

func TestObservationSystemEntries_DoNotBorrowRootIdentity(t *testing.T) {
	system, observer := operationObservedSystem(t)
	results := make(chan observationForwardResult, 1)
	traces := make(chan observability.TraceContext, 4)
	target, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(string); ok {
			traces <- ctx.Observation()
			if message != "try" {
				ctx.Reply("ok")
			}
		}
	}))
	require.NoError(t, err)
	sink, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if result, ok := ctx.Message().(*vivid.PipeResult); ok {
			results <- observationForwardResult{ctx.Observation(), result}
		}
	}))
	require.NoError(t, err)
	root := system.Context
	traceB := observer.NewContext(observability.TraceContext{})
	// 模拟根 Actor 正处理 B；系统并发入口不能借用该值。
	root.observation.Started(&observedEnvelop{Envelop: mailbox.NewEnvelop(false, root.ref, root.ref, "B"), trace: traceB, queuedAt: time.Now()})
	defer root.observation.Finished(nil)
	require.NoError(t, system.TryTell(target, "try"))
	require.NotEqual(t, traceB.TraceID, receiveRetryResult(t, traces).TraceID)
	system.PipeTo(target, "pipe", sink.ToActorRefs(), time.Second)
	pipeTrace := receiveRetryResult(t, traces)
	require.NotEqual(t, traceB.TraceID, pipeTrace.TraceID)
	result := receiveRetryResult(t, results)
	require.NoError(t, result.result.Error)
	require.NotEqual(t, traceB.TraceID, result.trace.TraceID)
	require.Equal(t, pipeTrace.TraceID, result.trace.TraceID)
	system.Entrust(time.Second, vivid.EntrustTaskFN(func() (vivid.Message, error) { return "entrusted-system", nil })).PipeTo(sink.ToActorRefs())
	result = receiveRetryResult(t, results)
	require.Equal(t, "entrusted-system", result.result.Message)
	require.NotEqual(t, traceB.TraceID, result.trace.TraceID)
	ask := system.Ask(target, "ask", time.Second)
	askTrace := receiveRetryResult(t, traces)
	ask.PipeTo(sink.ToActorRefs())
	result = receiveRetryResult(t, results)
	require.Equal(t, askTrace.TraceID, result.trace.TraceID)
	require.NotEqual(t, traceB.TraceID, result.trace.TraceID)
	_, err = system.Ping(target, time.Second)
	require.NoError(t, err)
	system.Kill(target, false)
	require.Eventually(t, func() bool {
		for _, event := range observer.ReadEvents(observability.Query{ActorPath: target.GetPath(), Limit: 256}).Events {
			if event.Kind == observability.KindActor && event.Phase == observability.PhaseStop {
				return event.Context.TraceID != traceB.TraceID
			}
		}
		return false
	}, time.Second, time.Millisecond)
	for _, event := range observer.ReadEvents(observability.Query{Limit: 256}).Events {
		if event.Kind == observability.KindRequest && event.Phase == observability.PhaseSend {
			require.NotEqual(t, traceB.TraceID, event.Context.TraceID)
		}
	}
}
