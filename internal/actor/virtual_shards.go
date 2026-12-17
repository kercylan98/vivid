package actor

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/kercylan98/vivid/internal/virtual"
)

// logicalShard 固定映射版本和字段边界；不同业务域不能因字符串拼接产生同一输入。
func logicalShard(count int, domain string, parts ...string) uint32 {
	if count <= 1 {
		return 0
	}
	h := sha256.New()
	h.Write([]byte("vivid/shard/mapping/v1\x00"))
	var length [8]byte
	for _, part := range append([]string{domain}, parts...) {
		binary.LittleEndian.PutUint64(length[:], uint64(len(part)))
		h.Write(length[:])
		h.Write([]byte(part))
	}
	digest := h.Sum(nil)
	return uint32(binary.LittleEndian.Uint64(digest[:8]) % uint64(count))
}

func (s *System) virtualCoordinatorFor(kind, name string) *virtualCoordinator {
	if len(s.virtualShards) == 0 {
		return s.virtualCoordinator
	}
	return s.virtualShards[logicalShard(len(s.virtualShards), "actor", kind, name)]
}

func (s *System) virtualCoordinators() []*virtualCoordinator {
	if len(s.virtualShards) != 0 {
		return s.virtualShards
	}
	return []*virtualCoordinator{s.virtualCoordinator}
}

func (m *virtualIngressMailbox) target(message any) *virtualIngressMailbox {
	s := m.coordinator.system
	if len(s.virtualShards) == 0 {
		return m
	}
	var group [32]byte
	var kind, name string
	var identified bool
	switch request := message.(type) {
	case *virtual.RoutedDelivery:
		if request != nil {
			group, kind, name, identified = request.Group, request.Kind, request.Name, true
		}
	case *virtual.ActivationRequest:
		if request != nil {
			group, kind, name, identified = request.Group, request.Kind, request.Name, true
		}
	case *virtual.DiscoveryRequest:
		if request != nil {
			group = request.Group
		}
	}
	if identified {
		v := s.virtualCoordinatorFor(kind, name)
		if v.gate != nil && v.gate.group == group {
			return &v.ingress
		}
		return m // 原入口返回明确无效响应，不把错误组指向其他身份。
	}
	for _, v := range s.virtualShards {
		if v != nil && v.gate != nil && v.gate.group == group {
			return &v.ingress
		}
	}
	return m
}
