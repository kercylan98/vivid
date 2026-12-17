package testkit

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestKit_MessageAssertionsAndWatch(t *testing.T) {
	k := New(t)
	p := k.NewProbe(1)
	worker := k.Spawn(vivid.ActorFN(func(ctx vivid.ActorContext) {
		switch message := ctx.Message().(type) {
		case string, int:
			ctx.Reply(message)
		}
	}))
	p.Send(worker, "hello")
	message := p.ExpectMessage("hello")
	require.True(t, message.Sender.Equals(worker))
	p.Send(worker, 42)
	require.Equal(t, 42, p.Expect[int]())
	p.ExpectNoMessage(10 * time.Millisecond)
	p.Watch(worker)
	k.System().Kill(worker, false)
	p.ExpectTerminated(worker)
}

func TestKit_CleanupStopsOwnedSystemAndProbe(t *testing.T) {
	var system vivid.ActorSystem
	var probe *Probe
	t.Run("owned resources", func(t *testing.T) {
		k := New(t)
		system, probe = k.System(), k.NewProbe()
	})
	require.ErrorIs(t, system.Stop(), vivid.ErrorActorSystemAlreadyStopped)
	select {
	case <-probe.Done():
	default:
		t.Fatal("probe survived test cleanup")
	}
}

func TestProbe_ReceiveCancellationAndClose(t *testing.T) {
	k := New(t)
	p := k.NewProbe()
	_, err := p.Receive(nil)
	require.ErrorIs(t, err, vivid.ErrorIllegalArgument)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = p.Receive(ctx)
	require.ErrorIs(t, err, context.Canceled)
	k.System().Tell(p.Ref(), "still alive")
	require.Equal(t, "still alive", p.Expect[string]())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(p.Close)
	}
	wg.Wait()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = p.Receive(ctx)
	require.ErrorIs(t, err, ErrProbeClosed)
}

func TestProbe_OverflowIsSticky(t *testing.T) {
	k := New(t)
	p := k.NewProbe(1)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				k.System().Tell(p.Ref(), i)
			}
		})
	}
	wg.Wait()
	select {
	case <-p.overflow:
	case <-time.After(time.Second):
		t.Fatal("overflow was silently ignored")
	}
	for range 2 {
		_, err := p.Receive(context.Background())
		require.ErrorIs(t, err, ErrProbeOverflow)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Receive(ctx)
	require.ErrorIs(t, err, ErrProbeOverflow)
	p.Close()
	select {
	case <-p.Done():
	case <-time.After(time.Second):
		t.Fatal("probe did not close")
	}
	_, err = p.Receive(context.Background())
	require.ErrorIs(t, err, ErrProbeOverflow)
}

type remoteMessage struct{ Value string }

func (*remoteMessage) Encode(w *vivid.Writer, value any) error {
	return w.Write(value.(*remoteMessage).Value).Err()
}
func (*remoteMessage) Decode(r *vivid.Reader, value any) error {
	return r.Read(&value.(*remoteMessage).Value)
}

func testRemoteKit(t *testing.T) *Kit {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return New(t, vivid.WithActorSystemRemoting(address), vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
		registry.RegisterMessage("testkit-message", new(remoteMessage))
	})))
}

func TestKit_RemoteProbeUsesRealCodecAndSender(t *testing.T) {
	first, second := testRemoteKit(t), testRemoteKit(t)
	p := first.NewProbe()
	worker := second.Spawn(vivid.ActorFN(func(ctx vivid.ActorContext) {
		if message, ok := ctx.Message().(*remoteMessage); ok {
			ctx.Reply(&remoteMessage{Value: message.Value + " reply"})
		}
	}))
	p.Send(worker, &remoteMessage{Value: "TCP"})
	message := p.ExpectMessage(&remoteMessage{Value: "TCP reply"})
	require.True(t, message.Sender.Equals(worker))
}
