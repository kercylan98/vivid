package clusterstore

import (
	"bytes"
	"net/url"
	"strings"
)

// VirtualOwnershipValidation 只构造读取条件，不是可提交的写命令。
func VirtualOwnershipValidation(ownership VirtualOwnership) (Command, error) {
	change, err := ownership.Release()
	if err != nil {
		return Command{}, err
	}
	return Command{Key: change.key, ExpectedRevision: ownership.Generation, Value: encodeVirtualOwner(ownership.Owner)}, nil
}

func validOwnershipValidation(guard Command) bool {
	if guard.Operation != Noop || guard.ExpectedRevision == 0 || !validKey(guard.Key) || !strings.HasPrefix(guard.Key, virtualOwnershipPrefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(guard.Key, virtualOwnershipPrefix), "/")
	if len(parts) != 2 {
		return false
	}
	kind, kindErr := url.PathUnescape(parts[0])
	name, nameErr := url.PathUnescape(parts[1])
	key, keyErr := VirtualOwnershipKey(kind, name)
	_, ownerErr := decodeVirtualOwner(guard.Value)
	return kindErr == nil && nameErr == nil && keyErr == nil && key == guard.Key && ownerErr == nil
}

// validateOwnership 在多数派确认且日志已应用后访问同一状态机视图，不复用为后续租约。
func (s *Store) validateOwnership(guard Command) bool {
	record, exists := s.records[guard.Key]
	return exists && record.Revision == guard.ExpectedRevision && bytes.Equal(record.Value, guard.Value) && s.acceptVirtualOwner(guard.Value)
}
