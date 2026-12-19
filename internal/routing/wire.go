// Package routing 定义服务发现与 Router 的有界传输消息。
package routing

import (
	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"reflect"
)

const Path = "/@services"
const MaxEndpoints = 4096

type Query struct{ Cluster, Instance, Service string }
type Endpoint struct{ ID, Ref string }
type Listing struct {
	Cluster, Instance, Service string
	Entries                    []Endpoint
	Status                     uint8
}

const (
	OK uint8 = iota
	Stale
	Invalid
	Stopped
)

func (*Query) Encode(w *serialization.Writer, message any) error {
	m := message.(*Query)
	return w.Write(m.Cluster, m.Instance, m.Service).Err()
}
func (*Query) Decode(r *serialization.Reader, message any) error {
	m := message.(*Query)
	return r.Read(&m.Cluster, &m.Instance, &m.Service)
}
func (*Listing) Encode(w *serialization.Writer, message any) error {
	m := message.(*Listing)
	if len(m.Entries) > MaxEndpoints {
		return vivid.ErrorServiceOverloaded
	}
	w.Write(m.Cluster, m.Instance, m.Service, m.Status, uint32(len(m.Entries)))
	for _, entry := range m.Entries {
		w.Write(entry.ID, entry.Ref)
	}
	return w.Err()
}
func (*Listing) Decode(r *serialization.Reader, message any) error {
	m := message.(*Listing)
	var count uint32
	if err := r.Read(&m.Cluster, &m.Instance, &m.Service, &m.Status, &count); err != nil {
		return err
	}
	if count > MaxEndpoints {
		return vivid.ErrorServiceOverloaded
	}
	if err := r.ReserveElements(uint64(count)); err != nil {
		return err
	}
	if err := r.ReserveAllocation(uint64(count) * uint64(reflect.TypeFor[Endpoint]().Size())); err != nil {
		return err
	}
	m.Entries = make([]Endpoint, int(count))
	for i := range m.Entries {
		if err := r.Read(&m.Entries[i].ID, &m.Entries[i].Ref); err != nil {
			return err
		}
	}
	return nil
}

// Delivery 在目标节点复核登记身份，避免旧列表跟随同路径的新实例；不提供业务重投。
type Delivery struct {
	Cluster, Instance, Service, Registration string
	Message                                  vivid.Message
}

// Codec 嵌套负载复用同一个 Reader，不重置外层资源预算。
type Codec struct {
	Codec    *serialization.VividCodec
	ParseRef func(string) (vivid.ActorRef, error)
}

func (c *Codec) Encode(w *serialization.Writer, message any) error {
	switch m := message.(type) {
	case *Delivery:
		w.Write(m.Cluster, m.Instance, m.Service, m.Registration)
		return c.Codec.Encode(w, m.Message)
	case *vivid.RouterBroadcast:
		if _, nested := m.Message.(*vivid.RouterBroadcast); nested {
			return vivid.ErrorIllegalArgument
		}
		return c.Codec.Encode(w, m.Message)
	case *vivid.RouterSetRoutees:
		if len(m.Routees) > MaxEndpoints {
			return vivid.ErrorServiceOverloaded
		}
		w.Write(uint32(len(m.Routees)))
		for _, ref := range m.Routees {
			if ref == nil || ref.IsVirtual() {
				return vivid.ErrorIllegalArgument
			}
			w.Write(ref.String())
		}
		return w.Err()
	}
	return vivid.ErrorIllegalArgument
}
func (c *Codec) Decode(r *serialization.Reader, message any) error {
	switch m := message.(type) {
	case *Delivery:
		if err := r.Read(&m.Cluster, &m.Instance, &m.Service, &m.Registration); err != nil {
			return err
		}
		var err error
		m.Message, err = c.Codec.Decode(r)
		return err
	case *vivid.RouterSetRoutees:
		var count uint32
		if err := r.Read(&count); err != nil {
			return err
		}
		if count > MaxEndpoints {
			return vivid.ErrorServiceOverloaded
		}
		if err := r.ReserveElements(uint64(count)); err != nil {
			return err
		}
		if err := r.ReserveAllocation(uint64(count) * uint64(reflect.TypeFor[vivid.ActorRef]().Size())); err != nil {
			return err
		}
		m.Routees = make(vivid.ActorRefs, int(count))
		for i := range m.Routees {
			var reference string
			if err := r.Read(&reference); err != nil {
				return err
			}
			if len(reference) > 4096 || c.ParseRef == nil {
				return vivid.ErrorIllegalArgument
			}
			ref, err := c.ParseRef(reference)
			if err != nil {
				return err
			}
			m.Routees[i] = ref
		}
		return nil
	case *vivid.RouterBroadcast:
		var err error
		m.Message, err = c.Codec.Decode(r)
		if _, nested := m.Message.(*vivid.RouterBroadcast); nested {
			return vivid.ErrorIllegalArgument
		}
		return err
	}
	return vivid.ErrorIllegalArgument
}
