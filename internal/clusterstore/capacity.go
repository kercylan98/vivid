package clusterstore

import (
	"encoding/binary"

	"github.com/kercylan98/vivid"
)

const storagePolicyMagic = "VIVIDSL1"
const storagePolicyBytes = len(storagePolicyMagic) + 4*8

func encodeStoragePolicy(o vivid.ClusterStorageOptions) []byte {
	o = o.Effective()
	data := append([]byte(nil), storagePolicyMagic...)
	for _, value := range []int{o.Bytes, o.Entries, o.ValueBytes, o.ActorStateBytes} {
		data = binary.LittleEndian.AppendUint64(data, uint64(value))
	}
	return data
}

func decodeStoragePolicy(data []byte) (vivid.ClusterStorageOptions, error) {
	if len(data) != storagePolicyBytes || string(data[:len(storagePolicyMagic)]) != storagePolicyMagic {
		return vivid.ClusterStorageOptions{}, ErrInvalidRaftConfig
	}
	data = data[len(storagePolicyMagic):]
	var values [4]int
	for i := range values {
		v := binary.LittleEndian.Uint64(data[i*8:])
		if v > 128<<20 || v == 0 {
			return vivid.ClusterStorageOptions{}, ErrInvalidRaftConfig
		}
		values[i] = int(v)
	}
	o := vivid.ClusterStorageOptions{Bytes: values[0], Entries: values[1], ValueBytes: values[2], ActorStateBytes: values[3]}
	if o.Validate() != nil {
		return vivid.ClusterStorageOptions{}, ErrInvalidRaftConfig
	}
	return o, nil
}

func customStoragePolicy(o vivid.ClusterStorageOptions) bool {
	return o.Effective() != (vivid.ClusterStorageOptions{}).Effective()
}

func (s *Store) storagePolicy() vivid.ClusterStorageOptions { return s.limits.Effective() }
