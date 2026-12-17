package clusteradmin

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
)

const maxShardBackupBytes = (256 << 20) + 4096

type shardBackupEntry struct {
	ID                  uint32
	File, Group, Digest string
	Commit              uint64
}
type shardBackupManifest struct {
	Version  int
	Cluster  string
	Manifest [32]byte
	Shards   []shardBackupEntry
}

// ExportShardedBackup 从每片选定的已停止副本形成一个完整备份包，不覆盖目标。
// sources 必须覆盖全部逻辑分片；各片提交位置独立，不保证跨片同一时刻。
func ExportShardedBackup(path string, sources map[uint32]*vivid.ActorSystemClusterOptions) (err error) {
	if len(sources) == 0 || len(sources) > 256 {
		return vivid.ErrorIllegalArgument
	}
	first := sources[0]
	if first == nil || first.Sharding == nil || len(first.Sharding.Shards) != len(sources) {
		return vivid.ErrorIllegalArgument
	}
	manifest := shardBackupManifest{Version: 1, Cluster: first.Name, Manifest: clusterstore.ShardingManifest(first)}
	work, err := os.MkdirTemp("", "vivid-shard-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	for id := uint32(0); int(id) < len(sources); id++ {
		o := sources[id]
		if o == nil || o.Sharding == nil || o.Validate() != nil || o.Sharding.NodeID == 0 || clusterstore.ShardingManifest(o) != manifest.Manifest {
			return vivid.ErrorIllegalArgument
		}
		config := clusterstore.ShardConfig(o, id, o.Sharding.NodeID)
		file := fmt.Sprintf("shard-%d.backup", id)
		output := filepath.Join(work, file)
		if err := clusterstore.ExportClusterBackup(output, shardWALPath(o, id), config); err != nil {
			return err
		}
		group, commit, identity, err := clusterstore.ClusterBackupMetadata(output)
		if err != nil {
			return err
		}
		if identity != clusterstore.SnapshotIdentity(config) || group != config.GroupID {
			return clusterstore.ErrRaftIdentity
		}
		digest, err := shardBackupDigest(output)
		if err != nil {
			return err
		}
		manifest.Shards = append(manifest.Shards, shardBackupEntry{ID: id, File: file, Group: group, Digest: digest, Commit: commit})
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".vivid-shard-backup-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	writer := zip.NewWriter(file)
	meta, err := writer.CreateHeader(&zip.FileHeader{Name: "manifest.json", Method: zip.Store})
	if err == nil {
		err = json.NewEncoder(meta).Encode(manifest)
	}
	for _, entry := range manifest.Shards {
		if err != nil {
			break
		}
		var target io.Writer
		target, err = writer.CreateHeader(&zip.FileHeader{Name: entry.File, Method: zip.Store})
		if err != nil {
			break
		}
		var source *os.File
		source, err = os.Open(filepath.Join(work, entry.File))
		if err != nil {
			break
		}
		_, err = io.Copy(target, source)
		err = errors.Join(err, source.Close())
	}
	err = errors.Join(err, writer.Close())
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	return clusterstore.PublishBackupFile(temporary, path)
}

// RestoreShardedBackup 核对完整包后恢复本节点承担的初始分片，目标必须为新逻辑集群。
// 多文件发布不构成跨片事务；中途失败保留已发布副本供诊断，不自动覆盖或清空。
func RestoreShardedBackup(path string, target *vivid.ActorSystemClusterOptions) error {
	if target == nil || target.Sharding == nil || target.Sharding.NodeID == 0 || len(target.Sharding.Bootstraps) != 0 || target.Validate() != nil {
		return vivid.ErrorIllegalArgument
	}
	archive, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer archive.Close()
	if len(archive.File) != len(target.Sharding.Shards)+1 {
		return clusterstore.ErrInvalidClusterBackup
	}
	entries := make(map[string]*zip.File, len(archive.File))
	for _, file := range archive.File {
		if entries[file.Name] != nil || file.UncompressedSize64 > maxShardBackupBytes {
			return clusterstore.ErrInvalidClusterBackup
		}
		entries[file.Name] = file
	}
	meta := entries["manifest.json"]
	if meta == nil || meta.UncompressedSize64 > 1<<20 {
		return clusterstore.ErrInvalidClusterBackup
	}
	reader, err := meta.Open()
	if err != nil {
		return err
	}
	var manifest shardBackupManifest
	decoder := json.NewDecoder(io.LimitReader(reader, 1<<20))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(&manifest)
	if err == nil {
		var extra any
		if next := decoder.Decode(&extra); next != io.EOF {
			err = clusterstore.ErrInvalidClusterBackup
		}
	}
	err = errors.Join(err, reader.Close())
	if err != nil {
		return err
	}
	if manifest.Version != 1 || manifest.Cluster == target.Name || manifest.Manifest == [32]byte{} || len(manifest.Shards) != len(target.Sharding.Shards) {
		return clusterstore.ErrRaftIdentity
	}
	work, err := os.MkdirTemp("", "vivid-shard-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	var selected []uint32
	for id, entry := range manifest.Shards {
		name := fmt.Sprintf("shard-%d.backup", id)
		file := entries[name]
		if entry.ID != uint32(id) || entry.File != name || file == nil {
			return clusterstore.ErrInvalidClusterBackup
		}
		source, err := file.Open()
		if err != nil {
			return err
		}
		output := filepath.Join(work, name)
		dest, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			source.Close()
			return err
		}
		written, copyErr := io.Copy(dest, io.LimitReader(source, maxShardBackupBytes+1))
		err = errors.Join(copyErr, source.Close(), dest.Close())
		if err != nil {
			return err
		}
		if written > maxShardBackupBytes {
			return clusterstore.ErrInvalidClusterBackup
		}
		digest, err := shardBackupDigest(output)
		if err != nil {
			return err
		}
		if digest != entry.Digest {
			return clusterstore.ErrInvalidClusterBackup
		}
		group, commit, identity, err := clusterstore.ClusterBackupMetadata(output)
		if err != nil {
			return err
		}
		if group != entry.Group || group != clusterstore.ShardGroupID(manifest.Manifest, uint32(id)) || commit != entry.Commit || identity != clusterstore.SnapshotIdentity(clusterstore.RaftConfig{GroupID: group, Manifest: manifest.Manifest}) {
			return clusterstore.ErrInvalidClusterBackup
		}
		shard := target.Sharding.Shards[id]
		if !slices.Contains(shard.Voters, target.Sharding.NodeID) && !slices.Contains(shard.Learners, target.Sharding.NodeID) {
			continue
		}
		config := clusterstore.ShardConfig(target, uint32(id), target.Sharding.NodeID)
		if err := clusterstore.ValidateClusterBackupTarget(output, config); err != nil {
			return err
		}
		if _, err := os.Stat(shardWALPath(target, uint32(id))); !os.IsNotExist(err) {
			if err == nil {
				return os.ErrExist
			}
			return err
		}
		selected = append(selected, uint32(id))
	}
	if len(selected) == 0 {
		return vivid.ErrorIllegalArgument
	}
	if err := os.MkdirAll(target.Sharding.Path, 0700); err != nil {
		return err
	}
	for _, id := range selected {
		if err := clusterstore.RestoreClusterBackup(filepath.Join(work, manifest.Shards[id].File), shardWALPath(target, id), clusterstore.ShardConfig(target, id, target.Sharding.NodeID)); err != nil {
			return err
		}
	}
	return nil
}

func shardWALPath(o *vivid.ActorSystemClusterOptions, id uint32) string {
	return filepath.Join(o.Sharding.Path, fmt.Sprintf("shard-%d.wal", id))
}
func shardBackupDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return hex.EncodeToString(hash.Sum(nil)), err
}
