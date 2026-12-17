package clusterstore

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	businessPrefix     = "\x00vivid.store/"
	maxBusinessBytes   = 16 << 20
	maxBusinessEntries = 1 << 15
)

// BusinessKey 使用命名空间字节长度分隔，用户名称不能逃逸到内部协调键或其他命名空间。
func BusinessKey(namespace, key string) (string, error) {
	if len(namespace) == 0 || len(namespace) > 128 || !utf8.ValidString(namespace) || len(key) == 0 || len(key) > 768 || !utf8.ValidString(key) {
		return "", ErrInvalidCommand
	}
	return businessPrefix + strconv.Itoa(len(namespace)) + ":" + namespace + key, nil
}

func validBusinessKey(key string) bool {
	if !strings.HasPrefix(key, businessPrefix) {
		return false
	}
	rest := key[len(businessPrefix):]
	separator := strings.IndexByte(rest, ':')
	if separator <= 0 || separator > 3 {
		return false
	}
	size := 0
	for _, digit := range []byte(rest[:separator]) {
		if digit < '0' || digit > '9' {
			return false
		}
		size = size*10 + int(digit-'0')
	}
	if rest[0] == '0' || size > 128 || len(rest) <= separator+1+size {
		return false
	}
	return len(rest)-(separator+1+size) <= 768 && utf8.ValidString(rest[separator+1:separator+1+size]) && utf8.ValidString(rest[separator+1+size:])
}

// hasCapacity 将业务 KV 与协调状态分别计量，共享的日志、磁盘和请求队列仍受原限制。
func (s *Store) hasCapacity(key string, valueBytes int) bool {
	current, exists := s.records[key]
	delta, entries := valueBytes-len(current.Value), 0
	if !exists {
		delta += len(key)
		entries = 1
	}
	if strings.HasPrefix(key, businessPrefix) {
		limits := s.storagePolicy()
		return valueBytes <= limits.ValueBytes && s.businessBytes+delta <= limits.Bytes && s.businessEntries+entries <= limits.Entries
	}
	return s.bytes-s.businessBytes+delta <= maxStateBytes && len(s.records)-s.businessEntries+entries <= maxEntries
}
