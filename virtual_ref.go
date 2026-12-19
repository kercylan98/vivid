package vivid

import (
	"net/url"

	"github.com/kercylan98/vivid/internal/serialization"
)

var (
	_ ActorRef                   = (*virtualActorRef)(nil)
	_ serialization.MessageCodec = (*virtualActorRef)(nil)
)

type virtualActorRef struct {
	kind string
	name string
}

// Decode 完整读取两个字段后再更新引用，截断输入不留下部分身份。
func (i *virtualActorRef) Decode(reader *serialization.Reader, message any) error {
	identity := message.(*virtualActorRef)
	var kind, name string
	if err := reader.Read(&kind, &name); err != nil {
		return err
	}
	identity.kind, identity.name = kind, name
	return nil
}

// Encode 保持逻辑 kind/name 的既有字段编码，不附加发送系统或集群身份。
func (i *virtualActorRef) Encode(writer *serialization.Writer, message any) error {
	identity := message.(*virtualActorRef)
	return writer.Write(identity.kind, identity.name).Err()
}

func (i *virtualActorRef) Clone() ActorRef {
	return &virtualActorRef{
		kind: i.kind,
		name: i.name,
	}
}

func (i *virtualActorRef) Equals(other ActorRef) bool {
	identity, ok := other.(*virtualActorRef)
	return ok && identity != nil && identity.kind == i.kind && identity.name == i.name
}

func (i *virtualActorRef) Kind() string { return i.kind }

func (i *virtualActorRef) Name() string { return i.name }

func (i *virtualActorRef) GetAddress() string {
	return "virtual:" + i.kind
}

func (i *virtualActorRef) GetPath() ActorPath {
	return i.name
}

func (i *virtualActorRef) String() string {
	return "virtual:" + url.PathEscape(i.kind) + "/" + url.PathEscape(i.name)
}

func (i *virtualActorRef) ToActorRefs() ActorRefs {
	return ActorRefs{i}
}

func (i *virtualActorRef) IsVirtual() bool {
	return true
}
