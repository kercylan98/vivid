// Package delivery 实现可靠投递协议、有界发送队列及可选磁盘待发队列。
package delivery

import (
	"errors"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/kercylan98/vivid/internal/topic"
)

const Path = "/@delivery"
const MaxMessageBytes = 1 << 20
const MaxPending = 32768
const MaxBytes = 16 << 20
const MaxSessions = 1024

const (
	Open uint8 = iota + 1
	Push
	Poll
	Release
)
const (
	Ready uint8 = iota + 1
	Pending
	Confirmed
	Busy
	Missing
	Stale
	Invalid
	Closed
)

var ErrInvalid = errors.New("invalid reliable delivery protocol")

type Request struct {
	Op                          uint8
	Consumer, Producer, Session string
	Sequence                    uint64
	Data                        []byte
}
type Response struct {
	Code                        uint8
	Consumer, Producer, Session string
	Sequence, Confirmed         uint64
	Credit                      uint32
}

func (r *Request) Valid() bool {
	if r == nil || !topic.ValidName(r.Consumer) || !topic.ValidName(r.Producer) || r.Sequence == 0 || r.Sequence == ^uint64(0) {
		return false
	}
	if r.Op < Open || r.Op > Release {
		return false
	}
	if r.Op == Open {
		return r.Session == "" && len(r.Data) == 0
	}
	if !topic.ValidName(r.Session) {
		return false
	}
	if r.Op == Push {
		return len(r.Data) > 0 && len(r.Data) <= MaxMessageBytes
	}
	return len(r.Data) == 0
}
func (*Request) Encode(w *serialization.Writer, m any) error {
	r := m.(*Request)
	if !r.Valid() {
		return ErrInvalid
	}
	return w.Write(r.Op, r.Consumer, r.Producer, r.Session, r.Sequence, r.Data).Err()
}
func (*Request) Decode(r *serialization.Reader, m any) error {
	v := m.(*Request)
	if err := r.Read(&v.Op, &v.Consumer, &v.Producer, &v.Session, &v.Sequence, &v.Data); err != nil {
		return err
	}
	if !v.Valid() {
		return ErrInvalid
	}
	return nil
}
func (*Response) Encode(w *serialization.Writer, m any) error {
	r := m.(*Response)
	return w.Write(r.Code, r.Consumer, r.Producer, r.Session, r.Sequence, r.Confirmed, r.Credit).Err()
}
func (*Response) Decode(r *serialization.Reader, m any) error {
	v := m.(*Response)
	return r.Read(&v.Code, &v.Consumer, &v.Producer, &v.Session, &v.Sequence, &v.Confirmed, &v.Credit)
}
