package topic

import (
	"errors"
	"github.com/kercylan98/vivid/internal/serialization"
)

const Path = "/@topics"
const MaxMessageBytes = 1 << 20

var ErrInvalid = errors.New("invalid topic protocol")

// Publish 绑定集群与目标启动实例，延迟请求不能进入同地址的新实例。
type Publish struct {
	Cluster, Instance, Topic string
	Data                     []byte
}
type Result struct {
	Cluster, Instance, Topic string
	Subscribers              uint32
	Status                   uint8
}

const (
	Accepted uint8 = iota + 1
	Overloaded
	Stopped
	Invalid
	Stale
)

func (p *Publish) Valid() bool {
	return p != nil && ValidName(p.Cluster) && ValidName(p.Instance) && ValidName(p.Topic) && len(p.Data) > 0 && len(p.Data) <= MaxMessageBytes
}

func (p *Publish) Encode(w *serialization.Writer, m any) error {
	v := m.(*Publish)
	if !v.Valid() {
		return ErrInvalid
	}
	return w.Write(v.Cluster, v.Instance, v.Topic, v.Data).Err()
}

func (p *Publish) Decode(r *serialization.Reader, m any) error {
	v := m.(*Publish)
	if err := r.Read(&v.Cluster, &v.Instance, &v.Topic, &v.Data); err != nil {
		return err
	}
	if !v.Valid() {
		return ErrInvalid
	}
	return nil
}

func (p *Result) Encode(w *serialization.Writer, m any) error {
	v := m.(*Result)
	return w.Write(v.Cluster, v.Instance, v.Topic, v.Subscribers, v.Status).Err()
}

func (p *Result) Decode(r *serialization.Reader, m any) error {
	v := m.(*Result)
	return r.Read(&v.Cluster, &v.Instance, &v.Topic, &v.Subscribers, &v.Status)
}
