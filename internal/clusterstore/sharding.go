package clusterstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/utils"
)

type ShardPlacement struct {
	Policy      vivid.ClusterShardOptions
	DataCenters map[uint64]string
}

func NewShardPlacement(o *vivid.ActorSystemClusterOptions, shard uint32) *ShardPlacement {
	if o == nil || o.Sharding == nil || int(shard) >= len(o.Sharding.Shards) {
		return nil
	}
	return &ShardPlacement{Policy: o.Sharding.Shards[shard], DataCenters: maps.Clone(o.Sharding.DataCenters)}
}

func (a *RaftActor) validPlacement(voters []uint64) bool {
	if a.opts.Placement == nil {
		return true
	}
	regions := make(map[uint64]string)
	if a.store != nil {
		members, _, err := a.store.RegisteredMembers()
		if err != nil {
			return false
		}
		for _, member := range members {
			regions[member.ID] = member.DataCenter
		}
	}
	return a.opts.Placement.Policy.ValidatePlacement(regions, voters) == nil
}

// ShardingManifest 固定初始目录、映射版本和地域策略，不包含本地托管或后续成员参数。
func ShardingManifest(o *vivid.ActorSystemClusterOptions) [32]byte {
	if o == nil || o.Sharding == nil {
		return [32]byte{}
	}
	data := []byte("vivid/sharding/v2\x00")
	appendString := func(s string) {
		data = binary.LittleEndian.AppendUint32(data, uint32(len(s)))
		data = append(data, s...)
	}
	appendString(o.Name)
	initial := make(map[uint64]bool)
	for _, shard := range o.Sharding.Shards {
		for _, id := range slices.Concat(shard.Voters, shard.Learners) {
			initial[id] = true
		}
	}
	ids := make([]uint64, 0, len(initial))
	for id := range initial {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(ids)))
	for _, id := range ids {
		data = binary.LittleEndian.AppendUint64(data, id)
		address, _ := utils.NormalizeRemoteAddress(o.CoordinationMembers[id])
		appendString(address)
	}
	data = binary.LittleEndian.AppendUint32(data, uint32(len(o.Sharding.Shards)))
	for _, shard := range o.Sharding.Shards {
		for _, roles := range [][]uint64{shard.Voters, shard.Learners} {
			roles = slices.Clone(roles)
			slices.Sort(roles)
			data = binary.LittleEndian.AppendUint32(data, uint32(len(roles)))
			for _, id := range roles {
				data = binary.LittleEndian.AppendUint64(data, id)
			}
		}
		appendString(shard.PrimaryDataCenter)
		data = binary.LittleEndian.AppendUint32(data, uint32(shard.MinDataCenters))
	}
	data = binary.LittleEndian.AppendUint32(data, uint32(len(ids)))
	for _, id := range ids {
		data = binary.LittleEndian.AppendUint64(data, id)
		appendString(o.Sharding.DataCenters[id])
	}
	data = append(data, encodeStoragePolicy(o.Storage)...)
	return sha256.Sum256(data)
}

func ShardPath(id uint32) string { return "/@shard-" + strconv.FormatUint(uint64(id), 10) }

// ShardGroupID 将目录身份与逻辑分片绑定，供持久化和备份共同核对。
func ShardGroupID(manifest [32]byte, shard uint32) string {
	identity := sha256.Sum256(append(append([]byte(nil), manifest[:]...), binary.LittleEndian.AppendUint32(nil, shard)...))
	return "vivid-shard/" + hex.EncodeToString(identity[:])
}

// SnapshotIdentity 将目录及单组身份绑定；普通未分片组沿用原快照格式。
func SnapshotIdentity(config RaftConfig) [32]byte {
	if config.Manifest == [32]byte{} {
		return [32]byte{}
	}
	data := append([]byte("vivid/snapshot/group/v1\x00"+config.GroupID), config.Manifest[:]...)
	return sha256.Sum256(data)
}

// ShardConfig 构造某逻辑分片的初始身份；运行期成员配置仍从该组已提交日志恢复。
func ShardConfig(o *vivid.ActorSystemClusterOptions, shard uint32, nodeID uint64) RaftConfig {
	if o == nil || o.Sharding == nil || int(shard) >= len(o.Sharding.Shards) {
		return RaftConfig{}
	}
	manifest := ShardingManifest(o)
	placement := o.Sharding.Shards[shard]
	config := RaftConfig{GroupID: ShardGroupID(manifest, shard), Manifest: manifest, NodeID: nodeID, Storage: o.Storage, Voters: slices.Clone(placement.Voters), Learners: slices.Clone(placement.Learners)}
	for _, id := range slices.Concat(placement.Voters, placement.Learners) {
		address, _ := utils.NormalizeRemoteAddress(o.CoordinationMembers[id])
		config.Registration = append(config.Registration, RegisteredMember{ID: id, Address: address, DataCenter: o.Sharding.DataCenters[id]})
	}
	if bootstrap := o.Sharding.Bootstraps[shard]; bootstrap != nil && bootstrap.NodeID == nodeID {
		config.Bootstrap = &RaftBootstrap{Address: bootstrap.Address, DataCenter: bootstrap.DataCenter, Revision: bootstrap.Revision, Digest: bootstrap.Digest}
	}
	return config
}
