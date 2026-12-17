package remoting

import (
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

type channelTestRef struct {
	vivid.ActorRef
	path string
}

func (r *channelTestRef) GetAddress() string { return "peer:1234" }
func (r *channelTestRef) GetPath() string    { return r.path }
func (r *channelTestRef) String() string     { return "peer:1234@" + r.path }

type channelTestEnvelop struct {
	*admissionTestEnvelop
	sender vivid.ActorRef
}

func (e *channelTestEnvelop) Sender() vivid.ActorRef { return e.sender }

func newChannelTestEnvelop(sender, receiver string, control bool) vivid.Envelop {
	return &channelTestEnvelop{admissionTestEnvelop: &admissionTestEnvelop{receiver: &channelTestRef{path: receiver}, system: control, message: "payload"}, sender: &channelTestRef{path: sender}}
}

func TestChannel_StableFlowAndBoundedRouting(t *testing.T) {
	for _, count := range []int{1, 4, 16} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			covered := make(map[uint8]bool)
			for i := range 256 {
				receiver := fmt.Sprintf("/target-%d", i)
				first := envelopChannel(newChannelTestEnvelop("/sender/@future@1", receiver, false), count)
				require.Equal(t, first, envelopChannel(newChannelTestEnvelop("/sender/@future@99", receiver, false), count))
				require.Equal(t, first, envelopChannel(newChannelTestEnvelop("/sender", receiver, false), count))
				require.Equal(t, first, envelopChannel(newChannelTestEnvelop("/sender", receiver+"/@future@reply", false), count))
				require.Less(t, int(first), count)
				covered[first] = true
				key := channelKey("peer:1234", first)
				address, channel := splitChannelKey(key)
				require.Equal(t, "peer:1234", address)
				require.Equal(t, first, channel)
			}
			require.Len(t, covered, count, "独立目标应能够使用全部业务通道")
			require.Equal(t, controlChannel, envelopChannel(newChannelTestEnvelop("/sender", "/target", true), count))
		})
	}
	require.Empty(t, stableFlowPath(nil))
	require.Equal(t, 4, businessChannels(0))
	require.Equal(t, 16, businessChannels(99))
}

func TestChannel_CorrelatedPathsUseAllChannels(t *testing.T) {
	for _, count := range []int{4, 16} {
		coverage := make(map[uint8]int)
		for i := range 512 {
			channel := envelopChannel(newChannelTestEnvelop(fmt.Sprintf("/client-%d", i), fmt.Sprintf("/session-%d", i), false), count)
			coverage[channel]++
		}
		require.Len(t, coverage, count, "常见同编号源与目标路径不能退化为部分通道")
	}
}

func TestChannel_AdmissionReservationAndStop(t *testing.T) {
	for _, limit := range []int{16, 32, 1024} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			options := vivid.NewActorSystemRemotingOptions()
			options.ConnectionsPerAddress, options.MaxPendingEnvelops, options.MaxTotalPendingEnvelops = 16, limit, limit*2
			admission := NewOutboundAdmission(options, nil, nil)
			completed := 0
			for i := range limit - limit/16 {
				_, err := admission.reserve(NewOwnedEnvelop(newChannelTestEnvelop("/sender", fmt.Sprintf("/target-%d", i), false), func(written bool) {
					require.False(t, written)
					completed++
				}))
				require.NoError(t, err)
			}
			_, err := admission.reserve(newChannelTestEnvelop("/sender", "/overflow", false))
			require.ErrorIs(t, err, vivid.ErrorRemotingPendingEnvelopsFull)
			for range limit / 16 {
				_, err := admission.reserve(newChannelTestEnvelop("/sender", "/control", true))
				require.NoError(t, err)
			}
			_, err = admission.reserve(newChannelTestEnvelop("/sender", "/overflow", true))
			require.ErrorIs(t, err, vivid.ErrorRemotingPendingEnvelopsFull)
			require.Len(t, admission.pending, limit, "总额度不能乘以物理通道数")
			pending := make([]*outboundEnvelop, 0, limit)
			for item := range admission.pending {
				pending = append(pending, item)
			}
			admission.Stop()
			admission.Stop()
			for _, item := range pending {
				completeOutboundEnvelop(item)
				failOutboundEnvelop(nil, item)
			}
			require.Equal(t, limit-limit/16, completed)
			require.Empty(t, admission.pending)
			require.Empty(t, admission.addresses)
			require.Empty(t, admission.businessAddresses)
			require.Zero(t, admission.businessPending)
		})
	}
	admission := NewOutboundAdmission(vivid.ActorSystemRemotingOptions{MaxPendingEnvelops: 64, MaxTotalPendingEnvelops: 32}, nil, nil)
	for i := range 30 {
		_, err := admission.reserve(newAdmissionTestEnvelop(fmt.Sprintf("peer-%d:1", i%2)))
		require.NoError(t, err)
	}
	_, err := admission.reserve(newAdmissionTestEnvelop("third:1"))
	require.ErrorIs(t, err, vivid.ErrorRemotingTotalPendingEnvelopsFull)
	for range 2 {
		_, err = admission.reserve(&admissionTestEnvelop{receiver: &admissionTestRef{address: "third:1"}, system: true})
		require.NoError(t, err)
	}
	_, err = admission.reserve(&admissionTestEnvelop{receiver: &admissionTestRef{address: "fourth:1"}, system: true})
	require.ErrorIs(t, err, vivid.ErrorRemotingTotalPendingEnvelopsFull)
	admission.Stop()
	require.Empty(t, admission.pending)
}

func TestChannel_HandshakeDeclarations(t *testing.T) {
	for _, count := range []uint8{1, 4, 16} {
		for _, channel := range []uint8{0, count - 1, controlChannel} {
			t.Run(fmt.Sprintf("%d/%d", count, channel), func(t *testing.T) {
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				sent := make(chan error, 1)
				go func() { sent <- (&Handshake{AdvertiseAddr: "peer:1234", Channel: channel, Channels: count}).Send(peer) }()
				actual := &Handshake{}
				require.NoError(t, actual.Wait(conn))
				require.NoError(t, <-sent)
				require.Equal(t, channel, actual.Channel)
				require.Equal(t, count, actual.Channels)
			})
		}
	}
	for i, declaration := range [][]byte{nil, {2}, {2, 0}, {1, 0, 4}, {2, 0, 0}, {2, 0, 17}, {2, 4, 4}, {2, 17, 16}, {2, 0, 4, 0}} {
		t.Run(fmt.Sprintf("invalid-%d", i), func(t *testing.T) {
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			frame := NewHandshakeFrame("peer:1234")
			frame.ControlData = declaration
			sent := make(chan error, 1)
			go func() { _, err := frame.WriteTo(peer); sent <- err }()
			require.ErrorIs(t, (&Handshake{}).Wait(conn), vivid.ErrorRemotingHandshake)
			require.NoError(t, <-sent)
		})
	}
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	sent := make(chan error, 1)
	go func() { sent <- (&Handshake{AdvertiseAddr: "peer:1234", Channels: 1}).Send(peer) }()
	_, err := (&acceptor{associationPolicy: endpointAssociationPolicy{channels: 4}}).doHandshake(conn)
	require.ErrorIs(t, err, vivid.ErrorRemotingHandshake)
	require.NoError(t, <-sent)
}

func TestChannel_AssociationIsolationAndUnknownPrefix(t *testing.T) {
	for _, channel := range []uint8{0, 3, controlChannel} {
		t.Run(fmt.Sprint(channel), func(t *testing.T) {
			e, ctx := newRetryTestEndpoint(t)
			e.channel = channel
			oldWriter, currentWriter := &retryTestRef{}, &retryTestRef{}
			e.association = &endpointAssociation{id: 2, writer: currentWriter}
			first, second, tail := newAdmissionTestEnvelop(e.address), newAdmissionTestEnvelop(e.address), newAdmissionTestEnvelop(e.address)
			e.outboundBuffer.items = []vivid.Envelop{first, second, tail}
			e.writing, e.inFlight = true, 2
			e.onWriterAck(ctx, endpointWriterAck{associationID: 1, writer: oldWriter, count: 2})
			e.onWriterFailed(ctx, endpointWriterFailed{associationID: 1, writer: oldWriter, completed: 1, err: errors.New("late")})
			require.Equal(t, 3, e.outboundBuffer.Len())
			require.True(t, e.writing)
			require.Equal(t, 2, e.inFlight)
			e.closeCurrentSession(ctx, false, "reader ended before writer result")
			require.False(t, e.writing)
			require.Zero(t, e.inFlight)
			require.Equal(t, 1, e.outboundBuffer.Len())
			require.Same(t, tail, e.outboundBuffer.Peek(), "交给旧writer的未知前缀不能重发")
			e.onWriterAck(ctx, endpointWriterAck{associationID: 2, writer: currentWriter, count: 2})
			require.Same(t, tail, e.outboundBuffer.Peek(), "已关闭代次的迟到结果不能释放未尝试尾部")
			for _, local := range []string{"a:1", "z:1"} {
				arbitration := &endpoint{address: "m:1", advertiseAddr: local, channel: channel, connecting: true}
				require.Equal(t, local > "m:1", arbitration.shouldAcceptSession(newSession("m:1", local, nil, sessionRoleInbound)))
			}
		})
	}
}
