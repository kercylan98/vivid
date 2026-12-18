package actor

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/observability"
	"github.com/stretchr/testify/require"
)

func observedChannelSystem(t *testing.T) (*System, *observability.Observer) {
	t.Helper()
	observer, err := observability.New(observability.Options{Mode: observability.Diagnostics, MaxEvents: 4096})
	require.NoError(t, err)
	system := NewSystem(vivid.WithActorSystemObserver(observer), vivid.WithActorSystemLogger(log.NewSilentLogger()),
		vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
		vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("observed-channels"), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)),
		vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
			registry.RegisterMessage("observed-channel", new(topicTestMessage))
		})))
	require.NoError(t, system.Start())
	require.NoError(t, system.clusterReady(time.Second).Wait())
	t.Cleanup(func() {
		require.NoError(t, system.Stop(3*time.Second))
		require.NoError(t, observer.Close(context.Background()))
	})
	return system, observer
}

func channelEvents(observer *observability.Observer, kind observability.Kind, phase observability.Phase, layer string) []observability.Event {
	var result []observability.Event
	for _, event := range observer.ReadEvents(observability.Query{Limit: 4096}).Events {
		if event.Kind == kind && event.Phase == phase && event.Layer == layer {
			result = append(result, event)
		}
	}
	return result
}

func TestObservationTopic_AdmissionAckAndDiscardAreDistinct(t *testing.T) {
	system, observer := observedChannelSystem(t)
	topic := system.Cluster().Topic("orders")
	sub, err := topic.Subscribe(vivid.WithTopicSubscriptionCapacity(1))
	require.NoError(t, err)
	parent := observer.NewContext(observability.TraceContext{})
	ctx := observability.ContextWithTrace(context.Background(), parent)
	_, err = topic.Publish(ctx, &topicTestMessage{Data: []byte("private-business-payload")})
	require.NoError(t, err)
	event := topicTestNext(t, sub)
	require.Empty(t, channelEvents(observer, observability.KindTopic, observability.PhaseComplete, "subscription"))
	_, err = topic.Publish(ctx, &topicTestMessage{})
	require.ErrorIs(t, err, vivid.ErrorTopicOverloaded)
	event.Ack()
	event.Ack()
	completed := channelEvents(observer, observability.KindTopic, observability.PhaseComplete, "subscription")
	require.Len(t, completed, 1)
	require.Equal(t, parent.TraceID, completed[0].Context.TraceID)
	_, err = topic.Publish(ctx, &topicTestMessage{})
	require.NoError(t, err)
	sub.Close()
	require.Len(t, channelEvents(observer, observability.KindTopic, observability.PhaseDiscard, "subscription"), 1)
	require.Len(t, channelEvents(observer, observability.KindTopic, observability.PhaseComplete, "subscription"), 1)
	admissions := channelEvents(observer, observability.KindTopic, observability.PhaseAdmission, "subscription")
	require.Len(t, admissions, 3)
	require.Equal(t, observability.OutcomeRejected, admissions[1].Outcome)
	require.Equal(t, observability.ReasonCapacity, admissions[1].Reason)
	var output bytes.Buffer
	require.NoError(t, observer.WriteJSON(&output))
	require.False(t, strings.Contains(output.String(), "private-business-payload"))
}

func TestObservationDelivery_ConfirmOnceAndCloseKeepsUnknown(t *testing.T) {
	system, observer := observedChannelSystem(t)
	consumer, err := system.Delivery().Consumer("orders")
	require.NoError(t, err)
	producer := deliveryProducer(t, system, "", "orders")
	parent := observer.NewContext(observability.TraceContext{})
	ctx := observability.ContextWithTrace(context.Background(), parent)
	receipt, err := producer.Enqueue(ctx, &topicTestMessage{Value: 1})
	require.NoError(t, err)
	event := deliveryNext(t, consumer)
	require.Empty(t, channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "consumer"))
	waitCtx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, receipt.Wait(waitCtx), vivid.ErrorDeliveryOutcomeUnknown)
	waitEvents := channelEvents(observer, observability.KindDelivery, observability.PhaseCancel, "producer")
	require.Len(t, waitEvents, 1)
	require.Equal(t, observability.OutcomeUnknown, waitEvents[0].Outcome)
	require.NoError(t, event.Confirm())
	require.NoError(t, event.Confirm())
	deliveryWait(t, receipt)
	require.Eventually(t, func() bool {
		return len(channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "producer")) == 1
	}, time.Second, time.Millisecond)
	completed := channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "consumer")
	require.Len(t, completed, 1)
	require.Equal(t, parent.TraceID, completed[0].Context.TraceID)
	producerCompleted := channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "producer")
	require.Equal(t, parent.TraceID, producerCompleted[0].Context.TraceID)
	_, err = producer.Enqueue(ctx, &topicTestMessage{Value: 2})
	require.NoError(t, err)
	unconfirmed := deliveryNext(t, consumer)
	consumer.Close()
	require.ErrorIs(t, unconfirmed.Confirm(), vivid.ErrorDeliveryStale)
	require.NoError(t, producer.Close())
	require.Len(t, channelEvents(observer, observability.KindDelivery, observability.PhaseDiscard, "consumer"), 1)
	require.Len(t, channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "consumer"), 1)
	producerCompleted = channelEvents(observer, observability.KindDelivery, observability.PhaseComplete, "producer")
	require.Len(t, producerCompleted, 2)
	require.Equal(t, observability.OutcomeUnknown, producerCompleted[1].Outcome)
}

func TestObservationChannels_OffHasNoState(t *testing.T) {
	system := NewSystem()
	require.Nil(t, system.observeChannel(nil))
	var observation *channelObservation
	require.Nil(t, observation.child())
	observation.record(observability.KindDelivery, observability.PhaseComplete, observability.OutcomeOK, observability.ReasonNone, true)
}
