package mailbox

import (
	"sync"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func receiveTestMailbox() *UnboundedMailbox {
	return NewUnboundedMailbox(1, testEnvelopHandler(func(vivid.Envelop) {}))
}

func TestReceiveBudget_CountBytesTransferAndIsolation(t *testing.T) {
	b := NewReceiveBudget(3, 30, 2, 20)
	a, other := receiveTestMailbox(), receiveTestMailbox()
	e := NewEnvelop(false, nil, nil, "message")
	first, err := a.ReserveReceive(e, 11, b)
	require.NoError(t, err)
	_, err = a.ReserveReceive(e, 10, b)
	require.ErrorIs(t, err, vivid.ErrorRemotingReceiveOverloaded)
	second, err := a.ReserveReceive(e, 9, b)
	require.NoError(t, err)
	_, err = a.ReserveReceive(e, 0, b)
	require.ErrorIs(t, err, vivid.ErrorRemotingReceiveOverloaded)
	third, err := other.ReserveReceive(e, 10, b)
	require.NoError(t, err)
	_, err = other.ReserveReceive(e, 0, b)
	require.ErrorIs(t, err, vivid.ErrorRemotingReceiveOverloaded)
	alias := TransferReceived(first, NewEnvelop(false, nil, nil, "business"))
	require.True(t, IsReceived(alias))
	require.Equal(t, "business", alias.Message())
	require.Equal(t, 3, b.count)
	ReleaseReceived(alias)
	ReleaseReceived(first)
	require.Equal(t, 2, b.count)
	require.Equal(t, 19, b.bytes)
	ReleaseReceived(second)
	ReleaseReceived(third)
	require.Zero(t, b.count)
	require.Zero(t, b.bytes)
}

func TestReceiveBudget_CloseAndConcurrentLateRelease(t *testing.T) {
	b := NewReceiveBudget(128, 128, 128, 128)
	m := receiveTestMailbox()
	var waiting sync.WaitGroup
	for range 32 {
		waiting.Go(func() {
			for range 20 {
				e, err := m.ReserveReceive(NewEnvelop(false, nil, nil, 1), 1, b)
				if err == nil {
					ReleaseReceived(e)
				}
			}
		})
	}
	waiting.Go(m.CloseReceive)
	waiting.Wait()
	require.Zero(t, b.count)
	require.Zero(t, b.bytes)
	_, err := m.ReserveReceive(NewEnvelop(false, nil, nil, 1), 1, b)
	require.ErrorIs(t, err, vivid.ErrorActorDeaded)

	// 从未收到远程消息的旧邮箱也不能在终止后首次申请额度。
	unseen := receiveTestMailbox()
	unseen.CloseReceive()
	_, err = unseen.ReserveReceive(NewEnvelop(false, nil, nil, 1), 1, b)
	require.ErrorIs(t, err, vivid.ErrorActorDeaded)
	// 同路径的新实例拥有独立邮箱，可以复用系统额度。
	replacement, err := receiveTestMailbox().ReserveReceive(NewEnvelop(false, nil, nil, 1), 1, b)
	require.NoError(t, err)
	ReleaseReceived(replacement)
}

func TestReceiveBudget_ClosePendingAndRejection(t *testing.T) {
	b := NewReceiveBudget(4, 40, 4, 40)
	m := NewBoundedMailbox(1, testEnvelopHandler(func(vivid.Envelop) {}), nil)
	m.Pause()
	first, err := m.ReserveReceive(NewEnvelop(false, nil, nil, 1), 10, b)
	require.NoError(t, err)
	require.NoError(t, m.TryEnqueue(first))
	second, err := m.ReserveReceive(NewEnvelop(false, nil, nil, 2), 10, b)
	require.NoError(t, err)
	require.ErrorIs(t, m.TryEnqueue(second), vivid.ErrorMailboxOverloaded)
	ReleaseReceived(second)
	require.Equal(t, 1, b.count)
	m.CloseReceive()
	require.Zero(t, b.count)
	require.Zero(t, b.bytes)
	ReleaseReceived(first)
	require.Zero(t, b.count)
}

// 仅测接收额度预留和归还，不包含解码、网络、Actor 调度或业务执行。
func BenchmarkReceiveBudget_ReserveRelease(b *testing.B) {
	budget := NewReceiveBudget(8192, 64<<20, 256, 8<<20)
	m := receiveTestMailbox()
	e := NewEnvelop(false, nil, nil, 1)
	b.ReportAllocs()
	for b.Loop() {
		pending, err := m.ReserveReceive(e, 512, budget)
		if err != nil {
			b.Fatal(err)
		}
		ReleaseReceived(pending)
	}
}
