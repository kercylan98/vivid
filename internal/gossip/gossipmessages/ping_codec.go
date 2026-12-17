package gossipmessages

import "github.com/kercylan98/vivid/internal/serialization"

// Encode 区分摘要与全量载荷，避免为摘要编码空成员表和空版本指针。
func (*Ping) Encode(w *serialization.Writer, message any) error {
	m := message.(*Ping)
	w.Write(m.Lightweight, m.ClusterName, m.GossipType, m.Timestamp, m.Info, m.ProbeSequence)
	if m.Lightweight {
		w.Write(m.Digest, m.Revision, m.Changes)
	} else {
		w.Write(m.MemberList, m.Version)
	}
	return w.Err()
}

func (*Ping) Decode(r *serialization.Reader, message any) error {
	m := message.(*Ping)
	if err := r.Read(&m.Lightweight, &m.ClusterName, &m.GossipType, &m.Timestamp, &m.Info, &m.ProbeSequence); err != nil {
		return err
	}
	if m.Lightweight {
		return r.Read(&m.Digest, &m.Revision, &m.Changes)
	}
	return r.Read(&m.MemberList, &m.Version)
}
