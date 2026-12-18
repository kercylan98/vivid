package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/remoting"
	"github.com/kercylan98/vivid/internal/virtual"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

func receiveQuotaSystem(t *testing.T, options ...vivid.ActorSystemRemotingOption) *System {
	return receiveQuotaSystemHook(t, nil, options...)
}

func TestReceiveQuota_TCPVirtualRouteKeepsReceiptUntilExecution(t *testing.T) {
	n := newRaftRuntimeNetwork(t, false, nil)
	n.leader(t, 1, 2, 3)
	seen := make(chan routedObservation, 4)
	owner, _ := newRoutedOwner(t, n, 4, seen, func(s *System, _ *virtualOwnershipClient) {
		options := vivid.NewActorSystemRemotingOptions()
		options.ReceiveActorCapacity = 1
		s.remotingEnvelopHandler = remoting.NewActorSystemEnvelopHandler(s, s, options)
	})
	caller := newRemoteControlSystemAt(t, n, 5, nil)
	client := remoteOwnershipClient(t, caller, n)
	require.NoError(t, owner.Ask(owner.Cluster().VirtualRef("worker", "quota"), 1, 3*time.Second).Wait())
	ownership, exists, err := client.lookup(context.Background(), virtualKey{"worker", "quota"})
	require.NoError(t, err)
	require.True(t, exists)
	box := waitVirtualMailbox(t, owner, "quota")
	box.Pause()
	status, err := client.deliver(context.Background(), ownership, caller.Ref(), caller.Ref())
	require.NoError(t, err)
	require.Equal(t, virtual.DeliveryAccepted, status)
	status, err = client.deliver(context.Background(), ownership, caller.Ref(), caller.Ref())
	require.NoError(t, err)
	require.Equal(t, virtual.DeliveryOverloaded, status)
	// 转入虚拟邮箱前的归属复核不得提前释放额度；原请求恢复后仍只执行一次。
	box.Resume()
	require.Equal(t, caller.Ref().String(), receiveRetryResult(t, seen).payload)
}

func receiveQuotaSystemHook(t *testing.T, hook func(*System), options ...vivid.ActorSystemRemotingOption) *System {
	t.Helper()
	s := NewSystem(
		vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))),
		vivid.WithActorSystemRemoting(admissionSystemAddress(t)),
		vivid.WithActorSystemRemotingOption(options...),
		vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
			registry.RegisterMessage("receive-test", new(topicTestMessage))
		})),
	)
	if hook != nil {
		hook(s)
	}
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop(3 * time.Second) })
	return s
}

func TestReceiveQuota_TCPExecutingCountsAndSlowActorIsolation(t *testing.T) {
	a := receiveQuotaSystem(t)
	b := receiveQuotaSystem(t, func(options *vivid.ActorSystemRemotingOptions) {
		options.ReceiveActorCapacity = 1
		options.ReceiveActorMaxBytes = 512
	})
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	slow, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			if message.Value == 1 {
				close(entered)
				<-release
			}
			ctx.Reply(message)
		}
	}))
	require.NoError(t, err)
	healthy, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			ctx.Reply(message)
		}
	}))
	require.NoError(t, err)
	first := a.Ask(slow, &topicTestMessage{Value: 1}, 2*time.Second)
	receiveRetryResult(t, entered)
	require.ErrorIs(t, a.Ask(slow, &topicTestMessage{Value: 2}, time.Second).Wait(), vivid.ErrorRemotingReceiveOverloaded)
	// 同一对节点的其他目标继续接收，满额不让 Reader 等待慢业务回调。
	require.NoError(t, a.Ask(healthy, &topicTestMessage{Value: 3}, time.Second).Wait())
	first.Close(vivid.ErrorRequestOutcomeUnknown)
}

func TestReceiveQuota_TCPEncodedBytesAndCompletionReuse(t *testing.T) {
	a := receiveQuotaSystem(t)
	b := receiveQuotaSystem(t, func(options *vivid.ActorSystemRemotingOptions) {
		options.ReceiveActorMaxBytes = 512
		options.ReceiveActorCapacity = 1
	})
	ref, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			ctx.Reply(message)
		}
	}))
	require.NoError(t, err)
	require.ErrorIs(t, a.Ask(ref, &topicTestMessage{Data: make([]byte, 1024)}, time.Second).Wait(), vivid.ErrorRemotingReceiveOverloaded)
	for value := range 5 {
		reply, err := a.Ask(ref, &topicTestMessage{Value: value, Data: make([]byte, 16)}, time.Second).Result()
		require.NoError(t, err)
		require.Equal(t, value, reply.(*topicTestMessage).Value)
	}
}

type receiveQuotaObserver struct {
	remoting.NetworkEnvelopHandler
	admitted chan struct{}
}

func (h *receiveQuotaObserver) HandleSizedRemotingEnvelop(system bool, sender, receiver string, message any, bytes int) error {
	err := h.NetworkEnvelopHandler.(interface {
		HandleSizedRemotingEnvelop(bool, string, string, any, int) error
	}).HandleSizedRemotingEnvelop(system, sender, receiver, message, bytes)
	if request, ok := message.(*topicTestMessage); ok && request.Value == 1 {
		select {
		case h.admitted <- struct{}{}:
		default:
		}
	}
	return err
}

func TestReceiveQuota_TCPQueuedDeathReleasesAndOldMailboxCannotReenter(t *testing.T) {
	a := receiveQuotaSystem(t)
	var observer *receiveQuotaObserver
	b := receiveQuotaSystemHook(t, func(system *System) {
		observer = &receiveQuotaObserver{NetworkEnvelopHandler: system.remotingEnvelopHandler, admitted: make(chan struct{}, 1)}
		system.remotingEnvelopHandler = observer
	}, func(options *vivid.ActorSystemRemotingOptions) { options.ReceiveCapacity = 1 })
	launch := make(chan *Context, 1)
	old, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if _, ok := ctx.Message().(*vivid.OnLaunch); ok {
			launch <- ctx.(*Context)
		}
	}), vivid.WithActorName("receive-replacement"))
	require.NoError(t, err)
	owner := receiveRetryResult(t, launch)
	owner.mailbox.Pause()
	// 首次请求无业务应答；用接收登记的确定性观察确认已进入暂停邮箱。
	first := a.Ask(old, &topicTestMessage{Value: 1}, 2*time.Second)
	receiveRetryResult(t, observer.admitted)
	address := a.Ref().GetAddress()
	require.NoError(t, a.Stop(3*time.Second))
	reconnected := receiveQuotaSystemHook(t, func(system *System) {
		system.options.RemotingBindAddress = address
		system.options.RemotingAdvertiseAddress = address
	})
	other, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			ctx.Reply(message)
		}
	}))
	require.NoError(t, err)
	// 连接重建不释放尚未消费的旧请求；新连接仍受同一系统额度限制。
	require.ErrorIs(t, reconnected.Ask(other, &topicTestMessage{Value: 3}, time.Second).Wait(), vivid.ErrorRemotingReceiveOverloaded)
	b.Kill(old, false, "receive quota cleanup")
	require.Eventually(t, func() bool { _, exists := b.actorContexts.Load(old.GetPath()); return !exists }, time.Second, time.Millisecond)
	ref, err := b.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*topicTestMessage); ok {
			ctx.Reply(message)
		}
	}), vivid.WithActorName("receive-replacement"))
	require.NoError(t, err)
	require.NoError(t, reconnected.Ask(ref, &topicTestMessage{Value: 2}, time.Second).Wait())
	first.Close(vivid.ErrorRequestOutcomeUnknown)
}
