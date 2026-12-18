package observability

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type privateObservationPayload struct{}

func (privateObservationPayload) String() string { panic("must not inspect payload") }

func TestTypeClassifiersSafeCachedBoundedAndReentrant(t *testing.T) {
	var observer *Observer
	var calls atomic.Int32
	var err error
	observer, err = New(Options{Mode: Diagnostics, MaxStringBytes: 8, Classifiers: TypeClassifiers{
		Message: func(reflect.Type) string {
			calls.Add(1)
			// 重入只读取预先发布的安全回退值，不等待本回调。
			_ = observer.MessageType(privateObservationPayload{})
			_ = observer.SnapshotSystem()
			return strings.Repeat("x", 32)
		},
		Actor: func(reflect.Type) string { panic("private classifier fault") },
	}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, observer.Close(context.Background())) })
	require.Equal(t, "xxxxxxxx", observer.MessageType(privateObservationPayload{}))
	require.Equal(t, "xxxxxxxx", observer.MessageType(privateObservationPayload{}))
	require.EqualValues(t, 1, calls.Load())
	require.NotEmpty(t, observer.ActorType(privateObservationPayload{}))
	require.EqualValues(t, 1, observer.ClassifierStats().Errors)
	for i := 0; i < maxTypeNames+20; i++ {
		value := reflect.New(reflect.ArrayOf(i+1, reflect.TypeFor[byte]())).Elem().Interface()
		_ = observer.MessageType(value)
	}
	stats := observer.ClassifierStats()
	require.Equal(t, maxTypeNames, stats.Messages)
	require.Greater(t, stats.Overflow, uint64(0))
	require.Greater(t, stats.Truncated, uint64(0))
}

func TestTypeClassifiersConcurrentQueryDoesNotWaitForCallback(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	observer, err := New(Options{Mode: Diagnostics, Classifiers: TypeClassifiers{Message: func(reflect.Type) string {
		close(entered)
		<-release
		return "message"
	}}})
	require.NoError(t, err)
	var done sync.WaitGroup
	done.Add(1)
	go func() { defer done.Done(); observer.MessageType(1) }()
	<-entered
	require.Equal(t, "int", observer.MessageType(1))
	close(release)
	done.Wait()
	require.Equal(t, "message", observer.MessageType(1))
	require.NoError(t, observer.Close(context.Background()))
}

func TestObservationLogFieldsUseExplicitIdentity(t *testing.T) {
	require.Empty(t, LogFields(TraceContext{}))
	observer, err := New(Options{Mode: Trace, SampleRate: 1})
	require.NoError(t, err)
	trace := observer.NewContext(TraceContext{})
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	logger.Info("associated", LogFields(trace)...)
	require.Contains(t, output.String(), trace.TraceString())
	require.Contains(t, output.String(), trace.SpanString())
	require.Contains(t, output.String(), `"trace_sampled":true`)
	require.NoError(t, observer.Close(context.Background()))
}
