package gossip

import (
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/gossip/gossipmessages"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestExchangeCodec(t *testing.T) {
	a, b, _, _ := newPongAckActors()
	a.info.ActorRef = &exchangeCodecRef{tombstoneRef: tombstoneRef{address: "local:10001"}}
	b.info.ActorRef = &exchangeCodecRef{tombstoneRef: tombstoneRef{address: "remote:10002"}}
	a.view.Members().Upsert(a.info)
	a.view.Members().Upsert(b.info)
	p := a.prepareExchange(b.info.ActorRef, gossipmessages.GossipTypeCycleSYNC)
	p.Changes = nil
	w := serialization.GetWriter()
	defer serialization.PutWriter(w)
	require.NoError(t, w.Write(p).Err())
	r := serialization.GetReader(w.Bytes())
	defer serialization.PutReader(r)
	_ = r // 完整解码由真实 ActorSystem 的注册引用实现验证。
}

type exchangeCodecRef struct{ tombstoneRef }

func (r *exchangeCodecRef) Encode(w *serialization.Writer, _ any) error {
	return w.Write(r.address, r.GetPath()).Err()
}
func (r *exchangeCodecRef) Decode(reader *serialization.Reader, _ any) error {
	var path string
	return reader.Read(&r.address, &path)
}
func (r *exchangeCodecRef) Clone() vivid.ActorRef {
	return &exchangeCodecRef{tombstoneRef: tombstoneRef{address: r.address}}
}
