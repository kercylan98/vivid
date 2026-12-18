package gossip

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"

	"github.com/kercylan98/vivid/internal/gossip/endpoint"
)

const (
	udpPacketLimit      = 1200
	udpChangeLimit      = 4
	udpPing        byte = 1
	udpPong        byte = 2
)

var errUDPPacket = errors.New("invalid gossip UDP packet")

type udpChange struct {
	id       string
	revision uint64
	status   endpoint.Status
}

// udpPacket 只传播已核实实例的有界状态增量；未知身份通过可靠通道修复。
type udpPacket struct {
	kind                                   byte
	source, session, target, targetSession string
	sequence, probe                        uint64
	digest                                 [32]byte
	changes                                []udpChange
}

func newUDPCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func encodeUDPPacket(aead cipher.AEAD, cluster string, p udpPacket) ([]byte, error) {
	if (p.kind != udpPing && p.kind != udpPong) || p.sequence == 0 || p.probe == 0 || len(p.changes) > udpChangeLimit {
		return nil, errUDPPacket
	}
	b := make([]byte, 0, 512)
	b = append(b, p.kind)
	for _, value := range []string{p.source, p.session, p.target, p.targetSession} {
		if len(value) == 0 || len(value) > 128 {
			return nil, errUDPPacket
		}
		b = append(b, byte(len(value)))
		b = append(b, value...)
	}
	b = binary.BigEndian.AppendUint64(b, p.sequence)
	b = binary.BigEndian.AppendUint64(b, p.probe)
	b = append(b, p.digest[:]...)
	b = append(b, byte(len(p.changes)))
	for _, c := range p.changes {
		if len(c.id) == 0 || len(c.id) > 128 || c.revision == 0 || c.status < endpoint.StatusJoining || c.status > endpoint.StatusRemoved {
			return nil, errUDPPacket
		}
		b = append(b, byte(len(c.id)))
		b = append(b, c.id...)
		b = binary.BigEndian.AppendUint64(b, c.revision)
		b = append(b, byte(c.status))
	}
	if len(b)+aead.Overhead() > udpPacketLimit {
		return nil, errUDPPacket
	}
	return aead.Seal(nil, nil, b, []byte("vivid-gossip-udp-v1:"+cluster)), nil
}

func decodeUDPPacket(aead cipher.AEAD, cluster string, data []byte) (udpPacket, error) {
	p := udpPacket{}
	if len(data) > udpPacketLimit || len(data) < aead.Overhead() {
		return p, errUDPPacket
	}
	b, err := aead.Open(nil, nil, data, []byte("vivid-gossip-udp-v1:"+cluster))
	if err != nil || len(b) == 0 {
		return p, errUDPPacket
	}
	p.kind, b = b[0], b[1:]
	if p.kind != udpPing && p.kind != udpPong {
		return p, errUDPPacket
	}
	readString := func() (string, bool) {
		if len(b) == 0 || b[0] == 0 || b[0] > 128 || int(b[0])+1 > len(b) {
			return "", false
		}
		n := int(b[0])
		value := string(b[1 : n+1])
		b = b[n+1:]
		return value, true
	}
	for _, field := range []*string{&p.source, &p.session, &p.target, &p.targetSession} {
		value, ok := readString()
		if !ok {
			return p, errUDPPacket
		}
		*field = value
	}
	if len(b) < 49 {
		return p, errUDPPacket
	}
	p.sequence, p.probe = binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:])
	copy(p.digest[:], b[16:48])
	count := int(b[48])
	b = b[49:]
	if p.sequence == 0 || p.probe == 0 || count > udpChangeLimit {
		return p, errUDPPacket
	}
	for range count {
		id, ok := readString()
		if !ok || len(b) < 9 {
			return p, errUDPPacket
		}
		c := udpChange{id: id, revision: binary.BigEndian.Uint64(b), status: endpoint.Status(b[8])}
		b = b[9:]
		if c.revision == 0 || c.status < endpoint.StatusJoining || c.status > endpoint.StatusRemoved {
			return p, errUDPPacket
		}
		p.changes = append(p.changes, c)
	}
	if len(b) != 0 {
		return p, errUDPPacket
	}
	return p, nil
}

// udpReplay 保留 64 个序号的滑动窗口，允许乱序但拒绝重复与过旧报文。
type udpReplay struct{ highest, seen uint64 }

func (r *udpReplay) accept(sequence uint64) bool {
	if sequence == 0 {
		return false
	}
	if sequence > r.highest {
		shift := sequence - r.highest
		if shift >= 64 {
			r.seen = 0
		} else {
			r.seen <<= shift
		}
		r.highest, r.seen = sequence, r.seen|1
		return true
	}
	shift := r.highest - sequence
	if shift >= 64 || r.seen&(uint64(1)<<shift) != 0 {
		return false
	}
	r.seen |= uint64(1) << shift
	return true
}
